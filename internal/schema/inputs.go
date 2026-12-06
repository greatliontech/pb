package schema

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/greatliontech/glob"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/wkt"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
)

// ExplicitPathInput holds `.proto` files loaded from an explicit `inputs[].path` entry
// (`REQ-codegen-inputs`, `REQ-rule-selection-and-inputs`).
type ExplicitPathInput struct {
	Protos        map[string][]byte
	Hosts         map[string]string
	Modules       map[string]string
	Candidates    []string
	ProtectedPath string
}

// LoadExplicitPathInput resolves a file or directory `inputs[].path` entry against `world`
// and `overlay`, reusing the owned module import path when `absPath` names an existing
// owned `.proto` file and preserving validated relative slash paths otherwise.
func LoadExplicitPathInput(
	absPath string,
	rawLabel string,
	world *World,
	baseProviders map[string]int,
	overlay *Overlay,
) (*ExplicitPathInput, error) {
	raw, exists, isSym, err := overlay.ReadRegularFile(absPath)
	if err != nil {
		return nil, err
	}
	if isSym {
		return nil, fmt.Errorf("%q must not be a symbolic link", rawLabel)
	}
	if exists {
		if !strings.HasSuffix(absPath, ".proto") {
			return nil, fmt.Errorf("%q is not a .proto file or directory", rawLabel)
		}
		cleanFile := filepath.Clean(absPath)
		if canon, cErr := config.CanonicalFilePath(cleanFile); cErr == nil {
			cleanFile = canon
		}
		if world != nil {
			for imp, idx := range baseProviders {
				src := world.Sources[idx]
				if hp := src.ProtoHostPath[imp]; hp != "" && filepath.Clean(hp) == cleanFile {
					return &ExplicitPathInput{
						Protos:        map[string][]byte{imp: raw},
						Hosts:         map[string]string{imp: cleanFile},
						Modules:       map[string]string{imp: src.Module},
						Candidates:    []string{imp},
						ProtectedPath: cleanFile,
					}, nil
				}
			}
		}
		imp := filepath.ToSlash(filepath.Base(cleanFile))
		if !filepath.IsAbs(rawLabel) {
			slashRel := strings.TrimPrefix(filepath.ToSlash(rawLabel), "./")
			if mod.ValidatePaths([]string{slashRel}) == nil {
				imp = slashRel
			}
		}
		if IsWellKnownImport(imp) {
			return nil, fmt.Errorf("%q collides with an embedded google/protobuf well-known type", rawLabel)
		}
		return &ExplicitPathInput{
			Protos:        map[string][]byte{imp: raw},
			Hosts:         map[string]string{imp: cleanFile},
			Candidates:    []string{imp},
			ProtectedPath: cleanFile,
		}, nil
	}

	dirClean, dErr := config.EvalExistingPath(absPath)
	if dErr != nil {
		if overlay.HasOverlayFilesUnder(absPath) {
			dirClean = filepath.Clean(absPath)
		} else {
			return nil, dErr
		}
	}
	st, stErr := statDirOrOverlay(dirClean, overlay)
	if stErr != nil {
		return nil, stErr
	}
	if !st {
		return nil, fmt.Errorf("%q is not a directory", rawLabel)
	}

	walked, wErr := overlay.WalkRegularFiles(dirClean, func(_, relSlash string) (bool, error) {
		b := filepath.Base(filepath.FromSlash(relSlash))
		return b == ".git" || b == "@v", nil
	})
	if wErr != nil {
		return nil, wErr
	}
	protos := make(map[string][]byte)
	hosts := make(map[string]string)
	var names []string
	var validatePaths []string
	for relSlash, f := range walked {
		if config.IsProtoFileName(relSlash) {
			if IsWellKnownImport(relSlash) {
				continue
			}
			validatePaths = append(validatePaths, relSlash)
			protos[relSlash] = f.Data
			hosts[relSlash] = f.HostPath
			names = append(names, relSlash)
		}
	}
	if len(validatePaths) > 0 {
		if err := mod.ValidatePaths(validatePaths); err != nil {
			return nil, err
		}
	}
	sort.Strings(names)
	return &ExplicitPathInput{
		Protos:        protos,
		Hosts:         hosts,
		Candidates:    names,
		ProtectedPath: dirClean,
	}, nil
}

func statDirOrOverlay(dir string, overlay *Overlay) (bool, error) {
	if overlay.HasOverlayFilesUnder(dir) {
		return true, nil
	}
	st, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	return st.IsDir(), nil
}

// SelectGlobFiles filters `candidates` against `patterns` (preserving `candidates` order)
// and rejects invalid glob syntax or any pattern that matches zero candidates (`REQ-codegen-inputs`, `REQ-rule-selection-and-inputs`).
func SelectGlobFiles(candidates, patterns []string, where string, configErr error) ([]string, error) {
	if len(patterns) == 0 {
		return slices.Clone(candidates), nil
	}
	compiled := make([]*glob.Pattern, len(patterns))
	for i, raw := range patterns {
		clean := strings.TrimPrefix(strings.TrimSpace(raw), "./")
		m, err := glob.Compile(clean)
		if err != nil {
			return nil, wrapCombinedConfigErr(configErr, "%s: invalid glob %q: %v", where, raw, err)
		}
		compiled[i] = m
	}

	live := make([]bool, len(compiled))
	var selected []string
	for _, c := range candidates {
		matched := false
		for i, m := range compiled {
			if m.Match(c) {
				matched = true
				live[i] = true
			}
		}
		if matched {
			selected = append(selected, c)
		}
	}
	for i, ok := range live {
		if !ok {
			return nil, wrapCombinedConfigErr(configErr, "%s: pattern %q matched zero files", where, patterns[i])
		}
	}
	return selected, nil
}

