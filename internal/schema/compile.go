package schema

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/wkt"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// Sentinel errors for schema compilation and registry resolution.
var (
	ErrAmbiguousImport   = errors.New("ambiguous protobuf import path")
	ErrUnsatisfiedImport = errors.New("unsatisfied protobuf import")
)

// TypeResolver combines isolated message and extension type resolution (`REQ-schema-registry-isolation`).
type TypeResolver interface {
	protoregistry.MessageTypeResolver
	protoregistry.ExtensionTypeResolver
}

// AmbiguousImport records one non-WKT `.proto` import path provided by two or more roots/modules.
type AmbiguousImport struct {
	Path      string
	Providers []string
}

// AmbiguousImportError reports every multiply-provided non-WKT import path in deterministic order (`REQ-schema-closure-compile`).
type AmbiguousImportError struct {
	Paths []AmbiguousImport
}

func (e *AmbiguousImportError) Error() string {
	var b strings.Builder
	b.WriteString(ErrAmbiguousImport.Error())
	b.WriteString(": ")
	for i, a := range e.Paths {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "%s is provided by %s", a.Path, strings.Join(a.Providers, " and "))
	}
	return b.String()
}

func (e *AmbiguousImportError) Unwrap() error { return ErrAmbiguousImport }

// UnsatisfiedImport records one missing `.proto` import edge in the reachable closure.
type UnsatisfiedImport struct {
	Module string
	File   string
	Import string
}

// UnsatisfiedImportError reports every unsatisfied import in deterministic `(Module, File, Import)` order (`REQ-schema-closure-compile`).
type UnsatisfiedImportError struct {
	Imports []UnsatisfiedImport
}

func (e *UnsatisfiedImportError) Error() string {
	var b strings.Builder
	for i, u := range e.Imports {
		if i > 0 {
			b.WriteString("; ")
		}
		if u.Module != "" {
			fmt.Fprintf(&b, "%s: module %s: file %s imports %q, which no root or module satisfies%s",
				ErrUnsatisfiedImport, u.Module, u.File, u.Import, FormatUnsatisfiedImportHint(u.Import))
		} else {
			fmt.Fprintf(&b, "%s: file %s imports %q, which no root or module satisfies%s",
				ErrUnsatisfiedImport, u.File, u.Import, FormatUnsatisfiedImportHint(u.Import))
		}
	}
	return b.String()
}

func (e *UnsatisfiedImportError) Unwrap() error { return ErrUnsatisfiedImport }

func newUnsatisfiedImportError(missing []UnsatisfiedImport) *UnsatisfiedImportError {
	slices.SortFunc(missing, func(a, b UnsatisfiedImport) int {
		if c := strings.Compare(a.Module, b.Module); c != 0 {
			return c
		}
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		return strings.Compare(a.Import, b.Import)
	})
	return &UnsatisfiedImportError{Imports: slices.Compact(missing)}
}

// DescriptorSetOptions controls `Result.DescriptorSet` projection (`REQ-schema-build`).
type DescriptorSetOptions struct {
	ExcludeImports    bool
	ExcludeSourceInfo bool
	RetainOptions     bool
}

// Result holds the linked descriptors and isolated registry constructors of a compiled closure.
type Result struct {
	World      *World
	EntryFiles []string
	Compiled   *compile.Result
	Set        *descriptor.Set
	rawByPath  map[string]*descriptorpb.FileDescriptorProto
	providers  map[string]int
}

// ProviderOf returns the `World.Sources` index providing `importPath`, or `(-1, false)` for embedded WKTs.
func (r *Result) ProviderOf(importPath string) (int, bool) {
	i, ok := r.providers[importPath]
	return i, ok
}

