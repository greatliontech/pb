package check

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/linker"
	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/glob"
	"github.com/greatliontech/provenance"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

// BaselineKind identifies how `--against <target>` or `breaking.against` is disambiguated (`REQ-rule-breaking-alignment`).
type BaselineKind uint8

const (
	BaselineDescriptorSet BaselineKind = iota + 1 // `*.binpb`
	BaselineRemoteModule                          // `<module-path>@<version>` or `pinned`
	BaselineLocalDir                              // `./...`, `../...`, or OS root/volume prefix
	BaselineRemoteGit                             // `*/*.git#<ref>`
	BaselineLocalGitRev                           // in-process `git-go` revision expression
)

// String returns a human-readable label for `k`.
func (k BaselineKind) String() string {
	switch k {
	case BaselineDescriptorSet:
		return "descriptor-set"
	case BaselineRemoteModule:
		return "remote-module"
	case BaselineLocalDir:
		return "local-dir"
	case BaselineRemoteGit:
		return "remote-git"
	case BaselineLocalGitRev:
		return "local-git-rev"
	default:
		return "unknown"
	}
}

// ClassifyAgainst deterministically disambiguates a `--against <target>` or `breaking.against` string
// into one of the five canonical baseline kinds (`REQ-rule-breaking-alignment`).
func ClassifyAgainst(raw string) (BaselineKind, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("%w: breaking baseline is required (specify --against or breaking.against)", ErrBaseline)
	}
	if strings.HasSuffix(s, ".binpb") {
		return BaselineDescriptorSet, nil
	}
	if s == "pinned" {
		return BaselineRemoteModule, nil
	}
	if !config.IsLocalOrAbsPath(s) && !strings.Contains(s, ".git#") {
		if modPath, verStr, ok := strings.Cut(s, "@"); ok &&
			config.ValidateModulePath(modPath) == nil &&
			config.ValidateVersionString(verStr) == nil {
			return BaselineRemoteModule, nil
		}
	}
	if config.IsLocalOrAbsPath(s) {
		return BaselineLocalDir, nil
	}
	if idx := strings.Index(s, ".git#"); idx >= 0 {
		repoPart := s[:idx+4]
		refPart := s[idx+5:]
		if repoPart == ".git" || strings.TrimSpace(refPart) == "" {
			return 0, fmt.Errorf("%w: invalid remote Git baseline %q (expected <repo>.git#<ref>)", ErrBaseline, raw)
		}
		return BaselineRemoteGit, nil
	}
	return BaselineLocalGitRev, nil
}

// Population holds a compiled `*Set`, the sorted `.proto` import paths to be judged,
// raw source bytes lookup for spans and `// pb:ignore`, and owned host file mappings for `--fix`.
type Population struct {
	Set          *Set
	CheckedPaths []string
	SrcLookup    SourceLookup
	HostByImport map[string]string
}

// ResolveInputPopulation compiles and selects either `world`'s default owned `.proto` files
// (when `inputs` is empty) or the explicit `inputs` population (`module`, `path`, `descriptor_set`
// with optional `files` globs where any zero-match glob fails closed) (`REQ-rule-selection-and-inputs`).
func ResolveInputPopulation(
	ctx context.Context,
	world *schema.World,
	baseDir string,
	overlay *schema.Overlay,
	inputs []config.InputSpec,
	cliTargets []string,
) (*Population, error) {
	return resolveInputPopulationScoped(ctx, world, baseDir, overlay, inputs, cliTargets, "", false)
}