// FilterGlobFilesAllowEmpty filters `candidates` against `patterns` without failing when a valid pattern matches zero candidates.
func FilterGlobFilesAllowEmpty(candidates, patterns []string, where string, configErr error) ([]string, error) {
	if len(patterns) == 0 {
		return slices.Clone(candidates), nil
	}
	compiled := make([]*glob.Pattern, len(patterns))
	for i, raw := range patterns {
		clean := strings.TrimPrefix(strings.TrimSpace(raw), "./")
		m, err := glob.Compile(clean)
		if err != nil {
			return nil, wrapCombinedConfigErr(configErr, "%s: invalid glob %q: %v", where, raw, err)
		}
		compiled[i] = m
	}
	var selected []string
	for _, c := range candidates {
		for _, m := range compiled {
			if m.Match(c) {
				selected = append(selected, c)
				break
			}
		}
	}
	return selected, nil
}

// TopologicalProtoOrder returns all reachable `FileDescriptorProto` paths starting from `roots`
// in dependency-before-importer order (including reachable `option_dependency` entries).
func TopologicalProtoOrder(roots []string, pool map[string]*descriptorpb.FileDescriptorProto, configErr error) ([]string, error) {
	var order []string
	seen := make(map[string]bool, len(pool))
	active := make(map[string]bool, len(pool))

	var visit func(p string) error
	visit = func(p string) error {
		if seen[p] {
			return nil
		}
		if active[p] {
			return wrapCombinedConfigErr(configErr, "import cycle involving %q", p)
		}
		fdp, ok := pool[p]
		if !ok {
			if IsWellKnownImport(p) {
				return nil
			}
			return wrapCombinedConfigErr(configErr, "missing dependency %q in descriptor inputs", p)
		}
		active[p] = true
		for _, dep := range fdp.GetDependency() {
			if err := visit(dep); err != nil {
				return err
			}
		}
		for _, odep := range fdp.GetOptionDependency() {
			if _, inPool := pool[odep]; inPool || IsWellKnownImport(odep) {
				if err := visit(odep); err != nil {
					return err
				}
			}
		}
		delete(active, p)
		seen[p] = true
		order = append(order, p)
		return nil
	}

	for _, r := range roots {
		if err := visit(r); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// InputSpecOptions configures unified `[]config.InputSpec` resolution across `check` and `gen`.
type InputSpecOptions struct {
	World     *World
	BaseDir   string
	Overlay   *Overlay
	Inputs    []config.InputSpec
	ConfigErr error
}

// ResolvedInputSpecs holds the resolved source bytes, descriptor sets, target lists,
// host-path mappings, module ownership map, and protected paths for an `inputs` array.
type ResolvedInputSpecs struct {
	SourceBytes      map[string][]byte
	ProtoTargets     []string
	DescSets         []*descriptorpb.FileDescriptorSet
	AllTargets       []string
	HostByImport     map[string]string // all owned/explicit-path host paths
	UnitHostByImport map[string]string // host paths belonging to BaseDir or explicit `path` inputs
	FileModule       map[string]string
	ProtectedPaths   []string
}

// ResolveInputSpecs resolves explicit `module`, `path`, and `descriptor_set` entries in `opts.Inputs`
// (`REQ-codegen-inputs`, `REQ-rule-selection-and-inputs`).
func ResolveInputSpecs(opts InputSpecOptions) (*ResolvedInputSpecs, error) {
	baseProviders, err := opts.World.Providers()
	if err != nil {
		return nil, err
	}
	sourceBytes := make(map[string][]byte, len(baseProviders))
	sourceLabels := make(map[string]string, len(baseProviders))
	sourceHosts := make(map[string]string, len(baseProviders))
	fileModule := make(map[string]string, len(baseProviders))
	hostByImport := make(map[string]string)
	unitHostByImport := make(map[string]string)

	baseDir := opts.BaseDir
	if baseDir == "" {
		baseDir = opts.World.WorkingDir
	}
	cleanBase := filepath.Clean(baseDir)
	if eval, eErr := config.EvalExistingPath(cleanBase); eErr == nil {
		cleanBase = eval
	}

	for p, idx := range baseProviders {
		src := opts.World.Sources[idx]
		sourceBytes[p] = src.ProtoFiles[p]
		sourceLabels[p] = src.Label
		if hp := src.ProtoHostPath[p]; hp != "" {
			sourceHosts[p] = filepath.Clean(hp)
		}
		fileModule[p] = src.Module
	}

	var protoTargets []string
	seenProtoTarget := make(map[string]bool)
	var descSets []*descriptorpb.FileDescriptorSet
	var descTargets []string
	seenDescTarget := make(map[string]bool)
	var protected []string

	for i, in := range opts.Inputs {
		where := fmt.Sprintf("inputs[%d]", i)
		switch {
		case in.Module != "":
			foundIdx := -1
			for idx, src := range opts.World.Sources {
				if src.Module == in.Module {
					foundIdx = idx
					break
				}
			}
			if foundIdx < 0 {
				return nil, wrapCombinedConfigErr(opts.ConfigErr, "%s: module %q is not in the workspace or dependencies", where, in.Module)
			}
			src := opts.World.Sources[foundIdx]
			srcDirClean := ""
			if src.ModuleDir != "" {
				srcDirClean = filepath.Clean(src.ModuleDir)
				if eval, eErr := config.EvalExistingPath(srcDirClean); eErr == nil {
					srcDirClean = eval
				}
			}
			matched, fErr := SelectGlobFiles(src.SortedProtos(), in.Files, where+".files", opts.ConfigErr)
			if fErr != nil {
				return nil, fErr
			}
			for _, imp := range matched {
				if !seenProtoTarget[imp] {
					seenProtoTarget[imp] = true
					protoTargets = append(protoTargets, imp)
				}
				if src.IsOwned() && src.ProtoHostPath[imp] != "" {
					hp := filepath.Clean(src.ProtoHostPath[imp])
					protected = append(protected, hp)
					hostByImport[imp] = hp
					if srcDirClean == cleanBase {
						unitHostByImport[imp] = hp
					}
				}
			}

		case in.Path != "":
			absPath := in.Path
			if !filepath.IsAbs(absPath) {
				absPath = filepath.Join(baseDir, filepath.FromSlash(in.Path))
			}
			loaded, pErr := LoadExplicitPathInput(absPath, in.Path, opts.World, baseProviders, opts.Overlay)
			if pErr != nil {
				return nil, wrapCombinedConfigErr(opts.ConfigErr, "%s: %v", where, pErr)
			}
			if loaded.ProtectedPath != "" {
				protected = append(protected, loaded.ProtectedPath)
			}
			matched, fErr := SelectGlobFiles(loaded.Candidates, in.Files, where+".files", opts.ConfigErr)
			if fErr != nil {
				return nil, fErr
			}
			for imp, raw := range loaded.Protos {
				if prevLabel, exists := sourceLabels[imp]; exists {
					samePhysical := sourceHosts[imp] != "" && loaded.Hosts[imp] != "" &&
						filepath.Clean(sourceHosts[imp]) == filepath.Clean(loaded.Hosts[imp])
					if !samePhysical {
						return nil, &AmbiguousImportError{
							Paths: []AmbiguousImport{{
								Path:      imp,
								Providers: []string{prevLabel, in.Path},
							}},
						}
					}
				} else {
					sourceBytes[imp] = raw
					sourceLabels[imp] = in.Path
					if hp := loaded.Hosts[imp]; hp != "" {
						sourceHosts[imp] = filepath.Clean(hp)
					}
					if m := loaded.Modules[imp]; m != "" {
						fileModule[imp] = m
					}
				}
			}
			for _, imp := range matched {
				if !seenProtoTarget[imp] {
					seenProtoTarget[imp] = true
					protoTargets = append(protoTargets, imp)
				}
				if hp := loaded.Hosts[imp]; hp != "" {
					cleanHP := filepath.Clean(hp)
					hostByImport[imp] = cleanHP
					unitHostByImport[imp] = cleanHP
					protected = append(protected, cleanHP)
				}
			}

		case in.DescriptorSet != "":
			dsPath := in.DescriptorSet
			if !filepath.IsAbs(dsPath) {
				dsPath = filepath.Join(baseDir, filepath.FromSlash(in.DescriptorSet))
			}
			raw, exists, isSym, rErr := opts.Overlay.ReadRegularFile(dsPath)
			if rErr != nil {
				return nil, wrapCombinedConfigErr(opts.ConfigErr, "%s: %v", where, rErr)
			}
			if isSym {
				return nil, wrapCombinedConfigErr(opts.ConfigErr, "%s: descriptor_set %q must not be a symbolic link", where, in.DescriptorSet)
			}
			if !exists {
				return nil, wrapCombinedConfigErr(opts.ConfigErr, "%s: descriptor_set %q: %v", where, in.DescriptorSet, fs.ErrNotExist)
			}
			cleanDS, _ := config.EvalExistingPath(dsPath)
			if cleanDS == "" {
				cleanDS = filepath.Clean(dsPath)
			}
			protected = append(protected, cleanDS)

			fds, uErr := UnmarshalIsolatedDescriptorSet(raw)
			if uErr != nil {
				return nil, wrapCombinedConfigErr(opts.ConfigErr, "%s: decoding %q: %v", where, in.DescriptorSet, uErr)
			}
			var dsFiles []string
			for _, fp := range fds.GetFile() {
				if p := fp.GetName(); p != "" && !IsWellKnownImport(p) {
					dsFiles = append(dsFiles, p)
				}
			}
			matched, fErr := SelectGlobFiles(dsFiles, in.Files, where+".files", opts.ConfigErr)
			if fErr != nil {
				return nil, fErr
			}
			descSets = append(descSets, fds)
			for _, p := range matched {
				if !seenDescTarget[p] {
					seenDescTarget[p] = true
					descTargets = append(descTargets, p)
				}
			}

		default:
			return nil, wrapCombinedConfigErr(opts.ConfigErr, "%s must set one of module, path, or descriptor_set", where)
		}
	}

	allTargets := make([]string, 0, len(protoTargets)+len(descTargets))
	seenTarget := make(map[string]bool, len(protoTargets)+len(descTargets))
	for _, p := range protoTargets {
		if !seenTarget[p] {
			seenTarget[p] = true
			allTargets = append(allTargets, p)
		}
	}
	for _, p := range descTargets {
		if !seenTarget[p] {
			seenTarget[p] = true
			allTargets = append(allTargets, p)
		}
	}

	return &ResolvedInputSpecs{
		SourceBytes:      sourceBytes,
		ProtoTargets:     protoTargets,
		DescSets:         descSets,
		AllTargets:       allTargets,
		HostByImport:     hostByImport,
		UnitHostByImport: unitHostByImport,
		FileModule:       fileModule,
		ProtectedPaths:   protected,
	}, nil
}

func isHostInsideOrEqual(child, parent string) bool {
	return config.IsPathInsideOrEqual(child, parent)
}

// NarrowInputTargets narrows `targets` against explicit CLI arguments (`REQ-schema-worlds`, `REQ-codegen-inputs`).
// When `allowEmptyMatch` is true, unmatched targets are recorded in the returned slice instead of
// returning an error (allowing multi-unit callers to validate aggregate matches).
// When `disambiguateHostPaths` is true (multiple distinct workspace-member base directories),
// CLI targets that exist on disk match solely by host path so sibling members with distinct roots
// are not pulled in via colliding logical import prefixes.
func NarrowInputTargets(
	targets []string,
	hostByImport map[string]string,
	baseDir string,
	workDir string,
	overlay *Overlay,
	cliTargets []string,
	allowEmptyMatch bool,
	disambiguateHostPaths bool,
	configErr error,
) ([]string, []bool, error) {
	var out []string
	seen := make(map[string]bool)
	matchedCLI := make([]bool, len(cliTargets))

	cleanBase := ""
	if baseDir != "" {
		cleanBase = filepath.Clean(baseDir)
		if eval, err := config.EvalExistingPath(cleanBase); err == nil {
			cleanBase = eval
		}
	}

	for k, rawT := range cliTargets {
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(workDir, rawT)
		}
		tClean := filepath.Clean(tAbs)
		if eval, err := config.EvalExistingPath(tClean); err == nil {
			tClean = eval
		}
		existsOnHost := PathExistsInOverlayOrHost(overlay, tClean)
		slashT := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(rawT), "./"), "/")
		selectAllInUnit := cleanBase != "" && existsOnHost && len(targets) > 0 && isHostInsideOrEqual(cleanBase, tClean)

		matched := false
		for _, imp := range targets {
			hp := hostByImport[imp]
			if disambiguateHostPaths && existsOnHost {
				if selectAllInUnit || (hp != "" && isHostInsideOrEqual(hp, tClean)) {
					matched = true
					if !seen[imp] {
						seen[imp] = true
						out = append(out, imp)
					}
				}
				continue
			}
			if selectAllInUnit || imp == slashT || strings.HasPrefix(imp, slashT+"/") ||
				(existsOnHost && hp != "" && isHostInsideOrEqual(hp, tClean)) {
				matched = true
				if !seen[imp] {
					seen[imp] = true
					out = append(out, imp)
				}
			}
		}
		matchedCLI[k] = matched
		if !matched && !allowEmptyMatch {
			return nil, nil, wrapCombinedConfigErr(configErr, "target %q matched zero files in configured inputs", rawT)
		}
	}
	return out, matchedCLI, nil
}

