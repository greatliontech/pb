//go:build unix

package gen

import (
	"bytes"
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

func TestCheckDiskHandlesNonRegularStaleFIFOInCleanDir(t *testing.T) {
	t.Parallel()

	// 1. Inside `clean: true`, non-regular FIFO entries MUST be flagged as binary drifts without opening/blocking.
	base := t.TempDir()
	genDir := filepath.Join(base, "gen")
	if err := os.MkdirAll(genDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(genDir, "stale.fifo"), 0o600); err != nil {
		t.Fatalf("Mkfifo stale: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(genDir, "out.go"), 0o600); err != nil {
		t.Fatalf("Mkfifo out.go: %v", err)
	}

	st, err := newOutputStaging(
		outputSafetyGuards{BaseDir: base, ResolutionRoots: []string{base}},
		true,
		[]config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "gen", Clean: true}},
	)
	if err != nil {
		t.Fatalf("newOutputStaging: %v", err)
	}
	if err := st.RecordPluginResponse(0, "p", nil, marshalFiles(t, map[string]string{"out.go": "package gen\n"})); err != nil {
		t.Fatal(err)
	}
	drifts, err := st.CheckDisk()
	if err != nil {
		t.Fatalf("CheckDisk with FIFOs in clean dir: %v", err)
	}
	if len(drifts) != 2 ||
		drifts[0].Path != "gen/out.go" || drifts[0].Kind != DriftModified || !drifts[0].Binary ||
		drifts[1].Path != "gen/stale.fifo" || drifts[1].Kind != DriftExtra || !drifts[1].Binary {
		t.Fatalf("unexpected FIFO drifts: %#v", drifts)
	}
	var diffBuf bytes.Buffer
	if err := FormatDriftDiff(&diffBuf, drifts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diffBuf.String(), "Binary files gen/out.go and gen/out.go differ\n") ||
		!strings.Contains(diffBuf.String(), "Binary files gen/stale.fifo and /dev/null differ\n") {
		t.Fatalf("unexpected FIFO diff output:\n%s", diffBuf.String())
	}

	// 2. Inside `clean: false`, a FIFO at the destination path MUST fail closed with `ErrOutput` without blocking.
	baseLoose := t.TempDir()
	looseDir := filepath.Join(baseLoose, "loose")
	if err := os.MkdirAll(looseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(looseDir, "out.go"), 0o600); err != nil {
		t.Fatalf("Mkfifo loose: %v", err)
	}
	stLoose, err := newOutputStaging(
		outputSafetyGuards{BaseDir: baseLoose, ResolutionRoots: []string{baseLoose}},
		false,
		[]config.PluginSpec{{Ref: "ghcr.io/a/b:v1", Out: "loose", Clean: false}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := stLoose.RecordPluginResponse(0, "p", nil, marshalFiles(t, map[string]string{"out.go": "package loose\n"})); err != nil {
		t.Fatal(err)
	}
	if _, err := stLoose.CheckDisk(); !errors.Is(err, ErrOutput) || !strings.Contains(err.Error(), "non-regular entry") {
		t.Fatalf("loose FIFO CheckDisk: got %v, want ErrOutput citing non-regular entry", err)
	}
}
