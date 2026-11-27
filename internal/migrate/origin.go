// Package migrate implements pb's deterministic, zero-heuristic, one-shot Buf
// v1, v1beta1, and v2 configuration migrator (`pb migrate`, docs/specs/migrate.md).
package migrate

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/object"

	"github.com/greatliontech/pb/internal/config"
)

// Sentinel errors returned by `pb migrate` (`REQ-mig-invocation`).
var (
	// ErrNoBufConfig indicates neither `buf.yaml` nor `buf.work.yaml` exists at the target config directory.
	ErrNoBufConfig = errors.New("no buf configuration found")
	// ErrTargetExists indicates a target `pb.yaml`, `pb.work`, or `pb.lock` already exists.
	ErrTargetExists = errors.New("target pb file already exists")
	// ErrNoModulePath indicates `--module` was omitted and no module path could be derived from Git `origin`.
	ErrNoModulePath = errors.New("no module path: pass --module")
	// ErrUnmapped indicates the migration completed with one or more unmapped facts (CLI exit status 1).
	ErrUnmapped = errors.New("some facts went unmapped: see the report")
)

// OriginPath derives the canonical `pb` module path for `dir` from the enclosing Git repository's
// `origin` remote URL and `dir`'s path relative to the repository worktree root via `git-go`
// (`REQ-mig-invocation`).
func OriginPath(ctx context.Context, dir string, getenv func(string) string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	absDir, err := config.EvalExistingPath(dir)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoModulePath, err)
	}

	canonCeil, litCeil := parseGitCeilingDirs(getenv("GIT_CEILING_DIRECTORIES"))
	acrossFS := false
	if v := strings.ToLower(strings.TrimSpace(getenv("GIT_DISCOVERY_ACROSS_FILESYSTEM"))); v == "1" || v == "true" {
		acrossFS = true
	}
	discOpts := git.DefaultDiscoverOptions()
	discOpts.CeilingDirs = canonCeil
	discOpts.LiteralCeilingDirs = litCeil
	discOpts.AcrossFilesystem = acrossFS

	layout, err := git.Discover(ctx, absDir, discOpts)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoModulePath, err)
	}
	if layout.WorktreeRoot == "" {
		return "", fmt.Errorf("%w: bare Git repository has no worktree", ErrNoModulePath)
	}

	wtRoot, err := config.EvalExistingPath(layout.WorktreeRoot)
	if err != nil {
		wtRoot = filepath.Clean(layout.WorktreeRoot)
	}
	rel, err := filepath.Rel(wtRoot, absDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s lies outside Git worktree %s", ErrNoModulePath, absDir, wtRoot)
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == "." {
		relSlash = ""
	}

	store := cfgremote.NewRepositoryConfigStore(cfgremote.RepositoryConfigStoreOptions{
		CommonDir: layout.CommonDir,
		GitDir:    layout.GitDir,
	})
	_, fetchURLs, _, _, _, err := store.ListRemotes(ctx, object.SHA1)
	if err != nil {
		return "", fmt.Errorf("%w: reading Git remotes: %v", ErrNoModulePath, err)
	}
	urls := fetchURLs["origin"]
	if len(urls) == 0 {
		rawURLs, rErr := store.ReadRawRemoteURLs(ctx, "origin", false)
		if rErr != nil {
			return "", fmt.Errorf("%w: reading Git origin remote: %v", ErrNoModulePath, rErr)
		}
		urls = rawURLs
	}
	if len(urls) == 0 {
		return "", fmt.Errorf("%w: Git repository has no origin remote URL", ErrNoModulePath)
	}

	basePath, err := SpellOrigin(urls[0])
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoModulePath, err)
	}
	fullPath := basePath
	if relSlash != "" {
		fullPath = basePath + "/" + relSlash
	}
	if err := config.ValidateModulePath(fullPath); err != nil {
		return "", fmt.Errorf("%w: origin %s: %v", ErrNoModulePath, urls[0], err)
	}
	return fullPath, nil
}

// SpellOrigin converts a Git remote URL (`https://github.com/o/r.git`, `ssh://git@github.com/o/r`,
// or SCP-style `git@github.com:o/r.git`) into a canonical `pb` module path (`github.com/o/r`),
// rejecting ports, query strings, fragments, and invalid module path segments (`REQ-mig-invocation`).
func SpellOrigin(raw string) (string, error) {
	var host, p string
	switch {
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("origin %s: %v", raw, err)
		}
		if u.Port() != "" {
			return "", fmt.Errorf("origin %s: module path cannot carry a port", raw)
		}
		if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
			return "", fmt.Errorf("origin %s: module path cannot carry a query or fragment", raw)
		}
		host, p = u.Hostname(), u.EscapedPath()
	default:
		h, rest, ok := strings.Cut(raw, ":")
		if !ok || strings.Contains(h, "/") {
			return "", fmt.Errorf("origin %s: expected URL or user@host:path", raw)
		}
		if _, after, ok := strings.Cut(h, "@"); ok {
			h = after
		}
		host, p = h, rest
	}
	p = strings.TrimSuffix(strings.Trim(p, "/"), ".git")
	mp := strings.ToLower(host) + "/" + p
	if err := config.ValidateModulePath(mp); err != nil {
		return "", fmt.Errorf("origin %s: %v", raw, err)
	}
	return mp, nil
}

func parseGitCeilingDirs(raw string) (canonical []string, literal []string) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, string(os.PathListSeparator))
	literalMode := false
	for _, p := range parts {
		if p == "" {
			literalMode = true
			continue
		}
		if !filepath.IsAbs(p) {
			continue
		}
		if literalMode {
			literal = append(literal, filepath.Clean(p))
		} else if eval, err := config.EvalExistingPath(p); err == nil {
			canonical = append(canonical, eval)
		} else {
			canonical = append(canonical, filepath.Clean(p))
		}
	}
	return canonical, literal
}
