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
	"math"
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
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/schema"
)

// Sentinel errors classifying code generation failures.
var (
	ErrConfig   = errors.New("invalid generation configuration")
	ErrOverride = errors.New("invalid file-option override")
	ErrRequest  = errors.New("invalid code generation request")
	ErrVerify   = fetch.ErrPluginVerify
	ErrRunner   = errors.New("plugin execution failed")
	ErrOutput   = errors.New("plugin output rejected")
	ErrDrift    = errors.New("generated output is out of date")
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
	World                 *schema.World
	BaseDir               string
	Manifest              *config.Manifest
	Inputs                []config.InputSpec
	Targets               []string
	Overlay               *schema.Overlay
	OwnedRelDir           string
	HasOwnedRelDir        bool
	MultiUnitWorkspace    bool // true when multiple distinct workspace-member base directories are targeted
	AllowEmptyTargetMatch bool // true when multiple units (including multi-job runs) defer unmatched targets to aggregate checking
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

		allowEmpty := opts.AllowEmptyTargetMatch || opts.MultiUnitWorkspace
		for k, rawT := range opts.Targets {
			singlePaths, sErr := opts.World.SelectOwnedHostPaths([]string{rawT})
			if sErr != nil {
				if !allowEmpty {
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
				if len(unitHostSet) > 0 && schema.PathExistsInOverlayOrHost(opts.Overlay, tClean) && isHostInsideOrEq(cleanBase, tClean) {
					for chp := range unitHostSet {
						hostSet[chp] = true
					}
					matchedCLI[k] = true
				}
			}
			if !matchedCLI[k] && !allowEmpty {
				return nil, fmt.Errorf("%w: target %q matched zero files in generation inputs", ErrConfig, rawT)
			}
		}

		if allowEmpty && len(hostSet) == 0 {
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
	hydrateRes := wktFallbackTypeResolver{primary: typesReg}
	for _, fd := range topo {
		p := fd.Path()
		order = append(order, p)
		rawSrc := res.SourceProto(p)
		if rawSrc == nil {
			rawSrc = descriptor.ToFileDescriptorProto(fd)
		}
		fdp := proto.Clone(rawSrc).(*descriptorpb.FileDescriptorProto)
		descriptor.HydrateOptions(fdp, hydrateRes)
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
	resolved, err := schema.ResolveInputSpecs(schema.InputSpecOptions{
		World:     opts.World,
		BaseDir:   baseDir,
		Overlay:   opts.Overlay,
		Inputs:    opts.Inputs,
		ConfigErr: ErrConfig,
	})
	if err != nil {
		return nil, err
	}

	allTargets := resolved.AllTargets
	protoTargets := resolved.ProtoTargets
	configuredTargets := slices.Clone(allTargets)
	var matchedCLI []bool
	if len(opts.Targets) > 0 {
		allowEmpty := opts.AllowEmptyTargetMatch || opts.MultiUnitWorkspace
		allTargets, matchedCLI, err = schema.NarrowInputTargets(
			allTargets,
			resolved.UnitHostByImport,
			baseDir,
			opts.World.WorkingDir,
			opts.Overlay,
			opts.Targets,
			allowEmpty,
			opts.MultiUnitWorkspace,
			ErrConfig,
		)
		if err != nil {
			return nil, err
		}
		if allowEmpty && len(allTargets) == 0 {
			return &CompiledInputs{
				ConfiguredTargets: configuredTargets,
				CLITargeted:       true,
				BuildModules:      buildModules,
				ProtectedPaths:    resolved.ProtectedPaths,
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

	linked, err := schema.LinkCombinedInputs(ctx, resolved.SourceBytes, protoTargets, resolved.DescSets, allTargets, resolved.FileModule, ErrConfig)
	if err != nil {
		return nil, err
	}
	hydrateRes := wktFallbackTypeResolver{primary: linked.TypesReg}
	protos := make(map[string]*descriptorpb.FileDescriptorProto, len(linked.Order))
	for _, p := range linked.Order {
		fdp := proto.Clone(linked.RawByPath[p]).(*descriptorpb.FileDescriptorProto)
		descriptor.HydrateOptions(fdp, hydrateRes)
		protos[p] = fdp
	}

	return &CompiledInputs{
		Order:             linked.Order,
		Protos:            protos,
		Targets:           allTargets,
		ConfiguredTargets: configuredTargets,
		CLITargeted:       len(opts.Targets) > 0,
		FilesReg:          linked.FilesReg,
		TypesReg:          linked.TypesReg,
		FileModule:        resolved.FileModule,
		BuildModules:      buildModules,
		ProtectedPaths:    resolved.ProtectedPaths,
		MatchedCLITargets: matchedCLI,
	}, nil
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
		if len(ov.Files) == 0 {
			return fmt.Errorf("%w: overrides[%d].files must not be empty", ErrOverride, i)
		}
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
		pats := make([]*glob.Pattern, 0, len(ov.Files))
		for _, rawPat := range ov.Files {
			cleanPat := strings.TrimPrefix(strings.TrimSpace(rawPat), "./")
			if cleanPat == "" {
				return fmt.Errorf("%w: overrides[%d].files: empty glob pattern", ErrOverride, i)
			}
			pat, err := glob.Compile(cleanPat)
			if err != nil {
				return fmt.Errorf("%w: overrides[%d].files: invalid glob %q: %v", ErrOverride, i, rawPat, err)
			}
			pats = append(pats, pat)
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
			if schema.IsWellKnownImport(p) {
				continue
			}
			matchedFile := false
			for _, pat := range pats {
				if pat.Match(p) {
					matchedFile = true
					break
				}
			}
			if !matchedFile {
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
	wktExtLookup := buildFileExtensionLookup(nil)
	for i, ov := range overrides {
		if ov.CEL == "" {
			continue
		}
		var targetOpt resolvedOptionTarget
		hasBuiltInTarget := false
		if t, tErr := resolveOptionTarget(ov.Option, wktExtLookup, nil); tErr == nil {
			targetOpt = t
			hasBuiltInTarget = true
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

type wktFallbackTypeResolver struct {
	primary schema.TypeResolver
}

func (r wktFallbackTypeResolver) FindMessageByName(name protoreflect.FullName) (protoreflect.MessageType, error) {
	if r.primary != nil {
		if mt, err := r.primary.FindMessageByName(name); err == nil && mt != nil {
			return mt, nil
		}
	}
	return wkt.DescriptorSet().Types().FindMessageByName(name)
}

func (r wktFallbackTypeResolver) FindMessageByURL(url string) (protoreflect.MessageType, error) {
	if r.primary != nil {
		if mt, err := r.primary.FindMessageByURL(url); err == nil && mt != nil {
			return mt, nil
		}
	}
	return wkt.DescriptorSet().Types().FindMessageByURL(url)
}

func (r wktFallbackTypeResolver) FindExtensionByName(field protoreflect.FullName) (protoreflect.ExtensionType, error) {
	if r.primary != nil {
		if xt, err := r.primary.FindExtensionByName(field); err == nil && xt != nil {
			return xt, nil
		}
	}
	return wkt.DescriptorSet().Types().FindExtensionByName(field)
}

func (r wktFallbackTypeResolver) FindExtensionByNumber(message protoreflect.FullName, field protoreflect.FieldNumber) (protoreflect.ExtensionType, error) {
	if r.primary != nil {
		if xt, err := r.primary.FindExtensionByNumber(message, field); err == nil && xt != nil {
			return xt, nil
		}
	}
	return wkt.DescriptorSet().Types().FindExtensionByNumber(message, field)
}

type resolvedOptionTarget struct {
	// rootField is either a built-in field on google.protobuf.FileOptions or a
	// dynamicpb extension FieldDescriptor extending google.protobuf.FileOptions.
	rootField protoreflect.FieldDescriptor
	// subfields holds zero or more message subfield or nested extension descriptors under rootField.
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
	addFile := func(fd protoreflect.FileDescriptor) {
		addExts(fd.Extensions())
		for i := 0; i < fd.Messages().Len(); i++ {
			walkMsg(fd.Messages().Get(i))
		}
	}
	// Seed authoritative embedded WKT extensions (such as Editions language feature
	// extensions in google/protobuf/{go,cpp,java,c_sharp}_features.proto) so overrides
	// like `features.(pb.go).api_level` resolve even when files do not explicitly import
	// the feature file (`REQ-schema-wkt-authority`, `REQ-codegen-overrides`).
	for _, df := range wkt.DescriptorSet().AllFiles() {
		addFile(df)
	}
	if filesReg == nil {
		return out
	}
	filesReg.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		addFile(fd)
		return true
	})
	return out
}

type optionPathSeg struct {
	name  string
	isExt bool
}

// parseOptionPath parses a Protobuf option path consisting of `.`-separated field
// identifiers and parenthesized extension names (`(pkg.ext)` or `(.pkg.ext)`) at
// any segment position, e.g. `features.(pb.go).api_level` or `(a.b).(c.d).leaf`.
func parseOptionPath(s string) ([]optionPathSeg, error) {
	var segs []optionPathSeg
	for i := 0; i < len(s); {
		if s[i] == '(' {
			closeIdx := strings.IndexByte(s[i+1:], ')')
			if closeIdx < 0 {
				return nil, errors.New("unclosed '(' in custom extension option")
			}
			inner := s[i+1 : i+1+closeIdx]
			if strings.ContainsRune(inner, '(') {
				return nil, fmt.Errorf("invalid extension identifier %q", inner)
			}
			extName := strings.TrimPrefix(inner, ".")
			if !isQualifiedProtoIdent(extName) {
				return nil, fmt.Errorf("invalid extension identifier %q", extName)
			}
			segs = append(segs, optionPathSeg{name: extName, isExt: true})
			i = i + 1 + closeIdx + 1
			if i < len(s) {
				if s[i] != '.' || i+1 == len(s) {
					return nil, fmt.Errorf("unexpected trailing %q after ')'", s[i:])
				}
				i++
			}
			continue
		}
		dot := strings.IndexByte(s[i:], '.')
		var part string
		if dot < 0 {
			part = s[i:]
			i = len(s)
		} else {
			part = s[i : i+dot]
			if i+dot+1 == len(s) {
				return nil, fmt.Errorf("invalid option identifier %q", s)
			}
			i = i + dot + 1
		}
		if !isProtoIdent(part) {
			return nil, fmt.Errorf("invalid option identifier %q", s)
		}
		segs = append(segs, optionPathSeg{name: part})
	}
	if len(segs) == 0 {
		return nil, errors.New("empty option name")
	}
	return segs, nil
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

	segs, err := parseOptionPath(s)
	if err != nil {
		return resolvedOptionTarget{}, err
	}

	fileOptsDesc := (*descriptorpb.FileOptions)(nil).ProtoReflect().Descriptor()
	extRes := wktFallbackTypeResolver{primary: typesReg}
	extTypeFor := func(xd protoreflect.ExtensionDescriptor) protoreflect.ExtensionType {
		if xt, err := extRes.FindExtensionByName(xd.FullName()); err == nil && xt != nil {
			return xt
		}
		return dynamicpb.NewExtensionType(xd)
	}
	resolveExt := func(name string, container protoreflect.MessageDescriptor) (protoreflect.FieldDescriptor, error) {
		xd, ok := extLookup[protoreflect.FullName(name)]
		if !ok {
			return nil, fmt.Errorf("extension %q not found in compiled descriptors", name)
		}
		if xd.ContainingMessage().FullName() != container.FullName() {
			return nil, fmt.Errorf("extension %q extends %s, not %s", name, xd.ContainingMessage().FullName(), container.FullName())
		}
		return extTypeFor(xd).TypeDescriptor(), nil
	}

	allPlain := true
	for _, seg := range segs {
		if seg.isExt {
			allPlain = false
			break
		}
	}
	if allPlain && fileOptsDesc.Fields().ByName(protoreflect.Name(segs[0].name)) == nil {
		// Also accept unparenthesized qualified extension names (`pkg.ext`) if unambiguous.
		if xd, ok := extLookup[protoreflect.FullName(s)]; ok {
			if xd.ContainingMessage().FullName() != fileOptsDesc.FullName() {
				return resolvedOptionTarget{}, fmt.Errorf("extension %q extends %s, not %s", s, xd.ContainingMessage().FullName(), fileOptsDesc.FullName())
			}
			fd := extTypeFor(xd).TypeDescriptor()
			if fd.IsList() || fd.IsMap() || fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
				return resolvedOptionTarget{}, fmt.Errorf("%q is not a scalar or enum option", fd.FullName())
			}
			return resolvedOptionTarget{rootField: fd}, nil
		}
		return resolvedOptionTarget{}, fmt.Errorf("unknown FileOptions field %q", s)
	}

	curMsg := fileOptsDesc
	var rootFD protoreflect.FieldDescriptor
	var subs []protoreflect.FieldDescriptor
	if len(segs) > 1 {
		subs = make([]protoreflect.FieldDescriptor, 0, len(segs)-1)
	}
	for i, seg := range segs {
		var fd protoreflect.FieldDescriptor
		if seg.isExt {
			fd, err = resolveExt(seg.name, curMsg)
			if err != nil {
				return resolvedOptionTarget{}, err
			}
		} else {
			fd = curMsg.Fields().ByName(protoreflect.Name(seg.name))
			if fd == nil {
				if i == 0 {
					return resolvedOptionTarget{}, fmt.Errorf("unknown FileOptions field %q", s)
				}
				return resolvedOptionTarget{}, fmt.Errorf("message %s has no field %q", curMsg.FullName(), seg.name)
			}
		}
		isLast := i == len(segs)-1
		if isLast {
			if fd.IsList() || fd.IsMap() || fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
				if i == 0 {
					return resolvedOptionTarget{}, fmt.Errorf("%q is not a scalar or enum option", fd.FullName())
				}
				return resolvedOptionTarget{}, fmt.Errorf("%q is not a scalar or enum field", fd.FullName())
			}
		} else {
			if fd.IsList() || fd.IsMap() || fd.Kind() != protoreflect.MessageKind {
				return resolvedOptionTarget{}, fmt.Errorf("%q is not a singular message; cannot select %q", fd.FullName(), segs[i+1].name)
			}
			curMsg = fd.Message()
		}
		if i == 0 {
			rootFD = fd
		} else {
			subs = append(subs, fd)
		}
	}
	return resolvedOptionTarget{rootField: rootFD, subfields: subs}, nil
}

func bindFieldOnMessage(m protoreflect.Message, fd protoreflect.FieldDescriptor) protoreflect.FieldDescriptor {
	if fd.IsExtension() || fd.Parent() == m.Descriptor() {
		return fd
	}
	if rebound := m.Descriptor().Fields().ByNumber(fd.Number()); rebound != nil {
		return rebound
	}
	return fd
}

func setOptionProtoreflectValue(opts *descriptorpb.FileOptions, target resolvedOptionTarget, v protoreflect.Value) {
	m := opts.ProtoReflect()
	if len(target.subfields) == 0 {
		m.Set(bindFieldOnMessage(m, target.rootField), v)
		return
	}
	cur := m.Mutable(bindFieldOnMessage(m, target.rootField)).Message()
	for i := 0; i < len(target.subfields)-1; i++ {
		cur = cur.Mutable(bindFieldOnMessage(cur, target.subfields[i])).Message()
	}
	cur.Set(bindFieldOnMessage(cur, target.subfields[len(target.subfields)-1]), v)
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
		hasOrigChain := orig != nil && orig.ProtoReflect().Has(bindFieldOnMessage(orig.ProtoReflect(), target.rootField))
		var origMsg protoreflect.Message
		if hasOrigChain {
			origMsg = orig.ProtoReflect().Get(bindFieldOnMessage(orig.ProtoReflect(), target.rootField)).Message()
			for i := 0; i < len(target.subfields)-1; i++ {
				sf := bindFieldOnMessage(origMsg, target.subfields[i])
				if !origMsg.Has(sf) {
					hasOrigChain = false
					break
				}
				origMsg = origMsg.Get(sf).Message()
			}
		}
		leaf := target.subfields[len(target.subfields)-1]
		if hasOrigChain && origMsg.Has(bindFieldOnMessage(origMsg, leaf)) {
			dst := curM.Mutable(bindFieldOnMessage(curM, target.rootField)).Message()
			for i := 0; i < len(target.subfields)-1; i++ {
				dst = dst.Mutable(bindFieldOnMessage(dst, target.subfields[i])).Message()
			}
			dst.Set(bindFieldOnMessage(dst, leaf), origMsg.Get(bindFieldOnMessage(origMsg, leaf)))
		} else if curM.Has(bindFieldOnMessage(curM, target.rootField)) {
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
	boundSubs := make([]protoreflect.FieldDescriptor, len(subs))
	rootFD := bindFieldOnMessage(curRoot, rootField)
	m := curRoot.Get(rootFD).Message()
	msgs[0] = m
	for i := 0; i < len(subs)-1; i++ {
		sf := bindFieldOnMessage(m, subs[i])
		boundSubs[i] = sf
		if !m.Has(sf) {
			return
		}
		m = m.Get(sf).Message()
		msgs[i+1] = m
	}
	leaf := bindFieldOnMessage(msgs[len(subs)-1], subs[len(subs)-1])
	msgs[len(subs)-1].Clear(leaf)

	origHas := make([]bool, len(subs))
	if orig != nil {
		omRoot := orig.ProtoReflect()
		if omRoot.Has(bindFieldOnMessage(omRoot, rootField)) {
			origHas[0] = true
			om := omRoot.Get(bindFieldOnMessage(omRoot, rootField)).Message()
			for i := 0; i < len(subs)-1; i++ {
				sf := bindFieldOnMessage(om, subs[i])
				if !om.Has(sf) {
					break
				}
				origHas[i+1] = true
				om = om.Get(sf).Message()
			}
		}
	}
	for i := len(subs) - 1; i > 0; i-- {
		if isReflectMessageEmpty(msgs[i]) && !origHas[i] {
			msgs[i-1].Clear(boundSubs[i-1])
		}
	}
	if isReflectMessageEmpty(msgs[0]) && !origHas[0] {
		curRoot.Clear(rootFD)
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

// buildCodeGeneratorRequest constructs a deterministic `CodeGeneratorRequest` as
// a pure function of the overridden descriptor set in `inputs` and `plugin`
// (`REQ-codegen-request`), delegating retention projection to
// `protoc-go/plugin.BuildRequestFromSet` so `source_file_descriptors` holds full
// source-retention descriptors strictly for `file_to_generate` entries while
// `proto_file` strips `RETENTION_SOURCE` options strictly on `file_to_generate`
// entries and preserves them on non-generated dependencies, with zero compiler
// version or host metadata.
func buildCodeGeneratorRequest(inputs *CompiledInputs, plugin config.PluginSpec) (*pluginpb.CodeGeneratorRequest, error) {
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
		if _, err := schema.SelectGlobFiles(inputs.ConfiguredTargets, plugin.Files, "plugin.files", ErrConfig); err != nil {
			return nil, nil, err
		}
		selectedTargets, err = schema.FilterGlobFilesAllowEmpty(inputs.Targets, plugin.Files, "plugin.files", ErrConfig)
		if err != nil {
			return nil, nil, err
		}
	} else {
		selectedTargets, err = schema.SelectGlobFiles(inputs.Targets, plugin.Files, "plugin.files", ErrConfig)
		if err != nil {
			return nil, nil, err
		}
	}

	entryOrder, err := schema.TopologicalProtoOrder(selectedTargets, inputs.Protos, ErrConfig)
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

	param := plugin.Parameter()
	if len(fileToGenerate) == 0 {
		protoFile := make([]*descriptorpb.FileDescriptorProto, 0, len(entryOrder))
		for _, p := range entryOrder {
			cloned := proto.Clone(inputs.Protos[p]).(*descriptorpb.FileDescriptorProto)
			stripPbIgnoreSourceCodeInfo(cloned)
			protoFile = append(protoFile, cloned)
		}
		req := &pluginpb.CodeGeneratorRequest{
			ProtoFile: protoFile,
		}
		if param != "" {
			req.Parameter = proto.String(param)
		}
		return req, nil, nil
	}

	fds := &descriptorpb.FileDescriptorSet{
		File: make([]*descriptorpb.FileDescriptorProto, 0, len(entryOrder)),
	}
	for _, p := range entryOrder {
		cloned := proto.Clone(inputs.Protos[p]).(*descriptorpb.FileDescriptorProto)
		stripPbIgnoreSourceCodeInfo(cloned)
		fds.File = append(fds.File, cloned)
	}
	descSet, err := descriptor.BuildFileDescriptorSet(fds, descriptor.BuildOptions{
		Fallback: wkt.FallbackResolver(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: materializing overridden descriptor set: %v", ErrRequest, err)
	}
	req, err := protoplugin.BuildRequestFromSet(descSet, protoplugin.RequestOptions{
		FilesToGenerate:   fileToGenerate,
		Parameter:         param,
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

// stripPbIgnoreSourceCodeInfo removes `// pb:ignore` directive lines from a cloned
// `FileDescriptorProto`'s `SourceCodeInfo` comments so internal `pb` suppression directives
// never leak into generated code documentation (`REQ-codegen-request`, `REQ-rule-suppressions`).
func stripPbIgnoreSourceCodeInfo(fdp *descriptorpb.FileDescriptorProto) {
	if fdp == nil || fdp.SourceCodeInfo == nil {
		return
	}
	for _, loc := range fdp.SourceCodeInfo.Location {
		if loc.LeadingComments != nil {
			cleaned := check.StripPbIgnoreCommentText(loc.GetLeadingComments())
			if cleaned == "" {
				loc.LeadingComments = nil
			} else {
				loc.LeadingComments = proto.String(cleaned)
			}
		}
		if loc.TrailingComments != nil {
			cleaned := check.StripPbIgnoreCommentText(loc.GetTrailingComments())
			if cleaned == "" {
				loc.TrailingComments = nil
			} else {
				loc.TrailingComments = proto.String(cleaned)
			}
		}
		if len(loc.LeadingDetachedComments) > 0 {
			cleaned := check.StripPbIgnoreDetached(loc.LeadingDetachedComments)
			if len(cleaned) == 0 {
				loc.LeadingDetachedComments = nil
			} else {
				loc.LeadingDetachedComments = cleaned
			}
		}
	}
}
