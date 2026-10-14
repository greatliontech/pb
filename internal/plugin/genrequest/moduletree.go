package genrequest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// CaptureModuleTree captures an explicitly selected native module directory.
// Its root aliases are resolved once; discovered links and special files are
// never read and supply no import providers. Nested
// module directories are excluded. Decode receives the retained ordinary
// pb.yaml bytes and the canonical directory for declaring-file path anchoring.
// It must validate the applicable configuration schema and return only source
// resolution intent. No legacy generation schema, policy discovery, acceptance
// records or authoring jobs are loaded here.
func CaptureModuleTree(ctx context.Context, directory string, decode func([]byte, string) (*ModuleManifest, error)) (ModuleTree, error) {
	if err := ctx.Err(); err != nil {
		return ModuleTree{}, err
	}
	if !filepath.IsAbs(directory) || decode == nil {
		return ModuleTree{}, fmt.Errorf("module capture requires an absolute directory and manifest decoder")
	}
	identity, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return ModuleTree{}, err
	}
	root, err := os.OpenRoot(identity)
	if err != nil {
		return ModuleTree{}, err
	}
	defer root.Close()
	info, err := root.Lstat("pb.yaml")
	if err != nil {
		return ModuleTree{}, fmt.Errorf("module manifest: %w", err)
	}
	if !info.Mode().IsRegular() {
		return ModuleTree{}, fmt.Errorf("module manifest must be an ordinary file")
	}
	f, err := openLocalRead(root, "pb.yaml")
	if err != nil {
		return ModuleTree{}, err
	}
	data, err := readMemberFile(f, info)
	if err != nil {
		return ModuleTree{}, err
	}
	manifest, err := decode(data, identity)
	if err != nil {
		return ModuleTree{}, err
	}
	if manifest == nil || manifest.Path == "" {
		return ModuleTree{}, fmt.Errorf("module manifest has no identity")
	}
	tree := ModuleTree{Directory: identity, Manifest: manifest}
	var walk func(*os.Root, string) error
	walk = func(dir *os.Root, prefix string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if prefix != "" {
			if _, err := dir.Lstat("pb.yaml"); err == nil {
				return nil
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		entries, err := fs.ReadDir(dir.FS(), ".")
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			info, err := dir.Lstat(entry.Name())
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			name := prefix + entry.Name()
			if info.IsDir() {
				nested, err := openMemberDirectory(dir, entry.Name(), info)
				if err != nil {
					return err
				}
				err = walk(nested, name+"/")
				closeErr := nested.Close()
				if err != nil {
					return err
				}
				if closeErr != nil {
					return closeErr
				}
			} else {
				if !info.Mode().IsRegular() {
					continue
				}
				f, err := openLocalRead(dir, entry.Name())
				if err != nil {
					return err
				}
				data, err := readMemberFile(f, info)
				if err != nil {
					return err
				}
				tree.Sources = append(tree.Sources, SourceFile{Path: name, Data: data})
			}
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return ModuleTree{}, err
	}
	return tree, nil
}
