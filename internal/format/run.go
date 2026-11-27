package format

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/greatliontech/pb/internal/config"
)

// Sentinel errors returned by `Run` (`REQ-fmt-verb`).
var (
	ErrUnformatted = errors.New("files not formatted")
	ErrSymlink     = errors.New("refusing to overwrite symbolic link")
)

// Options configures a `pb fmt` invocation (`REQ-fmt-verb`).
type Options struct {
	Paths      []string  // optional target paths; defaults to ["."] when empty, or ["-"] for stdin
	Stdin      io.Reader // required when Paths is ["-"]
	StdinName  string    // optional logical filename for stdin (defaults to "<stdin>.proto")
	Write      bool      // -w / --write: rewrite unformatted files atomically in place preserving mode
	Diff       bool      // -d / --diff: write 3-line unified diffs to out
	Check      bool      // --check / --exit-code: return ErrUnformatted if any target is unformatted
	WorkingDir string    // base directory for relative Paths (defaults to os.Getwd)
	CacheDir   string    // optional configured external dependency cache root to skip
}

// Run executes `pb fmt` (`REQ-fmt-verb`): parses and verifies every target file
// before modifying disk, refuses to overwrite symbolic links, skips external
// dependency caches, and emits formatted output, diffs, or atomic rewrites.
func Run(opts Options, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	paths := opts.Paths
	if len(paths) == 0 {
		paths = []string{"."}
	}

	if slices.Contains(paths, "-") {
		if len(paths) > 1 {
			return errors.New("fmt: '-' (stdin) cannot be combined with file or directory paths")
		}
		if opts.Write {
			return errors.New("fmt: --write cannot be used when reading from '-' (stdin)")
		}
		if opts.Stdin == nil {
			return errors.New("fmt: stdin reader is nil")
		}
		src, err := io.ReadAll(opts.Stdin)
		if err != nil {
			return fmt.Errorf("fmt: reading stdin: %w", err)
		}
		name := opts.StdinName
		if name == "" {
			name = "<stdin>.proto"
		}
		canonical, err := FormatFile(name, src)
		if err != nil {
			return fmt.Errorf("fmt: %w", err)
		}
		changed := !bytes.Equal(src, canonical)
		if opts.Diff {
			if changed {
				if _, err := out.Write(Unified("<stdin>", src, canonical)); err != nil {
					return err
				}
			}
		} else if !opts.Check {
			if _, err := out.Write(canonical); err != nil {
				return err
			}
		}
		if opts.Check && changed {
			return ErrUnformatted
		}
		return nil
	}

	workDir := opts.WorkingDir
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("fmt: %w", err)
		}
		workDir = wd
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return fmt.Errorf("fmt: %w", err)
	}

	skipCacheRoots := collectCacheRoots(opts.CacheDir)

	type targetFile struct {
		absPath     string
		displayPath string
	}
	seenAbs := make(map[string]bool)
	var targets []targetFile

	addTarget := func(absPath, displayPath string) {
		clean := filepath.Clean(absPath)
		if seenAbs[clean] {
			return
		}
		seenAbs[clean] = true
		targets = append(targets, targetFile{absPath: clean, displayPath: displayPath})
	}

	for _, rawArg := range paths {
		argPath := rawArg
		if !filepath.IsAbs(argPath) {
			argPath = filepath.Join(absWorkDir, argPath)
		}
		argPath = filepath.Clean(argPath)

		info, err := os.Lstat(argPath)
		if err != nil {
			return fmt.Errorf("fmt: %s: %w", rawArg, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("fmt: %w: %s", ErrSymlink, filepath.ToSlash(rawArg))
		}
		if !info.IsDir() {
			if isInsideCacheTree(argPath, skipCacheRoots) {
				continue
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("fmt: %s is not a regular file", rawArg)
			}
			if !IsSupportedFile(argPath) {
				return fmt.Errorf("fmt: %w: %s: unsupported file type (expected .proto, pb.yaml, pb.work, or *.rules.yaml)", ErrParse, filepath.ToSlash(rawArg))
			}
			addTarget(argPath, displayRelPath(absWorkDir, argPath, rawArg))
			continue
		}

		walkErr := filepath.WalkDir(argPath, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.IsDir() {
				if p != argPath {
					name := d.Name()
					if name == ".git" || name == "@v" {
						return fs.SkipDir
					}
					if isCacheDirectory(p, skipCacheRoots) {
						return fs.SkipDir
					}
				} else if isCacheDirectory(p, skipCacheRoots) {
					return fs.SkipDir
				}
				return nil
			}
			if !IsSupportedFile(p) {
				return nil
			}
			fallback := p
			if !filepath.IsAbs(rawArg) {
				if subRel, rErr := filepath.Rel(argPath, p); rErr == nil {
					fallback = filepath.Join(rawArg, subRel)
				}
			}
			disp := displayRelPath(absWorkDir, p, fallback)
			if d.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("fmt: %w: %s", ErrSymlink, disp)
			}
			if !d.Type().IsRegular() {
				return nil
			}
			addTarget(p, disp)
			return nil
		})
		if walkErr != nil {
			return walkErr
		}
	}

	slices.SortFunc(targets, func(a, b targetFile) int {
		return strings.Compare(a.displayPath, b.displayPath)
	})

	type verifiedTarget struct {
		targetFile
		perm      fs.FileMode
		src       []byte
		canonical []byte
		changed   bool
	}

	// Phase 1: Parse and verify EVERY target file before modifying anything on disk (`REQ-fmt-verb`).
	verified := make([]verifiedTarget, 0, len(targets))
	for _, tf := range targets {
		info, err := os.Lstat(tf.absPath)
		if err != nil {
			return fmt.Errorf("fmt: %s: %w", tf.displayPath, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("fmt: %w: %s", ErrSymlink, tf.displayPath)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fmt: %s is not a regular file", tf.displayPath)
		}
		src, err := os.ReadFile(tf.absPath)
		if err != nil {
			return fmt.Errorf("fmt: %s: %w", tf.displayPath, err)
		}
		canonical, err := FormatFile(tf.displayPath, src)
		if err != nil {
			return fmt.Errorf("fmt: %w", err)
		}
		verified = append(verified, verifiedTarget{
			targetFile: tf,
			perm:       info.Mode().Perm(),
			src:        src,
			canonical:  canonical,
			changed:    !bytes.Equal(src, canonical),
		})
	}

	// Phase 2: Emit diffs/paths and perform mode-preserving atomic rewrites.
	anyChanged := false
	for _, vt := range verified {
		if !vt.changed {
			continue
		}
		anyChanged = true
		if opts.Diff {
			if _, err := out.Write(Unified(vt.displayPath, vt.src, vt.canonical)); err != nil {
				return err
			}
		} else if !opts.Write {
			if _, err := fmt.Fprintln(out, vt.displayPath); err != nil {
				return err
			}
		}
		if opts.Write {
			if err := writeAtomicPreservingMode(vt.absPath, vt.perm, vt.canonical); err != nil {
				return fmt.Errorf("fmt: %s: %w", vt.displayPath, err)
			}
		}
	}

	if opts.Check && anyChanged {
		return ErrUnformatted
	}
	return nil
}

