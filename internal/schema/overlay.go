package schema

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
)

type overlayEntry struct {
	deleted bool
	data    []byte
}

// Overlay represents an immutable in-memory filesystem snapshot layered over disk
// for open, created, deleted, or renamed editor files (`REQ-schema-worlds`, `REQ-editor-snapshot-overlays`).
// A nil `*Overlay` reads directly from disk.
type Overlay struct {
	entries map[string]overlayEntry // canonical parent-resolved absolute OS path -> overlay state
}

// NewOverlay returns an empty immutable Overlay.
func NewOverlay() *Overlay {
	return &Overlay{}
}

// cleanAbsFilePath canonicalizes `p` by resolving symlinks on its parent directory while
// leaving the final path component unfollowed so leaf symlinks on disk remain observable via `os.Lstat`.
func cleanAbsFilePath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("overlay path must not be empty")
	}
	return config.CanonicalFilePath(p)
}

// cleanAbsDirPath canonicalizes a directory path including symlinked ancestors (`macOS /var -> /private/var`, etc.).
func cleanAbsDirPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("directory path must not be empty")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return config.EvalExistingPath(filepath.Clean(abs))
}

func (o *Overlay) cloneMap() map[string]overlayEntry {
	if o == nil || len(o.entries) == 0 {
		return make(map[string]overlayEntry)
	}
	m := make(map[string]overlayEntry, len(o.entries)+1)
	for k, v := range o.entries {
		m[k] = v
	}
	return m
}

// Clone returns an independent shallow copy of `o` (or a new empty `Overlay` if `o == nil`).
func (o *Overlay) Clone() *Overlay {
	if o == nil || len(o.entries) == 0 {
		return NewOverlay()
	}
	return &Overlay{entries: o.cloneMap()}
}

// Without returns a new immutable Overlay removing any in-memory override or deletion marker
// for `path`, restoring passthrough to disk for that path.
func (o *Overlay) Without(path string) (*Overlay, error) {
	abs, err := cleanAbsFilePath(path)
	if err != nil {
		return nil, err
	}
	if o == nil || len(o.entries) == 0 {
		return NewOverlay(), nil
	}
	if _, exists := o.entries[abs]; !exists {
		return o.Clone(), nil
	}
	m := o.cloneMap()
	delete(m, abs)
	return &Overlay{entries: m}, nil
}

// WithFile returns a new immutable Overlay with `path` set to `content` (creating or replacing it).
func (o *Overlay) WithFile(path string, content []byte) (*Overlay, error) {
	abs, err := cleanAbsFilePath(path)
	if err != nil {
		return nil, err
	}
	m := o.cloneMap()
	m[abs] = overlayEntry{data: slices.Clone(content)}
	return &Overlay{entries: m}, nil
}

// WithDeleted returns a new immutable Overlay marking `path` deleted.
func (o *Overlay) WithDeleted(path string) (*Overlay, error) {
	abs, err := cleanAbsFilePath(path)
	if err != nil {
		return nil, err
	}
	m := o.cloneMap()
	m[abs] = overlayEntry{deleted: true}
	return &Overlay{entries: m}, nil
}

// WithRenamed returns a new immutable Overlay moving `oldPath` to `newPath` without touching disk.
func (o *Overlay) WithRenamed(oldPath, newPath string) (*Overlay, error) {
	oldAbs, err := cleanAbsFilePath(oldPath)
	if err != nil {
		return nil, err
	}
	newAbs, err := cleanAbsFilePath(newPath)
	if err != nil {
		return nil, err
	}
	if oldAbs == newAbs {
		if o == nil {
			return NewOverlay(), nil
		}
		return o, nil
	}
	data, exists, isSym, err := o.ReadRegularFile(oldAbs)
	if err != nil {
		return nil, err
	}
	if isSym {
		return nil, fmt.Errorf("cannot rename symbolic link %s in overlay", oldPath)
	}
	if !exists {
		return nil, fmt.Errorf("overlay rename source %s: %w", oldPath, fs.ErrNotExist)
	}
	m := o.cloneMap()
	m[oldAbs] = overlayEntry{deleted: true}
	m[newAbs] = overlayEntry{data: data}
	return &Overlay{entries: m}, nil
}

// ReadRegularFile reads `path` through the overlay layered over disk.
// Symbolic links (`120000`) report `isSymlink = true` and are never followed as regular files (`REQ-mod-archive-format`).
func (o *Overlay) ReadRegularFile(path string) (data []byte, exists bool, isSymlink bool, err error) {
	abs, err := cleanAbsFilePath(path)
	if err != nil {
		return nil, false, false, err
	}
	if o != nil {
		if ent, ok := o.entries[abs]; ok {
			if ent.deleted {
				return nil, false, false, nil
			}
			return slices.Clone(ent.data), true, false, nil
		}
	}
	info, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, false, true, nil
	}
	if info.IsDir() {
		return nil, false, false, nil
	}
	if !info.Mode().IsRegular() {
		return nil, false, false, fmt.Errorf("%s is not a regular file", abs)
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, false, false, err
	}
	return raw, true, false, nil
}

