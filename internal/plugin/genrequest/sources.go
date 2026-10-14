package genrequest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/ast"
	"github.com/bufbuild/protocompile/linker"
	"github.com/bufbuild/protocompile/options"
	"github.com/bufbuild/protocompile/parser"
	"github.com/bufbuild/protocompile/reporter"
	"github.com/bufbuild/protocompile/sourceinfo"
	"github.com/bufbuild/protocompile/wellknownimports"
	"github.com/greatliontech/pb/internal/proto/descriptorgraph"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
)

// SourceFile is one declaration in a captured include-root-relative source tree.
// A slice, rather than a map, retains duplicate declarations for validation.
type SourceFile struct {
	Path string
	Data []byte
}

// SourceRoot captures a directory or archive subtree's protobuf files. Identity
// identifies the provider within its context, not the bytes. Paths are relative
// to the selected root; neither archive parents nor the host filesystem are read.
type SourceRoot struct {
	Identity string
	Files    []SourceFile
}

// SourceContext supplies an already-resolved source context. OrderedRoots selects
// loose-file include lookup (first root containing a path wins). Otherwise all
// roots are unordered providers and overlapping schema paths are errors.
// OrdinaryFiles distinguishes incidental import candidates in filesystem snapshots.
// Standard imports are fallback only. Resolution, acquisition and acceptance
// belong to the caller.
type SourceContext struct {
	Identity     string
	OrderedRoots bool
	Roots        []SourceRoot
	// OrdinaryFiles identifies ordinary-member module/include-root snapshots.
	// Non-.proto members are initially incidental import candidates. Explicit
	// starts promote them to schema providers before job selection; otherwise
	// their ambiguities are diagnosed when imported. When false,
	// Files explicitly declares schemas regardless of suffix, and every path
	// participates in pool-wide collision checks independently of job selection.
	OrdinaryFiles bool
}

// SourceInput selects starting occurrences in a named context. Repeated selection
// of the same path in the same context is a union, not another provider. Paths
// must name explicit source files; bundled standards are import context only.
type SourceInput struct {
	Context string
	Paths   []string
}

// SourceJob is named request intent. Nil Targets defaults to source starts only
// when the binding has no descriptor artifacts. A nonnil empty list is invalid.
// Explicit patterns select among bound starts and the explicit descriptor pool.
type SourceJob struct {
	Targets []string
	Imports ImportSelection
	Options []string
}

type sourceOwner struct {
	context, root string
	builtin       bool
}
type sourceEntry struct {
	owner      sourceOwner
	data       []byte
	importOnly bool
	ambiguity  error
}

