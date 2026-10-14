package genrequest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// NativeModuleInput selects a directory's source context. Relative Source and
// Workfile paths use invocation CWD. Empty Workfile enables ancestor discovery;
// DisableWorkspace selects standalone resolution and conflicts with Workfile.
// Module, Scope and Files retain LocalModuleInput semantics.
type NativeModuleInput struct {
	Source           string
	Workfile         string
	DisableWorkspace bool
	Module           string
	Scope            string
	Files            []string
}

// NativeModuleSelection identifies source acceptance ownership independently of
// generation configuration and policy selection. Main contains canonical module
// directories in lexical order; Workspace is the selected canonical workfile.
type NativeModuleSelection struct {
	Identity  string
	Workspace string
	Main      []string
}

// NativeModuleOptions supplies the invocation anchor and explicit source
// authority factory. The factory is called once per selected context after local
// discovery succeeds. Nil provides no acquisition authority; remote requirements
// then fail explicitly. No legacy session or lockfile fallback is performed.
type NativeModuleOptions struct {
	CWD       string
	Authority func(context.Context, NativeModuleSelection) (ModuleAuthority, error)
}

// BindNativeModules discovers and captures native source contexts, then binds
// them through BindLocalModules. The returned binding's Prepare method consumes
// only captured bytes. Inputs must remain unchanged during capture; this is not
// an atomic filesystem transaction. Separate authoring configuration is not read
// as intent, and discovery itself performs no acceptance writes.
func BindNativeModules(ctx context.Context, options NativeModuleOptions, inputs []NativeModuleInput, includes []string) (*ModuleBinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !nativeAbsoluteDirectory(options.CWD) {
		return nil, fmt.Errorf("native module binding requires absolute invocation CWD")
	}
	if len(includes) != 0 {
		return nil, fmt.Errorf("include roots require loose source inputs")
	}
	var contexts []LocalModuleContext
	var bound []LocalModuleInput
	loaded := map[string]int{}
	for _, input := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if input.Source == "" || input.DisableWorkspace && input.Workfile != "" {
			return nil, fmt.Errorf("module input requires a source and compatible workspace selection")
		}
		if input.Scope != "" && input.Scope != "workspace" || input.Scope != "" && input.Module != "" || input.Files != nil && len(input.Files) == 0 {
			return nil, fmt.Errorf("invalid module/scope/files selectors")
		}
		if _, err := compilePatterns(input.Files); err != nil {
			return nil, err
		}
		dir, err := nativeDirectory(options.CWD, input.Source)
		if err != nil {
			return nil, err
		}
		work := ""
		if input.Workfile != "" {
			work = input.Workfile
			if !filepath.IsAbs(work) {
				work = filepath.Join(options.CWD, work)
			}
			if !nativeAbsoluteDirectory(work) {
				return nil, fmt.Errorf("workfile %q is not absolute on this platform", work)
			}
			work, err = filepath.EvalSymlinks(work)
		} else if !input.DisableWorkspace {
			work, err = nativeAncestor(ctx, dir, "pb.work", "")
		}
		if err != nil {
			return nil, err
		}
		boundary := ""
		if work != "" && withinDirectory(filepath.Dir(work), dir) {
			boundary = filepath.Dir(work)
		}
		module, err := nativeAncestor(ctx, dir, "pb.yaml", boundary)
		if err != nil {
			return nil, err
		}
		identity := "native:module:" + module
		if work != "" {
			identity = "native:workspace:" + work
		} else if module == "" {
			return nil, fmt.Errorf("directory %q has no module or workspace", dir)
		}
		i, exists := loaded[identity]
		if !exists {
			c := LocalModuleContext{Identity: identity, Workspace: work, captureTree: captureNativeModule}
			var members []string
			if work != "" {
				data, err := readNativeConfig(work)
				if err != nil {
					return nil, err
				}
				members, c.Replacements, err = decodeNativeWorkspace(data, filepath.Dir(work))
				if err != nil {
					return nil, fmt.Errorf("%s: %w", work, err)
				}
			} else {
				members = []string{filepath.Dir(module)}
			}
			seen := map[string]bool{}
			for _, member := range members {
				tree, err := captureNativeModule(ctx, member)
				if err != nil {
					return nil, fmt.Errorf("module %q: %w", member, err)
				}
				if seen[tree.Directory] {
					return nil, fmt.Errorf("duplicate workspace member %q", tree.Directory)
				}
				seen[tree.Directory] = true
				c.Main = append(c.Main, tree.Directory)
				c.Trees = append(c.Trees, tree)
			}
			slices.Sort(c.Main)
			i = len(contexts)
			loaded[identity] = i
			contexts = append(contexts, c)
		}
		c := contexts[i]
		if module != "" && !slices.Contains(c.Main, filepath.Dir(module)) {
			return nil, fmt.Errorf("module %q is not a member of selected workspace %q", filepath.Dir(module), work)
		}
		if input.Scope == "workspace" && work == "" {
			return nil, fmt.Errorf("workspace scope requires an active workspace")
		}
		if module == "" && input.Scope == "" && input.Module == "" {
			return nil, fmt.Errorf("workspace-only input requires explicit workspace scope or module")
		}
		bound = append(bound, LocalModuleInput{Context: identity, Directory: dir, Module: input.Module, Scope: input.Scope, Files: input.Files})
	}
	for i := range contexts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if options.Authority != nil {
			c := &contexts[i]
			var err error
			c.Authority, err = options.Authority(ctx, NativeModuleSelection{Identity: c.Identity, Workspace: c.Workspace, Main: slices.Clone(c.Main)})
			if err != nil {
				return nil, err
			}
		}
	}
	return BindLocalModules(ctx, contexts, bound, nil)
}

func captureNativeModule(ctx context.Context, dir string) (ModuleTree, error) {
	if !nativeAbsoluteDirectory(dir) {
		return ModuleTree{}, fmt.Errorf("module directory %q is not absolute on this platform", dir)
	}
	return CaptureModuleTree(ctx, dir, decodeNativeManifest)
}

func nativeDirectory(base, path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	if !nativeAbsoluteDirectory(path) {
		return "", fmt.Errorf("module directory %q is not absolute on this platform", path)
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("module source %q is not a directory", path)
	}
	return path, nil
}

// A present nonordinary marker is a boundary error, never absence permitting
// fallback to an enclosing declaration. Module discovery does not escape an
// enclosing selected workspace; workfile discovery stops at the native root.
func nativeAncestor(ctx context.Context, dir, name, boundary string) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err == nil {
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("configuration %q must be an ordinary file", path)
			}
			return path, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir || dir == boundary {
			return "", nil
		}
		dir = parent
	}
}

func readNativeConfig(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	name := filepath.Base(path)
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("configuration %q must be an ordinary file", path)
	}
	f, err := openLocalRead(root, name)
	if err != nil {
		return nil, err
	}
	return readMemberFile(f, info)
}