func resolveInputPopulationScoped(
	ctx context.Context,
	world *schema.World,
	baseDir string,
	overlay *schema.Overlay,
	inputs []config.InputSpec,
	cliTargets []string,
	ownedRelDir string,
	hasOwnedRelDir bool,
) (*Population, error) {
	if world == nil {
		return nil, fmt.Errorf("%w: nil schema world", ErrConfig)
	}
	if baseDir == "" {
		baseDir = world.WorkingDir
	}

	// Default population: owned files only (`REQ-rule-selection-and-inputs`).
	if len(inputs) == 0 {
		ownedHostPaths, err := world.SelectOwnedHostPaths(cliTargets)
		if err != nil {
			return nil, err
		}
		hostSet := make(map[string]bool, len(ownedHostPaths))
		for _, hp := range ownedHostPaths {
			hostSet[filepath.Clean(hp)] = true
		}
		hostByImport := make(map[string]string, len(ownedHostPaths))
		var checked []string
		seenImp := make(map[string]bool, len(ownedHostPaths))
		for _, src := range world.Sources {
			if !src.IsOwned() {
				continue
			}
			if hasOwnedRelDir && src.RelDir != ownedRelDir {
				continue
			}
			for _, imp := range src.SortedProtos() {
				hp := filepath.Clean(src.ProtoHostPath[imp])
				if hostSet[hp] && !seenImp[imp] {
					seenImp[imp] = true
					checked = append(checked, imp)
					hostByImport[imp] = hp
				}
			}
		}
		sort.Strings(checked)

		res, err := world.CompileEntries(ctx, checked)
		if err != nil {
			return nil, err
		}
		providers, err := world.Providers()
		if err != nil {
			return nil, err
		}
		return &Population{
			Set:          NewSetFromResult(res),
			CheckedPaths: checked,
			SrcLookup: func(p string) ([]byte, error) {
				if idx, ok := providers[p]; ok {
					return world.Sources[idx].ProtoFiles[p], nil
				}
				return nil, fs.ErrNotExist
			},
			HostByImport: hostByImport,
		}, nil
	}

	// Explicit `inputs` population (`REQ-rule-selection-and-inputs`, matching `generate.inputs`).
	baseProviders, err := world.Providers()
	if err != nil {
		return nil, err
	}
	sourceBytes := make(map[string][]byte, len(baseProviders))
	sourceLabels := make(map[string]string, len(baseProviders))
	for p, idx := range baseProviders {
		sourceBytes[p] = world.Sources[idx].ProtoFiles[p]
		sourceLabels[p] = world.Sources[idx].Label
	}

	var protoEntries []string
	seenProtoEntry := make(map[string]bool)
	hostByImport := make(map[string]string)

	var descSets []*descriptorpb.FileDescriptorSet
	var descChecked []string
	seenDescChecked := make(map[string]bool)

	for i, in := range inputs {
		where := fmt.Sprintf("inputs[%d]", i)
		switch {
		case in.Module != "":
			foundIdx := -1
			for idx, src := range world.Sources {
				if src.Module == in.Module {
					foundIdx = idx
					break
				}
			}
			if foundIdx < 0 {
				return nil, fmt.Errorf("%w: %s: module %q is not in the workspace or dependencies", ErrConfig, where, in.Module)
			}
			src := world.Sources[foundIdx]
			matched, fErr := filterInputFiles(src.SortedProtos(), in.Files, where)
			if fErr != nil {
				return nil, fErr
			}
			for _, imp := range matched {
				if !seenProtoEntry[imp] {
					seenProtoEntry[imp] = true
					protoEntries = append(protoEntries, imp)
				}
				if src.IsOwned() {
					if hp := src.ProtoHostPath[imp]; hp != "" {
						hostByImport[imp] = filepath.Clean(hp)
					}
				}
			}

		case in.Path != "":
			absPath := in.Path
			if !filepath.IsAbs(absPath) {
				absPath = filepath.Join(baseDir, filepath.FromSlash(in.Path))
			}
			extraBytes, extraHosts, candidates, pErr := loadInputPathFiles(absPath, in.Path, overlay)
			if pErr != nil {
				return nil, fmt.Errorf("%w: %s: %v", ErrConfig, where, pErr)
			}
			matched, fErr := filterInputFiles(candidates, in.Files, where)
			if fErr != nil {
				return nil, fErr
			}
			for imp, raw := range extraBytes {
				if prevLabel, exists := sourceLabels[imp]; exists {
					// Permit identical physical host file when `path` points inside an already-loaded owned root;
					// otherwise reject ambiguous non-WKT import paths (`REQ-schema-closure-compile`).
					sameOwned := false
					if idx, ok := baseProviders[imp]; ok && world.Sources[idx].ProtoHostPath[imp] != "" &&
						filepath.Clean(world.Sources[idx].ProtoHostPath[imp]) == filepath.Clean(extraHosts[imp]) {
						sameOwned = true
					}
					if !sameOwned {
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
				}
			}
			for _, imp := range matched {
				if !seenProtoEntry[imp] {
					seenProtoEntry[imp] = true
					protoEntries = append(protoEntries, imp)
				}
				if hp := extraHosts[imp]; hp != "" {
					hostByImport[imp] = filepath.Clean(hp)
				}
			}

		case in.DescriptorSet != "":
			dsPath := in.DescriptorSet
			if !filepath.IsAbs(dsPath) {
				dsPath = filepath.Join(baseDir, filepath.FromSlash(in.DescriptorSet))
			}
			raw, exists, isSym, rErr := overlay.ReadRegularFile(dsPath)
			if rErr != nil {
				return nil, fmt.Errorf("%w: %s: %v", ErrConfig, where, rErr)
			}
			if isSym {
				return nil, fmt.Errorf("%w: %s: descriptor_set %q must not be a symbolic link", ErrConfig, where, in.DescriptorSet)
			}
			if !exists {
				return nil, fmt.Errorf("%w: %s: descriptor_set %q: %v", ErrConfig, where, in.DescriptorSet, fs.ErrNotExist)
			}
			fds, uErr := unmarshalIsolatedDescriptorSet(raw)
			if uErr != nil {
				return nil, fmt.Errorf("%w: %s: decoding %q: %v", ErrConfig, where, in.DescriptorSet, uErr)
			}
			var dsFiles []string
			for _, fp := range fds.GetFile() {
				if p := fp.GetName(); p != "" && !schema.IsWellKnownImport(p) {
					dsFiles = append(dsFiles, p)
				}
			}
			sort.Strings(dsFiles)
			matched, fErr := filterInputFiles(dsFiles, in.Files, where)
			if fErr != nil {
				return nil, fErr
			}
			descSets = append(descSets, fds)
			for _, p := range matched {
				if !seenDescChecked[p] {
					seenDescChecked[p] = true
					descChecked = append(descChecked, p)
				}
			}

		default:
			return nil, fmt.Errorf("%w: %s must set one of module, path, or descriptor_set", ErrConfig, where)
		}
	}

	set, err := compileCombinedInputs(ctx, sourceBytes, protoEntries, descSets)
	if err != nil {
		return nil, err
	}

	allChecked := make([]string, 0, len(protoEntries)+len(descChecked))
	seenAll := make(map[string]bool, len(protoEntries)+len(descChecked))
	for _, p := range protoEntries {
		if !seenAll[p] {
			seenAll[p] = true
			allChecked = append(allChecked, p)
		}
	}
	for _, p := range descChecked {
		if !seenAll[p] {
			seenAll[p] = true
			allChecked = append(allChecked, p)
		}
	}
	sort.Strings(allChecked)

	if len(cliTargets) > 0 {
		allChecked, err = narrowCheckedByTargets(allChecked, hostByImport, world.WorkingDir, cliTargets)
		if err != nil {
			return nil, err
		}
	}

	return &Population{
		Set:          set,
		CheckedPaths: allChecked,
		SrcLookup: func(p string) ([]byte, error) {
			if raw, ok := sourceBytes[p]; ok {
				return raw, nil
			}
			return nil, fs.ErrNotExist
		},
		HostByImport: hostByImport,
	}, nil
}

func filterInputFiles(candidates []string, patterns []string, where string) ([]string, error) {
	if len(patterns) == 0 {
		return slices.Clone(candidates), nil
	}
	matchedSet := make(map[string]bool)
	for _, rawPat := range patterns {
		clean := strings.TrimPrefix(strings.TrimSpace(rawPat), "./")
		m, err := glob.Compile(clean)
		if err != nil {
			return nil, fmt.Errorf("%w: %s.files: invalid glob %q: %v", ErrConfig, where, rawPat, err)
		}
		hits := 0
		for _, c := range candidates {
			if m.Match(c) {
				matchedSet[c] = true
				hits++
			}
		}
		if hits == 0 {
			return nil, fmt.Errorf("%w: %s.files: pattern %q matched zero files", ErrConfig, where, rawPat)
		}
	}
	return slices.Sorted(maps.Keys(matchedSet)), nil
}

func loadInputPathFiles(absPath, rawLabel string, overlay *schema.Overlay) (map[string][]byte, map[string]string, []string, error) {
	raw, exists, isSym, err := overlay.ReadRegularFile(absPath)
	if err != nil {
		return nil, nil, nil, err
	}
	if isSym {
		return nil, nil, nil, fmt.Errorf("%q must not be a symbolic link", rawLabel)
	}
	if exists {
		if !strings.HasSuffix(absPath, ".proto") {
			return nil, nil, nil, fmt.Errorf("%q is not a .proto file or directory", rawLabel)
		}
		base := filepath.ToSlash(filepath.Base(absPath))
		if schema.IsWellKnownImport(base) {
			return nil, nil, nil, fmt.Errorf("%q collides with an embedded google/protobuf well-known type", rawLabel)
		}
		return map[string][]byte{base: raw}, map[string]string{base: absPath}, []string{base}, nil
	}

	dirClean, dErr := config.EvalExistingPath(absPath)
	if dErr != nil {
		if overlay.HasOverlayFilesUnder(absPath) {
			dirClean = filepath.Clean(absPath)
		} else {
			return nil, nil, nil, dErr
		}
	}
	walked, wErr := overlay.WalkRegularFiles(dirClean, func(_, relSlash string) (bool, error) {
		b := filepath.Base(filepath.FromSlash(relSlash))
		return b == ".git" || b == "@v", nil
	})
	if wErr != nil {
		return nil, nil, nil, wErr
	}
	protos := make(map[string][]byte)
	hosts := make(map[string]string)
	var names []string
	for relSlash, f := range walked {
		leaf := filepath.Base(filepath.FromSlash(relSlash))
		if strings.HasSuffix(leaf, ".proto") && len(leaf) > len(".proto") && !schema.IsWellKnownImport(relSlash) {
			protos[relSlash] = f.Data
			hosts[relSlash] = f.HostPath
			names = append(names, relSlash)
		}
	}
	sort.Strings(names)
	return protos, hosts, names, nil
}

func compileCombinedInputs(
	ctx context.Context,
	sourceBytes map[string][]byte,
	protoEntries []string,
	descSets []*descriptorpb.FileDescriptorSet,
) (*Set, error) {
	if len(descSets) == 0 {
		if len(protoEntries) == 0 {
			return NewSet(nil), nil
		}
		linked, err := compileProtoByteMap(ctx, sourceBytes, protoEntries)
		if err != nil {
			return nil, err
		}
		return NewSet(linked), nil
	}
	if len(protoEntries) == 0 && len(descSets) == 1 {
		return NewSetFromDescriptorSet(descSets[0])
	}

	merged := &descriptorpb.FileDescriptorSet{}
	seen := make(map[string]bool)
	for _, ds := range descSets {
		for _, fp := range ds.GetFile() {
			if p := fp.GetName(); p != "" && !seen[p] {
				seen[p] = true
				merged.File = append(merged.File, proto.Clone(fp).(*descriptorpb.FileDescriptorProto))
			}
		}
	}
	if len(protoEntries) > 0 {
		linked, err := compileProtoByteMap(ctx, sourceBytes, protoEntries)
		if err != nil {
			return nil, err
		}
		var addFD func(fd protoreflect.FileDescriptor)
		addFD = func(fd protoreflect.FileDescriptor) {
			if seen[fd.Path()] {
				return
			}
			imps := fd.Imports()
			for i := 0; i < imps.Len(); i++ {
				addFD(imps.Get(i).FileDescriptor)
			}
			seen[fd.Path()] = true
			if r, ok := fd.(linker.Result); ok {
				merged.File = append(merged.File, proto.Clone(r.FileDescriptorProto()).(*descriptorpb.FileDescriptorProto))
			}
		}
		for _, f := range linked {
			addFD(f)
		}
	}
	return NewSetFromDescriptorSet(merged)
}

func compileProtoByteMap(ctx context.Context, sourceBytes map[string][]byte, entries []string) (linker.Files, error) {
	resolver := protocompile.ResolverFunc(func(p string) (protocompile.SearchResult, error) {
		if raw, ok := schema.WellKnownBytes(p); ok {
			return protocompile.SearchResult{Source: bytes.NewReader(raw)}, nil
		}
		if raw, ok := sourceBytes[p]; ok {
			return protocompile.SearchResult{Source: bytes.NewReader(raw)}, nil
		}
		return protocompile.SearchResult{}, protoregistry.NotFound
	})
	compiler := protocompile.Compiler{
		Resolver:       resolver,
		SourceInfoMode: protocompile.SourceInfoStandard,
	}
	return compiler.Compile(ctx, entries...)
}

func narrowCheckedByTargets(checked []string, hostByImport map[string]string, workDir string, targets []string) ([]string, error) {
	var out []string
	seen := make(map[string]bool)
	sep := string(filepath.Separator)
	for _, rawT := range targets {
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(workDir, tAbs)
		}
		tClean := filepath.Clean(tAbs)
		if eval, err := config.EvalExistingPath(tClean); err == nil {
			tClean = eval
		}
		slashT := strings.TrimPrefix(filepath.ToSlash(rawT), "./")
		matched := false
		for _, imp := range checked {
			hp := hostByImport[imp]
			if imp == slashT || strings.HasPrefix(imp, strings.TrimSuffix(slashT, "/")+"/") ||
				(hp != "" && (hp == tClean || strings.HasPrefix(hp, tClean+sep))) {
				matched = true
				if !seen[imp] {
					seen[imp] = true
					out = append(out, imp)
				}
			}
		}
		if !matched {
			return nil, fmt.Errorf("target %q matched zero files in the configured inputs population", rawT)
		}
	}
	sort.Strings(out)
	return out, nil
}

// --- Baseline Materialization (`REQ-rule-breaking-alignment`) ---

// BaselineOptions configures `MaterializeBaseline`.
type BaselineOptions struct {
	Against        string
	BaseDir        string
	IncludeDirs    []string
	Targets        []string
	OwnedRelDir    string
	HasOwnedRelDir bool
	World          *schema.World
	Manifest       *config.Manifest
	NewSet         *Set
	NewChecked     []string
	Overlay        *schema.Overlay
	Cache          *fetch.Cache
	Client         *fetch.Client
	ClientOptions  *fetch.ClientOptions
	TrustedRoot    *provenance.TrustedRoot
	OfflineOnly    bool
	Getenv         func(string) string // defaults to os.Getenv (`GIT_CEILING_DIRECTORIES`, `PBNETRC`, `PBSSH`, etc.)
	RemoteGitDial  func(ctx context.Context, rawRepoURL string) (transport.Peer, error)
}

// MaterializeBaseline materializes the `old` baseline schema and its checked file population
// for `--against <target>` or `breaking.against` (`REQ-rule-breaking-alignment`), failing closed
// on any missing, invalid, or uncompilable baseline without ever degrading to an empty schema.
func MaterializeBaseline(ctx context.Context, opts BaselineOptions) (*Population, error) {
	kind, err := ClassifyAgainst(opts.Against)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(opts.Against)
	baseDir := opts.BaseDir
	if baseDir == "" && opts.World != nil {
		baseDir = opts.World.WorkingDir
	}
	if baseDir == "" {
		wd, gErr := os.Getwd()
		if gErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrBaseline, gErr)
		}
		baseDir = wd
	}

	var pop *Population
	switch kind {
	case BaselineDescriptorSet:
		pop, err = materializeDescriptorSetBaseline(raw, baseDir, opts)
	case BaselineRemoteModule:
		pop, err = materializeRemoteModuleBaseline(ctx, raw, opts)
	case BaselineLocalDir:
		pop, err = materializeLocalDirBaseline(ctx, raw, baseDir, opts)
	case BaselineRemoteGit:
		pop, err = materializeRemoteGitBaseline(ctx, raw, opts)
	case BaselineLocalGitRev:
		pop, err = materializeLocalGitBaseline(ctx, raw, baseDir, opts)
	default:
		return nil, fmt.Errorf("%w: unsupported baseline kind for %q", ErrBaseline, raw)
	}
	if err != nil {
		return nil, err
	}
	narrowBaselineCheckedPaths(pop, kind, baseDir, opts)
	return pop, nil
}

