// Package gen implements pb's unified code generation pipeline, OCI plugin
// acquisition and offline provenance verification, native cross-platform
// sandboxing with container fallback, insertion-point merging and os.Root
// atomic output staging, and daemonless multi-platform plugin publishing
// (docs/specs/generation.md, docs/specs/provenance.md).
package gen

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/glob"
	"github.com/greatliontech/protoc-go/descriptor"
	protoplugin "github.com/greatliontech/protoc-go/plugin"
	"github.com/greatliontech/protoc-go/wkt"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/schema"
)

// Sentinel errors classifying code generation failures.
var (
	ErrConfig   = errors.New("invalid generation configuration")
	ErrOverride = errors.New("invalid file-option override")
	ErrRequest  = errors.New("invalid code generation request")
	ErrVerify   = errors.New("plugin verification failed")
	ErrRunner   = errors.New("plugin execution failed")
	ErrOutput   = errors.New("plugin output rejected")
	ErrPublish  = errors.New("plugin build or publish failed")
)

// CompiledInputs holds the linked descriptor closure, selected generation
// targets, isolated extension/type registries, and module ownership facts
// resolved for one generation job (`REQ-codegen-inputs`).
type CompiledInputs struct {
	// Order lists all reachable FileDescriptorProto import paths in topological
	// dependency-before-importer order.
	Order []string
	// Protos maps each path in Order to a fresh, isolated FileDescriptorProto
	// carrying full SourceCodeInfo and source-retention options.
	Protos map[string]*descriptorpb.FileDescriptorProto
	// Targets lists the primary `.proto` import paths selected for generation
	// (after any CLI target narrowing).
	Targets []string
	// ConfiguredTargets lists all `.proto` import paths selected by `pb.yaml`
	// BEFORE CLI target narrowing, so per-plugin `files` globs validate against
	// the manifest's configured population (`REQ-codegen-inputs`, `REQ-codegen-request`).
	ConfiguredTargets []string
	// CLITargeted reports whether explicit CLI targets narrowed this invocation.
	CLITargeted bool
	// FilesReg and TypesReg are isolated registries built solely from Order.
	FilesReg *protoregistry.Files
	TypesReg schema.TypeResolver
	// FileModule maps an import path in Order to its owning module path ("" for
	// local path/descriptor_set inputs and embedded WKTs).
	FileModule map[string]string
	// BuildModules holds every module path present in the active build graph.
	BuildModules map[string]bool
	// ProtectedPaths lists host file and directory paths read by explicit inputs
	// so `clean` safety validation never deletes input artifacts.
	ProtectedPaths []string
	// MatchedCLITargets records, for each entry in `InputOptions.Targets`,
	// whether at least one input file in this unit matched that CLI target.
	MatchedCLITargets []bool
}

// InputOptions configures `ResolveInputs`.
type InputOptions struct {
	World              *schema.World
	BaseDir            string
	Manifest           *config.Manifest
	Inputs             []config.InputSpec
	Targets            []string
	Overlay            *schema.Overlay
	OwnedRelDir        string
	HasOwnedRelDir     bool
	MultiUnitWorkspace bool
}

// ResolveInputs resolves and compiles a generation job's `inputs` (or the
// enclosing owned module when `inputs` is omitted and `module` is set, failing
// closed when `module` is omitted and `inputs` is empty) across workspace
// modules, external `deps`, local `.proto` directories/files, and `.binpb`
// descriptor sets (`REQ-codegen-inputs`).
func ResolveInputs(ctx context.Context, opts InputOptions) (*CompiledInputs, error) {
	if opts.World == nil {
		return nil, fmt.Errorf("%w: nil schema world", ErrConfig)
	}
	baseDir := opts.BaseDir
	if baseDir == "" {
		baseDir = opts.World.WorkingDir
	}

	buildModules := make(map[string]bool)
	for _, src := range opts.World.Sources {
		if src.Module != "" {
			buildModules[src.Module] = true
		}
	}
	if opts.Manifest != nil && opts.Manifest.Module != "" {
		buildModules[opts.Manifest.Module] = true
	}

	if len(opts.Inputs) == 0 {
		if opts.Manifest != nil && opts.Manifest.Module == "" && opts.World.Mode != schema.ModeManifestFree {
			return nil, fmt.Errorf("%w: generate.inputs is required when module is omitted in pb.yaml", ErrConfig)
		}
		return resolveDefaultModuleInputs(ctx, opts, baseDir, buildModules)
	}
	return resolveExplicitInputs(ctx, opts, baseDir, buildModules)
}

