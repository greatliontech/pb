//go:build unix

package gen

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/greatliontech/pb/internal/config"
)

func TestCleanRejectsNonRegularFIFOGitMetadata(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	genDir := filepath.Join(base, "gen")
	if err := os.MkdirAll(genDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(genDir, ".gitignore")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	guards := outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}}
	if _, err := newOutputStaging(guards, true, []config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}}); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "contains non-regular Git metadata entry") {
		t.Fatalf("expected ErrOutput citing non-regular Git metadata entry on FIFO .gitignore inside clean dir, got %v", err)
	}
}
