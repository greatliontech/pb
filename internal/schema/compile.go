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
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/wkt"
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
		fmt.Fprintf(&b, "%s: module %s: file %s imports %q, which no root or module satisfies",
			ErrUnsatisfiedImport, u.Module, u.File, u.Import)
	}
	return b.String()
}

func (e *UnsatisfiedImportError) Unwrap() error { return ErrUnsatisfiedImport }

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

	parsedTrees, err := w.checkReachableClosureImports(ctx, dedupEntries, providers)
	if err != nil {
		return nil, err
	}

	sourceBytes := make(map[string][]byte, len(parsedTrees))
	for p := range parsedTrees {
		if idx, ok := providers[p]; ok {
			sourceBytes[p] = w.Sources[idx].ProtoFiles[p]
		}
	}
	compRes, err := compile.Compile(dedupEntries, compile.Options{
		Resolver:               byteMapResolver(sourceBytes),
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

type byteMapResolver map[string][]byte

func (m byteMapResolver) Open(path string) ([]byte, error) {
	if err := source.ValidatePath(path); err != nil {
		return nil, err
	}
	raw, ok := m[path]
	if !ok {
		return nil, fmt.Errorf("%w: %s", source.ErrNotFound, path)
	}
	return slices.Clone(raw), nil
}

type parseFailure struct {
	label string
	file  string
	err   error
}

// checkReachableClosureImports parses ONLY the reachable `.proto` import closure starting from `entries`
// (never opening unimported `.proto` files outside that closure) and deterministically reports every
// unsatisfied import (`REQ-schema-closure-compile`).
func (w *World) checkReachableClosureImports(ctx context.Context, entries []string, providers map[string]int) (map[string]*syntax.Tree, error) {
	queue := slices.Clone(entries)
	visited := make(map[string]bool, len(entries))
	trees := make(map[string]*syntax.Tree, len(entries))
	var missing []UnsatisfiedImport
	var parseErrs []parseFailure

	for head := 0; head < len(queue); head++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p := queue[head]
		if visited[p] || IsWellKnownImport(p) {
			continue
		}
		visited[p] = true
		srcIdx, ok := providers[p]
		if !ok {
			continue
		}
		modSrc := w.Sources[srcIdx]
		tree, imports, pErr := parseTreeAndImports(p, modSrc.ProtoFiles[p])
		if pErr != nil {
			parseErrs = append(parseErrs, parseFailure{label: modSrc.Label, file: p, err: pErr})
		} else {
			trees[p] = tree
		}
		for _, imp := range imports {
			if IsWellKnownImport(imp) {
				continue
			}
			if _, exists := providers[imp]; !exists {
				missing = append(missing, UnsatisfiedImport{
					Module: modSrc.Label,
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
		slices.SortFunc(missing, func(a, b UnsatisfiedImport) int {
			if c := strings.Compare(a.Module, b.Module); c != 0 {
				return c
			}
			if c := strings.Compare(a.File, b.File); c != 0 {
				return c
			}
			return strings.Compare(a.Import, b.Import)
		})
		return nil, &UnsatisfiedImportError{Imports: slices.Compact(missing)}
	}
	if len(parseErrs) > 0 {
		pf := parseErrs[0]
		return nil, fmt.Errorf("%s: %w", pf.label, pf.err)
	}
	return trees, nil
}

// ExtractDeclaredImports returns all syntactically valid `import` (including
// `import public`, `import weak`, and `import option`) paths declared in tree
// in source order.
func ExtractDeclaredImports(tree *syntax.Tree) []string {
	if tree == nil {
		return nil
	}
	var out []string
	for impDecl := range tree.View().Imports() {
		if impPath, ok := impDecl.UnquotedPath(); ok {
			out = append(out, impPath)
		}
	}
	return out
}

// ParseProtoImports parses a `.proto` source buffer and returns its declared
// import paths, failing if any outer `.proto` syntax error is present.
func ParseProtoImports(filename string, src []byte) ([]string, error) {
	tree := syntax.Parse(src, syntax.Options{File: filename})
	li := tree.LineIndex()
	for _, d := range tree.Diagnostics() {
		if d.Severity == diag.SeverityError && !syntax.IsAggregateCode(d.Code) {
			pos, _ := li.OffsetToPos(d.Span.Start)
			return nil, fmt.Errorf("%s: %s", span.FormatLocation(filename, pos), d.Message)
		}
	}
	return ExtractDeclaredImports(tree), nil
}

func parseTreeAndImports(filename string, src []byte) (*syntax.Tree, []string, error) {
	tree := syntax.Parse(src, syntax.Options{File: filename})
	out := ExtractDeclaredImports(tree)
	var outerErrDiags []diag.Diagnostic
	for _, d := range tree.Diagnostics() {
		if d.Severity == diag.SeverityError && !syntax.IsAggregateCode(d.Code) {
			outerErrDiags = append(outerErrDiags, d)
		}
	}
	if len(outerErrDiags) > 0 {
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
	var order []protoreflect.FileDescriptor
	seen := make(map[string]bool)
	var visit func(protoreflect.FileDescriptor)
	visit = func(fd protoreflect.FileDescriptor) {
		if fd == nil || fd.IsPlaceholder() || seen[fd.Path()] {
			return
		}
		seen[fd.Path()] = true
		imps := fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			visit(imps.Get(i).FileDescriptor)
		}
		if hasOpt, ok := fd.(interface {
			OptionImports() protoreflect.FileImports
		}); ok {
			oimps := hasOpt.OptionImports()
			for i := 0; i < oimps.Len(); i++ {
				odep := oimps.Get(i).FileDescriptor
				if odep != nil && odep.IsPlaceholder() {
					if resolved, err := r.Set.FindFileByPath(odep.Path()); err == nil {
						odep = resolved
					}
				}
				visit(odep)
			}
		}
		order = append(order, fd)
	}
	for _, entryPath := range r.EntryFiles {
		if fd, err := r.Set.FindFileByPath(entryPath); err == nil {
			visit(fd)
		}
	}
	return order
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
			fdp = descriptor.ToFileDescriptorProto(fd)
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
