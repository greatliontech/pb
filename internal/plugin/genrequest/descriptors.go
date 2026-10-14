package genrequest

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/glob"
	"github.com/greatliontech/pb/internal/proto/descriptorgraph"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/pluginpb"
)

// Artifact is an explicitly selected binary FileDescriptorSet. Identity identifies
// the selected artifact, not its content digest: equal bytes from distinct
// artifacts still declare competing providers.
type Artifact struct {
	Identity string
	Data     []byte
}

// ImportSelection selects additional targets from the complete import closure.
// Its zero value represents omitted/false expansion. Constructors normalize the
// boolean and pattern-list forms to one pattern representation.
type ImportSelection struct{ patterns []string }

// AllImports represents include_imports: true, including standard imports.
func AllImports() ImportSelection { return MatchingImports("**") }

// MatchingImports represents a pattern list; an empty list adds no targets.
func MatchingImports(patterns ...string) ImportSelection {
	return ImportSelection{patterns: slices.Clone(patterns)}
}

// DescriptorJob is the request intent for a named descriptor-input job. Targets
// must be explicit and nonempty: nil is omission, an empty nonnil slice is an
// explicitly empty list. Options retain their order and opaque string values.
type DescriptorJob struct {
	Targets []string
	Imports ImportSelection
	Options []string
}

// PrepareDescriptors prepares selected named jobs from explicit descriptor bytes.
// An empty selection selects all jobs; repeated names select a job only once.
// Pool path collisions are rejected before selection, including unused paths.
// Only selected jobs' required closures are linked, without any ambient resolver.
// Starting targets are ordered by logical path; additional imported targets use
// dependency-first traversal order. Supplied descriptor information is preserved
// in independent job-local copies. Any failure returns no requests.
//
// This is schema/request preparation, not plugin execution or CLI configuration:
// callers must finish any job transformations and all other preparation before
// running plugins. It does not apply the legacy generation-file policy.
func PrepareDescriptors(artifacts []Artifact, jobs map[string]DescriptorJob, selected []string) (map[string]*pluginpb.CodeGeneratorRequest, error) {
	names, err := selectedJobs(jobs, selected)
	if err != nil {
		return nil, fmt.Errorf("descriptor preparation: %w", err)
	}
	pool, _, err := descriptorPool(artifacts)
	if err != nil {
		return nil, err
	}
	paths := slices.Sorted(maps.Keys(pool))
	requests := make(map[string]*pluginpb.CodeGeneratorRequest, len(names))
	for _, name := range names {
		request, err := prepareDescriptorJob(pool, paths, jobs[name])
		if err != nil {
			return nil, fmt.Errorf("descriptor job %q: %w", name, err)
		}
		requests[name] = request
	}
	return requests, nil
}

func selectedJobs[T any](jobs map[string]T, selected []string) ([]string, error) {
	names := slices.Sorted(maps.Keys(jobs))
	if len(selected) > 0 {
		names = slices.Clone(selected)
		slices.Sort(names)
		names = slices.Compact(names)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no selected jobs")
	}
	for _, name := range names {
		if _, ok := jobs[name]; !ok || name == "" {
			return nil, fmt.Errorf("unknown or empty job %q", name)
		}
	}
	return names, nil
}

func descriptorPool(artifacts []Artifact) (map[string]*descriptorpb.FileDescriptorProto, map[string]string, error) {
	pool := map[string]*descriptorpb.FileDescriptorProto{}
	owners := map[string]string{}
	seen := map[string][]byte{}
	for _, artifact := range artifacts {
		if artifact.Identity == "" {
			return nil, nil, fmt.Errorf("descriptor preparation: empty artifact identity")
		}
		if prior, ok := seen[artifact.Identity]; ok {
			if !bytes.Equal(prior, artifact.Data) {
				return nil, nil, fmt.Errorf("descriptor artifact %q supplied with different bytes", artifact.Identity)
			}
			continue
		}
		seen[artifact.Identity] = artifact.Data
		set := new(descriptorpb.FileDescriptorSet)
		// An empty explicit resolver keeps custom options as supplied wire data;
		// process-global extension registrations have no authority over artifacts.
		decode := proto.UnmarshalOptions{Resolver: new(protoregistry.Types)}
		if err := decode.Unmarshal(artifact.Data, set); err != nil {
			return nil, nil, fmt.Errorf("descriptor artifact %q: %w", artifact.Identity, err)
		}
		for _, file := range set.GetFile() {
			p := file.GetName()
			if owner, ok := owners[p]; ok {
				return nil, nil, fmt.Errorf("descriptor path %q provided by artifacts %q and %q", p, owner, artifact.Identity)
			}
			owners[p], pool[p] = artifact.Identity, file
		}
	}
	return pool, owners, nil
}

