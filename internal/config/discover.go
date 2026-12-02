package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// File names at project and workspace roots.
const (
	ManifestFileName = "pb.yaml"
	WorkFileName     = "pb.work"
	LockFileName     = "pb.lock"
)

// ProjectMode distinguishes standalone `pb.yaml` roots from `pb.work` workspaces.
type ProjectMode uint8

// Supported ProjectMode values.
const (
	ModeStandalone ProjectMode = iota + 1
	ModeWorkspace
)

// ProjectLayout describes the discovered resolution root and active member(s) (`REQ-cfg-discovery`).
type ProjectLayout struct {
	Mode           ProjectMode
	RootDir        string // directory containing pb.work (ModeWorkspace) or pb.yaml (ModeStandalone)
	LockPath       string // <RootDir>/pb.lock
	ActiveMember   string // "." at workspace root, or the enclosing use-member directory
	Work           *WorkFile
	RootManifest   *Manifest        // set in ModeStandalone
	Members        []MemberManifest // populated in ModeWorkspace in `use` declaration order
	EffectiveTrust *TrustConfig
}

// ReadRegularFileFunc reads a regular file at `absPath`, reporting `(nil, false, true, nil)`
// for symbolic links (`120000`) and `(nil, false, false, nil)` when absent or a directory.
type ReadRegularFileFunc func(absPath string) (data []byte, exists bool, isSymlink bool, err error)

func osReadRegularFile(absPath string) ([]byte, bool, bool, error) {
	info, err := os.Lstat(absPath)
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
		return nil, false, false, fmt.Errorf("%s is not a regular file", absPath)
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, false, false, err
	}
	return raw, true, false, nil
}

// Discover walks upward from startDir on disk to locate the governing workspace (`pb.work`)
// or standalone manifest (`pb.yaml`) per `REQ-cfg-discovery`.
func Discover(startDir string) (*ProjectLayout, error) {
	layout, found, err := DiscoverWithReader(startDir, osReadRegularFile)
	if err != nil {
		return nil, err
	}
	if !found {
		absStart, _ := filepath.Abs(startDir)
		return nil, fmt.Errorf("%w: no %s or %s found in %s or any parent directory", ErrDiscovery, WorkFileName, ManifestFileName, absStart)
	}
	return layout, nil
}