// Providers validates that every non-WKT `.proto` import path across `w.Sources` has a unique
// provider, returning `(importPath -> sourceIndex, nil)` or `*AmbiguousImportError` (`REQ-schema-closure-compile`).
func (w *World) Providers() (map[string]int, error) {
	index := make(map[string]int)
	who := make(map[string][]string)
	for i, s := range w.Sources {
		for p := range s.ProtoFiles {
			if IsWellKnownImport(p) {
				continue
			}
			who[p] = append(who[p], s.Label)
			index[p] = i
		}
	}
	var amb []AmbiguousImport
	for _, p := range slices.Sorted(maps.Keys(who)) {
		if providers := who[p]; len(providers) > 1 {
			amb = append(amb, AmbiguousImport{Path: p, Providers: providers})
		}
	}
	if len(amb) > 0 {
		return nil, &AmbiguousImportError{Paths: amb}
	}
	return index, nil
}

// Compile selects `targets` (or the world's default entry targets when `targets` is empty)
// and compiles ONLY those entry files and their transitive import closure (`REQ-schema-closure-compile`).
func (w *World) Compile(ctx context.Context, targets ...string) (*Result, error) {
	entries, err := w.SelectEntries(targets)
	if err != nil {
		return nil, err
	}
	return w.CompileEntries(ctx, entries)
}

// CompileEntries compiles the explicit `.proto` import-path entries and their transitive closure
// via `protoc-go` with full `SourceCodeInfo` and source-retention options preserved (`REQ-schema-closure-compile`).
func (w *World) CompileEntries(ctx context.Context, entries []string) (*Result, error) {
	return w.compileEntries(ctx, entries, true)
}

func (w *World) compileEntries(ctx context.Context, entries []string, allowManifestDescFallback bool) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	providers, err := w.Providers()
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return &Result{
			World:     w,
			providers: providers,
		}, nil
	}

	// Verify requested entry paths exist before scanning.
	dedupEntries := make([]string, 0, len(entries))
	seenEntry := make(map[string]bool, len(entries))
	for _, e := range entries {
		if seenEntry[e] {
			continue
		}
		seenEntry[e] = true
		if !IsWellKnownImport(e) {
			if _, ok := providers[e]; !ok {
				return nil, fmt.Errorf("schema: entry file %q not found in any source root", e)
			}
		}
		dedupEntries = append(dedupEntries, e)
	}

	parsedTrees, closureDescs, err := w.checkReachableClosureImports(ctx, dedupEntries, providers, allowManifestDescFallback)
	if err != nil {
		return nil, err
	}

	sourceBytes := make(map[string][]byte, len(parsedTrees))
	for p := range parsedTrees {
		if idx, ok := providers[p]; ok {
			sourceBytes[p] = w.Sources[idx].ProtoFiles[p]
		}
	}

	if len(closureDescs) > 0 {
		fileModule := make(map[string]string, len(sourceBytes)+len(closureDescs))
		for p := range sourceBytes {
			if idx, ok := providers[p]; ok {
				fileModule[p] = w.Sources[idx].Label
			}
		}
		linked, lErr := LinkCombinedInputs(
			ctx,
			sourceBytes,
			dedupEntries,
			[]*descriptorpb.FileDescriptorSet{{File: closureDescs}},
			dedupEntries,
			fileModule,
			nil,
		)
		if lErr != nil {
			return nil, lErr
		}
		return &Result{
			World:      w,
			EntryFiles: dedupEntries,
			Set:        linked.Set,
			rawByPath:  linked.RawByPath,
			providers:  providers,
		}, nil
	}

	srcResolver, err := source.NewMap(sourceBytes)
	if err != nil {
		return nil, err
	}
	compRes, err := compile.Compile(dedupEntries, compile.Options{
		Resolver:               srcResolver,
		IncludeStandardImports: true,
		IncludeImports:         true,
		IncludeSourceInfo:      true,
		RetainSourceOptions:    true,
		Trees:                  parsedTrees,
	})
	if err != nil {
		return nil, err
	}
	return &Result{
		World:      w,
		EntryFiles: dedupEntries,
		Compiled:   compRes,
		Set:        compRes.Set(),
		providers:  providers,
	}, nil
}

type closureWalkOptions struct {
	roots          []string
	lookupSource   func(p string) (raw []byte, label string, ok bool)
	lookupDesc     func(p string) (fdp *descriptorpb.FileDescriptorProto, label string, conflictErr error, ok bool)
	topological    bool
	failOnParseErr bool
	configErr      error
	onDescVisited  func(p string, fdp *descriptorpb.FileDescriptorProto)
}