func resolveDefaultModuleInputs(
	ctx context.Context,
	opts InputOptions,
	baseDir string,
	buildModules map[string]bool,
) (*CompiledInputs, error) {
	var hostSet map[string]bool
	var matchedCLI []bool
	var configuredTargets []string
	seenCfgImp := make(map[string]bool)
	for _, src := range opts.World.Sources {
		if !src.IsOwned() {
			continue
		}
		if opts.HasOwnedRelDir && src.RelDir != opts.OwnedRelDir {
			continue
		}
		for _, imp := range src.SortedProtos() {
			if !seenCfgImp[imp] {
				seenCfgImp[imp] = true
				configuredTargets = append(configuredTargets, imp)
			}
		}
	}

	if len(opts.Targets) == 0 {
		ownedHostPaths, err := opts.World.SelectOwnedHostPaths(nil)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrConfig, err)
		}
		hostSet = make(map[string]bool, len(ownedHostPaths))
		for _, hp := range ownedHostPaths {
			hostSet[filepath.Clean(hp)] = true
		}
	} else {
		matchedCLI = make([]bool, len(opts.Targets))
		hostSet = make(map[string]bool)

		unitHostSet := make(map[string]bool)
		for _, src := range opts.World.Sources {
			if !src.IsOwned() {
				continue
			}
			if opts.HasOwnedRelDir && src.RelDir != opts.OwnedRelDir {
				continue
			}
			for _, imp := range src.SortedProtos() {
				unitHostSet[filepath.Clean(src.ProtoHostPath[imp])] = true
			}
		}

		cleanBase := filepath.Clean(baseDir)
		if eval, eErr := config.EvalExistingPath(cleanBase); eErr == nil {
			cleanBase = eval
		}

		for k, rawT := range opts.Targets {
			singlePaths, sErr := opts.World.SelectOwnedHostPaths([]string{rawT})
			if sErr != nil {
				if !opts.MultiUnitWorkspace {
					return nil, fmt.Errorf("%w: %v", ErrConfig, sErr)
				}
				continue
			}
			for _, hp := range singlePaths {
				chp := filepath.Clean(hp)
				if unitHostSet[chp] {
					hostSet[chp] = true
					matchedCLI[k] = true
				}
			}
			if !matchedCLI[k] {
				tAbs := rawT
				if !filepath.IsAbs(tAbs) {
					tAbs = filepath.Join(opts.World.WorkingDir, rawT)
				}
				tClean := filepath.Clean(tAbs)
				if eval, eErr := config.EvalExistingPath(tClean); eErr == nil {
					tClean = eval
				}
				if len(unitHostSet) > 0 && pathExistsInOverlayOrHost(opts.Overlay, tClean) && isHostInsideOrEq(cleanBase, tClean) {
					for chp := range unitHostSet {
						hostSet[chp] = true
					}
					matchedCLI[k] = true
				}
			}
			if !matchedCLI[k] && !opts.MultiUnitWorkspace {
				return nil, fmt.Errorf("%w: target %q matched zero files in generation inputs", ErrConfig, rawT)
			}
		}

		if opts.MultiUnitWorkspace && len(hostSet) == 0 {
			return &CompiledInputs{
				ConfiguredTargets: configuredTargets,
				CLITargeted:       true,
				BuildModules:      buildModules,
				MatchedCLITargets: matchedCLI,
			}, nil
		}
	}

	var targets []string
	seenImp := make(map[string]bool, len(hostSet))
	var protected []string
	for _, src := range opts.World.Sources {
		if !src.IsOwned() {
			continue
		}
		if opts.HasOwnedRelDir && src.RelDir != opts.OwnedRelDir {
			continue
		}
		for _, imp := range src.SortedProtos() {
			hp := filepath.Clean(src.ProtoHostPath[imp])
			if hostSet[hp] && !seenImp[imp] {
				seenImp[imp] = true
				targets = append(targets, imp)
				protected = append(protected, hp)
			}
		}
	}

	res, err := opts.World.CompileEntries(ctx, targets)
	if err != nil {
		return nil, err
	}
	filesReg, typesReg, err := res.IsolatedRegistry()
	if err != nil {
		return nil, err
	}

	topo := res.Topological()
	order := make([]string, 0, len(topo))
	protos := make(map[string]*descriptorpb.FileDescriptorProto, len(topo))
	fileModule := make(map[string]string, len(topo))
	for _, fd := range topo {
		p := fd.Path()
		order = append(order, p)
		rawSrc := res.SourceProto(p)
		if rawSrc == nil {
			rawSrc = descriptor.ToFileDescriptorProto(fd)
		}
		fdp := proto.Clone(rawSrc).(*descriptorpb.FileDescriptorProto)
		descriptor.HydrateOptions(fdp, typesReg)
		protos[p] = fdp
		if srcIdx, ok := res.ProviderOf(p); ok && srcIdx >= 0 && srcIdx < len(opts.World.Sources) {
			fileModule[p] = opts.World.Sources[srcIdx].Module
		}
	}

	return &CompiledInputs{
		Order:             order,
		Protos:            protos,
		Targets:           targets,
		ConfiguredTargets: configuredTargets,
		CLITargeted:       len(opts.Targets) > 0,
		FilesReg:          filesReg,
		TypesReg:          typesReg,
		FileModule:        fileModule,
		BuildModules:      buildModules,
		ProtectedPaths:    protected,
		MatchedCLITargets: matchedCLI,
	}, nil
}