// DiscoverWithReader performs upward project discovery (`REQ-cfg-discovery`) using `readFile`.
// It returns `(nil, false, nil)` ONLY when neither `pb.work` nor `pb.yaml` exists in `startDir` or any ancestor.
func DiscoverWithReader(startDir string, readFile ReadRegularFileFunc) (*ProjectLayout, bool, error) {
	if readFile == nil {
		readFile = osReadRegularFile
	}
	absStart, err := filepath.Abs(startDir)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrDiscovery, err)
	}
	absStart, err = EvalExistingPath(absStart)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrDiscovery, err)
	}

	// First scan all ancestors for the nearest `pb.work`.
	var nearestManifestDir string
	for dir := absStart; ; {
		workPath := filepath.Join(dir, WorkFileName)
		workBytes, workExists, workSym, rErr := readFile(workPath)
		if rErr != nil {
			return nil, true, fmt.Errorf("%w: reading %s: %v", ErrDiscovery, workPath, rErr)
		}
		if workSym {
			return nil, true, fmt.Errorf("%w: %s must be a regular file, not a symbolic link", ErrDiscovery, workPath)
		}
		if workExists {
			layout, lErr := loadWorkspaceLayout(dir, absStart, workBytes, readFile)
			return layout, true, lErr
		}

		if nearestManifestDir == "" {
			manifestPath := filepath.Join(dir, ManifestFileName)
			_, mExists, mSym, mErr := readFile(manifestPath)
			if mErr != nil {
				return nil, true, fmt.Errorf("%w: reading %s: %v", ErrDiscovery, manifestPath, mErr)
			}
			if mSym {
				return nil, true, fmt.Errorf("%w: %s must be a regular file, not a symbolic link", ErrDiscovery, manifestPath)
			}
			if mExists {
				nearestManifestDir = dir
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	if nearestManifestDir == "" {
		return nil, false, nil
	}
	layout, err := loadStandaloneLayout(nearestManifestDir, readFile)
	return layout, true, err
}

func loadStandaloneLayout(rootDir string, readFile ReadRegularFileFunc) (*ProjectLayout, error) {
	manifestPath := filepath.Join(rootDir, ManifestFileName)
	manifestBytes, exists, isSym, err := readFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s: %v", ErrDiscovery, manifestPath, err)
	}
	if isSym {
		return nil, fmt.Errorf("%w: %s must be a regular file, not a symbolic link", ErrDiscovery, manifestPath)
	}
	if !exists {
		return nil, fmt.Errorf("%w: missing readable %s in %s", ErrDiscovery, ManifestFileName, rootDir)
	}
	m, err := ParseManifest(manifestBytes)
	if err != nil {
		return nil, err
	}
	tc := m.Trust
	if tc == nil {
		tc = &TrustConfig{Posture: PostureAllowUnsigned}
	}
	return &ProjectLayout{
		Mode:           ModeStandalone,
		RootDir:        rootDir,
		LockPath:       filepath.Join(rootDir, LockFileName),
		ActiveMember:   ".",
		RootManifest:   m,
		EffectiveTrust: tc,
	}, nil
}

func loadWorkspaceLayout(workRoot, startDir string, workBytes []byte, readFile ReadRegularFileFunc) (*ProjectLayout, error) {
	wf, err := ParseWork(workBytes)
	if err != nil {
		return nil, err
	}

	// REQ-cfg-discovery: a directory holding both pb.work and pb.yaml is valid
	// only when "." appears in pb.work's use list.
	rootManifestPath := filepath.Join(workRoot, ManifestFileName)
	_, rootHasManifest, rootManifestSym, err := readFile(rootManifestPath)
	if err != nil {
		return nil, fmt.Errorf("%w: stat %s: %v", ErrDiscovery, rootManifestPath, err)
	}
	if rootManifestSym {
		return nil, fmt.Errorf("%w: %s must be a regular file, not a symbolic link", ErrDiscovery, rootManifestPath)
	}
	if rootHasManifest && !slices.Contains(wf.Use, ".") {
		return nil, fmt.Errorf("%w: %s holds both %s and %s, so '.' must be listed in %s use", ErrDiscovery, workRoot, WorkFileName, ManifestFileName, WorkFileName)
	}

	members := make([]MemberManifest, 0, len(wf.Use))
	for _, useDir := range wf.Use {
		memberDir := filepath.Join(workRoot, filepath.FromSlash(useDir))
		if useDir != "." {
			// Member directories cannot carry their own pb.lock (`REQ-cfg-lock-schema`).
			memberLock := filepath.Join(memberDir, LockFileName)
			_, hasLock, lockSym, lErr := readFile(memberLock)
			if lErr != nil {
				return nil, fmt.Errorf("%w: stat %s: %v", ErrDiscovery, memberLock, lErr)
			}
			if hasLock || lockSym {
				return nil, fmt.Errorf("%w: workspace member %q must not contain %s (only workspace root %s holds %s)", ErrDiscovery, useDir, LockFileName, workRoot, LockFileName)
			}
		}
		mPath := filepath.Join(memberDir, ManifestFileName)
		mb, mExists, mSym, mErr := readFile(mPath)
		if mErr != nil {
			return nil, fmt.Errorf("%w: workspace member %q missing readable %s: %v", ErrDiscovery, useDir, ManifestFileName, mErr)
		}
		if mSym {
			return nil, fmt.Errorf("%w: %s must be a regular file, not a symbolic link", ErrDiscovery, mPath)
		}
		if !mExists {
			return nil, fmt.Errorf("%w: workspace member %q missing readable %s", ErrDiscovery, useDir, ManifestFileName)
		}
		m, pErr := ParseManifest(mb)
		if pErr != nil {
			return nil, fmt.Errorf("member %s: %w", useDir, pErr)
		}
		members = append(members, MemberManifest{UseDir: useDir, Manifest: m})
	}

	// Determine active member when startDir is below workRoot.
	rel, err := filepath.Rel(workRoot, startDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDiscovery, err)
	}
	relSlash := filepath.ToSlash(rel)
	active := "."
	if relSlash != "." {
		// Pick the longest matching `use` member containing startDir (`"."` matches only if no narrower member matches).
		bestLen := -1
		for _, useDir := range wf.Use {
			if useDir == "." {
				continue
			}
			if relSlash == useDir || strings.HasPrefix(relSlash, useDir+"/") {
				if len(useDir) > bestLen {
					bestLen = len(useDir)
					active = useDir
				}
			}
		}
		activeDir := workRoot
		if bestLen >= 0 {
			activeDir = filepath.Join(workRoot, filepath.FromSlash(active))
		}
		// Reject any unlisted nested `pb.yaml` between startDir and activeDir (`REQ-cfg-discovery`).
		for cur := startDir; cur != activeDir; cur = filepath.Dir(cur) {
			manifestPath := filepath.Join(cur, ManifestFileName)
			_, hasM, mSym, mErr := readFile(manifestPath)
			if mErr != nil {
				return nil, fmt.Errorf("%w: stat %s: %v", ErrDiscovery, manifestPath, mErr)
			}
			if hasM || mSym {
				unlistedRel, _ := filepath.Rel(workRoot, cur)
				return nil, fmt.Errorf("%w: module directory %q lies beneath %s at %s but is not listed in use", ErrDiscovery, filepath.ToSlash(unlistedRel), WorkFileName, workRoot)
			}
		}
		if bestLen < 0 {
			if !slices.Contains(wf.Use, ".") {
				return nil, fmt.Errorf("%w: directory %q is beneath %s at %s but outside every declared use member", ErrDiscovery, relSlash, WorkFileName, workRoot)
			}
			active = "."
		}
	}

	trust, err := resolveWorkspaceTrust(wf, members)
	if err != nil {
		return nil, err
	}
	return &ProjectLayout{
		Mode:           ModeWorkspace,
		RootDir:        workRoot,
		LockPath:       filepath.Join(workRoot, LockFileName),
		ActiveMember:   active,
		Work:           wf,
		Members:        members,
		EffectiveTrust: trust,
	}, nil
}

// EvalExistingPath resolves symlinks along the deepest existing ancestor of `p`,
// returning a clean path while preserving non-existent trailing path segments.
func EvalExistingPath(p string) (string, error) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// CanonicalFilePath resolves `p` to a clean absolute path with symlinked parent
// directories evaluated while leaving the final path component unfollowed so leaf
// symlinks remain observable via `os.Lstat`.
func CanonicalFilePath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("file path must not be empty")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs, nil
	}
	resolvedParent, err := EvalExistingPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(abs)), nil
}

// IsPathInsideOrEqual reports whether cleaned host path `child` equals `parent`
// or lies strictly beneath `parent` (including when `parent` is a filesystem root).
func IsPathInsideOrEqual(child, parent string) bool {
	if child == "" || parent == "" {
		return false
	}
	if child == parent {
		return true
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(parent, sep) {
		return strings.HasPrefix(child, parent)
	}
	return strings.HasPrefix(child, parent+sep)
}