// UnmarshalIsolatedDescriptorSet decodes serialized `FileDescriptorSet` bytes using an empty
// `protoregistry.Types` resolver so `protoregistry.GlobalTypes` is never consulted (`REQ-schema-registry-isolation`).
func UnmarshalIsolatedDescriptorSet(raw []byte) (*descriptorpb.FileDescriptorSet, error) {
	var fds descriptorpb.FileDescriptorSet
	opts := proto.UnmarshalOptions{
		Resolver: new(protoregistry.Types),
	}
	if err := opts.Unmarshal(raw, &fds); err != nil {
		return nil, err
	}
	return &fds, nil
}

// CombinedLinkResult holds the topologically ordered closure and isolated registries
// produced by `LinkCombinedInputs`.
type CombinedLinkResult struct {
	Order     []string
	RawByPath map[string]*descriptorpb.FileDescriptorProto
	Set       *descriptor.Set
	FilesReg  *protoregistry.Files
	TypesReg  TypeResolver
}

// LinkCombinedInputs compiles and links mixed `.proto` source and `.binpb` `FileDescriptorSet`
// inputs in topological dependency-before-importer order (`REQ-codegen-inputs`, `REQ-rule-selection-and-inputs`),
// keeping embedded standard WKTs authoritative (`REQ-schema-wkt-authority`) and rejecting conflicting
// descriptor or source-vs-descriptor schema definitions with `configErr` when non-nil.
func LinkCombinedInputs(
	ctx context.Context,
	sourceBytes map[string][]byte,
	protoTargets []string,
	descSets []*descriptorpb.FileDescriptorSet,
	allTargets []string,
	fileModule map[string]string,
	configErr error,
) (*CombinedLinkResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	descByPath := make(map[string]*descriptorpb.FileDescriptorProto)
	for _, ds := range descSets {
		for _, fp := range ds.GetFile() {
			p := fp.GetName()
			if p == "" {
				return nil, wrapCombinedConfigErr(configErr, "descriptor set contains file with empty name")
			}
			// Embedded standard WKTs are authoritative and unshadowable (`REQ-schema-wkt-authority`).
			if IsWellKnownImport(p) {
				continue
			}
			if prev, exists := descByPath[p]; exists {
				if !equalDescriptorSchema(prev, fp) {
					return nil, wrapCombinedConfigErr(configErr, "conflicting descriptor definitions for %q across inputs", p)
				}
				if prev.SourceCodeInfo == nil && fp.SourceCodeInfo != nil {
					descByPath[p] = proto.Clone(fp).(*descriptorpb.FileDescriptorProto)
				}
				continue
			}
			descByPath[p] = proto.Clone(fp).(*descriptorpb.FileDescriptorProto)
		}
	}

	if len(protoTargets) > 0 && len(descSets) == 0 {
		parsedTrees, err := checkSourceBytesClosureImports(ctx, protoTargets, sourceBytes, fileModule)
		if err != nil {
			return nil, err
		}
		mapRes, err := source.NewMap(sourceBytes)
		if err != nil {
			return nil, err
		}
		compRes, err := compile.Compile(protoTargets, compile.Options{
			Resolver:               mapRes,
			IncludeStandardImports: true,
			IncludeImports:         true,
			IncludeSourceInfo:      true,
			RetainSourceOptions:    true,
			Trees:                  parsedTrees,
		})
		if err != nil {
			return nil, err
		}
		files := compRes.Files()
		order := make([]string, 0, len(files))
		rawByPath := make(map[string]*descriptorpb.FileDescriptorProto, len(files))
		for _, cf := range files {
			order = append(order, cf.Path())
			rawByPath[cf.Path()] = cf.SourceProto()
		}
		set := compRes.Set()
		return &CombinedLinkResult{
			Order:     order,
			RawByPath: rawByPath,
			Set:       set,
			FilesReg:  set.ProtoRegistry(),
			TypesReg:  set.Types(),
		}, nil
	}

	// Compute the exact topological dependency-before-importer order across all
	// reachable `.proto` sources, `.binpb` descriptors, and embedded WKTs first,
	// so every path materializes into a single unified `*descriptor.Set`.
	reachableOrder, err := collectMixedTopologicalOrder(allTargets, sourceBytes, descByPath, fileModule, configErr)
	if err != nil {
		return nil, err
	}

	protoReg := new(protoregistry.Files)
	builtList := make([]*descriptor.File, 0, len(reachableOrder))
	builtSet := make(map[string]bool, len(reachableOrder))
	rawByPath := make(map[string]*descriptorpb.FileDescriptorProto, len(reachableOrder))

	registerBuilt := func(df *descriptor.File) error {
		if df == nil || builtSet[df.Path()] {
			return nil
		}
		if err := protoReg.RegisterFile(df); err != nil {
			return wrapCombinedConfigErr(configErr, "registering %q: %v", df.Path(), err)
		}
		builtSet[df.Path()] = true
		builtList = append(builtList, df)
		return nil
	}

	for i := 0; i < len(reachableOrder); {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		p := reachableOrder[i]
		if IsWellKnownImport(p) {
			df, ok := wkt.Lookup(p)
			if !ok || df == nil {
				return nil, wrapCombinedConfigErr(configErr, "missing embedded WKT %q", p)
			}
			if err := registerBuilt(df); err != nil {
				return nil, err
			}
			rawByPath[p] = df.ToSourceProto()
			i++
			continue
		}

		if _, inSrc := sourceBytes[p]; inSrc {
			// Batch contiguous `.proto` entries in topological order into one `protoc-go/compile` invocation.
			var batch []string
			batchMap := make(map[string][]byte)
			for i < len(reachableOrder) {
				cand := reachableOrder[i]
				if IsWellKnownImport(cand) {
					break
				}
				raw, ok := sourceBytes[cand]
				if !ok {
					break
				}
				batch = append(batch, cand)
				batchMap[cand] = raw
				i++
			}
			batchRes, mErr := source.NewMap(batchMap)
			if mErr != nil {
				return nil, mErr
			}
			var prebuiltSet *descriptor.Set
			if len(builtList) > 0 {
				var sErr error
				prebuiltSet, sErr = descriptor.NewSet(builtList...)
				if sErr != nil {
					return nil, sErr
				}
			}
			compRes, cErr := compile.Compile(batch, compile.Options{
				Resolver:               batchRes,
				Descriptors:            prebuiltSet,
				IncludeStandardImports: true,
				IncludeImports:         true,
				IncludeSourceInfo:      true,
				RetainSourceOptions:    true,
			})
			if cErr != nil {
				return nil, cErr
			}
			for _, fp := range batch {
				cf, ok := compRes.FileByPath(fp)
				if !ok || cf.Descriptor() == nil {
					return nil, wrapCombinedConfigErr(configErr, "missing compiled descriptor for %q", fp)
				}
				compiledFDP := cf.SourceProto()
				if existingDesc, hasDesc := descByPath[fp]; hasDesc {
					if !equalDescriptorSchema(compiledFDP, existingDesc) {
						return nil, wrapCombinedConfigErr(configErr, "conflicting schema definitions for %q between .proto source and descriptor_set input", fp)
					}
				}
				if err := registerBuilt(cf.Descriptor()); err != nil {
					return nil, err
				}
				rawByPath[fp] = compiledFDP
			}
			continue
		}

		// `.binpb`-only descriptor: all its dependencies precede `p` in `reachableOrder` and are already in `protoReg`.
		fdp, ok := descByPath[p]
		if !ok {
			return nil, wrapCombinedConfigErr(configErr, "missing dependency %q", p)
		}
		for _, widx := range fdp.GetWeakDependency() {
			if widx < 0 || int(widx) >= len(fdp.GetDependency()) {
				return nil, wrapCombinedConfigErr(configErr, "descriptor %q has invalid weak_dependency index %d", p, widx)
			}
		}
		df, nErr := descriptor.BuildFile(proto.Clone(fdp).(*descriptorpb.FileDescriptorProto), protoReg, descriptor.BuildOptions{
			Fallback: wkt.FallbackResolver(),
		}, nil)
		if nErr != nil {
			return nil, wrapCombinedConfigErr(configErr, "linking descriptor %q: %v", p, nErr)
		}
		if err := registerBuilt(df); err != nil {
			return nil, err
		}
		rawByPath[p] = fdp
		i++
	}

	finalSet, err := descriptor.NewSet(builtList...)
	if err != nil {
		return nil, wrapCombinedConfigErr(configErr, "building combined descriptor set: %v", err)
	}
	return &CombinedLinkResult{
		Order:     reachableOrder,
		RawByPath: rawByPath,
		Set:       finalSet,
		FilesReg:  finalSet.ProtoRegistry(),
		TypesReg:  finalSet.Types(),
	}, nil
}