func compilePatterns(patterns []string) ([]*glob.Pattern, error) {
	compiled := make([]*glob.Pattern, 0, len(patterns))
	for _, text := range patterns {
		p, err := glob.Compile(text)
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", text, err)
		}
		compiled = append(compiled, p)
	}
	return compiled, nil
}

func matchesAny(patterns []*glob.Pattern, path string) bool {
	return slices.ContainsFunc(patterns, func(p *glob.Pattern) bool { return p.Match(path) })
}

func prepareDescriptorJob(pool map[string]*descriptorpb.FileDescriptorProto, paths []string, job DescriptorJob) (*pluginpb.CodeGeneratorRequest, error) {
	if job.Targets == nil {
		return nil, fmt.Errorf("descriptor inputs require explicit targets")
	}
	if len(job.Targets) == 0 {
		return nil, fmt.Errorf("targets must not be an empty list")
	}
	patterns, err := compilePatterns(job.Targets)
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, path := range paths {
		if matchesAny(patterns, path) {
			targets = append(targets, path)
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("targets select no descriptor files")
	}
	return prepareTargets(pool, targets, job.Imports, job.Options)
}

func prepareTargets(pool map[string]*descriptorpb.FileDescriptorProto, targets []string, selection ImportSelection, options []string) (*pluginpb.CodeGeneratorRequest, error) {
	imports, err := compilePatterns(selection.patterns)
	if err != nil {
		return nil, err
	}
	// One closure defines both linking and request order. NewFiles does not
	// order option imports, and NewFile permits missing ones, so establish the
	// complete order ourselves and link against only these supplied declarations.
	order, err := descriptorgraph.ProtoClosure(targets, pool)
	if err != nil {
		return nil, err
	}
	linked := new(protoregistry.Files)
	// File registration checks declaration names, but extension wire identity
	// is (extendee, number). Check that identity over this job's closure alone.
	extensions := new(protoregistry.Types)
	for _, file := range order {
		fd, err := protodesc.NewFile(file, linked)
		if err != nil {
			return nil, err
		}
		if err := linked.RegisterFile(fd); err != nil {
			return nil, err
		}
		if err := registerDescriptorExtensions(extensions, fd.Extensions(), fd.Messages()); err != nil {
			return nil, err
		}
	}
	request := &pluginpb.CodeGeneratorRequest{FileToGenerate: targets}
	if len(options) > 0 {
		request.Parameter = proto.String(strings.Join(options, ","))
	}
	selected := map[string]bool{}
	for _, target := range targets {
		selected[target] = true
	}
	clones := map[string]*descriptorpb.FileDescriptorProto{}
	for _, file := range order {
		path := file.GetName()
		copy := proto.Clone(pool[path]).(*descriptorpb.FileDescriptorProto)
		clones[path] = copy
		request.ProtoFile = append(request.ProtoFile, copy)
		if !selected[path] && matchesAny(imports, path) {
			request.FileToGenerate = append(request.FileToGenerate, path)
		}
	}
	for _, target := range request.FileToGenerate {
		request.SourceFileDescriptors = append(request.SourceFileDescriptors, clones[target])
	}
	return request, nil
}

// registerDescriptorExtensions checks file-level and arbitrarily nested message
// declarations using only linked descriptors from the selected job. Registration
// validates wire identity without decoding or rewriting supplied option bytes.
func registerDescriptorExtensions(registry *protoregistry.Types, extensions protoreflect.ExtensionDescriptors, messages protoreflect.MessageDescriptors) error {
	for i := 0; i < extensions.Len(); i++ {
		extension := extensions.Get(i)
		if err := registry.RegisterExtension(dynamicpb.NewExtensionType(extension)); err != nil {
			return fmt.Errorf("extension %q in %q: %w", extension.FullName(), extension.ParentFile().Path(), err)
		}
	}
	for i := 0; i < messages.Len(); i++ {
		message := messages.Get(i)
		if err := registerDescriptorExtensions(registry, message.Extensions(), message.Messages()); err != nil {
			return err
		}
	}
	return nil
}