type closureWalkResult struct {
	trees   map[string]*syntax.Tree
	order   []string
	visited map[string]bool
}

// walkClosureImports is the single canonical `.proto` and descriptor closure
// walker used by `World.CompileEntries` and `LinkCombinedInputs`. It parses
// only reachable `.proto` files, reports every unsatisfied import
// deterministically, wraps parse errors with `%w` and module labels without
// losing secondary parse errors, and optionally returns topological
// dependency-before-importer order with import-cycle detection.
func walkClosureImports(ctx context.Context, opts closureWalkOptions) (*closureWalkResult, error) {
	visited := make(map[string]bool, len(opts.roots))
	trees := make(map[string]*syntax.Tree, len(opts.roots))
	var missing []UnsatisfiedImport
	var parseErrs []error

	wrapParseErr := func(label string, pErr error) error {
		err := pErr
		if label != "" {
			err = fmt.Errorf("%s: %w", label, err)
		}
		if opts.configErr != nil {
			err = fmt.Errorf("%w: %w", opts.configErr, err)
		}
		return err
	}

	hasProvider := func(imp string) bool {
		if IsWellKnownImport(imp) {
			return true
		}
		if opts.lookupSource != nil {
			if _, _, ok := opts.lookupSource(imp); ok {
				return true
			}
		}
		if opts.lookupDesc != nil {
			if _, _, _, ok := opts.lookupDesc(imp); ok {
				return true
			}
		}
		return false
	}

	inspectNode := func(p string) (reqDeps []string, optDeps []string, found bool, err error) {
		if IsWellKnownImport(p) {
			if !opts.topological {
				return nil, nil, true, nil
			}
			df, ok := wkt.Lookup(p)
			if !ok || df == nil {
				return nil, nil, false, wrapCombinedConfigErr(opts.configErr, "missing embedded WKT %q", p)
			}
			for i, imps := 0, df.Imports(); i < imps.Len(); i++ {
				reqDeps = append(reqDeps, imps.Get(i).Path())
			}
			for i, oimps := 0, df.OptionImports(); i < oimps.Len(); i++ {
				reqDeps = append(reqDeps, oimps.Get(i).Path())
			}
			return reqDeps, nil, true, nil
		}
		if opts.lookupSource != nil {
			if raw, label, ok := opts.lookupSource(p); ok {
				tree, imports, pErr := parseTreeAndImports(p, raw)
				if pErr != nil {
					parseErrs = append(parseErrs, wrapParseErr(label, pErr))
				} else {
					trees[p] = tree
				}
				for _, imp := range imports {
					if !opts.topological && IsWellKnownImport(imp) {
						continue
					}
					if !hasProvider(imp) {
						missing = append(missing, UnsatisfiedImport{
							Module: label,
							File:   p,
							Import: imp,
						})
						continue
					}
					reqDeps = append(reqDeps, imp)
				}
				return reqDeps, nil, true, nil
			}
		}
		if opts.lookupDesc != nil {
			if fdp, label, conflictErr, ok := opts.lookupDesc(p); ok {
				if conflictErr != nil {
					return nil, nil, true, conflictErr
				}
				if opts.onDescVisited != nil {
					opts.onDescVisited(p, fdp)
				}
				for _, dep := range fdp.GetDependency() {
					if dep == "" || (!opts.topological && IsWellKnownImport(dep)) {
						continue
					}
					if !hasProvider(dep) {
						missing = append(missing, UnsatisfiedImport{
							Module: label,
							File:   p,
							Import: dep,
						})
						continue
					}
					reqDeps = append(reqDeps, dep)
				}
				for _, optDep := range fdp.GetOptionDependency() {
					if optDep == "" || (!opts.topological && IsWellKnownImport(optDep)) {
						continue
					}
					if hasProvider(optDep) {
						optDeps = append(optDeps, optDep)
					}
				}
				return reqDeps, optDeps, true, nil
			}
		}
		return nil, nil, false, nil
	}

	var order []string
	if opts.topological {
		active := make(map[string]bool)
		var visit func(p string) error
		visit = func(p string) error {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if visited[p] {
				return nil
			}
			if active[p] {
				return wrapCombinedConfigErr(opts.configErr, "import cycle involving %q", p)
			}
			active[p] = true
			reqDeps, optDeps, found, err := inspectNode(p)
			if err != nil {
				return err
			}
			if !found {
				return wrapCombinedConfigErr(opts.configErr, "missing dependency %q in descriptor inputs", p)
			}
			for _, dep := range reqDeps {
				if err := visit(dep); err != nil {
					return err
				}
			}
			for _, optDep := range optDeps {
				if err := visit(optDep); err != nil {
					return err
				}
			}
			delete(active, p)
			visited[p] = true
			order = append(order, p)
			return nil
		}
		for _, r := range opts.roots {
			if err := visit(r); err != nil {
				return nil, err
			}
		}
	} else {
		queue := slices.Clone(opts.roots)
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
			reqDeps, optDeps, _, err := inspectNode(p)
			if err != nil {
				return nil, err
			}
			for _, dep := range reqDeps {
				if !visited[dep] {
					queue = append(queue, dep)
				}
			}
			for _, optDep := range optDeps {
				if !visited[optDep] {
					queue = append(queue, optDep)
				}
			}
		}
	}

	if len(missing) > 0 {
		return nil, newUnsatisfiedImportError(missing)
	}
	if opts.failOnParseErr && len(parseErrs) > 0 {
		if len(parseErrs) == 1 {
			return nil, parseErrs[0]
		}
		return nil, errors.Join(parseErrs...)
	}
	return &closureWalkResult{
		trees:   trees,
		order:   order,
		visited: visited,
	}, nil
}