func checkSourceBytesClosureImports(
	ctx context.Context,
	entries []string,
	sourceBytes map[string][]byte,
	fileModule map[string]string,
) (map[string]*syntax.Tree, error) {
	queue := slices.Clone(entries)
	visited := make(map[string]bool, len(entries))
	trees := make(map[string]*syntax.Tree, len(entries))
	var missing []UnsatisfiedImport

	for head := 0; head < len(queue); head++ {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		p := queue[head]
		if visited[p] || IsWellKnownImport(p) {
			continue
		}
		visited[p] = true
		raw, ok := sourceBytes[p]
		if !ok {
			continue
		}
		tree, imports, pErr := parseTreeAndImports(p, raw)
		if pErr == nil {
			trees[p] = tree
		}
		// Always walk declared imports even when `pErr != nil` so missing imports are
		// reported consistently via `*UnsatisfiedImportError` (matching `World.CompileEntries`),
		// while pure syntax errors with `len(missing) == 0` fall through to `compile.Compile`.
		modLabel := fileModule[p]
		for _, imp := range imports {
			if IsWellKnownImport(imp) {
				continue
			}
			if _, exists := sourceBytes[imp]; !exists {
				missing = append(missing, UnsatisfiedImport{
					Module: modLabel,
					File:   p,
					Import: imp,
				})
				continue
			}
			if !visited[imp] {
				queue = append(queue, imp)
			}
		}
	}
	if len(missing) > 0 {
		return nil, newUnsatisfiedImportError(missing)
	}
	return trees, nil
}