func narrowBaselineCheckedPaths(pop *Population, kind BaselineKind, baseDir string, opts BaselineOptions) {
	if pop == nil || len(pop.CheckedPaths) == 0 {
		return
	}
	newCheckedMap := make(map[string]bool, len(opts.NewChecked))
	for _, p := range opts.NewChecked {
		newCheckedMap[p] = true
	}

	unitUnscopedImports := make(map[string]bool)
	nonOwnedInWorld := make(map[string]bool)
	var includeDirs []string

	hasExplicitInputs := opts.Manifest != nil && opts.Manifest.Breaking != nil && len(opts.Manifest.Breaking.Inputs) > 0
	if opts.World != nil {
		for _, src := range opts.World.Sources {
			if !src.IsOwned() {
				for p := range src.ProtoFiles {
					nonOwnedInWorld[p] = true
				}
				continue
			}
			if opts.HasOwnedRelDir && src.RelDir != opts.OwnedRelDir {
				continue
			}
			if !hasExplicitInputs {
				for p := range src.ProtoFiles {
					unitUnscopedImports[p] = true
				}
			}
			if src.IncludeDir != "" {
				includeDirs = append(includeDirs, src.IncludeDir)
			}
		}
	}
	if hasExplicitInputs {
		for _, in := range opts.Manifest.Breaking.Inputs {
			switch {
			case in.Module != "" && opts.World != nil:
				for _, src := range opts.World.Sources {
					if src.Module == in.Module {
						for p := range src.ProtoFiles {
							unitUnscopedImports[p] = true
						}
						if src.IsOwned() && src.IncludeDir != "" {
							includeDirs = append(includeDirs, src.IncludeDir)
						}
						break
					}
				}
			case in.Path != "":
				absPath := in.Path
				if !filepath.IsAbs(absPath) {
					absPath = filepath.Join(baseDir, filepath.FromSlash(in.Path))
				}
				if _, _, cands, pErr := loadInputPathFiles(absPath, in.Path, opts.Overlay); pErr == nil {
					for _, p := range cands {
						unitUnscopedImports[p] = true
					}
				}
				includeDirs = append(includeDirs, absPath)
			case in.DescriptorSet != "":
				dsPath := in.DescriptorSet
				if !filepath.IsAbs(dsPath) {
					dsPath = filepath.Join(baseDir, filepath.FromSlash(in.DescriptorSet))
				}
				if raw, exists, isSym, rErr := opts.Overlay.ReadRegularFile(dsPath); rErr == nil && exists && !isSym {
					if fds, uErr := unmarshalIsolatedDescriptorSet(raw); uErr == nil {
						for _, fp := range fds.GetFile() {
							if p := fp.GetName(); p != "" && !schema.IsWellKnownImport(p) {
								unitUnscopedImports[p] = true
							}
						}
					}
				}
			}
		}
	}
	if len(includeDirs) == 0 && baseDir != "" {
		includeDirs = []string{baseDir}
	}

	// Build optional `breaking.inputs` glob matchers when every active `InputSpec` narrows via `files`.
	var inputMatchers []*glob.Pattern
	enforceInputGlobs := false
	if hasExplicitInputs {
		allHaveFiles := true
		for _, in := range opts.Manifest.Breaking.Inputs {
			if len(in.Files) == 0 {
				allHaveFiles = false
				break
			}
			for _, pat := range in.Files {
				clean := strings.TrimPrefix(strings.TrimSpace(pat), "./")
				if m, err := glob.Compile(clean); err == nil {
					inputMatchers = append(inputMatchers, m)
				}
			}
		}
		enforceInputGlobs = allHaveFiles && len(inputMatchers) > 0
	}

	workDir := baseDir
	if opts.World != nil && opts.World.WorkingDir != "" {
		workDir = opts.World.WorkingDir
	}

	hasNewSide := opts.NewSet != nil || opts.NewChecked != nil
	var narrowed []string
	for _, p := range pop.CheckedPaths {
		if newCheckedMap[p] {
			narrowed = append(narrowed, p)
			continue
		}
		if hasNewSide {
			if kind == BaselineDescriptorSet {
				// `.binpb` baselines may include transitive dependency descriptors alongside owned files.
				if unitUnscopedImports[p] || nonOwnedInWorld[p] || (opts.World == nil && opts.NewSet != nil && opts.NewSet.HasFile(p)) {
					continue
				}
			} else if unitUnscopedImports[p] {
				// Forms 2–5: `p` still belongs to this check unit's unscoped inputs, so it was not deleted —
				// it was excluded from `newChecked` by `Targets` or `breaking.inputs` `files:` globs.
				continue
			}
		}
		if enforceInputGlobs {
			matchedGlob := false
			for _, m := range inputMatchers {
				if m.Match(p) {
					matchedGlob = true
					break
				}
			}
			if !matchedGlob {
				continue
			}
		}
		if len(opts.Targets) > 0 && !baselineImportMatchesTargets(p, workDir, includeDirs, opts.Targets) {
			continue
		}
		narrowed = append(narrowed, p)
	}
	pop.CheckedPaths = narrowed
}

func baselineImportMatchesTargets(imp, workDir string, includeDirs, targets []string) bool {
	for _, rawT := range targets {
		slashT := strings.TrimPrefix(filepath.ToSlash(rawT), "./")
		slashT = strings.TrimSuffix(slashT, "/")
		if slashT == "." || slashT == "" {
			return true
		}
		if imp == slashT || (!strings.HasSuffix(slashT, ".proto") && strings.HasPrefix(imp, slashT+"/")) {
			return true
		}
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(workDir, tAbs)
		}
		tClean := filepath.Clean(tAbs)
		if eval, err := config.EvalExistingPath(tClean); err == nil {
			tClean = eval
		}
		for _, inc := range includeDirs {
			incClean := filepath.Clean(inc)
			if eval, err := config.EvalExistingPath(incClean); err == nil {
				incClean = eval
			}
			if tClean == incClean {
				return true
			}
			if rel, rErr := filepath.Rel(incClean, tClean); rErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				relSlash := filepath.ToSlash(rel)
				if imp == relSlash || (!strings.HasSuffix(relSlash, ".proto") && strings.HasPrefix(imp, relSlash+"/")) {
					return true
				}
			}
			// Target is an ancestor directory containing `incClean` (e.g., workspace/module directory).
			if relUp, rErr := filepath.Rel(tClean, incClean); rErr == nil && relUp != ".." && !strings.HasPrefix(relUp, ".."+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

func materializeDescriptorSetBaseline(raw, baseDir string, opts BaselineOptions) (*Population, error) {
	dsPath := raw
	if !filepath.IsAbs(dsPath) {
		dsPath = filepath.Join(baseDir, filepath.FromSlash(raw))
	}
	data, exists, isSym, err := opts.Overlay.ReadRegularFile(dsPath)
	if err != nil {
		return nil, fmt.Errorf("%w: reading %q: %v", ErrBaseline, raw, err)
	}
	if isSym {
		return nil, fmt.Errorf("%w: baseline %q must not be a symbolic link", ErrBaseline, raw)
	}
	if !exists {
		return nil, fmt.Errorf("%w: baseline %q: %v", ErrBaseline, raw, fs.ErrNotExist)
	}
	fds, err := unmarshalIsolatedDescriptorSet(data)
	if err != nil {
		return nil, fmt.Errorf("%w: decoding %q: %v", ErrBaseline, raw, err)
	}
	set, err := NewSetFromDescriptorSet(fds)
	if err != nil {
		return nil, fmt.Errorf("%w: linking %q: %v", ErrBaseline, raw, err)
	}

	// Exclude transitive non-owned dependency files when `.binpb` was built with imports included.
	newCheckedMap := make(map[string]bool, len(opts.NewChecked))
	for _, p := range opts.NewChecked {
		newCheckedMap[p] = true
	}
	nonOwnedInWorld := make(map[string]bool)
	if opts.World != nil {
		for _, src := range opts.World.Sources {
			if !src.IsOwned() {
				for p := range src.ProtoFiles {
					nonOwnedInWorld[p] = true
				}
			}
		}
	}

	var oldChecked []string
	for _, p := range sortedPathsFromSet(set) {
		if opts.NewSet != nil && opts.NewSet.HasFile(p) && !newCheckedMap[p] {
			continue
		}
		if nonOwnedInWorld[p] && !newCheckedMap[p] {
			continue
		}
		oldChecked = append(oldChecked, p)
	}

	return &Population{
		Set:          set,
		CheckedPaths: oldChecked,
	}, nil
}

func materializeRemoteModuleBaseline(ctx context.Context, raw string, opts BaselineOptions) (*Population, error) {
	var lf *config.LockFile
	if opts.World != nil && opts.World.LockPath != "" {
		lb, exists, isSym, rErr := opts.Overlay.ReadRegularFile(opts.World.LockPath)
		if rErr != nil {
			return nil, fmt.Errorf("%w: reading %s: %v", ErrBaseline, opts.World.LockPath, rErr)
		}
		if isSym {
			return nil, fmt.Errorf("%w: %s must not be a symbolic link", ErrBaseline, opts.World.LockPath)
		}
		if exists {
			parsedLF, pErr := config.ParseLock(lb)
			if pErr != nil {
				return nil, fmt.Errorf("%w: parsing %s: %v", ErrBaseline, opts.World.LockPath, pErr)
			}
			lf = parsedLF
		}
	}
	if lf == nil && opts.World != nil {
		lf = opts.World.Lock
	}

	var modPath, verStr string
	if raw == "pinned" {
		targetMod := ""
		if opts.Manifest != nil && opts.Manifest.Module != "" {
			targetMod = opts.Manifest.Module
		} else if opts.Manifest != nil && opts.Manifest.Breaking != nil {
			for _, in := range opts.Manifest.Breaking.Inputs {
				if in.Module != "" {
					targetMod = in.Module
					break
				}
			}
		}
		if targetMod == "" {
			return nil, fmt.Errorf("%w: against \"pinned\" requires module in pb.yaml (or a module entry in breaking.inputs)", ErrBaseline)
		}
		if lf == nil {
			return nil, fmt.Errorf("%w: against \"pinned\": pb.lock does not exist", ErrBaseline)
		}
		var bestVer *mod.Version
		for _, pin := range lf.Modules {
			if pin.Path == targetMod {
				if v, pErr := mod.ParseVersion(pin.Version); pErr == nil {
					if bestVer == nil || mod.Compare(v, *bestVer) > 0 {
						cp := v
						bestVer = &cp
					}
				}
			}
		}
		if bestVer == nil {
			return nil, fmt.Errorf("%w: against \"pinned\": module %s is not pinned in pb.lock", ErrBaseline, targetMod)
		}
		modPath = targetMod
		verStr = bestVer.String()
	} else {
		modPath, verStr, _ = strings.Cut(raw, "@")
	}

	// Synthesize an ephemeral consumer directory requiring `modPath@verStr` (carrying forward any
	// active `trust` policy from `opts.World`) so `schema.LoadWorld` resolves `modPath@verStr` +
	// its transitive MVS closure identically.
	tmpDir, err := os.MkdirTemp("", "pb-against-mod-*")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	defer os.RemoveAll(tmpDir)

	synthManifest := &config.Manifest{
		Deps: map[string]string{modPath: verStr},
	}
	if opts.World != nil {
		if opts.World.EffectiveTrust != nil {
			cpTrust := *opts.World.EffectiveTrust
			synthManifest.Trust = &cpTrust
		}
		if len(opts.World.Replacements) > 0 {
			reps := make(map[string]config.ReplaceTarget)
			for orig, rr := range opts.World.Replacements {
				if orig == modPath {
					continue
				}
				if rr.IsDir() {
					reps[orig] = config.ReplaceTarget{Dir: rr.AbsDir}
				} else {
					reps[orig] = config.ReplaceTarget{Module: rr.Module, Version: rr.Version.String()}
				}
			}
			if len(reps) > 0 {
				synthManifest.Replace = reps
			}
		}
	}
	if rawManifest, fErr := config.FormatManifest(synthManifest); fErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, fErr)
	} else if wErr := os.WriteFile(filepath.Join(tmpDir, config.ManifestFileName), rawManifest, 0o644); wErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, wErr)
	}

	// Seed matching existing pins from `pb.lock` so offline/verified loads succeed.
	if lf != nil && len(lf.Modules) > 0 {
		if lb, fErr := config.FormatLock(&config.LockFile{Version: 1, Modules: lf.Modules}); fErr == nil {
			_ = os.WriteFile(filepath.Join(tmpDir, config.LockFileName), lb, 0o644)
		}
	}

	baseWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    tmpDir,
		Cache:         opts.Cache,
		Client:        opts.Client,
		ClientOptions: opts.ClientOptions,
		TrustedRoot:   opts.TrustedRoot,
		OfflineOnly:   opts.OfflineOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: resolving %s@%s: %v", ErrBaseline, modPath, verStr, err)
	}
	if opts.OfflineOnly && len(baseWorld.Unpinned) > 0 {
		return nil, fmt.Errorf("%w: baseline %s@%s has uncached dependencies in offline mode", ErrBaseline, modPath, verStr)
	}

	var targetSrc *schema.ModuleSource
	for i := range baseWorld.Sources {
		if baseWorld.Sources[i].Module == modPath {
			targetSrc = &baseWorld.Sources[i]
			break
		}
	}
	if targetSrc == nil {
		return nil, fmt.Errorf("%w: baseline module %s@%s not found in resolved world", ErrBaseline, modPath, verStr)
	}

	checked := targetSrc.SortedProtos()
	res, err := baseWorld.CompileEntries(ctx, checked)
	if err != nil {
		return nil, fmt.Errorf("%w: compiling %s@%s: %v", ErrBaseline, modPath, verStr, err)
	}
	providers, err := baseWorld.Providers()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	srcCopy := make(map[string][]byte, len(providers))
	for p, idx := range providers {
		srcCopy[p] = baseWorld.Sources[idx].ProtoFiles[p]
	}

	return &Population{
		Set:          NewSetFromResult(res),
		CheckedPaths: checked,
		SrcLookup: func(p string) ([]byte, error) {
			if b, ok := srcCopy[p]; ok {
				return b, nil
			}
			return nil, fs.ErrNotExist
		},
	}, nil
}