func displayRelPath(absWorkDir, absTarget, fallback string) string {
	if rel, err := filepath.Rel(absWorkDir, absTarget); err == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(fallback)
}

func collectCacheRoots(explicitCacheDir string) []string {
	var roots []string
	seen := make(map[string]bool)
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			clean := filepath.Clean(abs)
			if !seen[clean] {
				seen[clean] = true
				roots = append(roots, clean)
			}
		}
	}
	add(explicitCacheDir)
	add(os.Getenv("PBCACHE"))
	if explicitCacheDir == "" {
		if ms, err := config.LoadMachineSettingsWithEnv(runtime.GOOS, os.Getenv); err == nil {
			if rs, rErr := ms.Resolve(config.KeyCache, "", false); rErr == nil && rs.Value != "" {
				add(rs.Value)
			}
		}
	}
	if def, err := config.DefaultCacheDir(runtime.GOOS, os.Getenv); err == nil {
		add(def)
	}
	return roots
}

func isInsideCacheTree(absFile string, cacheRoots []string) bool {
	for cur := filepath.Dir(filepath.Clean(absFile)); ; {
		base := filepath.Base(cur)
		if base == "@v" || isCacheDirectory(cur, cacheRoots) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func isCacheDirectory(dir string, cacheRoots []string) bool {
	cleanDir := filepath.Clean(dir)
	var dirInfo fs.FileInfo
	for _, root := range cacheRoots {
		if cleanDir == root || strings.HasPrefix(cleanDir, root+string(filepath.Separator)) {
			return true
		}
		if dirInfo == nil {
			dirInfo, _ = os.Stat(cleanDir)
		}
		if dirInfo != nil {
			if rootInfo, err := os.Stat(root); err == nil && os.SameFile(dirInfo, rootInfo) {
				return true
			}
		}
	}
	if strings.HasSuffix(cleanDir, ".dir") && filepath.Base(filepath.Dir(cleanDir)) == "@v" {
		return true
	}
	return false
}

func writeAtomicPreservingMode(destPath string, perm fs.FileMode, data []byte) error {
	info, err := os.Lstat(destPath)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlink, destPath)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", destPath)
	}

	parentDir := filepath.Dir(destPath)
	f, err := os.CreateTemp(parentDir, ".pb-fmt-*.tmp")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	_, wErr := f.Write(data)
	cErr := f.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpName)
		return errors.Join(wErr, cErr)
	}
	if err := os.Chmod(tmpName, perm); err != nil && runtime.GOOS != "windows" {
		_ = os.Remove(tmpName)
		return err
	}

	infoAfter, err := os.Lstat(destPath)
	if err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if infoAfter.Mode()&fs.ModeSymlink != 0 {
		_ = os.Remove(tmpName)
		return fmt.Errorf("%w: %s", ErrSymlink, destPath)
	}

	if err := os.Rename(tmpName, destPath); err != nil {
		if runtime.GOOS == "windows" {
			_ = os.Remove(destPath)
			if rErr := os.Rename(tmpName, destPath); rErr == nil {
				return nil
			}
		}
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
