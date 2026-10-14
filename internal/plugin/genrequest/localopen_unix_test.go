//go:build linux || darwin

package genrequest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLocalFilesFIFOReplacement(t *testing.T) {
	if mode := os.Getenv("PB_SOURCE_FIFO_CHILD"); mode != "" {
		dir := os.Getenv("PB_SOURCE_FIFO_DIR")
		name := filepath.Join(dir, "member")
		if err := os.WriteFile(name, []byte("ordinary"), 0600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(name, 0600); err != nil {
			t.Fatal(err)
		}
		var root *os.Root
		if mode == "source" {
			root, err = os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			name = "member"
		}
		file, err := openLocalRead(root, name)
		if err != nil {
			t.Fatal(err)
		}
		if data, err := readMemberFile(file, info); err == nil || data != nil {
			t.Fatalf("FIFO admitted: %q %v", data, err)
		}
		if _, err := file.Stat(); err == nil {
			t.Fatal("rejected FIFO handle leaked")
		}
		return
	}
	for _, mode := range []string{"source", "descriptor"} {
		t.Run(mode, func(t *testing.T) {
			// The parent owns the deadline and fixture cleanup. A blocking-open
			// regression is killed and reaped without a writer or leaked goroutine.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLocalFilesFIFOReplacement$")
			cmd.Env = append(os.Environ(), "PB_SOURCE_FIFO_CHILD="+mode, "PB_SOURCE_FIFO_DIR="+t.TempDir())
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s FIFO replacement did not reject promptly: %v (deadline: %v)\n%s", mode, err, ctx.Err(), output)
			}
		})
	}
}