func materializeLocalDirBaseline(ctx context.Context, raw, baseDir string, opts BaselineOptions) (*Population, error) {
	absDir := raw
	if !filepath.IsAbs(absDir) {
		absDir = filepath.Join(baseDir, filepath.FromSlash(raw))
	}
	absDir, err := config.EvalExistingPath(absDir)
	if err != nil {
		return nil, fmt.Errorf("%w: local directory %q: %v", ErrBaseline, raw, err)
	}
	st, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("%w: local directory %q: %v", ErrBaseline, raw, err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%w: baseline path %q is not a directory", ErrBaseline, raw)
	}

	oldWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    absDir,
		Cache:         opts.Cache,
		Client:        opts.Client,
		ClientOptions: opts.ClientOptions,
		TrustedRoot:   opts.TrustedRoot,
		OfflineOnly:   opts.OfflineOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: loading baseline directory %q: %v", ErrBaseline, raw, err)
	}
	if opts.OfflineOnly && len(oldWorld.Unpinned) > 0 {
		return nil, fmt.Errorf("%w: baseline directory %q has unpinned dependencies in offline mode", ErrBaseline, raw)
	}

	pop, err := resolveHistoricalWorldPopulation(ctx, oldWorld, absDir, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: compiling baseline directory %q: %v", ErrBaseline, raw, err)
	}
	return pop, nil
}

func resolveHistoricalWorldPopulation(ctx context.Context, oldWorld *schema.World, workDir string, opts BaselineOptions) (*Population, error) {
	if oldWorld.Mode == schema.ModeWorkspace {
		wantRel := ""
		hasWantRel := false
		if opts.HasOwnedRelDir {
			wantRel = opts.OwnedRelDir
			hasWantRel = true
		} else if oldWorld.ActiveMember != "." {
			wantRel = oldWorld.ActiveMember
			hasWantRel = true
		}
		if hasWantRel {
			for _, src := range oldWorld.Sources {
				if src.IsOwned() && src.RelDir == wantRel {
					var oldInputs []config.InputSpec
					if src.Manifest != nil && src.Manifest.Breaking != nil {
						oldInputs = src.Manifest.Breaking.Inputs
					}
					return resolveInputPopulationScoped(ctx, oldWorld, src.ModuleDir, nil, oldInputs, nil, wantRel, true)
				}
			}
			// Member was newly added in `new` and did not exist in the historical workspace.
			return &Population{Set: NewSet(nil)}, nil
		}
	}
	var oldInputs []config.InputSpec
	if oldM := singleActiveManifest(oldWorld); oldM != nil && oldM.Breaking != nil {
		oldInputs = oldM.Breaking.Inputs
	}
	return ResolveInputPopulation(ctx, oldWorld, workDir, nil, oldInputs, nil)
}