// checkReachableClosureImports parses ONLY the reachable `.proto` import closure starting from `entries`
// (never opening unimported `.proto` or `.binpb` files outside that closure) and deterministically reports
// every unsatisfied import (`REQ-schema-closure-compile`).
func (w *World) checkReachableClosureImports(
	ctx context.Context,
	entries []string,
	providers map[string]int,
	allowManifestDescFallback bool,
) (map[string]*syntax.Tree, []*descriptorpb.FileDescriptorProto, error) {
	var mdIndex *manifestDescIndex
	lookupMD := func(imp string) *manifestDescEntry {
		if !allowManifestDescFallback {
			return nil
		}
		if mdIndex == nil {
			mdIndex = indexManifestDescriptors(w)
		}
		return mdIndex.byPath[imp]
	}

	usedDSFiles := make(map[string]bool)
	usedDescByPath := make(map[string]*descriptorpb.FileDescriptorProto)

	res, err := walkClosureImports(ctx, closureWalkOptions{
		roots: entries,
		lookupSource: func(p string) ([]byte, string, bool) {
			if srcIdx, ok := providers[p]; ok {
				modSrc := w.Sources[srcIdx]
				return modSrc.ProtoFiles[p], modSrc.Label, true
			}
			return nil, "", false
		},
		lookupDesc: func(p string) (*descriptorpb.FileDescriptorProto, string, error, bool) {
			md := lookupMD(p)
			if md == nil {
				return nil, "", nil, false
			}
			return md.fdp, md.sourceLabel, md.conflictErr, true
		},
		failOnParseErr: true,
		onDescVisited: func(p string, fdp *descriptorpb.FileDescriptorProto) {
			if md := lookupMD(p); md != nil {
				for _, dsAbs := range md.dsAbsPaths {
					usedDSFiles[dsAbs] = true
				}
			}
			usedDescByPath[p] = fdp
		},
	})
	if err != nil {
		return nil, nil, err
	}
	if len(usedDescByPath) == 0 {
		return res.trees, nil, nil
	}

	var closureDescs []*descriptorpb.FileDescriptorProto
	for _, p := range slices.Sorted(maps.Keys(usedDescByPath)) {
		closureDescs = append(closureDescs, usedDescByPath[p])
	}
	for _, dsAbs := range slices.Sorted(maps.Keys(usedDSFiles)) {
		for _, fp := range mdIndex.byDSFile[dsAbs] {
			sp := fp.GetName()
			if _, inSrc := providers[sp]; inSrc && res.visited[sp] {
				closureDescs = append(closureDescs, fp)
			}
		}
	}
	return res.trees, closureDescs, nil
}

