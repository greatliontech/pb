package workspace

import (
	"fmt"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/pb/internal/module"
	"github.com/greatliontech/pb/internal/module/modfile"
)

type directoryChoice struct {
	dir      string
	identity string
	file     string
}

// memberDirectories composes declarations before opening any target. A workfile
// override suppresses a member's target even when that target is unavailable.
func (r *Root) memberDirectories(fsys fs.FS) (map[string]directoryChoice, error) {
	chosen := map[string]directoryChoice{}
	for _, m := range r.Modules {
		for _, replaced := range slices.Sorted(maps.Keys(m.File.Replace)) {
			if _, overridden := r.File.Replace[replaced]; overridden {
				continue
			}
			dir := moduleDirectory(m.Dir, m.File.Replace[replaced])
			identity := "tree:" + path.Join(r.Dir, dir)
			if modfile.IsAbsoluteDirectory(dir) {
				identity = dir
			} else if native, ok := fsys.(interface{ NativePath(string) string }); ok {
				identity = filepath.ToSlash(filepath.Clean(native.NativePath(path.Join(r.Dir, dir))))
			}
			candidate := directoryChoice{dir: dir, identity: identity, file: path.Join(m.Dir, module.ModuleFileName)}
			if previous, ok := chosen[replaced]; ok && previous.identity != candidate.identity {
				return nil, fmt.Errorf("conflicting replacements for %s: %s names %s; %s names %s; resolve explicitly in %s", replaced, previous.file, previous.dir, candidate.file, candidate.dir, FileName)
			} else if !ok {
				chosen[replaced] = candidate
			}
		}
	}
	return chosen, nil
}

// moduleDirectory keeps absolute paths native and rebases relative declarations
// from their module's directory into the resolution root's path namespace.
func moduleDirectory(moduleDir, declared string) string {
	if modfile.IsAbsoluteDirectory(declared) {
		if filepath.IsAbs(filepath.FromSlash(declared)) {
			return filepath.ToSlash(filepath.Clean(filepath.FromSlash(declared)))
		}
		// Inactive declarations may use another host's absolute spelling.
		// Normalize for conflicts; validate native applicability only at use.
		if len(declared) >= 3 && declared[1] == ':' {
			return declared[:3] + strings.TrimPrefix(path.Clean("/"+declared[3:]), "/")
		}
		return path.Clean(declared)
	}
	return path.Join(moduleDir, declared)
}

// checkReplacementDirectory protects owned module directories, not the directory
// merely holding a workfile. The latter can legitimately supply a replacement.
func (r *Root) checkReplacementDirectory(fsys fs.FS, replaced, dir string) error {
	target := path.Join(r.Dir, dir)
	absolute := modfile.IsAbsoluteDirectory(dir)
	for _, owned := range r.Modules {
		own := path.Join(r.Dir, owned.Dir)
		same := !absolute && target == own
		if native, ok := fsys.(interface{ NativePath(string) string }); ok {
			a, b := native.NativePath(own), native.NativePath(target)
			if absolute {
				b = filepath.FromSlash(dir)
			}
			if rel, err := filepath.Rel(a, b); err == nil && rel == "." {
				same = true
			}
			if identity, ok := fsys.(interface {
				SameDirectory(string, string) (bool, error)
			}); ok && !same {
				var err error
				same, err = identity.SameDirectory(a, b)
				if err != nil {
					return fmt.Errorf("replace %q: directory identity: %w", replaced, err)
				}
			}
		}
		if same {
			if r.File != nil {
				return fmt.Errorf("replace %q names %s, a workspace module's directory (%s)", replaced, dir, owned.File.Module)
			}
			return fmt.Errorf("replace %q cannot use the active module's directory (%s at %s)", replaced, owned.File.Module, owned.Dir)
		}
	}
	return nil
}