func materializeLocalGitBaseline(ctx context.Context, rev, baseDir string, opts BaselineOptions) (*Population, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	absDir, err := config.EvalExistingPath(baseDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	discoverStart := absDir
	if opts.World != nil && opts.World.WorkingDir != "" {
		if wd, wErr := config.EvalExistingPath(opts.World.WorkingDir); wErr == nil {
			if wd == absDir || strings.HasPrefix(wd, absDir+string(filepath.Separator)) {
				discoverStart = wd
			}
		}
	}

	canonCeil, litCeil := parseGitCeilingDirs(getenv("GIT_CEILING_DIRECTORIES"))
	acrossFS := false
	if v := strings.ToLower(strings.TrimSpace(getenv("GIT_DISCOVERY_ACROSS_FILESYSTEM"))); v == "1" || v == "true" {
		acrossFS = true
	}

	discOpts := git.DefaultDiscoverOptions()
	discOpts.CeilingDirs = canonCeil
	discOpts.LiteralCeilingDirs = litCeil
	discOpts.AcrossFilesystem = acrossFS

	layout, err := git.Discover(ctx, discoverStart, discOpts)
	if err != nil {
		return nil, fmt.Errorf("%w: discovering Git repository at %s: %v", ErrBaseline, discoverStart, err)
	}
	repo, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		return nil, fmt.Errorf("%w: opening Git repository: %v", ErrBaseline, err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	relSubdir := "."
	wtRoot := ""
	if layout.WorktreeRoot != "" {
		wClean, wErr := config.EvalExistingPath(layout.WorktreeRoot)
		if wErr != nil {
			wClean = filepath.Clean(layout.WorktreeRoot)
		}
		wtRoot = wClean
		if r, rErr := filepath.Rel(wtRoot, absDir); rErr == nil && !strings.HasPrefix(r, "..") {
			relSubdir = filepath.ToSlash(r)
		}
	}

	dateParser := revparse.DateParserFunc(func(spec string) (int64, error) {
		now := time.Now()
		if rt, dErr := gitdate.ParseDate(spec, now); dErr == nil {
			return rt.Seconds, nil
		}
		cutoff, dErr := gitdate.ParseExpiryDate(spec, now)
		if dErr != nil {
			return 0, dErr
		}
		if cutoff.Kind != gitdate.ExpiryInstant {
			return 0, fmt.Errorf("invalid date selector %q", spec)
		}
		return cutoff.Unix, nil
	})

	parseOpts := revparse.DefaultParseOptions()
	parseOpts.DateParser = dateParser
	expr, err := revparse.ParseWithOptions(repo.Format(), rev, parseOpts)
	if err != nil {
		return nil, fmt.Errorf("%w: parsing Git revision %q: %v", ErrBaseline, rev, err)
	}

	resOpts := revparse.DefaultResolveOptions()
	resOpts.History = revparse.HistoryFromReferences(repo.References())
	resOpts.DateParser = dateParser

	resolved, err := revparse.ResolveObject(ctx, repo.Objects(), repo.References(), expr, resOpts)
	if err != nil {
		return nil, fmt.Errorf("%w: resolving Git revision %q: %v", ErrBaseline, rev, err)
	}
	obj, err := repo.Objects().Object(ctx, resolved.ID)
	if err != nil {
		return nil, fmt.Errorf("%w: reading Git object %s for %q: %v", ErrBaseline, resolved.ID, rev, err)
	}
	rootTree, err := revision.PeelToTree(ctx, obj)
	if err != nil {
		return nil, fmt.Errorf("%w: peeling Git revision %q to tree: %v", ErrBaseline, rev, err)
	}

	treeFS := object.NewTreeFS(ctx, rootTree)
	return materializeTreeFSBaseline(ctx, treeFS, relSubdir, wtRoot, rev, opts)
}

func materializeRemoteGitBaseline(ctx context.Context, raw string, opts BaselineOptions) (*Population, error) {
	if opts.OfflineOnly {
		return nil, fmt.Errorf("%w: remote Git baseline %q cannot be fetched in offline mode", ErrBaseline, raw)
	}
	idx := strings.Index(raw, ".git#")
	repoURL := raw[:idx+4]
	fragment := raw[idx+5:]

	refSpec := fragment
	relSubdir := "."
	if before, after, hasOpt := strings.Cut(fragment, ","); hasOpt {
		refSpec = before
		for kv := range strings.SplitSeq(after, ",") {
			if sub, ok := strings.CutPrefix(kv, "subdir="); ok && sub != "" {
				cleanSub, vErr := config.ValidateRootSubdir(sub)
				if vErr != nil {
					return nil, fmt.Errorf("%w: invalid subdir in %q: %v", ErrBaseline, raw, vErr)
				}
				relSubdir = cleanSub
			} else {
				return nil, fmt.Errorf("%w: unsupported option %q in remote Git baseline %q", ErrBaseline, kv, raw)
			}
		}
	}
	// When no explicit `,subdir=` was given and the active project sits inside a Git subdirectory
	// matching the same layout, default to `.` at the remote root unless `pb.yaml` sets `root`.
	if strings.TrimSpace(refSpec) == "" {
		return nil, fmt.Errorf("%w: empty ref in remote Git baseline %q", ErrBaseline, raw)
	}

	peer, err := dialRemoteGitBaseline(ctx, repoURL, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: dialing %s: %v", ErrBaseline, repoURL, err)
	}
	defer peer.Close()

	lopts := transport.DefaultListRefsOptions()
	lopts.RefPrefixes = []string{"HEAD", "refs/heads/", "refs/tags/"}
	listing, err := peer.ListRefs(ctx, lopts)
	if err != nil {
		return nil, fmt.Errorf("%w: listing refs on %s: %v", ErrBaseline, repoURL, err)
	}
	if listing.Recognition != transport.RecognitionPresent {
		return nil, fmt.Errorf("%w: remote Git repository %s not found", ErrBaseline, repoURL)
	}

	baseStore := objmem.NewStore(listing.Format)
	quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format:    listing.Format,
		Objects:   baseStore,
		Persister: baseStore,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	defer quar.Discard()

	targetID, directReady, err := resolveOrFetchRemoteSkeleton(ctx, peer, &listing, quar, refSpec, repoURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %s#%s: %v", ErrBaseline, repoURL, refSpec, err)
	}
	if !directReady {
		// Round 1: shallow `blob:none` commit + tree skeleton fetch (`REQ-mod-private-transport`).
		skelOpts := transport.DefaultFetchOptions()
		skelOpts.Format = listing.Format
		skelOpts.Quarantine = quar
		skelOpts.Listing = &listing
		skelOpts.WantIDs = []object.ID{targetID}
		skelOpts.FilterSpec = "blob:none"
		skelOpts.Depth = transport.DepthSpec{Deepen: 1, HasDeepen: true}
		skelOpts.Negotiation = transport.NegotiationNoop
		skelOpts.UnpromotedDelivery = true
		skelOpts.NoProgress = true
		if _, err := peer.Fetch(ctx, skelOpts); err != nil {
			// Fallback for remotes rejecting non-tip direct OID wants: fetch `blob:none` skeleton from advertised tips.
			if tipErr := fetchAllTipsBlobNoneSkeleton(ctx, peer, &listing, quar); tipErr != nil {
				return nil, fmt.Errorf("%w: fetching tree skeleton for %s#%s: %v", ErrBaseline, repoURL, refSpec, err)
			}
		}
	}

	reader := quar.UnionView()
	rootObj, err := reader.Object(ctx, targetID)
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s from %s: %v", ErrBaseline, targetID, repoURL, err)
	}
	rootObj = object.BindReader(rootObj, reader)
	rootTree, err := revision.PeelToTree(ctx, rootObj)
	if err != nil {
		return nil, fmt.Errorf("%w: peeling %s#%s to tree: %v", ErrBaseline, repoURL, refSpec, err)
	}

	// Collect ONLY the blob IDs required to reconstruct `pb.work`, `pb.yaml`, `pb.lock`, `*.proto`, and `*.binpb`.
	blobIDs, err := collectSchemaBlobIDs(ctx, reader, rootTree)
	if err != nil {
		return nil, fmt.Errorf("%w: walking tree of %s#%s: %v", ErrBaseline, repoURL, refSpec, err)
	}
	if len(blobIDs) > 0 {
		bOpts := transport.DefaultFetchOptions()
		bOpts.Format = listing.Format
		bOpts.Quarantine = quar
		bOpts.Listing = &listing
		bOpts.WantIDs = blobIDs
		bOpts.Refetch = true
		bOpts.Negotiation = transport.NegotiationNoop
		bOpts.UnpromotedDelivery = true
		bOpts.NoProgress = true
		if _, err := peer.Fetch(ctx, bOpts); err != nil {
			return nil, fmt.Errorf("%w: fetching schema blobs for %s#%s: %v", ErrBaseline, repoURL, refSpec, err)
		}
	}

	boundTree, _ := object.BindReader(rootTree, reader).(object.Tree)
	treeFS := object.NewTreeFS(ctx, boundTree)
	return materializeTreeFSBaseline(ctx, treeFS, relSubdir, "", raw, opts)
}

func dialRemoteGitBaseline(ctx context.Context, rawRepoURL string, opts BaselineOptions) (transport.Peer, error) {
	if opts.RemoteGitDial != nil {
		return opts.RemoteGitDial(ctx, rawRepoURL)
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	var co fetch.ClientOptions
	if opts.ClientOptions != nil {
		co = *opts.ClientOptions
	}

	httpSettings := transport.DefaultHTTPClientSettings()
	httpSettings.UserAgent = "pb"
	httpSettings.RootCAs = co.RootCAs
	httpSettings.AllowCleartextCreds = false
	httpOpts := transport.DefaultHTTPCarrierOptions()
	httpOpts.StaticMode = transport.HTTPStaticDisabled
	httpOpts.FollowRedirects = transport.RedirectInitial

	httpCarrier, err := transport.NewHTTPCarrierFromSettings(httpSettings, httpOpts)
	if err != nil {
		return nil, err
	}
	lowerURL := strings.ToLower(rawRepoURL)
	isFileURL := strings.HasPrefix(lowerURL, "file://")
	isHTTPSURL := strings.HasPrefix(lowerURL, "https://")

	var homeDir string
	if !isFileURL {
		homeDir, _ = os.UserHomeDir()
	}

	sshMatchers := co.SSHMatchers
	netrc := co.Netrc
	sshCarrier := co.SSHCarrier

	var machineSettings *config.MachineSettings
	if !isFileURL && (netrc == nil || sshMatchers.IsZero()) {
		if ms, mErr := config.LoadMachineSettingsWithEnv(runtime.GOOS, getenv); mErr == nil {
			machineSettings = ms
		}
	}
	if isHTTPSURL {
		if sshMatchers.IsZero() && machineSettings != nil {
			if sshSetting, sErr := machineSettings.Resolve(config.KeySSH, "", false); sErr == nil && sshSetting.Value != "" {
				if parsed, cErr := fetch.CompilePathMatchers(sshSetting.Value); cErr == nil {
					sshMatchers = parsed
				}
			}
		}
		if canonicalURL, dialURL, host, repoPath, dialRepoPath, pErr := fetch.ParseCanonicalRepoURL(rawRepoURL); pErr == nil {
			modCoord := host + "/" + repoPath
			if sshMatchers.Match(modCoord) {
				origin := fetch.Origin{
					CanonicalRepoURL: canonicalURL,
					HTTPSDialURL:     dialURL,
					Host:             host,
					RepoPath:         repoPath,
					DialRepoPath:     dialRepoPath,
				}
				rawRepoURL = origin.SSHDialURL("")
				isHTTPSURL = false
			}
		}
	}

	entries := []transport.CarrierEntry{
		{Name: "https", Carrier: httpCarrier},
		{Name: "file", Carrier: gitdir.NewLocalCarrier(gitdir.DefaultLocalCarrierOptions())},
	}
	if !isFileURL && !isHTTPSURL {
		if sshCarrier == nil {
			if c, sErr := fetch.DefaultSSHCarrier(getenv("SSH_AUTH_SOCK"), getenv("SSH_KNOWN_HOSTS"), homeDir); sErr == nil {
				sshCarrier = c
			}
		}
		if sshCarrier != nil {
			entries = append(entries, transport.CarrierEntry{Name: "ssh", Carrier: sshCarrier})
		}
	}

	dialOpts := transport.DefaultDialOptions()
	dialOpts.UserInitiated = true
	dialOpts.Format = object.FormatUnset
	dialOpts.Carriers = transport.NewCarrierSet(entries...)
	dialOpts.SchemePolicy = transport.AllowSchemes("https", "ssh", "file")
	if isHTTPSURL {
		if netrc == nil {
			netrcOverride := getenv("PBNETRC")
			if netrcOverride == "" && machineSettings != nil {
				if ns, nErr := machineSettings.Resolve(config.KeyNetrc, "", false); nErr == nil {
					netrcOverride = ns.Value
				}
			}
			if loaded, nErr := fetch.LoadHTTPSNetrc(netrcOverride, homeDir); nErr == nil {
				netrc = loaded
			}
		}
		if credSrc := netrc.GitCredentialSource(); credSrc != nil {
			dialOpts.Credentials = []credential.Source{credSrc}
		}
	}
	return transport.Dial(ctx, rawRepoURL, dialOpts)
}

func resolveOrFetchRemoteSkeleton(
	ctx context.Context,
	peer transport.Peer,
	listing *transport.ListResult,
	quar *transport.FetchQuarantine,
	refSpec, repoURL string,
) (object.ID, bool, error) {
	byName := make(map[string]transport.ServedRef, len(listing.Refs))
	for _, r := range listing.Refs {
		if !r.Unborn && r.ID.IsSet() {
			byName[r.Name.String()] = r
		}
	}
	for _, cand := range []string{
		refSpec,
		"refs/heads/" + refSpec,
		"refs/tags/" + refSpec,
	} {
		if r, ok := byName[cand]; ok {
			return r.ID, false, nil
		}
	}
	if id, err := object.ParseID(listing.Format, refSpec); err == nil {
		return id, false, nil
	}
	if isHexOIDPrefix(refSpec, listing.Format) {
		var tipMatches []object.ID
		seenTip := make(map[object.ID]bool)
		lowerRef := strings.ToLower(refSpec)
		for _, r := range listing.Refs {
			if !r.Unborn && r.ID.IsSet() && !seenTip[r.ID] && object.MatchesPrefix(r.ID, lowerRef) {
				seenTip[r.ID] = true
				tipMatches = append(tipMatches, r.ID)
			}
		}
		if len(tipMatches) == 1 {
			return tipMatches[0], false, nil
		}
		// Fetch `blob:none` commit+tree skeleton across advertised tips and resolve prefix in quarantine.
		if err := fetchAllTipsBlobNoneSkeleton(ctx, peer, listing, quar); err != nil {
			return object.ID{}, false, fmt.Errorf("fetching commit skeleton to resolve %q on %s: %v", refSpec, repoURL, err)
		}
		union := quar.UnionView()
		if pr, ok := object.UnwrapAs[object.PrefixResolver](union); ok {
			id, rErr := pr.ResolvePrefix(ctx, lowerRef)
			if rErr != nil {
				return object.ID{}, false, rErr
			}
			return id, true, nil
		}
	}
	return object.ID{}, false, fmt.Errorf("reference %q not found on remote", refSpec)
}

func fetchAllTipsBlobNoneSkeleton(
	ctx context.Context,
	peer transport.Peer,
	listing *transport.ListResult,
	quar *transport.FetchQuarantine,
) error {
	var tipWants []object.ID
	seen := make(map[object.ID]bool)
	for _, r := range listing.Refs {
		if !r.Unborn && r.ID.IsSet() && !seen[r.ID] {
			seen[r.ID] = true
			tipWants = append(tipWants, r.ID)
		}
	}
	if len(tipWants) == 0 {
		return errors.New("remote repository has no advertised references")
	}
	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = listing.Format
	fOpts.Quarantine = quar
	fOpts.Listing = listing
	fOpts.WantIDs = tipWants
	fOpts.FilterSpec = "blob:none"
	fOpts.Negotiation = transport.NegotiationNoop
	fOpts.UnpromotedDelivery = true
	fOpts.NoProgress = true
	_, err := peer.Fetch(ctx, fOpts)
	return err
}

func isHexOIDPrefix(s string, format object.Format) bool {
	if len(s) < 4 || len(s) >= format.HexSize() {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func collectSchemaBlobIDs(ctx context.Context, r object.Reader, tr object.Tree) ([]object.ID, error) {
	var out []object.ID
	seen := make(map[object.ID]bool)
	var walk func(t object.Tree) error
	walk = func(t object.Tree) error {
		entries, err := t.Entries(ctx)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.Mode() == object.ModeDir {
				if name == ".git" || name == "@v" {
					continue
				}
				subObj, sErr := r.Object(ctx, ent.TargetID())
				if sErr != nil {
					return sErr
				}
				subTree, ok := subObj.(object.Tree)
				if !ok {
					return fmt.Errorf("entry %q is not a tree", name)
				}
				if err := walk(subTree); err != nil {
					return err
				}
				continue
			}
			if ent.Mode() != object.ModeRegular && ent.Mode() != object.ModeExecutable && ent.Mode() != object.ModeDeprecatedGroupWritable {
				continue
			}
			if isHistoricalSchemaFilename(name) && !seen[ent.TargetID()] {
				seen[ent.TargetID()] = true
				out = append(out, ent.TargetID())
			}
		}
		return nil
	}
	if err := walk(tr); err != nil {
		return nil, err
	}
	return out, nil
}

func isHistoricalSchemaFilename(name string) bool {
	return name == config.ManifestFileName ||
		name == config.WorkFileName ||
		name == config.LockFileName ||
		(strings.HasSuffix(name, ".proto") && len(name) > len(".proto")) ||
		(strings.HasSuffix(name, ".binpb") && len(name) > len(".binpb"))
}

func materializeTreeFSBaseline(ctx context.Context, treeFS *object.TreeFS, relSubdir, wtRoot, label string, opts BaselineOptions) (*Population, error) {
	st, err := treeFS.Stat(relSubdir)
	if err != nil {
		return nil, fmt.Errorf("%w: directory %q absent in baseline %q: %v", ErrBaseline, relSubdir, label, err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%w: %q is not a directory in baseline %q", ErrBaseline, relSubdir, label)
	}

	tmpDir, err := os.MkdirTemp("", "pb-against-git-*")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}
	defer os.RemoveAll(tmpDir)

	histWorkDir := filepath.Join(tmpDir, filepath.FromSlash(relSubdir))
	if err := os.MkdirAll(histWorkDir, 0o755); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBaseline, err)
	}

	// Materialize ONLY historical `pb.work`, `pb.yaml`, `pb.lock`, `*.proto`, and `*.binpb` files
	// into `tmpDir`, rejecting symlinks on control manifests (`REQ-mod-archive-format`).
	wErr := fs.WalkDir(treeFS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "@v" {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if name == config.ManifestFileName || name == config.WorkFileName || name == config.LockFileName {
				return fmt.Errorf("historical %s at %s must not be a symbolic link", name, p)
			}
			return nil
		}
		if !d.Type().IsRegular() || !isHistoricalSchemaFilename(name) {
			return nil
		}
		raw, rErr := treeFS.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		dest := filepath.Join(tmpDir, filepath.FromSlash(p))
		if mkErr := os.MkdirAll(filepath.Dir(dest), 0o755); mkErr != nil {
			return mkErr
		}
		return os.WriteFile(dest, raw, 0o644)
	})
	if wErr != nil {
		return nil, fmt.Errorf("%w: materializing historical tree for %q: %v", ErrBaseline, label, wErr)
	}

	var histIncludeDirs []string
	workRef := wtRoot
	if workRef == "" && opts.World != nil {
		workRef = opts.World.WorkingDir
	}
	for _, inc := range opts.IncludeDirs {
		incAbs := inc
		if !filepath.IsAbs(incAbs) && opts.World != nil && opts.World.WorkingDir != "" {
			incAbs = filepath.Join(opts.World.WorkingDir, inc)
		}
		if eval, eErr := config.EvalExistingPath(incAbs); eErr == nil {
			incAbs = eval
		}
		if wtRoot != "" {
			if rel, rErr := filepath.Rel(wtRoot, incAbs); rErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				mapped := filepath.Join(tmpDir, rel)
				if stInc, sErr := os.Stat(mapped); sErr == nil && stInc.IsDir() {
					histIncludeDirs = append(histIncludeDirs, mapped)
					continue
				}
			}
		} else if workRef != "" {
			if rel, rErr := filepath.Rel(workRef, incAbs); rErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				mapped := filepath.Join(histWorkDir, rel)
				if stInc, sErr := os.Stat(mapped); sErr == nil && stInc.IsDir() {
					histIncludeDirs = append(histIncludeDirs, mapped)
					continue
				}
			}
		}
		histIncludeDirs = append(histIncludeDirs, incAbs)
	}

	// If `histWorkDir` and its ancestors up to `tmpDir` predate `pb.yaml` / `pb.work` and the active
	// uncommitted `pb.yaml` declares `root: <subdir>`, root historical manifest-free discovery at
	// `<histWorkDir>/<root>` so import paths align 1:1 even in monorepos with unrelated sibling manifests.
	if len(histIncludeDirs) == 0 && !hasControlManifestUpTo(histWorkDir, tmpDir) && opts.Manifest != nil && opts.Manifest.Root != "" && opts.Manifest.Root != "." {
		candRoot := filepath.Join(histWorkDir, filepath.FromSlash(opts.Manifest.Root))
		if stRoot, sErr := os.Stat(candRoot); sErr == nil && stRoot.IsDir() {
			histIncludeDirs = []string{candRoot}
		}
	}

	oldWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:    histWorkDir,
		IncludeDirs:   histIncludeDirs,
		Cache:         opts.Cache,
		Client:        opts.Client,
		ClientOptions: opts.ClientOptions,
		TrustedRoot:   opts.TrustedRoot,
		OfflineOnly:   opts.OfflineOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: loading historical project at %q: %v", ErrBaseline, label, err)
	}
	if opts.OfflineOnly && len(oldWorld.Unpinned) > 0 {
		return nil, fmt.Errorf("%w: historical project at %q has uncached dependencies in offline mode", ErrBaseline, label)
	}

	pop, err := resolveHistoricalWorldPopulation(ctx, oldWorld, histWorkDir, opts)
	if err != nil {
		return nil, fmt.Errorf("%w: compiling historical schema at %q: %v", ErrBaseline, label, err)
	}
	return pop, nil
}

