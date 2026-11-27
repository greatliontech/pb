package schema

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/ast"
	"github.com/bufbuild/protocompile/linker"
	"github.com/bufbuild/protocompile/parser"
	"github.com/bufbuild/protocompile/reporter"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Sentinel errors for schema compilation and registry resolution.
var (
	ErrAmbiguousImport   = errors.New("ambiguous protobuf import path")
	ErrUnsatisfiedImport = errors.New("unsatisfied protobuf import")
)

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
}

// Result holds the linked descriptors and isolated registry constructors of a compiled closure.
type Result struct {
	World      *World
	EntryFiles []string
	Files      linker.Files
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
// via `protocompile` with full `SourceCodeInfo` and source-retention options preserved (`REQ-schema-closure-compile`).
func (w *World) CompileEntries(ctx context.Context, entries []string) (*Result, error) {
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

	if err := w.checkReachableClosureImports(ctx, dedupEntries, providers); err != nil {
		return nil, err
	}

	sourceBytes := make(map[string][]byte, len(providers))
	for p, idx := range providers {
		sourceBytes[p] = w.Sources[idx].ProtoFiles[p]
	}
	resolver, err := newEmbeddedFirstResolver(byteMapResolver(sourceBytes))
	if err != nil {
		return nil, err
	}
	compiler := protocompile.Compiler{
		Resolver:       resolver,
		SourceInfoMode: protocompile.SourceInfoStandard,
	}
	linked, err := compiler.Compile(ctx, dedupEntries...)
	if err != nil {
		return nil, err
	}
	return &Result{
		World:      w,
		EntryFiles: dedupEntries,
		Files:      linked,
		providers:  providers,
	}, nil
}

type byteMapResolver map[string][]byte

func (m byteMapResolver) FindFileByPath(p string) (protocompile.SearchResult, error) {
	raw, ok := m[p]
	if !ok {
		return protocompile.SearchResult{}, protoregistry.NotFound
	}
	return protocompile.SearchResult{Source: bytes.NewReader(raw)}, nil
}

type parseFailure struct {
	label string
	file  string
	err   error
}

// checkReachableClosureImports parses ONLY the reachable `.proto` import closure starting from `entries`
// (never opening unimported `.proto` files outside that closure) and deterministically reports every
// unsatisfied import (`REQ-schema-closure-compile`).
func (w *World) checkReachableClosureImports(ctx context.Context, entries []string, providers map[string]int) error {
	queue := slices.Clone(entries)
	visited := make(map[string]bool, len(entries))
	var missing []UnsatisfiedImport
	var parseErrs []parseFailure

	for head := 0; head < len(queue); head++ {
		if err := ctx.Err(); err != nil {
			return err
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
		imports, err := parseDeclaredImports(p, modSrc.ProtoFiles[p])
		if err != nil {
			parseErrs = append(parseErrs, parseFailure{label: modSrc.Label, file: p, err: err})
			continue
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
		return &UnsatisfiedImportError{Imports: slices.Compact(missing)}
	}
	if len(parseErrs) > 0 {
		pf := parseErrs[0]
		return fmt.Errorf("%s: %w", pf.label, pf.err)
	}
	return nil
}

func parseDeclaredImports(filename string, src []byte) ([]string, error) {
	var errs []error
	handler := reporter.NewHandler(reporter.NewReporter(
		func(err reporter.ErrorWithPos) error { errs = append(errs, err); return nil },
		func(reporter.ErrorWithPos) {},
	))
	f, err := parser.Parse(filename, bytes.NewReader(src), handler)
	if err != nil || len(errs) > 0 {
		if len(errs) > 0 {
			err = errors.Join(errs...)
		}
		return nil, fmt.Errorf("parsing %s: %w", filename, err)
	}
	var out []string
	for _, decl := range f.Decls {
		if imp, ok := decl.(*ast.ImportNode); ok && imp.Name != nil {
			out = append(out, imp.Name.AsString())
		}
	}
	return out, nil
}

// Topological returns all reachable `FileDescriptor`s in topological dependency-before-importer order,
// visiting roots in `EntryFiles` order and each file's imports in declaration order.
func (r *Result) Topological() []protoreflect.FileDescriptor {
	if r == nil || len(r.Files) == 0 {
		return nil
	}
	var order []protoreflect.FileDescriptor
	seen := make(map[string]bool)
	var visit func(protoreflect.FileDescriptor)
	visit = func(fd protoreflect.FileDescriptor) {
		if seen[fd.Path()] {
			return
		}
		seen[fd.Path()] = true
		imps := fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			visit(imps.Get(i).FileDescriptor)
		}
		order = append(order, fd)
	}
	for _, root := range r.Files {
		visit(root)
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

// DescriptorSet constructs a fresh `FileDescriptorSet` in topological dependency-before-importer order (`REQ-schema-build`).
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
		fdp := protodesc.ToFileDescriptorProto(fd)
		if opts.ExcludeSourceInfo {
			fdp.SourceCodeInfo = nil
		}
		set.File = append(set.File, fdp)
	}
	return set
}

// IsolatedRegistry builds isolated per-compilation `*protoregistry.Files` and `*dynamicpb.Types`
// registries from `r` alone, never reading or mutating `protoregistry.GlobalFiles` or `protoregistry.GlobalTypes` (`REQ-schema-registry-isolation`).
func (r *Result) IsolatedRegistry() (*protoregistry.Files, *dynamicpb.Types, error) {
	filesReg := new(protoregistry.Files)
	if r != nil {
		for _, fd := range r.Topological() {
			if err := filesReg.RegisterFile(fd); err != nil {
				return nil, nil, fmt.Errorf("registering %s in isolated registry: %w", fd.Path(), err)
			}
		}
	}
	return filesReg, dynamicpb.NewTypes(filesReg), nil
}

// IsolatedRegistryFromDescriptorSet builds isolated `*protoregistry.Files` and `*dynamicpb.Types`
// from an explicit `FileDescriptorSet` (satisfying any omitted 14-WKT dependencies exclusively
// from `pb`'s embedded WKT bundle and never consulting `protoregistry.GlobalFiles` or `protoregistry.GlobalTypes`) (`REQ-schema-registry-isolation`).
func IsolatedRegistryFromDescriptorSet(fds *descriptorpb.FileDescriptorSet) (*protoregistry.Files, *dynamicpb.Types, error) {
	if fds == nil {
		return nil, nil, errors.New("descriptor set is nil")
	}
	pool := make(map[string]*descriptorpb.FileDescriptorProto, len(fds.File))
	roots := make([]string, 0, len(fds.File))
	for _, f := range fds.File {
		name := f.GetName()
		if name == "" {
			return nil, nil, errors.New("descriptor set contains file with empty name")
		}
		if _, dup := pool[name]; dup {
			return nil, nil, fmt.Errorf("descriptor set contains duplicate file %q", name)
		}
		pool[name] = f
		roots = append(roots, name)
	}

	var missingWKTs []string
	seenMissing := make(map[string]bool)
	for _, f := range fds.File {
		for _, dep := range f.GetDependency() {
			if _, inPool := pool[dep]; !inPool && IsWellKnownImport(dep) && !seenMissing[dep] {
				seenMissing[dep] = true
				missingWKTs = append(missingWKTs, dep)
			}
		}
		for _, odep := range f.GetOptionDependency() {
			if _, inPool := pool[odep]; !inPool && IsWellKnownImport(odep) && !seenMissing[odep] {
				seenMissing[odep] = true
				missingWKTs = append(missingWKTs, odep)
			}
		}
	}

	wktDescs, err := compileEmbeddedWKTs(missingWKTs)
	if err != nil {
		return nil, nil, err
	}

	filesReg := new(protoregistry.Files)
	registered := make(map[string]bool, len(pool))
	active := make(map[string]bool, len(pool))

	var registerWKT func(string) error
	registerWKT = func(p string) error {
		if registered[p] {
			return nil
		}
		fd, ok := wktDescs[p]
		if !ok {
			return fmt.Errorf("missing embedded WKT %q", p)
		}
		imps := fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			if err := registerWKT(imps.Get(i).Path()); err != nil {
				return err
			}
		}
		if err := filesReg.RegisterFile(fd); err != nil {
			return err
		}
		registered[p] = true
		return nil
	}

	var visit func(string) error
	visit = func(name string) error {
		if registered[name] {
			return nil
		}
		if active[name] {
			return fmt.Errorf("descriptor import cycle at %q", name)
		}
		fdp, inPool := pool[name]
		if !inPool {
			if IsWellKnownImport(name) {
				return registerWKT(name)
			}
			return fmt.Errorf("missing dependency %q in descriptor set", name)
		}
		for _, widx := range fdp.GetWeakDependency() {
			if widx < 0 || int(widx) >= len(fdp.GetDependency()) {
				return fmt.Errorf("descriptor %q: invalid weak_dependency index %d", name, widx)
			}
		}
		active[name] = true
		for _, dep := range fdp.GetDependency() {
			if err := visit(dep); err != nil {
				return err
			}
		}
		for _, odep := range fdp.GetOptionDependency() {
			if _, ok := pool[odep]; ok || IsWellKnownImport(odep) {
				if err := visit(odep); err != nil {
					return err
				}
			}
		}
		delete(active, name)

		fd, nErr := protodesc.FileOptions{}.New(fdp, filesReg)
		if nErr != nil {
			return fmt.Errorf("linking descriptor %q: %w", name, nErr)
		}
		if rErr := filesReg.RegisterFile(fd); rErr != nil {
			return fmt.Errorf("registering descriptor %q: %w", name, rErr)
		}
		registered[name] = true
		return nil
	}

	for _, r := range roots {
		if err := visit(r); err != nil {
			return nil, nil, err
		}
	}
	return filesReg, dynamicpb.NewTypes(filesReg), nil
}
