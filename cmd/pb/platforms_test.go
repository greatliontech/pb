package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/greatliontech/stipulator/stipulate/structural"
)

// TestPlatformPureGoAndForbiddenDependencies proves `REQ-cli-platform-pure-go`:
//   - Zero direct or transitive production imports of `protocompile`, `go-git`, `go-billy`, FUSE/ProjFS/FSKit/`ocifs/mount`,
//     `gitprov`, `sigstore`, or cloud KMS SDKs (`structural.NoImport`).
//   - `CGO_ENABLED=0` pure-Go compilation closure across all six supported target platforms
//     (`{linux, darwin, windows} × {amd64, arm64}`) with zero cgo files and zero build-constraint gaps.
func TestPlatformPureGoAndForbiddenDependencies(t *testing.T) {
	forbidden := []string{
		"github.com/bufbuild/protocompile",
		"github.com/bufbuild/protocompile/...",
		"github.com/go-git/...",
		"github.com/go-billy/...",
		"github.com/hanwen/go-fuse/...",
		"github.com/greatliontech/projfs-go/...",
		"github.com/greatliontech/fskit-go/...",
		"github.com/greatliontech/ocifs/mount/...",
		"github.com/greatliontech/gitprov/...",
		"github.com/sigstore/...",
		"cloud.google.com/...",
		"github.com/aws/...",
		"github.com/Azure/...",
		"net/http/httptest",
		"testing",
		"testing/...",
		"github.com/google/go-containerregistry/pkg/registry",
	}

	structural.NoImport(t, "github.com/greatliontech/pb/...", forbidden...)

	goCacheBytes, err := exec.Command("go", "env", "GOCACHE").Output()
	if err != nil {
		t.Fatalf("go env GOCACHE: %v", err)
	}
	goCache := strings.TrimSpace(string(goCacheBytes))

	// Verify none of pb's own packages contain cgo files even when CGO_ENABLED=1.
	own := exec.Command("go", "list", "-f", "{{.ImportPath}}|{{.CgoFiles}}", "./...")
	own.Dir = "../.."
	own.Env = append(own.Environ(), "CGO_ENABLED=1", "GOCACHE="+goCache)
	out, err := own.Output()
	if err != nil {
		t.Fatalf("go list ./...: %v", err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if path, cgo, _ := strings.Cut(line, "|"); cgo != "[]" {
			t.Errorf("%s carries cgo files %s", path, cgo)
		}
	}

	// Verify all 6 target platforms resolve `./cmd/pb` cleanly under CGO_ENABLED=0 with zero forbidden packages.
	forbiddenPrefixes := []string{
		"github.com/bufbuild/protocompile",
		"github.com/go-git/",
		"github.com/go-billy/",
		"github.com/hanwen/go-fuse/",
		"github.com/greatliontech/projfs-go",
		"github.com/greatliontech/fskit-go",
		"github.com/greatliontech/ocifs/mount",
		"github.com/greatliontech/gitprov",
		"github.com/sigstore/",
		"cloud.google.com/",
		"github.com/aws/",
		"github.com/Azure/",
		"net/http/httptest",
		"testing",
		"github.com/google/go-containerregistry/pkg/registry",
	}

	for _, platform := range []string{
		"linux/amd64", "linux/arm64",
		"darwin/amd64", "darwin/arm64",
		"windows/amd64", "windows/arm64",
	} {
		goos, goarch, _ := strings.Cut(platform, "/")
		cmd := exec.Command("go", "list", "-deps", "-e", "-f", "{{.ImportPath}}|{{.CgoFiles}}|{{if .Error}}{{.Error.Err}}{{end}}", "./cmd/pb")
		cmd.Dir = "../.."
		cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch, "GOCACHE="+goCache)
		platOut, pErr := cmd.Output()
		if pErr != nil {
			t.Fatalf("%s: go list -deps ./cmd/pb: %v", platform, pErr)
		}
		for line := range strings.SplitSeq(strings.TrimSpace(string(platOut)), "\n") {
			pkgPath, rest, _ := strings.Cut(line, "|")
			cgo, errText, _ := strings.Cut(rest, "|")
			if cgo != "[]" {
				t.Errorf("%s: %s carries cgo files %s", platform, pkgPath, cgo)
			}
			if errText != "" {
				t.Errorf("%s: %s: %s", platform, pkgPath, errText)
			}
			for _, fp := range forbiddenPrefixes {
				if pkgPath == fp || strings.HasPrefix(pkgPath, fp) {
					t.Errorf("%s: forbidden transitive dependency %s in ./cmd/pb closure", platform, pkgPath)
				}
			}
		}
	}
}
