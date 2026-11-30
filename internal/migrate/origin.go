// Package migrate implements pb's deterministic, zero-heuristic, one-shot Buf
// v1, v1beta1, and v2 configuration migrator (`pb migrate`, docs/specs/migrate.md).
package migrate

import (
	"context"
	"errors"

	"github.com/greatliontech/pb/internal/fetch"
)

// Sentinel errors returned by `pb migrate` (`REQ-mig-invocation`).
var (
	// ErrNoBufConfig indicates neither `buf.yaml` nor `buf.work.yaml` exists at the target config directory.
	ErrNoBufConfig = errors.New("no buf configuration found")
	// ErrTargetExists indicates a target `pb.yaml`, `pb.work`, or `pb.lock` already exists.
	ErrTargetExists = errors.New("target pb file already exists")
	// ErrNoModulePath indicates `--module` was omitted and no module path could be derived from Git `origin`.
	ErrNoModulePath = fetch.ErrNoModulePath
	// ErrUnmapped indicates the migration completed with one or more unmapped facts (CLI exit status 1).
	ErrUnmapped = errors.New("some facts went unmapped: see the report")
)

// OriginPath derives the canonical `pb` module path for `dir` from the enclosing Git repository's
// `origin` remote URL and `dir`'s path relative to the repository worktree root (`REQ-mig-invocation`).
func OriginPath(ctx context.Context, dir string, getenv func(string) string) (string, error) {
	return fetch.OriginPath(ctx, dir, getenv)
}

// SpellOrigin converts a Git remote URL into a canonical `pb` module path (`REQ-mig-invocation`).
func SpellOrigin(raw string) (string, error) {
	return fetch.SpellOrigin(raw)
}
