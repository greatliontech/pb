package schema

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/pbtest"
)

func writeMapToDir(tb pbtest.T, baseDir string, files map[string]string) {
	for rel, content := range files {
		abs := filepath.Join(baseDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			tb.Fatalf("MkdirAll(%s): %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			tb.Fatalf("WriteFile(%s): %v", abs, err)
		}
	}
}

func TestWorldOverlayEquivalenceAndMultiSyntaxBuildRapid(t *testing.T) {
	base := t.TempDir()
	sharedCache, err := fetch.NewCache(filepath.Join(base, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	extPin := pbtest.StoreCachedModule(t, sharedCache, pbtest.ModuleSpec{
		Path:    "example.com/ext/common",
		Version: "v1.0.0",
		Files: map[string]string{
			"ext/v1/tag.proto": "syntax = \"proto3\";\npackage ext.v1;\nmessage ExtTag { string code = 1; }\n",
		},
	})

	iter := 0
	rapid.Check(t, func(rt *rapid.T) {
		iter++
		closure := pbtest.GenProtoClosure(true).Draw(rt, "closure")
		mode := rapid.SampledFrom([]WorldMode{ModeManifestFree, ModeStandalone, ModeWorkspace}).Draw(rt, "mode")
		rootSub := "."
		if mode != ModeManifestFree && rapid.Bool().Draw(rt, "useProtoRoot") {
			rootSub = "proto"
		}
		useExtDep := mode != ModeManifestFree && rapid.Bool().Draw(rt, "useExtDep")

		diskDir := filepath.Join(base, "disk", "run_"+itoaSmall(iter))
		refDir := filepath.Join(base, "ref", "run_"+itoaSmall(iter))
		if err := os.MkdirAll(diskDir, 0o755); err != nil {
			rt.Fatal(err)
		}
		if err := os.MkdirAll(refDir, 0o755); err != nil {
			rt.Fatal(err)
		}

		// Construct initial disk file map and post-overlay effective file map!
		diskFiles := make(map[string]string)
		effectiveFiles := make(map[string]string)

		prefix := ""
		switch mode {
		case ModeStandalone:
			if rootSub != "." {
				prefix = rootSub + "/"
			}
			m := &config.Manifest{
				Module: "github.com/acme/primary",
				Root:   rootSub,
			}
			if useExtDep {
				m.Deps = map[string]string{"example.com/ext/common": "v1.0.0"}
			}
			mb, fErr := config.FormatManifest(m)
			if fErr != nil {
				rt.Fatal(fErr)
			}
			diskFiles[config.ManifestFileName] = string(mb)
			effectiveFiles[config.ManifestFileName] = string(mb)
		case ModeWorkspace:
			prefix = "member_a/"
			if rootSub != "." {
				prefix = "member_a/" + rootSub + "/"
			}
			wb, _ := config.FormatWork(&config.WorkFile{Use: []string{"member_a", "member_b"}})
			diskFiles[config.WorkFileName] = string(wb)
			effectiveFiles[config.WorkFileName] = string(wb)

			ma := &config.Manifest{Module: "github.com/acme/member_a", Root: rootSub}
			if useExtDep {
				ma.Deps = map[string]string{"example.com/ext/common": "v1.0.0"}
			}
			mab, _ := config.FormatManifest(ma)
			diskFiles["member_a/pb.yaml"] = string(mab)
			effectiveFiles["member_a/pb.yaml"] = string(mab)

			mb, _ := config.FormatManifest(&config.Manifest{Module: "github.com/acme/member_b", Root: "."})
			diskFiles["member_b/pb.yaml"] = string(mb)
			effectiveFiles["member_b/pb.yaml"] = string(mb)
			diskFiles["member_b/b/v1/peer.proto"] = "syntax = \"proto3\";\npackage b.v1;\nmessage Peer { string name = 1; }\n"
			effectiveFiles["member_b/b/v1/peer.proto"] = diskFiles["member_b/b/v1/peer.proto"]
		}

		for _, f := range closure.Files {
			rel := prefix + f.Path
			src := f.Source
			if useExtDep && f.Path == closure.Files[0].Path && f.Syntax == pbtest.SyntaxProto3 {
				src = strings.Replace(src, "package "+f.Package+";\n", "package "+f.Package+";\nimport \"ext/v1/tag.proto\";\n", 1)
			}
			diskFiles[rel] = src
			effectiveFiles[rel] = src
		}
		// Add an extra disk-only leaf file that overlay may delete or rename!
		staleLeafRel := prefix + "gen/stale_leaf.proto"
		staleLeafSrc := "syntax = \"proto3\";\npackage gen.stale.v1;\nmessage StaleLeaf { int32 x = 1; }\n"
		diskFiles[staleLeafRel] = staleLeafSrc
		effectiveFiles[staleLeafRel] = staleLeafSrc

		writeMapToDir(rt, diskDir, diskFiles)
		if useExtDep {
			pbtest.WriteLockFile(rt, filepath.Join(diskDir, config.LockFileName), extPin)
		}

		ov := NewOverlay()
		// Apply 1..3 overlay mutations (modify existing file, add overlay-only file, delete/rename staleLeafRel)
		if rapid.Bool().Draw(rt, "ovAddNew") {
			newRel := prefix + "gen/overlay_only.proto"
			newSrc := "syntax = \"proto3\";\npackage gen.ov.v1;\nmessage OverlayOnly { string k = 1; }\n"
			var oErr error
			ov, oErr = ov.WithFile(filepath.Join(diskDir, filepath.FromSlash(newRel)), []byte(newSrc))
			if oErr != nil {
				rt.Fatal(oErr)
			}
			effectiveFiles[newRel] = newSrc
		}
		switch rapid.IntRange(0, 2).Draw(rt, "leafOp") {
		case 0: // delete staleLeafRel in overlay
			var oErr error
			ov, oErr = ov.WithDeleted(filepath.Join(diskDir, filepath.FromSlash(staleLeafRel)))
			if oErr != nil {
				rt.Fatal(oErr)
			}
			delete(effectiveFiles, staleLeafRel)
		case 1: // rename staleLeafRel -> renamed_leaf.proto in overlay!
			renRel := prefix + "gen/renamed_leaf.proto"
			var oErr error
			ov, oErr = ov.WithRenamed(
				filepath.Join(diskDir, filepath.FromSlash(staleLeafRel)),
				filepath.Join(diskDir, filepath.FromSlash(renRel)),
			)
			if oErr != nil {
				rt.Fatal(oErr)
			}
			effectiveFiles[renRel] = effectiveFiles[staleLeafRel]
			delete(effectiveFiles, staleLeafRel)
		case 2: // modify then restore via Without!
			tmpOv, oErr := ov.WithDeleted(filepath.Join(diskDir, filepath.FromSlash(staleLeafRel)))
			if oErr != nil {
				rt.Fatal(oErr)
			}
			ov, oErr = tmpOv.Without(filepath.Join(diskDir, filepath.FromSlash(staleLeafRel)))
			if oErr != nil {
				rt.Fatal(oErr)
			}
		}

		// Materialize effectiveFiles cleanly on refDir with nil Overlay!
		writeMapToDir(rt, refDir, effectiveFiles)
		if useExtDep {
			pbtest.WriteLockFile(rt, filepath.Join(refDir, config.LockFileName), extPin)
		}

		mkWorldOpts := func(dir string, overlay *Overlay) WorldOptions {
			wo := WorldOptions{
				WorkingDir: dir,
				Overlay:    overlay,
				Cache:      sharedCache,
				Locked:     useExtDep,
			}
			if mode == ModeManifestFree {
				wo.IncludeDirs = []string{dir}
			}
			return wo
		}

		// 1. Differential ListFiles check: `(diskDir + ov)` MUST match `(refDir + nil)`!
		lfOv, err := ListFiles(rt.Context(), ListFilesOptions{World: mkWorldOpts(diskDir, ov)}, nil)
		if err != nil {
			rt.Fatalf("ListFiles(overlay): %v", err)
		}
		lfRef, err := ListFiles(rt.Context(), ListFilesOptions{World: mkWorldOpts(refDir, nil)}, nil)
		if err != nil {
			rt.Fatalf("ListFiles(ref): %v", err)
		}
		if !slices.Equal(lfOv, lfRef) {
			rt.Fatalf("ListFiles mismatch:\noverlay: %v\nref:     %v", lfOv, lfRef)
		}

		// 2. Differential Build check (`ExcludeImports` x `RetainOptions` + topological order invariant)!
		retainOpts := rapid.Bool().Draw(rt, "retainOpts")
		exclImps := rapid.Bool().Draw(rt, "exclImps")

		var outOv, outRef bytes.Buffer
		fdsOv, err := Build(rt.Context(), BuildOptions{
			World:             mkWorldOpts(diskDir, ov),
			Output:            "-",
			Stdout:            &outOv,
			ExcludeImports:    exclImps,
			ExcludeSourceInfo: true,
			RetainOptions:     retainOpts,
		})
		if err != nil {
			rt.Fatalf("Build(overlay): %v", err)
		}
		fdsRef, err := Build(rt.Context(), BuildOptions{
			World:             mkWorldOpts(refDir, nil),
			Output:            "-",
			Stdout:            &outRef,
			ExcludeImports:    exclImps,
			ExcludeSourceInfo: true,
			RetainOptions:     retainOpts,
		})
		if err != nil {
			rt.Fatalf("Build(ref): %v", err)
		}
		if !bytes.Equal(outOv.Bytes(), outRef.Bytes()) || !proto.Equal(fdsOv, fdsRef) {
			rt.Fatalf("Build output mismatch between (disk+Overlay) and materialized refDir")
		}

		// Verify topological dependency-before-importer order on returned FileDescriptorSet!
		if !exclImps {
			seen := make(map[string]bool, len(fdsOv.GetFile()))
			present := make(map[string]bool, len(fdsOv.GetFile()))
			for _, fd := range fdsOv.GetFile() {
				present[fd.GetName()] = true
			}
			for _, fd := range fdsOv.GetFile() {
				for _, dep := range fd.GetDependency() {
					if present[dep] && !seen[dep] {
						rt.Fatalf("topological order violated: %s appeared before dependency %s", fd.GetName(), dep)
					}
				}
				seen[fd.GetName()] = true
			}
		}

		// 3. `--locked` drift & `OfflineOnly` unpinned invariants when external deps are declared!
		if useExtDep {
			ovMissingLock, _ := ov.WithDeleted(filepath.Join(diskDir, config.LockFileName))
			if _, lErr := LoadWorld(rt.Context(), mkWorldOpts(diskDir, ovMissingLock)); !errors.Is(lErr, fetch.ErrLockedDrift) {
				rt.Fatalf("expected ErrLockedDrift when pb.lock is deleted in overlay under Locked=true, got %v", lErr)
			}

			emptyCache, _ := fetch.NewCache(filepath.Join(diskDir, ".empty_cache"))
			offOpts := mkWorldOpts(diskDir, ovMissingLock)
			offOpts.Locked = false
			offOpts.OfflineOnly = true
			offOpts.Cache = emptyCache
			offWorld, oErr := LoadWorld(rt.Context(), offOpts)
			if oErr != nil {
				rt.Fatalf("OfflineOnly LoadWorld failed unexpectedly: %v", oErr)
			}
			if len(offWorld.Unpinned) == 0 {
				rt.Fatalf("expected non-empty world.Unpinned under OfflineOnly with cold cache, got %+v", maps.Keys(effectiveFiles))
			}
		}
	})
}

func itoaSmall(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + (n % 10))
		n /= 10
	}
	return string(digits[i:])
}
