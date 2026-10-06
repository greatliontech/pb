// Package localtree adapts a local source directory to read-only filesystem
// operations while retaining non-following metadata reads for editor ownership.
package localtree

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/helper/iofs"
)

// FS is a source tree whose symlink metadata can be inspected without following
// it. The directory owner supplies the backing filesystem and its lifetime.
type FS interface {
	fs.FS
	Lstat(string) (fs.FileInfo, error)
}

type view struct {
	fs.FS
	tree billy.Filesystem
}

// New exposes tree as a source reader without granting callers write operations.
func New(tree billy.Filesystem) FS {
	return &view{FS: iofs.New(tree), tree: tree}
}

func (v *view) Lstat(name string) (fs.FileInfo, error) { return v.tree.Lstat(name) }

// Relative returns name relative to dir only when it is inside that directory.
// Both paths must use the same relative/absolute namespace. Filesystem roots,
// volumes and native case rules are handled by filepath rather than separators
// appended to already-rooted directory names.
func Relative(dir, name string) (string, bool) {
	d, p := filepath.FromSlash(dir), filepath.FromSlash(name)
	if filepath.IsAbs(d) != filepath.IsAbs(p) {
		return "", false
	}
	rel, err := filepath.Rel(d, p)
	rel = filepath.ToSlash(rel)
	return rel, err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// SameHostDirectory is an explicit host-filesystem capability. Callers with
// virtual filesystems supply their own identity operation or leave it absent;
// opaque FileInfo.Sys metadata is not authority to access the host.
func SameHostDirectory(a, b string) (bool, error) {
	left, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	right, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(left, right), nil
}