func wrapCombinedConfigErr(configErr error, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if configErr != nil {
		return fmt.Errorf("%w: %s", configErr, msg)
	}
	return fmt.Errorf("%s", msg)
}

func collectMixedTopologicalOrder(
	roots []string,
	sourceBytes map[string][]byte,
	descByPath map[string]*descriptorpb.FileDescriptorProto,
	fileModule map[string]string,
	configErr error,
) ([]string, error) {
	var order []string
	seen := make(map[string]bool)
	active := make(map[string]bool)
	parsedImports := make(map[string][]string)
	var missing []UnsatisfiedImport
	var firstParseErr error

	hasProvider := func(imp string) bool {
		if IsWellKnownImport(imp) {
			return true
		}
		if _, inSrc := sourceBytes[imp]; inSrc {
			return true
		}
		return descByPath[imp] != nil
	}

	var visit func(p string) error
	visit = func(p string) error {
		if seen[p] {
			return nil
		}
		if active[p] {
			return wrapCombinedConfigErr(configErr, "import cycle involving %q", p)
		}
		active[p] = true

		switch {
		case IsWellKnownImport(p):
			df, ok := wkt.Lookup(p)
			if !ok || df == nil {
				return wrapCombinedConfigErr(configErr, "missing embedded WKT %q", p)
			}
			for i, imps := 0, df.Imports(); i < imps.Len(); i++ {
				if err := visit(imps.Get(i).Path()); err != nil {
					return err
				}
			}
			for i, oimps := 0, df.OptionImports(); i < oimps.Len(); i++ {
				if err := visit(oimps.Get(i).Path()); err != nil {
					return err
				}
			}

		default:
			if raw, inSrc := sourceBytes[p]; inSrc {
				imps, ok := parsedImports[p]
				if !ok {
					var pErr error
					_, imps, pErr = parseTreeAndImports(p, raw)
					if pErr != nil && firstParseErr == nil {
						firstParseErr = wrapCombinedConfigErr(configErr, "%v", pErr)
					}
					parsedImports[p] = imps
				}
				for _, dep := range imps {
					if !hasProvider(dep) {
						missing = append(missing, UnsatisfiedImport{
							Module: fileModule[p],
							File:   p,
							Import: dep,
						})
						continue
					}
					if err := visit(dep); err != nil {
						return err
					}
				}
				break
			}
			fdp, ok := descByPath[p]
			if !ok {
				return wrapCombinedConfigErr(configErr, "missing dependency %q in descriptor inputs", p)
			}
			for _, dep := range fdp.GetDependency() {
				if !hasProvider(dep) {
					missing = append(missing, UnsatisfiedImport{
						Module: fileModule[p],
						File:   p,
						Import: dep,
					})
					continue
				}
				if err := visit(dep); err != nil {
					return err
				}
			}
			for _, odep := range fdp.GetOptionDependency() {
				if hasProvider(odep) {
					if err := visit(odep); err != nil {
						return err
					}
				}
			}
		}

		delete(active, p)
		seen[p] = true
		order = append(order, p)
		return nil
	}

	for _, r := range roots {
		if err := visit(r); err != nil {
			return nil, err
		}
	}
	if len(missing) > 0 {
		return nil, newUnsatisfiedImportError(missing)
	}
	if firstParseErr != nil {
		return nil, firstParseErr
	}
	return order, nil
}

