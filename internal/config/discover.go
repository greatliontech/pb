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

// Discover walks upward from startDir to locate the governing workspace (`pb.work`)
// or standalone manifest (`pb.yaml`) per `REQ-cfg-discovery`.
func Discover(startDir string) (*ProjectLayout, error) {
	absStart, err := filepath.Abs(startDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDiscovery, err)
	}
	absStart, err = evalExistingPath(absStart)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDiscovery, err)
	}

	// First scan all ancestors for the nearest `pb.work`.
	var nearestManifestDir string
	for dir := absStart; ; {
		workPath := filepath.Join(dir, WorkFileName)
		if info, err := os.Stat(workPath); err == nil && !info.IsDir() {
			return loadWorkspaceLayout(dir, absStart)
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: stat %s: %v", ErrDiscovery, workPath, err)
		}

		if nearestManifestDir == "" {
			manifestPath := filepath.Join(dir, ManifestFileName)
			if info, err := os.Stat(manifestPath); err == nil && !info.IsDir() {
				nearestManifestDir = dir
			} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("%w: stat %s: %v", ErrDiscovery, manifestPath, err)
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	if nearestManifestDir == "" {
		return nil, fmt.Errorf("%w: no %s or %s found in %s or any parent directory", ErrDiscovery, WorkFileName, ManifestFileName, absStart)
	}
	return loadStandaloneLayout(nearestManifestDir)
}

func loadStandaloneLayout(rootDir string) (*ProjectLayout, error) {
	manifestBytes, err := os.ReadFile(filepath.Join(rootDir, ManifestFileName))
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s: %v", ErrDiscovery, filepath.Join(rootDir, ManifestFileName), err)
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

func loadWorkspaceLayout(workRoot, startDir string) (*ProjectLayout, error) {
	workBytes, err := os.ReadFile(filepath.Join(workRoot, WorkFileName))
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s: %v", ErrDiscovery, filepath.Join(workRoot, WorkFileName), err)
	}
	wf, err := ParseWork(workBytes)
	if err != nil {
		return nil, err
	}

	// REQ-cfg-discovery: a directory holding both pb.work and pb.yaml is valid
	// only when "." appears in pb.work's use list.
	rootManifestPath := filepath.Join(workRoot, ManifestFileName)
	if info, err := os.Stat(rootManifestPath); err == nil && !info.IsDir() {
		if !slices.Contains(wf.Use, ".") {
			return nil, fmt.Errorf("%w: %s holds both %s and %s, so '.' must be listed in %s use", ErrDiscovery, workRoot, WorkFileName, ManifestFileName, WorkFileName)
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: stat %s: %v", ErrDiscovery, rootManifestPath, err)
	}

	members := make([]MemberManifest, 0, len(wf.Use))
	for _, useDir := range wf.Use {
		memberDir := filepath.Join(workRoot, filepath.FromSlash(useDir))
		if useDir != "." {
			// Member directories cannot carry their own pb.lock (`REQ-cfg-lock-schema`).
			memberLock := filepath.Join(memberDir, LockFileName)
			if info, err := os.Stat(memberLock); err == nil && !info.IsDir() {
				return nil, fmt.Errorf("%w: workspace member %q must not contain %s (only workspace root %s holds %s)", ErrDiscovery, useDir, LockFileName, workRoot, LockFileName)
			}
		}
		mb, err := os.ReadFile(filepath.Join(memberDir, ManifestFileName))
		if err != nil {
			return nil, fmt.Errorf("%w: workspace member %q missing readable %s: %v", ErrDiscovery, useDir, ManifestFileName, err)
		}
		m, err := ParseManifest(mb)
		if err != nil {
			return nil, fmt.Errorf("member %s: %w", useDir, err)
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
			if info, err := os.Stat(manifestPath); err == nil && !info.IsDir() {
				unlistedRel, _ := filepath.Rel(workRoot, cur)
				return nil, fmt.Errorf("%w: module directory %q lies beneath %s at %s but is not listed in use", ErrDiscovery, filepath.ToSlash(unlistedRel), WorkFileName, workRoot)
			} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("%w: stat %s: %v", ErrDiscovery, manifestPath, err)
			}
		}
		if bestLen < 0 {
			if !slices.Contains(wf.Use, ".") {
				return nil, fmt.Errorf("%w: directory %q is beneath %s at %s but outside every declared use member", ErrDiscovery, relSlash, WorkFileName, workRoot)
			}
			active = "."
		}
	}

	trust, err := ResolveWorkspaceTrust(wf, members)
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

func evalExistingPath(p string) (string, error) {
	resolved, err := filepath.EvalSymlinks(p)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return p, nil
	}
	// Resolve symlinks on the deepest existing ancestor when leaf directories do not exist yet.
	var suffix []string
	cur := p
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return p, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if anc, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(suffix)
			return filepath.Join(append([]string{anc}, suffix...)...), nil
		}
	}
}