// ExtractDeclaredImports returns all syntactically valid `import` (including
// `import public`, `import weak`, and `import option`) paths declared in tree
// in source order.
func ExtractDeclaredImports(tree *syntax.Tree) []string {
	return tree.DeclaredImports()
}

// ParseProtoImports parses a `.proto` source buffer and returns its declared
// import paths, failing if any outer `.proto` syntax error is present.
func ParseProtoImports(filename string, src []byte) ([]string, error) {
	tree := syntax.Parse(src, syntax.Options{File: filename})
	if diags := tree.ProtoDiagnostics(); len(diags) > 0 {
		pos, _ := tree.LineIndex().OffsetToPos(diags[0].Span.Start)
		return nil, fmt.Errorf("%s: %s", span.FormatLocation(filename, pos), diags[0].Message)
	}
	return tree.DeclaredImports(), nil
}

func parseTreeAndImports(filename string, src []byte) (*syntax.Tree, []string, error) {
	tree := syntax.Parse(src, syntax.Options{File: filename})
	out := tree.DeclaredImports()
	if outerErrDiags := tree.ProtoDiagnostics(); len(outerErrDiags) > 0 {
		compErr := compile.NewError(outerErrDiags, map[string]*span.LineIndex{
			filename: tree.LineIndex(),
		})
		return nil, out, fmt.Errorf("parsing %s: %w", filename, compErr)
	}
	return tree, out, nil
}

// Topological returns all reachable `FileDescriptor`s (including `option_dependency` imports)
// in topological dependency-before-importer order, visiting roots in `EntryFiles` order and
// each file's imports in declaration order.
func (r *Result) Topological() []protoreflect.FileDescriptor {
	if r == nil || r.Set == nil {
		return nil
	}
	roots := make([]protoreflect.FileDescriptor, 0, len(r.EntryFiles))
	for _, entryPath := range r.EntryFiles {
		if fd, err := r.Set.FindFileByPath(entryPath); err == nil && fd != nil {
			roots = append(roots, fd)
		}
	}
	return descriptor.TopologicalClosure(roots, func(path string) (protoreflect.FileDescriptor, bool) {
		fd, err := r.Set.FindFileByPath(path)
		return fd, err == nil && fd != nil
	})
}

// Closure returns the sorted non-WKT `.proto` import paths in the compiled transitive closure.
func (r *Result) Closure() []string {
	var paths []string
	for _, fd := range r.Topological() {
		if !IsWellKnownImport(fd.Path()) {
			paths = append(paths, fd.Path())
		}
	}
	slices.Sort(paths)
	return paths
}

// SourceProto returns a defensive copy of the compiled source-retention `FileDescriptorProto`
// for `importPath`, or `nil` when absent.
func (r *Result) SourceProto(importPath string) *descriptorpb.FileDescriptorProto {
	if r == nil {
		return nil
	}
	if r.Compiled != nil {
		if cf, ok := r.Compiled.FileByPath(importPath); ok && cf != nil {
			return cf.SourceProto()
		}
	}
	if raw, ok := r.rawByPath[importPath]; ok && raw != nil {
		return proto.Clone(raw).(*descriptorpb.FileDescriptorProto)
	}
	if r.Set != nil {
		if fd, err := r.Set.FindFileByPath(importPath); err == nil && fd != nil {
			return descriptor.ToFileDescriptorProto(fd)
		}
	}
	return nil
}

