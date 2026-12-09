//go:build unix

package main

import (
	"path/filepath"
	"syscall"
	"testing"

	"github.com/spf13/cobra"
)

func TestCompletionDescriptorSetRejectsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "pipe.binpb")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	got := runComplete(t, dir, nil, nil, nil, "convert", "--descriptor-set", fifoPath, "--type", "")
	if len(got.values) != 0 || got.directive != cobra.ShellCompDirectiveNoFileComp {
		t.Fatalf("FIFO --descriptor-set completion: got %v (%v), want empty NoFileComp", got.values, got.directive)
	}
}