// RegularFileExists reports whether a regular (non-symlink) file exists at `path` in the overlay/disk view.
func (o *Overlay) RegularFileExists(path string) (bool, error) {
	abs, err := cleanAbsFilePath(path)
	if err != nil {
		return false, err
	}
	if o != nil {
		if ent, ok := o.entries[abs]; ok {
			return !ent.deleted, nil
		}
	}
	info, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

// HasOverlayFilesUnder reports whether the overlay creates any non-deleted files strictly beneath `absDir`.
func (o *Overlay) HasOverlayFilesUnder(absDir string) bool {
	if o == nil || len(o.entries) == 0 {
		return false
	}
	cleanDir, err := cleanAbsDirPath(absDir)
	if err != nil {
		cleanDir = filepath.Clean(absDir)
	}
	prefix := cleanDir + string(filepath.Separator)
	for p, ent := range o.entries {
		if !ent.deleted && strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// DiffersFromDiskUnder reports whether any overlay entry at or beneath `absDir`
// differs from the current regular file state on disk, returning the first
// sorted path that differs.
func (o *Overlay) DiffersFromDiskUnder(absDir string) (string, bool) {
	if o == nil || len(o.entries) == 0 {
		return "", false
	}
	cleanDir, err := cleanAbsDirPath(absDir)
	if err != nil {
		cleanDir = filepath.Clean(absDir)
	}
	prefix := cleanDir + string(filepath.Separator)
	for _, p := range slices.Sorted(maps.Keys(o.entries)) {
		if p != cleanDir && !strings.HasPrefix(p, prefix) {
			continue
		}
		ent := o.entries[p]
		info, stErr := os.Lstat(p)
		if ent.deleted {
			if stErr == nil {
				return p, true
			}
			continue
		}
		if stErr != nil || !info.Mode().IsRegular() {
			return p, true
		}
		diskB, rErr := os.ReadFile(p)
		if rErr != nil || !bytes.Equal(diskB, ent.data) {
			return p, true
		}
	}
	return "", false
}

// OverlayFile holds one regular file's host path and content bytes inside a walked root.
type OverlayFile struct {
	RelSlash string
	HostPath string
	Data     []byte
}

// WalkRegularFiles walks all regular files beneath `rootAbsDir`, merging disk files with
// overlay additions/modifications/deletions, never following symlinks, and invoking `skipSubdir`
// on each nested directory (`relSlash != "."`).
func (o *Overlay) WalkRegularFiles(
	rootAbsDir string,
	skipSubdir func(absSubdir, relSlash string) (bool, error),
) (map[string]OverlayFile, error) {
	return o.WalkRegularFilesContext(context.Background(), rootAbsDir, skipSubdir, nil)
}

// WalkRegularFilesContext walks regular files beneath `rootAbsDir` honoring `ctx`
// cancellation, skipping subdirectories per `skipSubdir`, and reading disk file
// bytes only when `shouldRead` is nil or returns true (leaving `Data` nil for
// unread files while preserving their paths in the returned map).
func (o *Overlay) WalkRegularFilesContext(
	ctx context.Context,
	rootAbsDir string,
	skipSubdir func(absSubdir, relSlash string) (bool, error),
	shouldRead func(relSlash string, info fs.FileInfo) bool,
) (map[string]OverlayFile, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanRoot, err := cleanAbsDirPath(rootAbsDir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]OverlayFile)
	skippedDirs := make(map[string]bool)

	checkSkip := func(absSubdir string) (bool, error) {
		cleanSub := filepath.Clean(absSubdir)
		if skip, cached := skippedDirs[cleanSub]; cached {
			return skip, nil
		}
		if skipSubdir == nil {
			skippedDirs[cleanSub] = false
			return false, nil
		}
		rel, rErr := filepath.Rel(cleanRoot, cleanSub)
		if rErr != nil {
			return false, rErr
		}
		skip, sErr := skipSubdir(cleanSub, filepath.ToSlash(rel))
		if sErr != nil {
			return false, sErr
		}
		skippedDirs[cleanSub] = skip
		return skip, nil
	}

	if rootInfo, stErr := os.Stat(cleanRoot); stErr == nil && rootInfo.IsDir() {
		wErr := filepath.WalkDir(cleanRoot, func(p string, d fs.DirEntry, err error) error {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			if err != nil {
				return err
			}
			cleanP := filepath.Clean(p)
			if d.IsDir() {
				if cleanP == cleanRoot {
					return nil
				}
				skip, sErr := checkSkip(cleanP)
				if sErr != nil {
					return sErr
				}
				if skip {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			rel, rErr := filepath.Rel(cleanRoot, cleanP)
			if rErr != nil {
				return rErr
			}
			relSlash := filepath.ToSlash(rel)
			if o != nil {
				if ent, overridden := o.entries[cleanP]; overridden {
					if ent.deleted {
						return nil
					}
					var data []byte
					if shouldRead == nil || shouldRead(relSlash, nil) {
						data = slices.Clone(ent.data)
					}
					out[relSlash] = OverlayFile{RelSlash: relSlash, HostPath: cleanP, Data: data}
					return nil
				}
			}
			if shouldRead != nil {
				info, iErr := d.Info()
				if iErr != nil {
					return iErr
				}
				if !shouldRead(relSlash, info) {
					out[relSlash] = OverlayFile{RelSlash: relSlash, HostPath: cleanP}
					return nil
				}
			}
			raw, readErr := os.ReadFile(cleanP)
			if readErr != nil {
				return readErr
			}
			out[relSlash] = OverlayFile{RelSlash: relSlash, HostPath: cleanP, Data: raw}
			return nil
		})
		if wErr != nil {
			return nil, wErr
		}
	} else if stErr != nil && !errors.Is(stErr, fs.ErrNotExist) {
		return nil, stErr
	}

	// Merge overlay-created files beneath `cleanRoot` whose parent directories might not exist on disk.
	if o != nil && len(o.entries) > 0 {
		prefix := cleanRoot + string(filepath.Separator)
		keys := make([]string, 0, len(o.entries))
		for k := range o.entries {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			if cErr := ctx.Err(); cErr != nil {
				return nil, cErr
			}
			ent := o.entries[k]
			if ent.deleted {
				continue
			}
			rel, rErr := filepath.Rel(cleanRoot, k)
			if rErr != nil {
				return nil, rErr
			}
			relSlash := filepath.ToSlash(rel)
			if _, already := out[relSlash]; already {
				continue
			}
			skipped := false
			parts := strings.Split(relSlash, "/")
			curDir := cleanRoot
			for _, seg := range parts[:len(parts)-1] {
				curDir = filepath.Join(curDir, seg)
				skip, sErr := checkSkip(curDir)
				if sErr != nil {
					return nil, sErr
				}
				if skip {
					skipped = true
					break
				}
			}
			if skipped {
				continue
			}
			var data []byte
			if shouldRead == nil || shouldRead(relSlash, nil) {
				data = slices.Clone(ent.data)
			}
			out[relSlash] = OverlayFile{RelSlash: relSlash, HostPath: k, Data: data}
		}
	}

	return out, nil
}

// ReadProjectLock reads and parses `lockPath` over `overlay` + disk (`REQ-mod-proxy-protocol`),
// rejecting symbolic links, wrapping parse errors with `fetch.ErrLockedDrift` when `locked` is true,
// and failing with `fetch.ErrLockedDrift` when `locked && requireExistingWhenLocked && !exists`.
func ReadProjectLock(lockPath string, overlay *Overlay, locked, requireExistingWhenLocked bool) (*config.LockFile, []byte, bool, error) {
	if lockPath == "" {
		return nil, nil, false, nil
	}
	raw, exists, isSym, err := overlay.ReadRegularFile(lockPath)
	if err != nil {
		return nil, nil, false, fmt.Errorf("reading %s: %w", lockPath, err)
	}
	if isSym {
		return nil, nil, false, fmt.Errorf("%s must be a regular file, not a symbolic link", lockPath)
	}
	if !exists {
		if locked && requireExistingWhenLocked {
			return nil, nil, false, fmt.Errorf("%w: %s does not exist (--locked requires an up-to-date lockfile)", fetch.ErrLockedDrift, lockPath)
		}
		return nil, nil, false, nil
	}
	lf, err := config.ParseLock(raw)
	if err != nil {
		if locked {
			return nil, raw, true, fmt.Errorf("%w: %v", fetch.ErrLockedDrift, err)
		}
		return nil, raw, true, err
	}
	return lf, raw, true, nil
}

// PathExistsInOverlayOrHost reports whether `absPath` exists as a regular file or non-empty
// directory in `overlay` or as a non-symlink directory on disk.
func PathExistsInOverlayOrHost(overlay *Overlay, absPath string) bool {
	if ok, err := overlay.RegularFileExists(absPath); err == nil && ok {
		return true
	}
	if overlay.HasOverlayFilesUnder(absPath) {
		return true
	}
	st, err := os.Lstat(absPath)
	return err == nil && st.Mode()&fs.ModeSymlink == 0 && st.IsDir()
}
