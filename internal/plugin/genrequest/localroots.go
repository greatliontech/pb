package genrequest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type localSourceRoot struct{ anchor, identity string }

// selectLocalRoot shares the ordered membership decision for explicit starts and
// glob-prefix directories. An enclosing spelling alone does not confer membership.
// Only selected root aliases are resolved; resolving the input could admit links
// beneath a root. Errors do not advance lookup; absent ordinary membership does.
func selectLocalRoot(roots []localSourceRoot, name string, member func(localSourceRoot, string) (bool, error)) (localSourceRoot, string, bool, error) {
	for _, root := range roots {
		rel, err := filepath.Rel(root.anchor, name)
		if err != nil || !filepath.IsLocal(rel) {
			rel, err = filepath.Rel(root.identity, name)
		}
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		logical := filepath.ToSlash(rel)
		ok, err := member(root, logical)
		if err != nil {
			return localSourceRoot{}, "", false, err
		}
		if ok {
			return root, logical, true, nil
		}
	}
	return localSourceRoot{}, "", false, nil
}

func ordinaryDirectory(root localSourceRoot, path string) (bool, error) {
	dir, err := os.OpenRoot(root.anchor)
	if err != nil {
		return false, err
	}
	defer func() { dir.Close() }()
	if path == "." {
		return true, nil
	}
	for _, component := range strings.Split(path, "/") {
		info, err := dir.Lstat(component)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, nil
		}
		next, err := openMemberDirectory(dir, component, info)
		if err != nil {
			return false, err
		}
		if err := dir.Close(); err != nil {
			next.Close()
			return false, err
		}
		dir = next
	}
	return true, nil
}