func hasControlManifestUpTo(startDir, stopDir string) bool {
	cur := filepath.Clean(startDir)
	stop := filepath.Clean(stopDir)
	for {
		if _, err := os.Stat(filepath.Join(cur, config.ManifestFileName)); err == nil {
			return true
		}
		if _, err := os.Stat(filepath.Join(cur, config.WorkFileName)); err == nil {
			return true
		}
		if cur == stop {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func parseGitCeilingDirs(raw string) (canon, literal []string) {
	if raw == "" {
		return nil, nil
	}
	inLiteral := false
	for part := range strings.SplitSeq(raw, string(filepath.ListSeparator)) {
		if part == "" {
			inLiteral = true
			continue
		}
		if inLiteral {
			literal = append(literal, part)
		} else {
			canon = append(canon, part)
		}
	}
	return canon, literal
}

func singleActiveManifest(w *schema.World) *config.Manifest {
	if w == nil {
		return nil
	}
	var active *config.Manifest
	count := 0
	for _, src := range w.Sources {
		if !src.IsOwned() || src.Manifest == nil {
			continue
		}
		if w.Mode == schema.ModeWorkspace && w.ActiveMember != "." && src.RelDir != w.ActiveMember {
			continue
		}
		active = src.Manifest
		count++
	}
	if count == 1 {
		return active
	}
	return nil
}

// --- High-Level `Lint`, `Breaking`, and `Check` Entry Points ---

// LintOptions configures `Lint` (`pb lint [--fix]`).
type LintOptions struct {
	World          *schema.World
	WorkingDir     string
	IncludeDirs    []string
	Targets        []string
	ConfigOverride *config.Manifest // optional `--config <path>` override
	ConfigDir      string           // base directory of `ConfigOverride`
	Fix            bool             // `pb lint --fix`
	Overlay        *schema.Overlay
	Cache          *fetch.Cache
	Client         *fetch.Client
	ClientOptions  *fetch.ClientOptions
	TrustedRoot    *provenance.TrustedRoot
	Locked         bool
	OfflineOnly    bool
	UpdateLock     bool
}

// BreakingOptions configures `Breaking` (`pb breaking [--against <ref>]`).
type BreakingOptions struct {
	World          *schema.World
	WorkingDir     string
	IncludeDirs    []string
	Targets        []string
	Against        string           // `--against <target>`, overriding `breaking.against`
	ConfigOverride *config.Manifest // optional `--config <path>` override
	ConfigDir      string
	Overlay        *schema.Overlay
	Cache          *fetch.Cache
	Client         *fetch.Client
	ClientOptions  *fetch.ClientOptions
	TrustedRoot    *provenance.TrustedRoot
	Locked         bool
	OfflineOnly    bool
	UpdateLock     bool
	Getenv         func(string) string
	RemoteGitDial  func(ctx context.Context, rawRepoURL string) (transport.Peer, error)
}

// CheckOptions configures `Check` (`pb check [--against <ref>]`).
type CheckOptions struct {
	World          *schema.World
	WorkingDir     string
	IncludeDirs    []string
	Targets        []string
	Against        string           // `--against <target>`, overriding `breaking.against`
	ConfigOverride *config.Manifest // optional `--config <path>` override
	ConfigDir      string
	Overlay        *schema.Overlay
	Cache          *fetch.Cache
	Client         *fetch.Client
	ClientOptions  *fetch.ClientOptions
	TrustedRoot    *provenance.TrustedRoot
	Locked         bool
	OfflineOnly    bool
	UpdateLock     bool
	Getenv         func(string) string
	RemoteGitDial  func(ctx context.Context, rawRepoURL string) (transport.Peer, error)
}

type checkUnit struct {
	baseDir        string
	manifest       *config.Manifest
	targets        []string
	ownedRelDir    string
	hasOwnedRelDir bool
}

func resolveCheckUnits(world *schema.World, override *config.Manifest, overrideDir string, cliTargets []string) ([]checkUnit, error) {
	if override != nil {
		dir := overrideDir
		if dir == "" {
			dir = world.WorkingDir
		}
		var ownedRel string
		hasRel := false
		for _, s := range world.Sources {
			if s.IsOwned() && filepath.Clean(s.ModuleDir) == filepath.Clean(dir) {
				ownedRel = s.RelDir
				hasRel = true
				break
			}
		}
		return []checkUnit{{baseDir: dir, manifest: override, targets: cliTargets, ownedRelDir: ownedRel, hasOwnedRelDir: hasRel}}, nil
	}
	if world.Mode == schema.ModeManifestFree {
		return []checkUnit{{baseDir: world.WorkingDir, manifest: &config.Manifest{}, targets: cliTargets}}, nil
	}

	var owned []schema.ModuleSource
	for _, s := range world.Sources {
		if !s.IsOwned() {
			continue
		}
		if world.Mode == schema.ModeWorkspace && len(cliTargets) == 0 && world.ActiveMember != "." && s.RelDir != world.ActiveMember {
			continue
		}
		owned = append(owned, s)
	}
	if len(owned) <= 1 {
		if len(owned) == 0 {
			return []checkUnit{{baseDir: world.WorkingDir, manifest: &config.Manifest{}, targets: cliTargets}}, nil
		}
		return []checkUnit{{
			baseDir:        owned[0].ModuleDir,
			manifest:       owned[0].Manifest,
			targets:        cliTargets,
			ownedRelDir:    owned[0].RelDir,
			hasOwnedRelDir: true,
		}}, nil
	}

	// Workspace with multiple active `use` members (`use: [".", "sub"]` safe via `ownedRelDir`).
	if len(cliTargets) == 0 {
		units := make([]checkUnit, 0, len(owned))
		for _, s := range owned {
			units = append(units, checkUnit{
				baseDir:        s.ModuleDir,
				manifest:       s.Manifest,
				ownedRelDir:    s.RelDir,
				hasOwnedRelDir: true,
			})
		}
		return units, nil
	}

	// Partition explicit CLI targets across `use` members while preserving directory target strings
	// (so deleted-file breaking checks inside targeted member directories continue to match `[base]`).
	if _, err := world.SelectOwnedHostPaths(cliTargets); err != nil {
		return nil, err
	}
	targetsByMember := partitionWorkspaceTargets(world, owned, cliTargets)
	var units []checkUnit
	for i, s := range owned {
		if len(targetsByMember[i]) > 0 {
			units = append(units, checkUnit{
				baseDir:        s.ModuleDir,
				manifest:       s.Manifest,
				targets:        targetsByMember[i],
				ownedRelDir:    s.RelDir,
				hasOwnedRelDir: true,
			})
		}
	}
	return units, nil
}

func partitionWorkspaceTargets(world *schema.World, owned []schema.ModuleSource, cliTargets []string) [][]string {
	sep := string(filepath.Separator)
	out := make([][]string, len(owned))

	canonDir := func(p string) string {
		c := filepath.Clean(p)
		if eval, err := config.EvalExistingPath(c); err == nil {
			return eval
		}
		return c
	}
	modDirs := make([]string, len(owned))
	incDirs := make([]string, len(owned))
	for i, s := range owned {
		modDirs[i] = canonDir(s.ModuleDir)
		incDirs[i] = canonDir(s.IncludeDir)
	}

	isInsideOrEq := func(child, parent string) bool {
		return child == parent || strings.HasPrefix(child, parent+sep)
	}

	for _, rawT := range cliTargets {
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(world.WorkingDir, rawT)
		}
		tClean := canonDir(tAbs)

		// 1. Exact owned host-file match.
		matchedExactFile := false
		for i, s := range owned {
			for _, hp := range s.ProtoHostPath {
				if canonDir(hp) == tClean {
					out[i] = append(out[i], rawT)
					matchedExactFile = true
					break
				}
			}
		}
		if matchedExactFile {
			continue
		}

		// 2. Directory / path containment:
		//    - Any member whose `ModuleDir` or `IncludeDir` lies at or inside `tClean` (e.g. `.` / `wsDir`
		//      enclosing all members, or `sub` targeting member `sub` even when `sub` sets `root: subpkg`)
		//      receives `rawT`.
		//    - When `tClean` is not itself a member's `ModuleDir`, also bind to the deepest enclosing member
		//      if `tClean` lies inside its `IncludeDir` (or inside its `ModuleDir` when no enclosed member matched).
		matchedMember := make([]bool, len(owned))
		isExactMemberDir := false
		matchedAny := false
		for i := range owned {
			if tClean == modDirs[i] {
				isExactMemberDir = true
			}
			if isInsideOrEq(modDirs[i], tClean) || isInsideOrEq(incDirs[i], tClean) {
				matchedMember[i] = true
				matchedAny = true
			}
		}
		if !isExactMemberDir {
			bestIdx := -1
			bestModLen := -1
			for i := range owned {
				if isInsideOrEq(tClean, incDirs[i]) || (!matchedAny && isInsideOrEq(tClean, modDirs[i])) {
					if len(modDirs[i]) > bestModLen {
						bestModLen = len(modDirs[i])
						bestIdx = i
					}
				}
			}
			if bestIdx >= 0 {
				matchedMember[bestIdx] = true
				matchedAny = true
			}
		}
		if matchedAny {
			for i := range owned {
				if matchedMember[i] {
					out[i] = append(out[i], rawT)
				}
			}
			continue
		}

		// 3. Logical import-path match (`acme/v1/foo.proto`).
		slashT := strings.TrimPrefix(filepath.ToSlash(rawT), "./")
		for i, s := range owned {
			if _, ok := s.ProtoFiles[slashT]; ok {
				out[i] = append(out[i], rawT)
			}
		}
	}
	return out
}

// Lint executes `pb lint [--fix]` (`REQ-rule-selection-and-inputs`, `REQ-rule-params-and-fixes`, `REQ-rule-suppressions`).
func Lint(ctx context.Context, opts LintOptions) (*Report, error) {
	if opts.Fix && opts.Overlay != nil {
		return nil, fmt.Errorf("%w: --fix cannot be combined with an in-memory editor overlay", ErrConfig)
	}
	world := opts.World
	if world == nil {
		var err error
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:    opts.WorkingDir,
			IncludeDirs:   opts.IncludeDirs,
			Targets:       opts.Targets,
			Overlay:       opts.Overlay,
			Cache:         opts.Cache,
			Client:        opts.Client,
			ClientOptions: opts.ClientOptions,
			TrustedRoot:   opts.TrustedRoot,
			Locked:        opts.Locked,
			OfflineOnly:   opts.OfflineOnly,
		})
		if err != nil {
			return nil, err
		}
	}
	if opts.Locked && opts.ConfigOverride == nil {
		if err := verifyProjectLockedRulesets(ctx, world, RulesetLoadOptions{
			World:         world,
			Overlay:       opts.Overlay,
			Cache:         opts.Cache,
			Client:        opts.Client,
			ClientOptions: opts.ClientOptions,
			TrustedRoot:   opts.TrustedRoot,
			Locked:        true,
			OfflineOnly:   opts.OfflineOnly,
		}); err != nil {
			return nil, err
		}
	}

	report, patchedByHost, displayByHost, err := runLintPass(ctx, world, opts)
	if err != nil || !opts.Fix || len(patchedByHost) == 0 {
		return report, err
	}

	identityHostMap := make(map[string]string, len(patchedByHost))
	var fixedLabels []string
	for hp := range patchedByHost {
		identityHostMap[hp] = hp
		if lbl := displayByHost[hp]; lbl != "" {
			fixedLabels = append(fixedLabels, lbl)
		} else {
			fixedLabels = append(fixedLabels, hp)
		}
	}
	sort.Strings(fixedLabels)

	modifiedHost, err := ApplyFixesToDisk(patchedByHost, identityHostMap)
	if err != nil {
		return nil, err
	}

	// Re-load and re-evaluate after writing fixes so remaining unfixable findings have exact post-fix locations
	// and fixed findings are cleared (`REQ-rule-params-and-fixes`, `REQ-rule-selection-and-inputs`).
	reloadOpts := opts
	reloadOpts.World = nil
	reloadOpts.Fix = false
	reloadOpts.WorkingDir = world.WorkingDir
	postReport, err := Lint(ctx, reloadOpts)
	if err != nil {
		return nil, err
	}
	postReport.FixedFiles = slices.Compact(fixedLabels)
	postReport.ModifiedHost = modifiedHost
	return postReport, nil
}