func equalDescriptorSchema(a, b *descriptorpb.FileDescriptorProto) bool {
	return proto.Equal(stripNonSchemaMetadata(a), stripNonSchemaMetadata(b))
}

func stripNonSchemaMetadata(src *descriptorpb.FileDescriptorProto) *descriptorpb.FileDescriptorProto {
	c := proto.Clone(src).(*descriptorpb.FileDescriptorProto)
	c.SourceCodeInfo = nil
	c.OptionDependency = nil
	c.Options = nil

	var stripEnum func(e *descriptorpb.EnumDescriptorProto)
	stripEnum = func(e *descriptorpb.EnumDescriptorProto) {
		e.Options = nil
		for _, v := range e.Value {
			v.Options = nil
		}
	}
	var stripMsg func(m *descriptorpb.DescriptorProto)
	stripMsg = func(m *descriptorpb.DescriptorProto) {
		m.Options = nil
		for _, f := range m.Field {
			f.Options = nil
		}
		for _, ext := range m.Extension {
			ext.Options = nil
		}
		for _, o := range m.OneofDecl {
			o.Options = nil
		}
		for _, er := range m.ExtensionRange {
			er.Options = nil
		}
		for _, ne := range m.EnumType {
			stripEnum(ne)
		}
		for _, nm := range m.NestedType {
			stripMsg(nm)
		}
	}

	for _, m := range c.MessageType {
		stripMsg(m)
	}
	for _, e := range c.EnumType {
		stripEnum(e)
	}
	for _, s := range c.Service {
		s.Options = nil
		for _, m := range s.Method {
			m.Options = nil
		}
	}
	for _, ext := range c.Extension {
		ext.Options = nil
	}
	return c
}