// PrepareSources compiles explicit source contexts and prepares isolated requests
// for selected jobs, optionally composing an explicit binary descriptor pool.
// Inputs never supply imports to another context or repair descriptor closures.
// Only selected starts and required imports are compiled; provider collisions
// are checked before path deduplication. Any error returns no partial collection.
// The caller must not mutate the captured inputs during preparation.
func PrepareSources(ctx context.Context, contexts []SourceContext, inputs []SourceInput, artifacts []Artifact, jobs map[string]SourceJob, selected []string) (map[string]*pluginpb.CodeGeneratorRequest, error) {
	names, err := selectedJobs(jobs, selected)
	if err != nil {
		return nil, fmt.Errorf("source preparation: %w", err)
	}
	pool, descriptorOwners, err := descriptorPool(artifacts)
	if err != nil {
		return nil, err
	}
	definitions := map[string]SourceContext{}
	for _, c := range contexts {
		if c.Identity == "" {
			return nil, fmt.Errorf("empty source context identity")
		}
		if prior, ok := definitions[c.Identity]; ok && !reflect.DeepEqual(prior, c) {
			return nil, fmt.Errorf("context %q supplied with conflicting definitions", c.Identity)
		}
		definitions[c.Identity] = c
	}
	// Only bound contexts participate. An unbound registry entry is not an input.
	indexes := map[string]map[string]sourceEntry{}
	starts := map[string]sourceEntry{}
	owners := map[string]sourceOwner{}
	claim := func(path string, owner sourceOwner) error {
		if artifact, ok := descriptorOwners[path]; ok {
			return fmt.Errorf("path %q provided by source %v and descriptor artifact %q", path, owner, artifact)
		}
		if prior, ok := owners[path]; ok && prior != owner {
			return fmt.Errorf("path %q provided by %v and %v", path, prior, owner)
		}
		owners[path] = owner
		return nil
	}
	for _, input := range inputs {
		c, ok := definitions[input.Context]
		if !ok {
			return nil, fmt.Errorf("unknown source context %q", input.Context)
		}
		index, ok := indexes[c.Identity]
		if !ok {
			index, err = indexSources(c)
			if err != nil {
				return nil, err
			}
			indexes[c.Identity] = index
			for _, path := range slices.Sorted(maps.Keys(index)) {
				if index[path].importOnly {
					continue
				}
				if err := claim(path, index[path].owner); err != nil {
					return nil, err
				}
			}
		}
		if len(input.Paths) == 0 {
			return nil, fmt.Errorf("context %q: no starting files", c.Identity)
		}
		for _, path := range input.Paths {
			entry, ok := index[path]
			if !ok {
				return nil, fmt.Errorf("context %q: starting file %q absent", c.Identity, path)
			}
			if entry.ambiguity != nil {
				return nil, entry.ambiguity
			}
			// Explicit binding promotes an incidental member to a schema
			// occurrence, regardless of suffix or the jobs selecting it. Claim
			// before deduplication so another contextual provider cannot win.
			if err := claim(path, entry.owner); err != nil {
				return nil, err
			}
			starts[path] = entry
		}
	}
	paths := slices.Sorted(maps.Keys(starts))
	for path := range pool {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	requests := map[string]*pluginpb.CodeGeneratorRequest{}
	for _, name := range names {
		job := jobs[name]
		request, err := prepareSourceJob(ctx, indexes, starts, pool, paths, len(artifacts) != 0, job, claim)
		if err != nil {
			return nil, fmt.Errorf("source job %q: %w", name, err)
		}
		requests[name] = request
	}
	return requests, nil
}

func indexSources(c SourceContext) (map[string]sourceEntry, error) {
	index := map[string]sourceEntry{}
	roots := map[string]SourceRoot{}
	for _, root := range c.Roots {
		if root.Identity == "" {
			return nil, fmt.Errorf("context %q: empty provider identity", c.Identity)
		}
		if prior, ok := roots[root.Identity]; ok {
			if !reflect.DeepEqual(prior, root) {
				return nil, fmt.Errorf("context %q: provider %q has conflicting content", c.Identity, root.Identity)
			}
			continue
		}
		roots[root.Identity] = root
		seen := map[string]bool{}
		for _, file := range root.Files {
			if !fs.ValidPath(file.Path) || file.Path == "." {
				return nil, fmt.Errorf("context %q provider %q: invalid source path %q", c.Identity, root.Identity, file.Path)
			}
			if seen[file.Path] {
				return nil, fmt.Errorf("context %q provider %q: duplicate path %q", c.Identity, root.Identity, file.Path)
			}
			seen[file.Path] = true
			importOnly := c.OrdinaryFiles && !strings.HasSuffix(file.Path, ".proto")
			if prior, ok := index[file.Path]; ok {
				if c.OrderedRoots {
					continue
				}
				collision := fmt.Errorf("path %q provided by %v and context %q provider %q", file.Path, prior.owner, c.Identity, root.Identity)
				if importOnly {
					prior.ambiguity = collision
					index[file.Path] = prior
					continue
				}
				return nil, collision
			}
			index[file.Path] = sourceEntry{owner: sourceOwner{context: c.Identity, root: root.Identity}, data: file.Data, importOnly: importOnly}
		}
	}
	return index, nil
}

func prepareSourceJob(ctx context.Context, indexes map[string]map[string]sourceEntry, starts map[string]sourceEntry, descriptors map[string]*descriptorpb.FileDescriptorProto, paths []string, hasDescriptors bool, job SourceJob, claim func(string, sourceOwner) error) (*pluginpb.CodeGeneratorRequest, error) {
	if job.Targets == nil && hasDescriptors {
		return nil, fmt.Errorf("descriptor inputs require explicit targets")
	}
	if job.Targets != nil && len(job.Targets) == 0 {
		return nil, fmt.Errorf("targets must not be an empty list")
	}
	patterns, err := compilePatterns(job.Targets)
	if err != nil {
		return nil, err
	}
	var targets, descriptorTargets []string
	groups := map[string][]string{}
	for _, path := range paths {
		if job.Targets != nil && !matchesAny(patterns, path) {
			continue
		}
		targets = append(targets, path)
		if entry, ok := starts[path]; ok {
			groups[entry.owner.context] = append(groups[entry.owner.context], path)
		} else {
			descriptorTargets = append(descriptorTargets, path)
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("targets select no files")
	}
	// Validate descriptor closure in its own pool before composition: compiled
	// sources and standard fallback cannot repair missing binary declarations.
	combined := map[string]*descriptorpb.FileDescriptorProto{}
	if len(descriptorTargets) > 0 {
		request, err := prepareTargets(descriptors, descriptorTargets, ImportSelection{}, nil)
		if err != nil {
			return nil, err
		}
		for _, file := range request.ProtoFile {
			combined[file.GetName()] = file
		}
	}
	for _, contextID := range slices.Sorted(maps.Keys(groups)) {
		index := indexes[contextID]
		resolver := protocompile.ResolverFunc(func(path string) (protocompile.SearchResult, error) {
			if entry, ok := index[path]; ok {
				if entry.ambiguity != nil {
					return protocompile.SearchResult{}, entry.ambiguity
				}
				return protocompile.SearchResult{Source: bytes.NewReader(entry.data)}, nil
			}
			return protocompile.SearchResult{}, protoregistry.NotFound
		})
		closure, err := sourceClosure(ctx, wellknownimports.WithStandardImports(resolver), groups[contextID])
		if err != nil {
			return nil, fmt.Errorf("context %q: %w", contextID, err)
		}
		files, err := compileSourceClosure(ctx, closure, groups[contextID])
		if err != nil {
			return nil, fmt.Errorf("context %q: %w", contextID, err)
		}
		for _, file := range descriptorgraph.Topological(files) {
			owner := sourceOwner{builtin: true}
			if entry, ok := index[file.Path()]; ok {
				owner = entry.owner
			}
			if err := claim(file.Path(), owner); err != nil {
				return nil, err
			}
			combined[file.Path()] = protodesc.ToFileDescriptorProto(file)
		}
	}
	return prepareTargets(combined, targets, job.Imports, job.Options)
}

// sourceClosure parses only declared dependencies, retaining ASTs for option
// interpretation and source information. Standard fallback belongs to discovery,
// not to later option-type lookup, which must not enlarge the input schema.
func sourceClosure(ctx context.Context, resolver protocompile.Resolver, roots []string) (map[string]parser.Result, error) {
	parsed := map[string]parser.Result{}
	var visit func(string) error
	visit = func(path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := parsed[path]; ok {
			return nil
		}
		result, err := resolver.FindFileByPath(path)
		if err != nil {
			return fmt.Errorf("source %q: %w", path, err)
		}
		handler := reporter.NewHandler(nil)
		ast, err := parser.Parse(path, result.Source, handler)
		if closer, ok := result.Source.(io.Closer); ok {
			_ = closer.Close()
		}
		if err != nil {
			return err
		}
		file, err := parser.ResultFromAST(ast, true, handler)
		if err != nil {
			return err
		}
		parsed[path] = file
		for _, dependency := range file.FileDescriptorProto().GetDependency() {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		for _, dependency := range file.FileDescriptorProto().GetOptionDependency() {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		return nil
	}
	for _, root := range roots {
		if err := visit(root); err != nil {
			return nil, err
		}
	}
	return parsed, nil
}

// compileSourceClosure links the declared DAG before interpreting options. A
// descriptor.proto override may import a helper whose options use that override;
// option-type lookup must not create a reverse import edge or a compiler task
// cycle. A private bootstrap graph establishes option definitions. The request
// graph interprets fresh parse-result copies against that completed snapshot:
// option uses must see targets/features on definitions before being accepted.
func compileSourceClosure(ctx context.Context, parsed map[string]parser.Result, roots []string) (linker.Files, error) {
	pool := make(map[string]*descriptorpb.FileDescriptorProto, len(parsed))
	for path, file := range parsed {
		pool[path] = file.FileDescriptorProto()
	}
	order, err := descriptorgraph.ProtoClosure(roots, pool)
	if err != nil {
		return nil, err
	}
	bootstrap, err := interpretSourceGraph(ctx, parsed, order, nil)
	if err != nil {
		return nil, err
	}
	// Rebuild descriptors from completed protos: feature-derived descriptor
	// properties must not retain caches populated during bootstrap interpretation.
	metadata := new(descriptorpb.FileDescriptorSet)
	for _, file := range order {
		metadata.File = append(metadata.File, proto.Clone(bootstrap[file.GetName()].FileDescriptorProto()).(*descriptorpb.FileDescriptorProto))
	}
	registry, err := protodesc.NewFiles(metadata)
	if err != nil {
		return nil, err
	}
	definitions := make(map[string]linker.File, len(order))
	for _, file := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fd, err := registry.FindFileByPath(file.GetName())
		if err != nil {
			return nil, err
		}
		var dependencies linker.Files
		for _, path := range file.GetDependency() {
			dependencies = append(dependencies, definitions[path])
		}
		linked, err := linker.NewFile(fd, dependencies)
		if err != nil {
			return nil, err
		}
		definitions[file.GetName()] = linked
	}
	linked, err := interpretSourceGraph(ctx, parsed, order, definitions)
	if err != nil {
		return nil, err
	}
	files := make(linker.Files, 0, len(roots))
	for _, path := range roots {
		files = append(files, linked[path])
	}
	return files, nil
}

func linkSourceGraph(ctx context.Context, parsed map[string]parser.Result, order []*descriptorpb.FileDescriptorProto) (map[string]linker.Result, *linker.Symbols, error) {
	symbols := new(linker.Symbols)
	handler := reporter.NewHandler(nil)
	linked := make(map[string]linker.Result, len(order))
	for _, file := range order {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		var dependencies linker.Files
		for _, path := range file.GetDependency() {
			dependencies = append(dependencies, linked[path])
		}
		result, err := linker.Link(parser.Clone(parsed[file.GetName()]), dependencies, symbols, handler)
		if err != nil {
			return nil, nil, err
		}
		linked[file.GetName()] = result
	}
	return linked, symbols, nil
}

func interpretSourceGraph(ctx context.Context, parsed map[string]parser.Result, order []*descriptorpb.FileDescriptorProto, definitions map[string]linker.File) (map[string]linker.Result, error) {
	linked, symbols, err := linkSourceGraph(ctx, parsed, order)
	if err != nil {
		return nil, err
	}
	handler := reporter.NewHandler(nil)
	var interpretation []options.InterpreterOption
	lookup := definitions
	if lookup == nil {
		lookup = make(map[string]linker.File, len(linked))
		for path, file := range linked {
			lookup[path] = file
		}
	}
	if override := lookup["google/protobuf/descriptor.proto"]; override != nil {
		interpretation = append(interpretation, options.WithOverrideDescriptorProto(override))
	}
	for _, file := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result := linked[file.GetName()]
		var input linker.Result = result
		if definitions != nil {
			input = optionSource{File: definitions[file.GetName()], Result: result, linked: result}
		}
		index, err := options.InterpretOptions(input, handler, interpretation...)
		if err != nil {
			return nil, err
		}
		result.FileDescriptorProto().SourceCodeInfo = sourceinfo.GenerateSourceInfo(result.AST(), index)
		result.PopulateSourceCodeInfo()
	}
	// Validation may inspect imported options, so all interpretation completes
	// before validating any file. The shared symbol table checks wire identities.
	for _, file := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := linked[file.GetName()].ValidateOptions(handler, symbols); err != nil {
			return nil, err
		}
	}
	return linked, nil
}

// optionSource separates immutable definition lookup (File, including imports
// and recursively resolved extension/message fields) from writes to a fresh
// parse result. AST nodes are shared read-only; descriptor protos are cloned.
type optionSource struct {
	linker.File
	parser.Result
	linked linker.Result
}

func (s optionSource) ResolveMessageLiteralExtensionName(node ast.IdentValueNode) string {
	return s.linked.ResolveMessageLiteralExtensionName(node)
}
func (s optionSource) ValidateOptions(h *reporter.Handler, symbols *linker.Symbols) error {
	return s.linked.ValidateOptions(h, symbols)
}
func (s optionSource) CheckForUnusedImports(h *reporter.Handler) { s.linked.CheckForUnusedImports(h) }
func (s optionSource) PopulateSourceCodeInfo()                   { s.linked.PopulateSourceCodeInfo() }
func (s optionSource) RemoveAST()                                { s.linked.RemoveAST() }