func resolveExplicitInputs(
	ctx context.Context,
	opts InputOptions,
	baseDir string,
	buildModules map[string]bool,
) (*CompiledInputs, error) {
	baseProviders, err := opts.World.Providers()
	if err != nil {
		return nil, err
	}
	sourceBytes := make(map[string][]byte, len(baseProviders))
	sourceLabels := make(map[string]string, len(baseProviders))
	sourceHosts := make(map[string]string, len(baseProviders))
	fileModule := make(map[string]string, len(baseProviders))
	hostByImport := make(map[string]string)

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
				return nil, fmt.Errorf("%w: %s: module %q is not in the workspace or dependencies", ErrConfig, where, in.Module)
			}
			src := opts.World.Sources[foundIdx]
			srcDirClean := ""
			if src.ModuleDir != "" {
				srcDirClean = filepath.Clean(src.ModuleDir)
				if eval, eErr := config.EvalExistingPath(srcDirClean); eErr == nil {
					srcDirClean = eval
				}
			}
			matched, fErr := selectGlobFiles(src.SortedProtos(), in.Files, where+".files")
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
					if srcDirClean == cleanBase {
						hostByImport[imp] = hp
					}
				}
			}

		case in.Path != "":
			absPath := in.Path
			if !filepath.IsAbs(absPath) {
				absPath = filepath.Join(baseDir, filepath.FromSlash(in.Path))
			}
			loaded, pErr := schema.LoadExplicitPathInput(absPath, in.Path, opts.World, baseProviders, opts.Overlay)
			if pErr != nil {
				return nil, fmt.Errorf("%w: %s: %v", ErrConfig, where, pErr)
			}
			if loaded.ProtectedPath != "" {
				protected = append(protected, loaded.ProtectedPath)
			}
			matched, fErr := selectGlobFiles(loaded.Candidates, in.Files, where+".files")
			if fErr != nil {
				return nil, fErr
			}
			for imp, raw := range loaded.Protos {
				if prevLabel, exists := sourceLabels[imp]; exists {
					samePhysical := sourceHosts[imp] != "" && loaded.Hosts[imp] != "" &&
						filepath.Clean(sourceHosts[imp]) == filepath.Clean(loaded.Hosts[imp])
					if !samePhysical {
						return nil, &schema.AmbiguousImportError{
							Paths: []schema.AmbiguousImport{{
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
				return nil, fmt.Errorf("%w: %s: %v", ErrConfig, where, rErr)
			}
			if isSym {
				return nil, fmt.Errorf("%w: %s: descriptor_set %q must not be a symbolic link", ErrConfig, where, in.DescriptorSet)
			}
			if !exists {
				return nil, fmt.Errorf("%w: %s: descriptor_set %q: %v", ErrConfig, where, in.DescriptorSet, fs.ErrNotExist)
			}
			cleanDS, _ := config.EvalExistingPath(dsPath)
			if cleanDS == "" {
				cleanDS = filepath.Clean(dsPath)
			}
			protected = append(protected, cleanDS)

			fds, uErr := schema.UnmarshalIsolatedDescriptorSet(raw)
			if uErr != nil {
				return nil, fmt.Errorf("%w: %s: decoding %q: %v", ErrConfig, where, in.DescriptorSet, uErr)
			}
			var dsFiles []string
			for _, fp := range fds.GetFile() {
				if p := fp.GetName(); p != "" && !schema.IsWellKnownImport(p) {
					dsFiles = append(dsFiles, p)
				}
			}
			matched, fErr := selectGlobFiles(dsFiles, in.Files, where+".files")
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
			return nil, fmt.Errorf("%w: %s must set one of module, path, or descriptor_set", ErrConfig, where)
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

	configuredTargets := slices.Clone(allTargets)
	var matchedCLI []bool
	if len(opts.Targets) > 0 {
		allTargets, matchedCLI, err = narrowTargetsByCLI(allTargets, hostByImport, baseDir, opts.World.WorkingDir, opts.Overlay, opts.Targets, opts.MultiUnitWorkspace)
		if err != nil {
			return nil, err
		}
		if opts.MultiUnitWorkspace && len(allTargets) == 0 {
			return &CompiledInputs{
				ConfiguredTargets: configuredTargets,
				CLITargeted:       true,
				BuildModules:      buildModules,
				ProtectedPaths:    protected,
				MatchedCLITargets: matchedCLI,
			}, nil
		}
		narrowedSet := make(map[string]bool, len(allTargets))
		for _, p := range allTargets {
			narrowedSet[p] = true
		}
		var keptProto []string
		for _, p := range protoTargets {
			if narrowedSet[p] {
				keptProto = append(keptProto, p)
			}
		}
		protoTargets = keptProto
	}

	linked, err := schema.LinkCombinedInputs(ctx, sourceBytes, protoTargets, descSets, allTargets, ErrConfig)
	if err != nil {
		return nil, err
	}
	order := linked.Order
	rawProtos := linked.RawByPath
	filesReg := linked.FilesReg
	typesReg := linked.TypesReg

	protos := make(map[string]*descriptorpb.FileDescriptorProto, len(order))
	for _, p := range order {
		fdp := proto.Clone(rawProtos[p]).(*descriptorpb.FileDescriptorProto)
		descriptor.HydrateOptions(fdp, typesReg)
		protos[p] = fdp
	}

	return &CompiledInputs{
		Order:             order,
		Protos:            protos,
		Targets:           allTargets,
		ConfiguredTargets: configuredTargets,
		CLITargeted:       len(opts.Targets) > 0,
		FilesReg:          filesReg,
		TypesReg:          typesReg,
		FileModule:        fileModule,
		BuildModules:      buildModules,
		ProtectedPaths:    protected,
		MatchedCLITargets: matchedCLI,
	}, nil
}

func topologicalProtoOrder(roots []string, pool map[string]*descriptorpb.FileDescriptorProto) ([]string, error) {
	var order []string
	seen := make(map[string]bool, len(pool))
	active := make(map[string]bool, len(pool))

	var visit func(p string) error
	visit = func(p string) error {
		if seen[p] {
			return nil
		}
		if active[p] {
			return fmt.Errorf("%w: import cycle involving %q", ErrConfig, p)
		}
		fdp, ok := pool[p]
		if !ok {
			if schema.IsWellKnownImport(p) {
				return nil
			}
			return fmt.Errorf("%w: missing dependency %q in descriptor inputs", ErrConfig, p)
		}
		active[p] = true
		for _, dep := range fdp.GetDependency() {
			if err := visit(dep); err != nil {
				return err
			}
		}
		for _, odep := range fdp.GetOptionDependency() {
			if _, inPool := pool[odep]; inPool || schema.IsWellKnownImport(odep) {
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

func selectGlobFiles(candidates, patterns []string, where string) ([]string, error) {
	if len(patterns) == 0 {
		return slices.Clone(candidates), nil
	}
	compiled := make([]*glob.Pattern, len(patterns))
	for i, raw := range patterns {
		clean := strings.TrimPrefix(strings.TrimSpace(raw), "./")
		m, err := glob.Compile(clean)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: invalid glob %q: %v", ErrConfig, where, raw, err)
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
			return nil, fmt.Errorf("%w: %s: pattern %q matched zero files", ErrConfig, where, patterns[i])
		}
	}
	return selected, nil
}

func filterGlobFilesAllowEmpty(candidates, patterns []string, where string) ([]string, error) {
	if len(patterns) == 0 {
		return slices.Clone(candidates), nil
	}
	compiled := make([]*glob.Pattern, len(patterns))
	for i, raw := range patterns {
		clean := strings.TrimPrefix(strings.TrimSpace(raw), "./")
		m, err := glob.Compile(clean)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: invalid glob %q: %v", ErrConfig, where, raw, err)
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

func pathExistsInOverlayOrHost(overlay *schema.Overlay, absPath string) bool {
	if ok, err := overlay.RegularFileExists(absPath); err == nil && ok {
		return true
	}
	if overlay.HasOverlayFilesUnder(absPath) {
		return true
	}
	st, err := os.Lstat(absPath)
	return err == nil && st.Mode()&fs.ModeSymlink == 0 && st.IsDir()
}

func narrowTargetsByCLI(
	targets []string,
	hostByImport map[string]string,
	baseDir string,
	workDir string,
	overlay *schema.Overlay,
	cliTargets []string,
	multiUnitWorkspace bool,
) ([]string, []bool, error) {
	var out []string
	seen := make(map[string]bool)
	matchedCLI := make([]bool, len(cliTargets))

	cleanBase := filepath.Clean(baseDir)
	if eval, err := config.EvalExistingPath(cleanBase); err == nil {
		cleanBase = eval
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
		existsOnHost := pathExistsInOverlayOrHost(overlay, tClean)
		slashT := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(rawT), "./"), "/")
		selectAllInUnit := existsOnHost && len(targets) > 0 && isHostInsideOrEq(cleanBase, tClean)

		matched := false
		for _, imp := range targets {
			hp := hostByImport[imp]
			if multiUnitWorkspace && existsOnHost {
				// Host-path-first workspace scoping (`REQ-schema-worlds`): an existing host path
				// scopes to units containing or explicitly referencing that host path, never pulling
				// in sibling consumer units whose `inputs: [{module: ...}]` came from another directory.
				if selectAllInUnit || (hp != "" && isHostInsideOrEq(hp, tClean)) {
					matched = true
					if !seen[imp] {
						seen[imp] = true
						out = append(out, imp)
					}
				}
				continue
			}
			if selectAllInUnit || imp == slashT || strings.HasPrefix(imp, slashT+"/") ||
				(existsOnHost && hp != "" && isHostInsideOrEq(hp, tClean)) {
				matched = true
				if !seen[imp] {
					seen[imp] = true
					out = append(out, imp)
				}
			}
		}
		matchedCLI[k] = matched
		if !matched && !multiUnitWorkspace {
			return nil, nil, fmt.Errorf("%w: target %q matched zero files in generation inputs", ErrConfig, rawT)
		}
	}
	return out, matchedCLI, nil
}

// --- Declarative & CEL File-Option Overrides (`REQ-codegen-overrides`) ---

// ApplyOverrides validates and applies `overrides` in declaration order (later
// entries winning) over non-WKT files in `inputs`, supporting `preserve: true`,
// exact `value` scalar/enum/extension assignments, and bounded-cost `celEnv: 1`
// `cel` expressions over each file's pre-override descriptor (`REQ-codegen-overrides`).
func ApplyOverrides(inputs *CompiledInputs, overrides []config.OverrideSpec) error {
	if inputs == nil || len(overrides) == 0 {
		return nil
	}

	// Validate module/except scopes and mode exclusivity up front before mutating any descriptors (`REQ-codegen-overrides`).
	needsCELEnv := false
	for i, ov := range overrides {
		if ov.Module != "" && len(ov.Except) > 0 {
			return fmt.Errorf("%w: overrides[%d] cannot specify both module and except", ErrOverride, i)
		}
		if ov.Module != "" && !inputs.BuildModules[ov.Module] {
			return fmt.Errorf("%w: overrides[%d] names module %q, which is absent from the build", ErrOverride, i, ov.Module)
		}
		for _, ex := range ov.Except {
			if !inputs.BuildModules[ex] {
				return fmt.Errorf("%w: overrides[%d] excepts module %q, which is absent from the build", ErrOverride, i, ex)
			}
		}
		modes := 0
		if ov.Preserve {
			modes++
		}
		if ov.HasValue {
			modes++
		}
		if strings.TrimSpace(ov.CEL) != "" {
			modes++
			needsCELEnv = true
		} else if ov.CEL != "" {
			return fmt.Errorf("%w: overrides[%d].cel must be non-empty CEL text", ErrOverride, i)
		}
		if modes != 1 {
			return fmt.Errorf("%w: overrides[%d] must specify exactly one of preserve: true, value, or cel", ErrOverride, i)
		}
	}

	extLookup := buildFileExtensionLookup(inputs.FilesReg)

	// Snapshot each non-WKT file's authored FileOptions so `preserve: true` restores
	// the exact `.proto`-authored value over narrower paths (`REQ-codegen-overrides`),
	// and stage mutations in `workingOpts` so a failed `ApplyOverrides` call leaves
	// `inputs.Protos` completely unmutated.
	origOptions := make(map[string]*descriptorpb.FileOptions, len(inputs.Order))
	workingOpts := make(map[string]*descriptorpb.FileOptions, len(inputs.Order))
	hadNilOptions := make(map[string]bool, len(inputs.Order))
	nonWKTPaths := make([]string, 0, len(inputs.Order))
	for _, p := range inputs.Order {
		if schema.IsWellKnownImport(p) {
			continue
		}
		nonWKTPaths = append(nonWKTPaths, p)
		fdp := inputs.Protos[p]
		if fdp.Options == nil {
			hadNilOptions[p] = true
		} else {
			origOptions[p] = proto.Clone(fdp.Options).(*descriptorpb.FileOptions)
			workingOpts[p] = proto.Clone(fdp.Options).(*descriptorpb.FileOptions)
		}
	}

	var celEnv *check.Env
	var actByPath map[string]check.EntityActivation
	if needsCELEnv {
		set, err := check.NewSetFromFilesRegistry(inputs.Order, inputs.FilesReg, inputs.Protos)
		if err != nil {
			return fmt.Errorf("%w: constructing celEnv: 1 schema set: %v", ErrOverride, err)
		}
		celEnv, err = check.NewEnv(set, nil)
		if err != nil {
			return fmt.Errorf("%w: constructing celEnv: 1 environment: %v", ErrOverride, err)
		}
		acts, err := celEnv.Population(check.TargetFile, nonWKTPaths)
		if err != nil {
			return fmt.Errorf("%w: building celEnv: 1 file activations: %v", ErrOverride, err)
		}
		actByPath = make(map[string]check.EntityActivation, len(acts))
		for _, act := range acts {
			actByPath[act.Path] = act
		}
	}

	for i, ov := range overrides {
		cleanPat := strings.TrimPrefix(strings.TrimSpace(ov.Files), "./")
		pat, err := glob.Compile(cleanPat)
		if err != nil {
			return fmt.Errorf("%w: overrides[%d].files: invalid glob %q: %v", ErrOverride, i, ov.Files, err)
		}
		targetOpt, err := resolveOptionTarget(ov.Option, extLookup, inputs.TypesReg)
		if err != nil {
			return fmt.Errorf("%w: overrides[%d].option %q: %v", ErrOverride, i, ov.Option, err)
		}

		var compiledCEL *check.CompiledFileExpr
		if ov.CEL != "" {
			compiledCEL, err = celEnv.CompileFileExpr(ov.CEL)
			if err != nil {
				return fmt.Errorf("%w: overrides[%d].cel: %v", ErrOverride, i, err)
			}
			if err := compiledCEL.CheckOptionKind(targetOpt.leafField().Kind()); err != nil {
				return fmt.Errorf("%w: overrides[%d].cel (%s): %v", ErrOverride, i, ov.Option, err)
			}
		}

		for _, p := range inputs.Order {
			if schema.IsWellKnownImport(p) || !pat.Match(p) {
				continue
			}
			modPath := inputs.FileModule[p]
			if ov.Module != "" && modPath != ov.Module {
				continue
			}
			if len(ov.Except) > 0 && slices.Contains(ov.Except, modPath) {
				continue
			}

			switch {
			case ov.Preserve:
				workingOpts[p] = restoreAuthoredOptionValue(workingOpts[p], origOptions[p], hadNilOptions[p], targetOpt)

			case ov.HasValue:
				v, vErr := parseOptionScalar(targetOpt.leafField(), ov.Value)
				if vErr != nil {
					return fmt.Errorf("%w: overrides[%d] (%s on %s): %v", ErrOverride, i, ov.Option, p, vErr)
				}
				if workingOpts[p] == nil {
					workingOpts[p] = new(descriptorpb.FileOptions)
				}
				setOptionProtoreflectValue(workingOpts[p], targetOpt, v)

			default:
				act, ok := actByPath[p]
				if !ok {
					return fmt.Errorf("%w: overrides[%d].cel: missing file activation for %s", ErrOverride, i, p)
				}
				val, hasVal, evalErr := compiledCEL.Eval(act)
				if evalErr != nil {
					return fmt.Errorf("%w: overrides[%d].cel (%s on %s): %v", ErrOverride, i, ov.Option, p, evalErr)
				}
				if !hasVal {
					continue
				}
				v, vErr := celValueToOptionScalar(targetOpt.leafField(), val)
				if vErr != nil {
					return fmt.Errorf("%w: overrides[%d].cel (%s on %s): %v", ErrOverride, i, ov.Option, p, vErr)
				}
				if workingOpts[p] == nil {
					workingOpts[p] = new(descriptorpb.FileOptions)
				}
				setOptionProtoreflectValue(workingOpts[p], targetOpt, v)
			}
		}
	}

	for _, p := range nonWKTPaths {
		inputs.Protos[p].Options = workingOpts[p]
	}
	return nil
}

// ValidateOverridesCEL performs read-only `celEnv: 1` compilation and static option-type validation
// of `cel` entries in `overrides` (without mutating `inputs`), returning a map from override index
// to its error. When `inputs` is nil (for example in `pb lsp` while `.proto` files fail compilation
// or lack `pb.lock` pins), pure CEL syntax and built-in `FileOptions` scalar/subfield return-type
// mismatches are still reported while suppressing unresolved proto symbol/extension errors that
// depend on uncompiled `.proto` files.
func ValidateOverridesCEL(inputs *CompiledInputs, overrides []config.OverrideSpec) map[int]error {
	if len(overrides) == 0 {
		return nil
	}
	var out map[int]error
	record := func(idx int, err error) {
		if out == nil {
			out = make(map[int]error)
		}
		out[idx] = err
	}

	if inputs != nil {
		extLookup := buildFileExtensionLookup(inputs.FilesReg)
		var celEnv *check.Env
		for i, ov := range overrides {
			if ov.CEL == "" {
				continue
			}
			if celEnv == nil {
				set, sErr := check.NewSetFromFilesRegistry(inputs.Order, inputs.FilesReg, inputs.Protos)
				if sErr != nil {
					return out
				}
				var eErr error
				celEnv, eErr = check.NewEnv(set, nil)
				if eErr != nil {
					return out
				}
			}
			cf, cErr := celEnv.CompileFileExpr(ov.CEL)
			if cErr != nil {
				record(i, cErr)
				continue
			}
			if targetOpt, tErr := resolveOptionTarget(ov.Option, extLookup, inputs.TypesReg); tErr == nil {
				if kErr := cf.CheckOptionKind(targetOpt.leafField().Kind()); kErr != nil {
					record(i, kErr)
				}
			}
		}
		return out
	}

	var baseEnv *check.Env
	for i, ov := range overrides {
		if ov.CEL == "" {
			continue
		}
		var targetOpt resolvedOptionTarget
		hasBuiltInTarget := false
		if !strings.HasPrefix(strings.TrimSpace(ov.Option), "(") {
			if t, tErr := resolveOptionTarget(ov.Option, nil, nil); tErr == nil {
				targetOpt = t
				hasBuiltInTarget = true
			}
		}
		if baseEnv == nil {
			var eErr error
			baseEnv, eErr = check.NewEnv(nil, nil)
			if eErr != nil {
				return out
			}
		}
		if pErr := baseEnv.ParseFileExpr(ov.CEL); pErr != nil {
			record(i, pErr)
			continue
		}
		cf, cErr := baseEnv.CompileFileExpr(ov.CEL)
		if cErr != nil {
			msg := cErr.Error()
			if !strings.Contains(msg, "undeclared reference") && !strings.Contains(msg, "undefined field") {
				record(i, cErr)
			}
			continue
		}
		if hasBuiltInTarget {
			if kErr := cf.CheckOptionKind(targetOpt.leafField().Kind()); kErr != nil {
				record(i, kErr)
			}
		}
	}
	return out
}

type resolvedOptionTarget struct {
	// rootField is either a built-in field on google.protobuf.FileOptions or a
	// dynamicpb extension FieldDescriptor extending google.protobuf.FileOptions.
	rootField protoreflect.FieldDescriptor
	// subfields holds zero or more message subfield descriptors under rootField.
	subfields []protoreflect.FieldDescriptor
}

func (t resolvedOptionTarget) leafField() protoreflect.FieldDescriptor {
	if len(t.subfields) == 0 {
		return t.rootField
	}
	return t.subfields[len(t.subfields)-1]
}

func buildFileExtensionLookup(filesReg *protoregistry.Files) map[protoreflect.FullName]protoreflect.ExtensionDescriptor {
	out := make(map[protoreflect.FullName]protoreflect.ExtensionDescriptor)
	if filesReg == nil {
		return out
	}
	var walkMsg func(md protoreflect.MessageDescriptor)
	addExts := func(xds protoreflect.ExtensionDescriptors) {
		for i := 0; i < xds.Len(); i++ {
			xd := xds.Get(i)
			out[xd.FullName()] = xd
		}
	}
	walkMsg = func(md protoreflect.MessageDescriptor) {
		addExts(md.Extensions())
		for i := 0; i < md.Messages().Len(); i++ {
			walkMsg(md.Messages().Get(i))
		}
	}
	filesReg.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		addExts(fd.Extensions())
		for i := 0; i < fd.Messages().Len(); i++ {
			walkMsg(fd.Messages().Get(i))
		}
		return true
	})
	return out
}

func resolveOptionTarget(
	raw string,
	extLookup map[protoreflect.FullName]protoreflect.ExtensionDescriptor,
	typesReg schema.TypeResolver,
) (resolvedOptionTarget, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return resolvedOptionTarget{}, errors.New("empty option name")
	}

	fileOptsDesc := (*descriptorpb.FileOptions)(nil).ProtoReflect().Descriptor()
	extTypeFor := func(xd protoreflect.ExtensionDescriptor) protoreflect.ExtensionType {
		if typesReg != nil {
			if xt, err := typesReg.FindExtensionByName(xd.FullName()); err == nil && xt != nil {
				return xt
			}
		}
		return dynamicpb.NewExtensionType(xd)
	}

	if s[0] == '(' {
		closeIdx := strings.IndexByte(s, ')')
		if closeIdx < 0 {
			return resolvedOptionTarget{}, errors.New("unclosed '(' in custom extension option")
		}
		extName := strings.TrimPrefix(s[1:closeIdx], ".")
		if !isQualifiedProtoIdent(extName) {
			return resolvedOptionTarget{}, fmt.Errorf("invalid extension identifier %q", extName)
		}
		rest := s[closeIdx+1:]
		var subNames []string
		if rest != "" {
			if rest[0] != '.' || len(rest) == 1 {
				return resolvedOptionTarget{}, fmt.Errorf("unexpected trailing %q after ')'", rest)
			}
			subNames = strings.Split(rest[1:], ".")
			for _, sn := range subNames {
				if !isProtoIdent(sn) {
					return resolvedOptionTarget{}, fmt.Errorf("invalid subfield identifier %q", sn)
				}
			}
		}
		xd, ok := extLookup[protoreflect.FullName(extName)]
		if !ok {
			return resolvedOptionTarget{}, fmt.Errorf("extension %q not found in compiled descriptors", extName)
		}
		if xd.ContainingMessage().FullName() != fileOptsDesc.FullName() {
			return resolvedOptionTarget{}, fmt.Errorf("extension %q extends %s, not %s", extName, xd.ContainingMessage().FullName(), fileOptsDesc.FullName())
		}
		xt := extTypeFor(xd)
		return resolveSubfieldChain(xt.TypeDescriptor(), subNames)
	}

	if !isQualifiedProtoIdent(s) {
		return resolvedOptionTarget{}, fmt.Errorf("invalid option identifier %q", s)
	}
	parts := strings.Split(s, ".")
	if fd := fileOptsDesc.Fields().ByName(protoreflect.Name(parts[0])); fd != nil {
		return resolveSubfieldChain(fd, parts[1:])
	}
	// Also accept unparenthesized qualified extension names (`pkg.ext`) if unambiguous.
	if xd, ok := extLookup[protoreflect.FullName(s)]; ok {
		if xd.ContainingMessage().FullName() != fileOptsDesc.FullName() {
			return resolvedOptionTarget{}, fmt.Errorf("extension %q extends %s, not %s", s, xd.ContainingMessage().FullName(), fileOptsDesc.FullName())
		}
		xt := extTypeFor(xd)
		return resolveSubfieldChain(xt.TypeDescriptor(), nil)
	}
	return resolvedOptionTarget{}, fmt.Errorf("unknown FileOptions field %q", s)
}

func resolveSubfieldChain(root protoreflect.FieldDescriptor, subNames []string) (resolvedOptionTarget, error) {
	if len(subNames) == 0 {
		if root.IsList() || root.IsMap() || root.Kind() == protoreflect.MessageKind || root.Kind() == protoreflect.GroupKind {
			return resolvedOptionTarget{}, fmt.Errorf("%q is not a scalar or enum option", root.FullName())
		}
		return resolvedOptionTarget{rootField: root}, nil
	}
	cur := root
	subs := make([]protoreflect.FieldDescriptor, 0, len(subNames))
	for i, name := range subNames {
		if cur.IsList() || cur.IsMap() || cur.Kind() != protoreflect.MessageKind {
			return resolvedOptionTarget{}, fmt.Errorf("%q is not a singular message; cannot select %q", cur.FullName(), name)
		}
		next := cur.Message().Fields().ByName(protoreflect.Name(name))
		if next == nil {
			return resolvedOptionTarget{}, fmt.Errorf("message %s has no field %q", cur.Message().FullName(), name)
		}
		if i == len(subNames)-1 {
			if next.IsList() || next.IsMap() || next.Kind() == protoreflect.MessageKind || next.Kind() == protoreflect.GroupKind {
				return resolvedOptionTarget{}, fmt.Errorf("%q is not a scalar or enum field", next.FullName())
			}
		}
		subs = append(subs, next)
		cur = next
	}
	return resolvedOptionTarget{rootField: root, subfields: subs}, nil
}

func setOptionProtoreflectValue(opts *descriptorpb.FileOptions, target resolvedOptionTarget, v protoreflect.Value) {
	m := opts.ProtoReflect()
	if len(target.subfields) == 0 {
		m.Set(target.rootField, v)
		return
	}
	cur := m.Mutable(target.rootField).Message()
	for i := 0; i < len(target.subfields)-1; i++ {
		cur = cur.Mutable(target.subfields[i]).Message()
	}
	cur.Set(target.subfields[len(target.subfields)-1], v)
}

func celValueToOptionScalar(fd protoreflect.FieldDescriptor, val any) (protoreflect.Value, error) {
	switch fd.Kind() {
	case protoreflect.StringKind:
		s, ok := val.(string)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("expected string, got %T", val)
		}
		return protoreflect.ValueOfString(s), nil

	case protoreflect.BytesKind:
		switch b := val.(type) {
		case []byte:
			return protoreflect.ValueOfBytes(slices.Clone(b)), nil
		case string:
			return protoreflect.ValueOfBytes([]byte(b)), nil
		default:
			return protoreflect.Value{}, fmt.Errorf("expected bytes or string, got %T", val)
		}

	case protoreflect.BoolKind:
		b, ok := val.(bool)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("expected bool, got %T", val)
		}
		return protoreflect.ValueOfBool(b), nil

	case protoreflect.EnumKind:
		switch v := val.(type) {
		case string:
			ev := fd.Enum().Values().ByName(protoreflect.Name(v))
			if ev == nil {
				return protoreflect.Value{}, fmt.Errorf("%q is not a value of enum %s", v, fd.Enum().FullName())
			}
			return protoreflect.ValueOfEnum(ev.Number()), nil
		case int64:
			if v < math.MinInt32 || v > math.MaxInt32 {
				return protoreflect.Value{}, fmt.Errorf("%d overflows enum %s", v, fd.Enum().FullName())
			}
			ev := fd.Enum().Values().ByNumber(protoreflect.EnumNumber(v))
			if ev == nil {
				return protoreflect.Value{}, fmt.Errorf("%d is not a value of enum %s", v, fd.Enum().FullName())
			}
			return protoreflect.ValueOfEnum(ev.Number()), nil
		default:
			return protoreflect.Value{}, fmt.Errorf("expected enum name or number, got %T", val)
		}

	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		n, ok := val.(int64)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("expected int, got %T", val)
		}
		if n < math.MinInt32 || n > math.MaxInt32 {
			return protoreflect.Value{}, fmt.Errorf("%d overflows int32", n)
		}
		return protoreflect.ValueOfInt32(int32(n)), nil

	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		n, ok := val.(int64)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("expected int, got %T", val)
		}
		return protoreflect.ValueOfInt64(n), nil

	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		switch n := val.(type) {
		case uint64:
			if n > math.MaxUint32 {
				return protoreflect.Value{}, fmt.Errorf("%d overflows uint32", n)
			}
			return protoreflect.ValueOfUint32(uint32(n)), nil
		case int64:
			if n < 0 || n > math.MaxUint32 {
				return protoreflect.Value{}, fmt.Errorf("%d out of uint32 range", n)
			}
			return protoreflect.ValueOfUint32(uint32(n)), nil
		default:
			return protoreflect.Value{}, fmt.Errorf("expected uint, got %T", val)
		}

	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		switch n := val.(type) {
		case uint64:
			return protoreflect.ValueOfUint64(n), nil
		case int64:
			if n < 0 {
				return protoreflect.Value{}, fmt.Errorf("%d out of uint64 range", n)
			}
			return protoreflect.ValueOfUint64(uint64(n)), nil
		default:
			return protoreflect.Value{}, fmt.Errorf("expected uint, got %T", val)
		}

	case protoreflect.FloatKind:
		f, ok := val.(float64)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("expected double, got %T", val)
		}
		if !math.IsInf(f, 0) && !math.IsNaN(f) && math.Abs(f) > math.MaxFloat32 {
			return protoreflect.Value{}, fmt.Errorf("%g overflows float32", f)
		}
		return protoreflect.ValueOfFloat32(float32(f)), nil

	case protoreflect.DoubleKind:
		f, ok := val.(float64)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("expected double, got %T", val)
		}
		return protoreflect.ValueOfFloat64(f), nil

	default:
		return protoreflect.Value{}, fmt.Errorf("%s options are not scalar", fd.Kind())
	}
}