type manifestDSRef struct {
	absPath     string
	sourceLabel string
	raw         []byte
}

func collectManifestDSRefs(
	world *World,
	overlay *Overlay,
	cfgOverride *config.Manifest,
	cfgDir string,
) []manifestDSRef {
	if world == nil {
		return nil
	}
	var refs []manifestDSRef
	seenAbs := make(map[string]bool)
	collectInputs := func(baseDir, ownerLabel string, inputs []config.InputSpec) {
		for _, in := range inputs {
			if in.DescriptorSet == "" {
				continue
			}
			dsPath := in.DescriptorSet
			if !filepath.IsAbs(dsPath) {
				dsPath = filepath.Join(baseDir, filepath.FromSlash(dsPath))
			}
			clean, err := cleanAbsFilePath(dsPath)
			if err != nil || seenAbs[clean] {
				continue
			}
			raw, exists, isSym, rErr := overlay.ReadRegularFile(clean)
			if rErr != nil || !exists || isSym {
				continue
			}
			seenAbs[clean] = true
			label := filepath.ToSlash(in.DescriptorSet)
			if ownerLabel != "" && ownerLabel != "." {
				label = ownerLabel + " (" + label + ")"
			}
			refs = append(refs, manifestDSRef{
				absPath:     clean,
				sourceLabel: label,
				raw:         raw,
			})
		}
	}
	collectManifest := func(baseDir, ownerLabel string, m *config.Manifest) {
		m.ForEachInputSpec(func(in config.InputSpec) {
			collectInputs(baseDir, ownerLabel, []config.InputSpec{in})
		})
	}
	if cfgOverride != nil && cfgDir != "" {
		collectManifest(cfgDir, cmp.Or(cfgOverride.Module, "."), cfgOverride)
	}
	for _, src := range world.Sources {
		if src.IsOwned() && src.Manifest != nil {
			collectManifest(src.ModuleDir, src.Label, src.Manifest)
		}
	}
	slices.SortFunc(refs, func(a, b manifestDSRef) int { return strings.Compare(a.absPath, b.absPath) })
	return refs
}

type manifestDescEntry struct {
	sourceLabel string
	dsAbsPaths  []string
	fdp         *descriptorpb.FileDescriptorProto
	conflictErr error
}

type manifestDescIndex struct {
	byPath   map[string]*manifestDescEntry
	byDSFile map[string][]*descriptorpb.FileDescriptorProto
}

func indexManifestDescriptors(world *World) *manifestDescIndex {
	idx := &manifestDescIndex{
		byPath:   make(map[string]*manifestDescEntry),
		byDSFile: make(map[string][]*descriptorpb.FileDescriptorProto),
	}
	if world == nil {
		return idx
	}
	refs := collectManifestDSRefs(world, world.overlay, world.cfgOverride, world.cfgDir)
	for _, ref := range refs {
		fds, err := UnmarshalIsolatedDescriptorSet(ref.raw)
		if err != nil {
			continue
		}
		for _, fp := range fds.GetFile() {
			p := fp.GetName()
			if p == "" || IsWellKnownImport(p) {
				continue
			}
			cloned := proto.Clone(fp).(*descriptorpb.FileDescriptorProto)
			idx.byDSFile[ref.absPath] = append(idx.byDSFile[ref.absPath], cloned)
			if prev, dup := idx.byPath[p]; dup {
				if !slices.Contains(prev.dsAbsPaths, ref.absPath) {
					prev.dsAbsPaths = append(prev.dsAbsPaths, ref.absPath)
				}
				if prev.conflictErr == nil && !equalDescriptorSchema(prev.fdp, cloned) {
					prev.conflictErr = fmt.Errorf("conflicting descriptor definitions for %q between %s and %s", p, prev.sourceLabel, ref.sourceLabel)
				} else if prev.conflictErr == nil && prev.fdp.SourceCodeInfo == nil && cloned.SourceCodeInfo != nil {
					prev.fdp = cloned
				}
				continue
			}
			idx.byPath[p] = &manifestDescEntry{
				sourceLabel: ref.sourceLabel,
				dsAbsPaths:  []string{ref.absPath},
				fdp:         cloned,
			}
		}
	}
	return idx
}

