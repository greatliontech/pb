package oci

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// overrideTempRoot captures extraction on Unix and Windows and checks the
// allocator itself so a cleanup assertion cannot inspect an unused directory.
func overrideTempRoot(t *testing.T) string {
	t.Helper()
	scratch := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, scratch)
	}
	probe, err := os.MkdirTemp("", "pb-override-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(probe) })
	if filepath.Dir(probe) != filepath.Clean(scratch) {
		t.Fatalf("temporary allocation %q is outside cleanup observation root %q", probe, scratch)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	return scratch
}

func TestAcquireOverrideFailureCleanup(t *testing.T) {
	var partial bytes.Buffer
	tw := tar.NewWriter(&partial)
	for _, name := range []string{"blobs/sha256/partial", "../escape"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: 7}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("payload")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		data    []byte
		partial bool
	}{
		{name: "malformed", data: []byte("not a tar archive")},
		{name: "partial extraction", data: partial.Bytes(), partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "override.tar")
			if err := os.WriteFile(source, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.partial {
				// Establish that this fixture writes content before extraction fails.
				dir := t.TempDir()
				if err := untar(ctx, source, dir); err == nil || !strings.Contains(err.Error(), "escapes the layout") {
					t.Fatalf("partial extraction: %v", err)
				}
				if data, err := os.ReadFile(filepath.Join(dir, "blobs/sha256/partial")); err != nil || string(data) != "payload" {
					t.Fatalf("extracted content = %q, error = %v", data, err)
				}
			}
			scratch := overrideTempRoot(t)
			// Loading must fail before any registry or store is needed.
			got, err := new(Acquirer).AcquireOverride(ctx, "example.invalid/plugin:dev", source, Host())
			if got != nil || err == nil || !strings.Contains(err.Error(), "neither an OCI layout archive") {
				t.Fatalf("acquired = %v, error = %v", got, err)
			}
			entries, err := os.ReadDir(scratch)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("failed override left temporary extraction: %v", entries)
			}
			if data, err := os.ReadFile(source); err != nil || !bytes.Equal(data, tc.data) {
				t.Fatalf("source changed: %q, error = %v", data, err)
			}
		})
	}
}