func restoreAuthoredOptionValue(
	cur *descriptorpb.FileOptions,
	orig *descriptorpb.FileOptions,
	origWasNil bool,
	target resolvedOptionTarget,
) *descriptorpb.FileOptions {
	if cur == nil {
		if orig == nil {
			return nil
		}
		cur = new(descriptorpb.FileOptions)
	}
	curM := cur.ProtoReflect()

	if len(target.subfields) == 0 {
		if orig != nil && orig.ProtoReflect().Has(target.rootField) {
			curM.Set(target.rootField, orig.ProtoReflect().Get(target.rootField))
		} else {
			curM.Clear(target.rootField)
		}
	} else {
		// Check whether `orig` had the exact subfield chain populated.
		hasOrigChain := orig != nil && orig.ProtoReflect().Has(target.rootField)
		var origMsg protoreflect.Message
		if hasOrigChain {
			origMsg = orig.ProtoReflect().Get(target.rootField).Message()
			for i := 0; i < len(target.subfields)-1; i++ {
				sf := target.subfields[i]
				if !origMsg.Has(sf) {
					hasOrigChain = false
					break
				}
				origMsg = origMsg.Get(sf).Message()
			}
		}
		leaf := target.subfields[len(target.subfields)-1]
		if hasOrigChain && origMsg.Has(leaf) {
			dst := curM.Mutable(target.rootField).Message()
			for i := 0; i < len(target.subfields)-1; i++ {
				dst = dst.Mutable(target.subfields[i]).Message()
			}
			dst.Set(leaf, origMsg.Get(leaf))
		} else if curM.Has(target.rootField) {
			clearSubfieldAndPruneEmpty(curM, orig, target.rootField, target.subfields)
		}
	}

	if origWasNil && isReflectMessageEmpty(curM) {
		return nil
	}
	return cur
}

