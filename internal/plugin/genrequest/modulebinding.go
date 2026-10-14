package genrequest

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/pb/internal/module/modfile"
	"github.com/greatliontech/pb/internal/module/mvs"
	"github.com/greatliontech/pb/internal/module/version"
	"google.golang.org/protobuf/types/pluginpb"
)

// ModuleManifest is the source-resolution projection of a module declaration.
// Authoring jobs, checking configuration and trust policy are deliberately not
// part of this projection. The configuration reader owns their wire schema.
type ModuleManifest struct {
	Path         string
	Dependencies map[string]string
	Replacements map[string]ModuleReplacement
}

// ModuleReplacement selects either a captured local directory or an exact pair.
// Directory paths have already been anchored at their declaring configuration.
// Portable absolute declarations retain their volume; an effective directory must
// be absolute on the current host when reached through dependency resolution.
type ModuleReplacement struct {
	Directory string
	Path      string
	Version   string
}

// ModuleTree is an ordinary-member snapshot of an explicitly selected local
// directory. Directory is its canonical absolute location, after root aliases
// have been resolved. Manifest must exist; Sources exclude nested module trees.
// CaptureModuleTree supplies this boundary for native filesystems. Memory and
// editor adapters can supply equivalent captured trees without host access.
type ModuleTree struct {
	Directory string
	Manifest  *ModuleManifest
	Sources   []SourceFile
}

// AcceptedModule is content returned by a source-context acceptance authority.
// A missing Manifest denotes a manifest-free acquired source unit, not a missing
// local declaration. Identity identifies accepted origin/revision/subtree content.
type AcceptedModule struct {
	Identity string
	Manifest *ModuleManifest
	Sources  []SourceFile
}

// ModuleAuthority acquires source content under the selected source context's
// records and current trust/acceptance policy. Before returning it must verify
// content and persist required first-use acceptance, or refuse. Frozen operation
// must refuse missing acceptance. Generation locks and source-author policy must
// not be substituted for this authority. Calls are sequential, and each reached
// source pair is acquired once per capture, including superseded graph nodes.
// Return the source's declaration unchanged: the binder validates its identity
// against each required-to-source relationship, independently of acquisition.
type ModuleAuthority interface {
	AcquireModule(context.Context, string, version.Version) (AcceptedModule, error)
}

// LocalModuleContext is prepared local selection, independent of acceptance
// storage and configuration discovery. Identity distinguishes the filesystem and
// selected resolution authority, not content equality. Main lists canonical
// module directories; Workspace names the canonical selected workfile, or is
// empty for standalone module mode. Trees includes reachable effective local
// replacements; unused replacement targets need not be captured or available.
// Workfile replacements override main-module replacements. No dependency's own
// replacements or authoring configuration participates.
//
// Callers must prepare canonical context selection before constructing this
// value. In particular, two independent origins cannot reuse Identity. This API
// does not load dep.Session or implement native workfile discovery/lock routing.
type LocalModuleContext struct {
	Identity     string
	Workspace    string
	Main         []string
	Trees        []ModuleTree
	Replacements map[string]ModuleReplacement
	Authority    ModuleAuthority
	// captureTree supplies native replacement trees lazily, only when reached.
	captureTree func(context.Context, string) (ModuleTree, error)
}

// LocalModuleInput selects starts from a prepared context. Directory is the
// canonical selected local directory, including any subdirectory spelling.
// Module selects a resolved module path; Scope accepts only "workspace".
// Files narrows starts (each pattern must match), never the import environment.
type LocalModuleInput struct {
	Context   string
	Directory string
	Module    string
	Scope     string
	Files     []string
}

// ModuleBinding retains captured source contexts for production PrepareSources.
// Preparation performs no further filesystem, acquisition or acceptance reads.
type ModuleBinding struct {
	contexts []SourceContext
	inputs   []SourceInput
}

// Prepare validates and compiles every selected named job before returning any.
func (b *ModuleBinding) Prepare(ctx context.Context, jobs map[string]SourceJob, selected []string) (map[string]*pluginpb.CodeGeneratorRequest, error) {
	return PrepareSources(ctx, b.contexts, b.inputs, nil, jobs, selected)
}

