//go:build linux || darwin

package genrequest

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCapturedSpecialFiles(t *testing.T) {
	if os.Getenv("PB_CAPTURE_SPECIAL_CHILD") != "1" {
		// The parent owns cleanup and a process deadline. No writer opens the
		// FIFO: even a blocking-open regression is killed and reaped safely.
		dir, err := os.MkdirTemp("", "pb-special-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCapturedSpecialFiles$")
		cmd.Env = append(os.Environ(), "PB_CAPTURE_SPECIAL_CHILD=1", "PB_CAPTURE_SPECIAL_DIR="+dir)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("special-file capture failed: %v (deadline: %v)\n%s", err, ctx.Err(), output)
		}
		return
	}
	dir := os.Getenv("PB_CAPTURE_SPECIAL_DIR")
	putLocal(t, dir, "pb.yaml", "module: example.com/main\n")
	names := []string{"pipe.inc", "pipe.proto", "socket.inc", "socket.proto"}
	for _, name := range names {
		if strings.HasPrefix(name, "pipe") {
			if err := syscall.Mkfifo(filepath.Join(dir, name), 0600); err != nil {
				t.Fatal(err)
			}
		} else {
			listener, err := net.Listen("unix", filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
		}
	}
	jobs := map[string]SourceJob{"job": {}}
	for _, required := range append([]string{""}, names...) {
		text := `syntax="proto3";`
		if required != "" {
			text += ` import "` + required + `";`
		}
		putLocal(t, dir, "a.proto", text)
		tree := captureFixtureModule(t, dir)
		for _, source := range tree.Sources {
			if slices.Contains(names, source.Path) {
				t.Fatalf("special member captured: %q", source.Path)
			}
		}
		c := LocalModuleContext{Identity: "native", Main: []string{tree.Directory}, Trees: []ModuleTree{tree}}
		module, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "native", Module: "example.com/main"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		loose, err := CaptureLocalFiles(t.Context(), dir, []LocalFileInput{{Source: "a.proto"}}, nil)
		if err != nil {
			t.Fatalf("unrelated special file poisoned loose capture: %v", err)
		}
		for _, mode := range []string{"module", "loose"} {
			t.Run(mode+"/"+required, func(t *testing.T) {
				prepare := module.Prepare
				if mode == "loose" {
					prepare = loose.Prepare
				}
				r, err := prepare(t.Context(), jobs, nil)
				if required == "" {
					if err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"a.proto"}) {
						t.Fatalf("unrelated special file poisoned generation: %v %v", r, err)
					}
				} else if err == nil || r != nil || !strings.Contains(err.Error(), required) || !strings.Contains(err.Error(), "not found") {
					t.Fatalf("required special file did not fail as missing provider: %v %v", r, err)
				}
			})
		}
		if required == "" {
			if _, err := BindLocalModules(t.Context(), []LocalModuleContext{c}, []LocalModuleInput{{Context: "native", Module: "example.com/main", Files: []string{"pipe.proto"}}}, nil); err == nil {
				t.Fatal("special .proto became a module start")
			}
			if _, err := CaptureLocalFiles(t.Context(), dir, []LocalFileInput{{Source: "pipe.proto"}}, nil); err == nil {
				t.Fatal("explicit special source admitted")
			}
		}
	}
}