func clearSubfieldAndPruneEmpty(
	curRoot protoreflect.Message,
	orig *descriptorpb.FileOptions,
	rootField protoreflect.FieldDescriptor,
	subs []protoreflect.FieldDescriptor,
) {
	msgs := make([]protoreflect.Message, len(subs))
	m := curRoot.Get(rootField).Message()
	msgs[0] = m
	for i := 0; i < len(subs)-1; i++ {
		if !m.Has(subs[i]) {
			return
		}
		m = m.Get(subs[i]).Message()
		msgs[i+1] = m
	}
	leaf := subs[len(subs)-1]
	msgs[len(subs)-1].Clear(leaf)

	for i := len(subs) - 1; i > 0; i-- {
		if isReflectMessageEmpty(msgs[i]) {
			msgs[i-1].Clear(subs[i-1])
		}
	}
	if isReflectMessageEmpty(msgs[0]) && (orig == nil || !orig.ProtoReflect().Has(rootField)) {
		curRoot.Clear(rootField)
	}
}

func isReflectMessageEmpty(m protoreflect.Message) bool {
	if len(m.GetUnknown()) > 0 {
		return false
	}
	empty := true
	m.Range(func(protoreflect.FieldDescriptor, protoreflect.Value) bool {
		empty = false
		return false
	})
	return empty
}