// BindLocalModules resolves prepared local contexts and captures their providers.
// Includes are rejected: binding-level includes are exclusively for loose files.
// Contexts are resolved once, on first selection; repeated inputs union starts.
// This is not an atomic filesystem snapshot; its inputs must remain unchanged
// during the call. Successful bindings own copies of every consumed source byte.
func BindLocalModules(ctx context.Context, contexts []LocalModuleContext, inputs []LocalModuleInput, includes []string) (*ModuleBinding, error) {
	if len(includes) != 0 {
		return nil, fmt.Errorf("include roots require loose source inputs")
	}
	if len(inputs) == 0 {
		return nil, fmt.Errorf("module binding: no inputs")
	}
	definitions := map[string]LocalModuleContext{}
	for _, c := range contexts {
		if c.Identity == "" {
			return nil, fmt.Errorf("empty module context identity")
		}
		if _, exists := definitions[c.Identity]; exists {
			return nil, fmt.Errorf("duplicate module context %q", c.Identity)
		}
		definitions[c.Identity] = c
	}
	b := new(ModuleBinding)
	type resolved struct {
		source  SourceContext
		modules map[string][]string
		mains   map[string]string
	}
	loaded := map[string]resolved{}
	for _, input := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c, ok := definitions[input.Context]
		if !ok {
			return nil, fmt.Errorf("unknown module context %q", input.Context)
		}
		if input.Scope != "" && input.Scope != "workspace" || input.Scope != "" && input.Module != "" {
			return nil, fmt.Errorf("incompatible module/scope selectors")
		}
		if input.Scope == "workspace" && c.Workspace == "" {
			return nil, fmt.Errorf("workspace scope requires an active workspace")
		}
		if input.Files != nil && len(input.Files) == 0 {
			return nil, fmt.Errorf("files must not be empty")
		}
		patterns, err := compilePatterns(input.Files)
		if err != nil {
			return nil, err
		}
		r, ok := loaded[c.Identity]
		if !ok {
			r.source, r.modules, r.mains, err = resolveModuleContext(ctx, c)
			if err != nil {
				return nil, fmt.Errorf("module context %q: %w", c.Identity, err)
			}
			loaded[c.Identity] = r
			b.contexts = append(b.contexts, r.source)
		}
		var paths []string
		switch {
		case input.Scope == "workspace":
			for _, name := range r.mains {
				paths = append(paths, r.modules[name]...)
			}
		case input.Module != "":
			selected, exists := r.modules[input.Module]
			if !exists {
				return nil, fmt.Errorf("module %q is absent from context %q", input.Module, input.Context)
			}
			paths = append(paths, selected...)
		default:
			if !canonicalDirectory(input.Directory) {
				return nil, fmt.Errorf("module input requires a canonical absolute directory")
			}
			nearest, name := "", ""
			for dir, candidate := range r.mains {
				if withinDirectory(dir, input.Directory) && len(dir) > len(nearest) {
					nearest, name = dir, candidate
				}
			}
			// A nested non-member declaration must not fall back to its parent.
			for _, tree := range c.Trees {
				if withinDirectory(tree.Directory, input.Directory) && len(tree.Directory) > len(nearest) {
					return nil, fmt.Errorf("selected directory belongs to a non-main module %q", tree.Directory)
				}
			}
			if name == "" {
				return nil, fmt.Errorf("directory %q has no selected main module; workspace-only inputs require workspace scope", input.Directory)
			}
			paths = append(paths, r.modules[name]...)
		}
		slices.Sort(paths)
		paths = slices.Compact(paths)
		if input.Files != nil {
			for i, pattern := range patterns {
				if !slices.ContainsFunc(paths, pattern.Match) {
					return nil, fmt.Errorf("files selector %q matches no starting files", input.Files[i])
				}
			}
			paths = slices.DeleteFunc(paths, func(p string) bool { return !matchesAny(patterns, p) })
		}
		if len(paths) == 0 {
			return nil, fmt.Errorf("module input selects no starting files")
		}
		b.inputs = append(b.inputs, SourceInput{Context: c.Identity, Paths: paths})
	}
	return b, nil
}