func runLintPass(ctx context.Context, world *schema.World, opts LintOptions) (*Report, map[string][]byte, map[string]string, error) {
	units, err := resolveCheckUnits(world, opts.ConfigOverride, opts.ConfigDir, opts.Targets)
	if err != nil {
		return nil, nil, nil, err
	}

	var allFindings []Finding
	totalRules := 0

	var hostFixFindings []Finding
	hostSrcBytes := make(map[string][]byte)
	displayByHost := make(map[string]string)

	for _, u := range units {
		var lintCfg config.LintConfig
		if u.manifest != nil && u.manifest.Lint != nil {
			lintCfg = *u.manifest.Lint
		}

		pop, pErr := resolveInputPopulationScoped(ctx, world, u.baseDir, opts.Overlay, lintCfg.Inputs, u.targets, u.ownedRelDir, u.hasOwnedRelDir)
		if pErr != nil {
			return nil, nil, nil, pErr
		}

		trustOv, repOv, oErr := overridesFromManifest(opts.ConfigOverride, cmp.Or(opts.ConfigDir, u.baseDir))
		if oErr != nil {
			return nil, nil, nil, oErr
		}
		rulesets, _, rErr := LoadRulesets(ctx, RulesetLoadOptions{
			World:                world,
			BaseDir:              u.baseDir,
			TrustOverride:        trustOv,
			ReplacementsOverride: repOv,
			Overlay:              opts.Overlay,
			Cache:                opts.Cache,
			Client:               opts.Client,
			ClientOptions:        opts.ClientOptions,
			TrustedRoot:          opts.TrustedRoot,
			Locked:               opts.Locked,
			OfflineOnly:          opts.OfflineOnly,
			UpdateLock:           opts.UpdateLock,
		}, lintCfg.Rulesets)
		if rErr != nil {
			return nil, nil, nil, rErr
		}

		selected, sErr := SelectRules(KindLint, rulesets, SelectionConfig{
			Enable:    lintCfg.Enable,
			HasEnable: lintCfg.HasEnable,
			Exclude:   lintCfg.Exclude,
			Severity:  lintCfg.Severity,
			Params:    lintCfg.Params,
		})
		if sErr != nil {
			return nil, nil, nil, sErr
		}
		totalRules += len(selected)
		if len(selected) == 0 {
			continue
		}

		env, eErr := NewEnv(pop.Set, nil)
		if eErr != nil {
			return nil, nil, nil, eErr
		}

		rep, evalErr := EvaluateLint(env, pop.CheckedPaths, pop.SrcLookup, rulesets, selected, SuppressionConfig{
			Ignore:                 lintCfg.Ignore,
			IgnoreOnly:             lintCfg.IgnoreOnly,
			DisallowCommentIgnores: lintCfg.DisallowCommentIgnores,
		})
		if evalErr != nil {
			return nil, nil, nil, evalErr
		}
		allFindings = append(allFindings, rep.Findings...)

		if opts.Fix {
			for _, f := range rep.Findings {
				if f.Fix == nil || f.Path == "" {
					continue
				}
				hp := pop.HostByImport[f.Path]
				if hp == "" {
					continue
				}
				if _, ok := hostSrcBytes[hp]; !ok {
					raw, sErr := pop.SrcLookup(f.Path)
					if sErr != nil {
						return nil, nil, nil, sErr
					}
					hostSrcBytes[hp] = raw
				}
				if _, ok := displayByHost[hp]; !ok {
					displayByHost[hp] = f.Path
				}
				hf := f
				hf.Path = hp
				hostFixFindings = append(hostFixFindings, hf)
			}
		}
	}

	var patchedByHost map[string][]byte
	if opts.Fix && len(hostFixFindings) > 0 {
		var fErr error
		patchedByHost, fErr = ComputeFixedFiles(hostFixFindings, func(hp string) ([]byte, error) {
			if raw, ok := hostSrcBytes[hp]; ok {
				return raw, nil
			}
			return nil, fs.ErrNotExist
		})
		if fErr != nil {
			return nil, nil, nil, fErr
		}
	}

	Sort(allFindings)
	return &Report{
		Findings: allFindings,
		Rules:    totalRules,
	}, patchedByHost, displayByHost, nil
}