func parseOptionScalar(fd protoreflect.FieldDescriptor, raw string) (protoreflect.Value, error) {
	switch fd.Kind() {
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(raw), nil
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte(raw)), nil
	case protoreflect.BoolKind:
		switch raw {
		case "true":
			return protoreflect.ValueOfBool(true), nil
		case "false":
			return protoreflect.ValueOfBool(false), nil
		default:
			return protoreflect.Value{}, fmt.Errorf("%q is not true or false", raw)
		}
	case protoreflect.EnumKind:
		ev := fd.Enum().Values().ByName(protoreflect.Name(raw))
		if ev == nil {
			return protoreflect.Value{}, fmt.Errorf("%q is not a value of enum %s", raw, fd.Enum().FullName())
		}
		return protoreflect.ValueOfEnum(ev.Number()), nil
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		n, err := strconv.ParseInt(raw, 10, 32)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfInt32(int32(n)), nil
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfInt64(n), nil
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		n, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfUint32(uint32(n)), nil
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfUint64(n), nil
	case protoreflect.FloatKind:
		f, err := strconv.ParseFloat(raw, 32)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfFloat32(float32(f)), nil
	case protoreflect.DoubleKind:
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfFloat64(f), nil
	default:
		return protoreflect.Value{}, fmt.Errorf("%s options are not scalar", fd.Kind())
	}
}

func isProtoIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		alpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		if !alpha && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func isQualifiedProtoIdent(s string) bool {
	for seg := range strings.SplitSeq(s, ".") {
		if !isProtoIdent(seg) {
			return false
		}
	}
	return true
}

// --- Deterministic `CodeGeneratorRequest` Construction (`REQ-codegen-request`) ---

// BuildCodeGeneratorRequest constructs a deterministic `CodeGeneratorRequest` as
// a pure function of the overridden descriptor set in `inputs` and `plugin`
// (`REQ-codegen-request`), delegating retention projection to
// `protoc-go/plugin.BuildRequestFromSet` so `source_file_descriptors` holds full
// source-retention descriptors strictly for `file_to_generate` entries while
// `proto_file` strips `RETENTION_SOURCE` options strictly on `file_to_generate`
// entries and preserves them on non-generated dependencies, with zero compiler
// version or host metadata.
func BuildCodeGeneratorRequest(inputs *CompiledInputs, plugin config.PluginSpec) (*pluginpb.CodeGeneratorRequest, error) {
	req, _, err := buildCodeGeneratorRequestAndFiles(inputs, plugin)
	return req, err
}

func buildCodeGeneratorRequestAndFiles(inputs *CompiledInputs, plugin config.PluginSpec) (*pluginpb.CodeGeneratorRequest, []*descriptor.File, error) {
	if inputs == nil {
		return nil, nil, fmt.Errorf("%w: nil compiled inputs", ErrRequest)
	}
	if (plugin.Ref != "" && len(plugin.Local) > 0) || (plugin.Ref == "" && len(plugin.Local) == 0) {
		return nil, nil, fmt.Errorf("%w: plugin must set exactly one of ref or local", ErrRequest)
	}
	if plugin.Ref != "" {
		if err := config.ValidateOCIPluginRef(plugin.Ref); err != nil {
			return nil, nil, fmt.Errorf("%w: plugin ref %q: %v", ErrRequest, plugin.Ref, err)
		}
	}
	if plugin.IncludeWKT && !plugin.IncludeImports {
		return nil, nil, fmt.Errorf("%w: include_wkt requires include_imports: true", ErrRequest)
	}
	if _, err := config.ValidateCleanRelDir(plugin.Out); err != nil {
		return nil, nil, fmt.Errorf("%w: invalid plugin out %q: %v", ErrRequest, plugin.Out, err)
	}

	var selectedTargets []string
	var err error
	if inputs.CLITargeted && len(inputs.ConfiguredTargets) > 0 {
		// Validate that every `plugin.files` glob matches >= 1 configured target in `pb.yaml` (`REQ-codegen-inputs`),
		// then filter the CLI-narrowed target subset without failing when CLI targets hit a disjoint subset.
		if _, err := selectGlobFiles(inputs.ConfiguredTargets, plugin.Files, "plugin.files"); err != nil {
			return nil, nil, err
		}
		selectedTargets, err = filterGlobFilesAllowEmpty(inputs.Targets, plugin.Files, "plugin.files")
		if err != nil {
			return nil, nil, err
		}
	} else {
		selectedTargets, err = selectGlobFiles(inputs.Targets, plugin.Files, "plugin.files")
		if err != nil {
			return nil, nil, err
		}
	}

	entryOrder, err := topologicalProtoOrder(selectedTargets, inputs.Protos)
	if err != nil {
		return nil, nil, err
	}

	selectedSet := make(map[string]bool, len(selectedTargets))
	fileToGenerate := make([]string, 0, len(entryOrder))
	for _, p := range selectedTargets {
		selectedSet[p] = true
		if schema.IsWellKnownImport(p) && !plugin.IncludeWKT {
			continue
		}
		fileToGenerate = append(fileToGenerate, p)
	}
	if plugin.IncludeImports {
		for _, p := range entryOrder {
			if selectedSet[p] {
				continue
			}
			if schema.IsWellKnownImport(p) && !plugin.IncludeWKT {
				continue
			}
			fileToGenerate = append(fileToGenerate, p)
		}
	}

	if len(fileToGenerate) == 0 {
		protoFile := make([]*descriptorpb.FileDescriptorProto, 0, len(entryOrder))
		for _, p := range entryOrder {
			protoFile = append(protoFile, proto.Clone(inputs.Protos[p]).(*descriptorpb.FileDescriptorProto))
		}
		req := &pluginpb.CodeGeneratorRequest{
			ProtoFile: protoFile,
		}
		if plugin.Opt != "" {
			req.Parameter = proto.String(plugin.Opt)
		}
		return req, nil, nil
	}

	fds := &descriptorpb.FileDescriptorSet{
		File: make([]*descriptorpb.FileDescriptorProto, 0, len(entryOrder)),
	}
	for _, p := range entryOrder {
		fds.File = append(fds.File, proto.Clone(inputs.Protos[p]).(*descriptorpb.FileDescriptorProto))
	}
	descSet, err := descriptor.BuildFileDescriptorSet(fds, descriptor.BuildOptions{
		Fallback: wkt.FallbackResolver(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: materializing overridden descriptor set: %v", ErrRequest, err)
	}
	req, err := protoplugin.BuildRequestFromSet(descSet, protoplugin.RequestOptions{
		FilesToGenerate:   fileToGenerate,
		Parameter:         plugin.Opt,
		IncludeSourceInfo: true,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrRequest, err)
	}
	targetFiles := make([]*descriptor.File, 0, len(fileToGenerate))
	for _, fp := range fileToGenerate {
		if df, ok := descSet.FileByPath(fp); ok && df != nil {
			targetFiles = append(targetFiles, df)
		}
	}
	return req, targetFiles, nil
}