func canonicalDirectory(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p }
func withinDirectory(root, name string) bool {
	rel, err := filepath.Rel(root, name)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveModuleContext(ctx context.Context, c LocalModuleContext) (SourceContext, map[string][]string, map[string]string, error) {
	source := SourceContext{Identity: c.Identity, OrdinaryFiles: true}
	paths, mains := map[string][]string{}, map[string]string{}
	trees := map[string]ModuleTree{}
	fail := func(err error) (SourceContext, map[string][]string, map[string]string, error) {
		return SourceContext{}, nil, nil, err
	}
	for _, tree := range c.Trees {
		if !canonicalDirectory(tree.Directory) || tree.Manifest == nil || tree.Manifest.Path == "" {
			return fail(fmt.Errorf("local directory %q requires a canonical location and module manifest", tree.Directory))
		}
		if _, exists := trees[tree.Directory]; exists {
			return fail(fmt.Errorf("duplicate local directory %q", tree.Directory))
		}
		trees[tree.Directory] = tree
	}
	if len(c.Main) == 0 || c.Workspace == "" && len(c.Main) != 1 {
		return fail(fmt.Errorf("standalone selection requires one main module; workspace selection requires members"))
	}
	if c.Workspace != "" && !canonicalDirectory(c.Workspace) {
		return fail(fmt.Errorf("workspace selection must name a canonical absolute workfile"))
	}
	byName := map[string]bool{}
	effective := maps.Clone(c.Replacements)
	if effective == nil {
		effective = map[string]ModuleReplacement{}
	}
	for _, dir := range slices.Sorted(slices.Values(c.Main)) {
		tree, ok := trees[dir]
		if !ok {
			return fail(fmt.Errorf("main module %q is missing its captured manifest", dir))
		}
		if byName[tree.Manifest.Path] {
			return fail(fmt.Errorf("duplicate main module %q", tree.Manifest.Path))
		}
		byName[tree.Manifest.Path] = true
		mains[dir] = tree.Manifest.Path
		for _, name := range slices.Sorted(maps.Keys(tree.Manifest.Replacements)) {
			replacement := tree.Manifest.Replacements[name]
			if _, overridden := c.Replacements[name]; overridden {
				continue
			}
			if prior, exists := effective[name]; exists && prior != replacement {
				return fail(fmt.Errorf("conflicting main replacements for %q", name))
			}
			effective[name] = replacement
		}
	}
	for _, name := range slices.Sorted(maps.Keys(effective)) {
		replacement := effective[name]
		if byName[name] {
			continue
		}
		if replacement.Directory != "" {
			if replacement.Path != "" || replacement.Version != "" {
				return fail(fmt.Errorf("replacement %q mixes directory and pair", name))
			}
			if !canonicalDirectory(replacement.Directory) && !(modfile.IsAbsoluteDirectory(replacement.Directory) && !nativeAbsoluteDirectory(replacement.Directory)) {
				return fail(fmt.Errorf("replacement %q requires a canonical absolute directory", name))
			}
		} else if replacement.Path == "" {
			return fail(fmt.Errorf("replacement %q has no source", name))
		} else if _, err := version.Parse(replacement.Version); err != nil {
			return fail(err)
		}
	}
	accepted := map[mvs.Requirement]AcceptedModule{}
	acquire := func(name string, v version.Version) (AcceptedModule, error) {
		key := mvs.Requirement{Path: name, Version: v}
		if a, exists := accepted[key]; exists {
			return a, nil
		}
		if c.Authority == nil {
			return AcceptedModule{}, fmt.Errorf("%s@%s requires explicit source acceptance authority", name, v)
		}
		a, err := c.Authority.AcquireModule(ctx, name, v)
		if err != nil {
			return AcceptedModule{}, err
		}
		if a.Identity == "" {
			return AcceptedModule{}, fmt.Errorf("%s@%s: missing accepted content identity", name, v)
		}
		a.Sources = cloneSources(a.Sources)
		accepted[key] = a
		return a, nil
	}
	content := func(name string, v version.Version) (AcceptedModule, error) {
		required := name
		if replacement, exists := effective[name]; exists {
			if replacement.Directory != "" {
				if !nativeAbsoluteDirectory(replacement.Directory) {
					return AcceptedModule{}, fmt.Errorf("replacement %q directory %q is not absolute on this platform", required, replacement.Directory)
				}
				tree, exists := trees[replacement.Directory]
				if !exists && c.captureTree != nil {
					var err error
					tree, err = c.captureTree(ctx, replacement.Directory)
					if err != nil {
						return AcceptedModule{}, err
					}
					trees[replacement.Directory] = tree
					exists = true
				}
				if !exists {
					return AcceptedModule{}, fmt.Errorf("replacement %q missing local manifest at %q", required, replacement.Directory)
				}
				return AcceptedModule{Identity: tree.Directory, Manifest: tree.Manifest, Sources: tree.Sources}, nil
			}
			name = replacement.Path
			v, _ = version.Parse(replacement.Version)
		}
		a, err := acquire(name, v)
		if err != nil {
			return AcceptedModule{}, err
		}
		// Validate each required-to-source relationship, including cached uses:
		// acquisition and acceptance stay keyed by the actual source pair.
		if a.Manifest != nil && a.Manifest.Path != name && a.Manifest.Path != required {
			return AcceptedModule{}, fmt.Errorf("%s replaced by %s@%s declares unrelated identity %q", required, name, v, a.Manifest.Path)
		}
		return a, nil
	}
	requirements := func(manifest *ModuleManifest) ([]mvs.Requirement, error) {
		var reqs []mvs.Requirement
		if manifest == nil {
			return reqs, nil
		}
		for _, name := range slices.Sorted(maps.Keys(manifest.Dependencies)) {
			if byName[name] {
				continue
			}
			v, err := version.Parse(manifest.Dependencies[name])
			if err != nil {
				return nil, err
			}
			reqs = append(reqs, mvs.Requirement{Path: name, Version: v})
		}
		return reqs, nil
	}
	add := func(name, identity string, files []SourceFile) {
		root := SourceRoot{Identity: fmt.Sprintf("%q:%q", name, identity), Files: cloneSources(files)}
		source.Roots = append(source.Roots, root)
		paths[name] = []string{}
		for _, file := range files {
			if strings.HasSuffix(file.Path, ".proto") {
				paths[name] = append(paths[name], file.Path)
			}
		}
	}
	var seeds []mvs.Requirement
	for _, dir := range slices.Sorted(maps.Keys(mains)) {
		tree := trees[dir]
		reqs, err := requirements(tree.Manifest)
		if err != nil {
			return fail(err)
		}
		seeds = append(seeds, reqs...)
		add(tree.Manifest.Path, dir, tree.Sources)
	}
	list, _, err := mvs.BuildList(seeds, func(name string, v version.Version) ([]mvs.Requirement, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		a, err := content(name, v)
		if err != nil {
			return nil, err
		}
		return requirements(a.Manifest)
	})
	// Canonical selection orders SemVer releases without the legacy implicit
	// major-crossing acceptance gate. Explicit policy remains the authority's job.
	// Only BuildList's own result is informational. A wrapped acquisition
	// failure carrying this type must still refuse consumption.
	_, crossing := err.(*mvs.CrossingError)
	if err != nil && !crossing {
		return fail(err)
	}
	for _, selected := range list {
		a, err := content(selected.Path, selected.Version)
		if err != nil {
			return fail(err)
		}
		add(selected.Path, selected.Version.String()+"\x00"+a.Identity, a.Sources)
	}
	if _, err := indexSources(source); err != nil {
		return fail(err)
	}
	return source, paths, mains, nil
}

func cloneSources(files []SourceFile) []SourceFile {
	out := make([]SourceFile, len(files))
	for i, file := range files {
		out[i] = SourceFile{Path: file.Path, Data: bytes.Clone(file.Data)}
	}
	return out
}