// Breaking executes `pb breaking [--against <ref>]` (`REQ-rule-breaking-alignment`, `REQ-rule-selection-and-inputs`).
// Fails closed with `ErrBaseline` if neither `opts.Against` nor `breaking.against` is configured.
func Breaking(ctx context.Context, opts BreakingOptions) (*Report, error) {
	world := opts.World
	if world == nil {
		var err error
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:    opts.WorkingDir,
			IncludeDirs:   opts.IncludeDirs,
			Targets:       opts.Targets,
			Overlay:       opts.Overlay,
			Cache:         opts.Cache,
			Client:        opts.Client,
			ClientOptions: opts.ClientOptions,
			TrustedRoot:   opts.TrustedRoot,
			Locked:        opts.Locked,
			OfflineOnly:   opts.OfflineOnly,
		})
		if err != nil {
			return nil, err
		}
	}
	if opts.Locked && opts.ConfigOverride == nil {
		if err := verifyProjectLockedRulesets(ctx, world, RulesetLoadOptions{
			World:         world,
			Overlay:       opts.Overlay,
			Cache:         opts.Cache,
			Client:        opts.Client,
			ClientOptions: opts.ClientOptions,
			TrustedRoot:   opts.TrustedRoot,
			Locked:        true,
			OfflineOnly:   opts.OfflineOnly,
		}); err != nil {
			return nil, err
		}
	}

	units, err := resolveCheckUnits(world, opts.ConfigOverride, opts.ConfigDir, opts.Targets)
	if err != nil {
		return nil, err
	}

	var allFindings []Finding
	totalRules := 0

	for _, u := range units {
		var brkCfg config.BreakingConfig
		if u.manifest != nil && u.manifest.Breaking != nil {
			brkCfg = *u.manifest.Breaking
		}
		against := strings.TrimSpace(opts.Against)
		if against == "" {
			against = strings.TrimSpace(brkCfg.Against)
		}
		if against == "" {
			return nil, fmt.Errorf("%w: no breaking baseline configured (pass --against <target> or set breaking.against in pb.yaml)", ErrBaseline)
		}
		unitRep, uErr := runBreakingUnit(ctx, world, u, against, opts)
		if uErr != nil {
			return nil, uErr
		}
		allFindings = append(allFindings, unitRep.Findings...)
		totalRules += unitRep.Rules
	}

	Sort(allFindings)
	return &Report{
		Findings: allFindings,
		Rules:    totalRules,
	}, nil
}

func runBreakingUnit(
	ctx context.Context,
	world *schema.World,
	u checkUnit,
	against string,
	opts BreakingOptions,
) (*Report, error) {
	var brkCfg config.BreakingConfig
	if u.manifest != nil && u.manifest.Breaking != nil {
		brkCfg = *u.manifest.Breaking
	}

	newPop, pErr := resolveInputPopulationScoped(ctx, world, u.baseDir, opts.Overlay, brkCfg.Inputs, u.targets, u.ownedRelDir, u.hasOwnedRelDir)
	if pErr != nil {
		return nil, pErr
	}

	oldPop, bErr := MaterializeBaseline(ctx, BaselineOptions{
		Against:        against,
		BaseDir:        u.baseDir,
		IncludeDirs:    opts.IncludeDirs,
		Targets:        u.targets,
		OwnedRelDir:    u.ownedRelDir,
		HasOwnedRelDir: u.hasOwnedRelDir,
		World:          world,
		Manifest:       u.manifest,
		NewSet:         newPop.Set,
		NewChecked:     newPop.CheckedPaths,
		Overlay:        opts.Overlay,
		Cache:          opts.Cache,
		Client:         opts.Client,
		ClientOptions:  opts.ClientOptions,
		TrustedRoot:    opts.TrustedRoot,
		OfflineOnly:    opts.OfflineOnly,
		Getenv:         opts.Getenv,
		RemoteGitDial:  opts.RemoteGitDial,
	})
	if bErr != nil {
		return nil, bErr
	}

	trustOv, repOv, oErr := overridesFromManifest(opts.ConfigOverride, cmp.Or(opts.ConfigDir, u.baseDir))
	if oErr != nil {
		return nil, oErr
	}
	rulesets, _, rErr := LoadRulesets(ctx, RulesetLoadOptions{
		World:                world,
		BaseDir:              u.baseDir,
		TrustOverride:        trustOv,
		ReplacementsOverride: repOv,
		Overlay:              opts.Overlay,
		Cache:                opts.Cache,
		Client:               opts.Client,
		ClientOptions:        opts.ClientOptions,
		TrustedRoot:          opts.TrustedRoot,
		Locked:               opts.Locked,
		OfflineOnly:          opts.OfflineOnly,
		UpdateLock:           opts.UpdateLock,
	}, brkCfg.Rulesets)
	if rErr != nil {
		return nil, rErr
	}

	selected, sErr := SelectRules(KindBreaking, rulesets, SelectionConfig{
		Enable:    brkCfg.Enable,
		HasEnable: brkCfg.HasEnable,
		Exclude:   brkCfg.Exclude,
		Severity:  brkCfg.Severity,
		Params:    brkCfg.Params,
	})
	if sErr != nil {
		return nil, sErr
	}
	if len(selected) == 0 {
		return &Report{Rules: 0}, nil
	}

	env, eErr := NewEnv(newPop.Set, oldPop.Set)
	if eErr != nil {
		return nil, eErr
	}

	return EvaluateBreaking(env, oldPop.CheckedPaths, newPop.CheckedPaths, newPop.SrcLookup, oldPop.SrcLookup, rulesets, selected, SuppressionConfig{
		Ignore:     brkCfg.Ignore,
		IgnoreOnly: brkCfg.IgnoreOnly,
	})
}

// Check executes `pb check [--against <ref>]` (`REQ-rule-selection-and-inputs`):
// runs `lint` plus `breaking` when `--against` or `breaking.against` is present, and `lint` alone when neither is set.
func Check(ctx context.Context, opts CheckOptions) (*Report, error) {
	world := opts.World
	if world == nil {
		var err error
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:    opts.WorkingDir,
			IncludeDirs:   opts.IncludeDirs,
			Targets:       opts.Targets,
			Overlay:       opts.Overlay,
			Cache:         opts.Cache,
			Client:        opts.Client,
			ClientOptions: opts.ClientOptions,
			TrustedRoot:   opts.TrustedRoot,
			Locked:        opts.Locked,
			OfflineOnly:   opts.OfflineOnly,
		})
		if err != nil {
			return nil, err
		}
	}

	lintRep, err := Lint(ctx, LintOptions{
		World:          world,
		Targets:        opts.Targets,
		ConfigOverride: opts.ConfigOverride,
		ConfigDir:      opts.ConfigDir,
		Overlay:        opts.Overlay,
		Cache:          opts.Cache,
		Client:         opts.Client,
		ClientOptions:  opts.ClientOptions,
		TrustedRoot:    opts.TrustedRoot,
		Locked:         opts.Locked,
		OfflineOnly:    opts.OfflineOnly,
		UpdateLock:     opts.UpdateLock,
	})
	if err != nil {
		return nil, err
	}

	// Determine which check units have `--against` or `breaking.against` configured.
	units, err := resolveCheckUnits(world, opts.ConfigOverride, opts.ConfigDir, opts.Targets)
	if err != nil {
		return nil, err
	}

	combined := slices.Clone(lintRep.Findings)
	totalRules := lintRep.Rules

	for _, u := range units {
		against := strings.TrimSpace(opts.Against)
		if against == "" && u.manifest != nil && u.manifest.Breaking != nil {
			against = strings.TrimSpace(u.manifest.Breaking.Against)
		}
		if against == "" {
			continue
		}
		brkRep, bErr := runBreakingUnit(ctx, world, u, against, BreakingOptions{
			World:         world,
			IncludeDirs:   opts.IncludeDirs,
			Overlay:       opts.Overlay,
			Cache:         opts.Cache,
			Client:        opts.Client,
			ClientOptions: opts.ClientOptions,
			TrustedRoot:   opts.TrustedRoot,
			Locked:        opts.Locked,
			OfflineOnly:   opts.OfflineOnly,
			UpdateLock:    opts.UpdateLock,
			Getenv:        opts.Getenv,
			RemoteGitDial: opts.RemoteGitDial,
		})
		if bErr != nil {
			return nil, bErr
		}
		combined = append(combined, brkRep.Findings...)
		totalRules += brkRep.Rules
	}

	Sort(combined)
	return &Report{
		Findings: combined,
		Rules:    totalRules,
	}, nil
}