// DescriptorSet constructs a fresh `FileDescriptorSet` in topological dependency-before-importer order,
// stripping `RETENTION_SOURCE` options and pruned `SourceCodeInfo` paths unless `opts.RetainOptions`
// is true (`REQ-schema-build`).
func (r *Result) DescriptorSet(opts DescriptorSetOptions) *descriptorpb.FileDescriptorSet {
	set := &descriptorpb.FileDescriptorSet{}
	if r == nil {
		return set
	}
	entrySet := make(map[string]bool, len(r.EntryFiles))
	for _, e := range r.EntryFiles {
		entrySet[e] = true
	}
	for _, fd := range r.Topological() {
		if opts.ExcludeImports && !entrySet[fd.Path()] {
			continue
		}
		var fdp *descriptorpb.FileDescriptorProto
		if r.Compiled != nil {
			if cf, ok := r.Compiled.FileByPath(fd.Path()); ok && cf != nil {
				if opts.RetainOptions {
					fdp = cf.SourceProto()
				} else {
					fdp = cf.RuntimeProto()
				}
			}
		}
		if fdp == nil {
			if raw, ok := r.rawByPath[fd.Path()]; ok && raw != nil {
				fdp = proto.Clone(raw).(*descriptorpb.FileDescriptorProto)
			} else {
				fdp = descriptor.ToFileDescriptorProto(fd)
			}
			if !opts.RetainOptions {
				var extRes protoregistry.ExtensionTypeResolver
				if r.Set != nil {
					extRes = r.Set.Types()
				}
				fdp = descriptor.StripSourceRetention(fdp, extRes)
			}
		}
		if opts.ExcludeSourceInfo {
			fdp.SourceCodeInfo = nil
		}
		set.File = append(set.File, fdp)
	}
	return set
}

// IsolatedRegistry builds isolated per-compilation `*protoregistry.Files` and `*descriptor.Types`
// registries from `r` alone, never reading or mutating `protoregistry.GlobalFiles` or `protoregistry.GlobalTypes` (`REQ-schema-registry-isolation`).
func (r *Result) IsolatedRegistry() (*protoregistry.Files, *descriptor.Types, error) {
	if r == nil || r.Set == nil {
		emptySet, err := descriptor.NewSet()
		if err != nil {
			return nil, nil, err
		}
		return emptySet.ProtoRegistry(), emptySet.Types(), nil
	}
	return r.Set.ProtoRegistry(), r.Set.Types(), nil
}

// IsolatedRegistryFromDescriptorSet builds isolated `*protoregistry.Files` and `*descriptor.Types`
// from an explicit `FileDescriptorSet` (satisfying all 20 standard WKT files exclusively
// from `pb`'s embedded WKT bundle so caller entries can never shadow them, and never consulting
// `protoregistry.GlobalFiles` or `protoregistry.GlobalTypes`) (`REQ-schema-wkt-authority`, `REQ-schema-registry-isolation`).
func IsolatedRegistryFromDescriptorSet(fds *descriptorpb.FileDescriptorSet) (*protoregistry.Files, *descriptor.Types, error) {
	if fds == nil {
		return nil, nil, errors.New("descriptor set is nil")
	}
	seen := make(map[string]bool, len(fds.File))
	nonWKT := make([]*descriptorpb.FileDescriptorProto, 0, len(fds.File))
	var explicitWKTs []string
	for _, f := range fds.File {
		name := f.GetName()
		if name == "" {
			return nil, nil, errors.New("descriptor set contains file with empty name")
		}
		if seen[name] {
			return nil, nil, fmt.Errorf("descriptor set contains duplicate file %q", name)
		}
		seen[name] = true
		if IsWellKnownImport(name) {
			explicitWKTs = append(explicitWKTs, name)
			continue
		}
		nonWKT = append(nonWKT, f)
	}
	bopts := descriptor.DefaultBuildOptions()
	bopts.Fallback = wkt.FallbackResolver()
	built, err := descriptor.BuildFileDescriptorSet(&descriptorpb.FileDescriptorSet{File: nonWKT}, bopts)
	if err != nil {
		return nil, nil, err
	}
	if len(explicitWKTs) > 0 {
		combined := slices.Clone(built.Files())
		for _, wp := range explicitWKTs {
			if wf, ok := wkt.Lookup(wp); ok {
				combined = append(combined, wf)
			}
		}
		merged, mErr := descriptor.NewSet(combined...)
		if mErr != nil {
			return nil, nil, mErr
		}
		built = merged
	}
	return built.ProtoRegistry(), built.Types(), nil
}