// LoadManifestDescriptorSet collects all `descriptor_set` `.binpb` inputs declared
// across `world`'s owned manifests (and optional `cfgOverride` at `cfgDir`), computes
// a deterministic SHA-256 content signature (including any transitive `.proto`
// dependencies resolved from `providers`), and links them into a unified `*descriptor.Set`.
func LoadManifestDescriptorSet(
	world *World,
	overlay *Overlay,
	providers map[string]int,
	cfgOverride *config.Manifest,
	cfgDir string,
) (*descriptor.Set, [32]byte) {
	var zero [32]byte
	refs := collectManifestDSRefs(world, overlay, cfgOverride, cfgDir)
	if len(refs) == 0 {
		return nil, zero
	}

	h := sha256.New()
	for _, ref := range refs {
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00", ref.absPath, len(ref.raw))
		_, _ = h.Write(ref.raw)
	}

	var nonWKT []*descriptorpb.FileDescriptorProto
	byPath := make(map[string]*descriptorpb.FileDescriptorProto)
	hasConflict := false
	for _, ref := range refs {
		fds, err := UnmarshalIsolatedDescriptorSet(ref.raw)
		if err != nil {
			continue
		}
		for _, fp := range fds.GetFile() {
			p := fp.GetName()
			if p == "" || IsWellKnownImport(p) {
				continue
			}
			if prev, dup := byPath[p]; dup {
				if !equalDescriptorSchema(prev, fp) {
					hasConflict = true
				} else if prev.SourceCodeInfo == nil && fp.SourceCodeInfo != nil {
					cloned := proto.Clone(fp).(*descriptorpb.FileDescriptorProto)
					byPath[p] = cloned
					for idx, existing := range nonWKT {
						if existing.GetName() == p {
							nonWKT[idx] = cloned
							break
						}
					}
				}
				continue
			}
			cloned := proto.Clone(fp).(*descriptorpb.FileDescriptorProto)
			byPath[p] = cloned
			nonWKT = append(nonWKT, cloned)
		}
	}

	// Include any omitted `--exclude-imports` dependencies (direct, `option_dependency`, and transitive)
	// resolved from `providers` in `sig` so callers invalidate caches whenever a transitive source dependency changes.
	var extSourceDeps []string
	seenExtDep := make(map[string]bool)
	enqueueExtDep := func(dep string) {
		if dep == "" || IsWellKnownImport(dep) || seenExtDep[dep] {
			return
		}
		if _, inSrc := providers[dep]; inSrc {
			seenExtDep[dep] = true
			extSourceDeps = append(extSourceDeps, dep)
		}
	}
	for _, fp := range nonWKT {
		for _, dep := range fp.GetDependency() {
			if byPath[dep] == nil {
				enqueueExtDep(dep)
			}
		}
		for _, optDep := range fp.GetOptionDependency() {
			if byPath[optDep] == nil {
				enqueueExtDep(optDep)
			}
		}
	}
	for head := 0; head < len(extSourceDeps); head++ {
		dep := extSourceDeps[head]
		raw := world.Sources[providers[dep]].ProtoFiles[dep]
		tree := syntax.Parse(raw, syntax.Options{File: dep})
		for _, sub := range tree.DeclaredImports() {
			enqueueExtDep(sub)
		}
	}
	slices.Sort(extSourceDeps)
	for _, dep := range extSourceDeps {
		raw := world.Sources[providers[dep]].ProtoFiles[dep]
		_, _ = fmt.Fprintf(h, "srcdep:%s\x00%d\x00", dep, len(raw))
		_, _ = h.Write(raw)
	}

	var sig [32]byte
	copy(sig[:], h.Sum(nil))
	if hasConflict || len(nonWKT) == 0 {
		return nil, sig
	}

	bopts := descriptor.DefaultBuildOptions()
	bopts.Fallback = &worldDescriptorFallback{
		world:         world,
		providers:     providers,
		extSourceDeps: extSourceDeps,
		wktFB:         wkt.FallbackResolver(),
	}
	built, err := descriptor.BuildFileDescriptorSet(&descriptorpb.FileDescriptorSet{File: nonWKT}, bopts)
	if err != nil {
		return nil, sig
	}
	return built, sig
}

type worldDescriptorFallback struct {
	world         *World
	providers     map[string]int
	extSourceDeps []string
	wktFB         descriptor.FallbackResolver

	once sync.Once
	res  *Result
}

func (f *worldDescriptorFallback) FindFileByPath(path string) (protoreflect.FileDescriptor, error) {
	if f.wktFB != nil {
		if fd, err := f.wktFB.FindFileByPath(path); err == nil && fd != nil {
			return fd, nil
		}
	}
	if f.world == nil {
		return nil, fmt.Errorf("not found: %s", path)
	}
	if _, ok := f.providers[path]; !ok {
		return nil, fmt.Errorf("not found: %s", path)
	}
	f.once.Do(func() {
		if len(f.extSourceDeps) > 0 {
			f.res, _ = f.world.compileEntries(context.Background(), f.extSourceDeps, false)
		}
	})
	if f.res != nil && f.res.Set != nil {
		if fd, err := f.res.Set.FindFileByPath(path); err == nil && fd != nil {
			return fd, nil
		}
	}
	if single, err := f.world.compileEntries(context.Background(), []string{path}, false); err == nil && single != nil && single.Set != nil {
		return single.Set.FindFileByPath(path)
	}
	return nil, fmt.Errorf("not found: %s", path)
}
