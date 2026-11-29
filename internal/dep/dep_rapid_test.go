package dep

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/pb/internal/schema"
)

type oracleReq struct {
	path string
	ver  string
}

// computeOracleBuildList computes pure monotonic Russ Cox MVS (`REQ-mod-pure-mvs`):
// expands every reachable `(path, ver)` node from `seeds`, returning `(selectedMaxPerPath, allVisitedNodes)`.
func computeOracleBuildList(u *pbtest.Universe, seeds []oracleReq) (map[string]string, []oracleReq) {
	modIndex := make(map[string]int, len(u.Mods))
	for i, m := range u.Mods {
		modIndex[m.Path] = i
	}
	depMapFor := func(modPath, verStr string) map[string]string {
		i, ok := modIndex[modPath]
		if !ok {
			return nil
		}
		if lr, isLocal := u.LocalReplaced[i]; isLocal {
			return lr.Spec.Deps
		}
		if vr, isVerRep := u.VersionReplaced[i]; isVerRep {
			return vr.Deps
		}
		for _, v := range u.Mods[i].Versions {
			if v.Spec.Version == verStr {
				return v.Spec.Deps
			}
		}
		return nil
	}

	visited := make(map[oracleReq]bool)
	var visitedList []oracleReq
	var queue []oracleReq
	selected := make(map[string]string)
	enqueue := func(r oracleReq) {
		if cur, ok := selected[r.path]; !ok || cmpSemVer(r.ver, cur) > 0 {
			selected[r.path] = r.ver
		}
		if !visited[r] {
			visited[r] = true
			visitedList = append(visitedList, r)
			queue = append(queue, r)
		}
	}
	for _, s := range seeds {
		enqueue(s)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for depPath, depVer := range depMapFor(cur.path, cur.ver) {
			enqueue(oracleReq{path: depPath, ver: depVer})
		}
	}
	return selected, visitedList
}

// computeOracleMinimalDeps computes the exact minimized `deps` map for one owned member
// purely from `(u, initialSelected)` without inspecting `TidyProject`'s output:
//  1. Walks `.proto` import reachability starting from `directModIndices` (plus `peerModIndices`
//     when `importsPeer` is true) across `u.Mods` at `initialSelected` to determine `memberClosure`.
//  2. Starts with every direct external import at `initialSelected` (plus `github.com/acme/peer: v0.1.0`
//     when `importsPeer` is true), then iteratively promotes the lexically first transitive module in
//     `memberClosure` whose implied MVS version is absent or `< initialSelected` until fixed point.
func computeOracleMinimalDeps(
	u *pbtest.Universe,
	directModIndices []int,
	importsPeer bool,
	peerModIndices []int,
	initialSelected map[string]string,
) map[string]string {
	modIdxByPath := make(map[string]int, len(u.Mods))
	for i, m := range u.Mods {
		modIdxByPath[m.Path] = i
	}
	reachable := make(map[int]bool)
	var queue []int
	enqueue := func(i int) {
		if !reachable[i] {
			reachable[i] = true
			queue = append(queue, i)
		}
	}
	for _, idx := range directModIndices {
		enqueue(idx)
	}
	if importsPeer {
		for _, idx := range peerModIndices {
			enqueue(idx)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		var curDeps map[string]string
		if lr, isLocal := u.LocalReplaced[cur]; isLocal {
			curDeps = lr.Spec.Deps
		} else if vr, isVerRep := u.VersionReplaced[cur]; isVerRep {
			curDeps = vr.Deps
		} else {
			selVer := initialSelected[u.Mods[cur].Path]
			for _, mv := range u.Mods[cur].Versions {
				if mv.Spec.Version == selVer {
					curDeps = mv.Spec.Deps
					break
				}
			}
		}
		for depPath := range curDeps {
			if j, ok := modIdxByPath[depPath]; ok {
				enqueue(j)
			}
		}
	}

	out := make(map[string]string)
	inOut := make(map[string]bool)
	var baseSeeds []oracleReq
	for _, idx := range directModIndices {
		mp := u.Mods[idx].Path
		if !inOut[mp] {
			inOut[mp] = true
			v := initialSelected[mp]
			out[mp] = v
			baseSeeds = append(baseSeeds, oracleReq{path: mp, ver: v})
		}
	}
	if importsPeer {
		out["github.com/acme/peer"] = "v0.1.0"
	}

	var closurePaths []string
	for idx := range reachable {
		closurePaths = append(closurePaths, u.Mods[idx].Path)
	}
	slices.Sort(closurePaths)

	for {
		implied, _ := computeOracleBuildList(u, baseSeeds)
		added := false
		for _, p := range closurePaths {
			if inOut[p] {
				continue
			}
			wantV := initialSelected[p]
			gotV, ok := implied[p]
			if !ok || cmpSemVer(wantV, gotV) > 0 {
				inOut[p] = true
				out[p] = wantV
				baseSeeds = append(baseSeeds, oracleReq{path: p, ver: wantV})
				added = true
				break
			}
		}
		if !added {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cmpSemVer(a, b string) int {
	va, _ := mod.ParseVersion(a)
	vb, _ := mod.ParseVersion(b)
	return mod.Compare(va, vb)
}

func TestTidyDifferentialMVSAndReachabilityRapid(t *testing.T) {
	sharedTR, err := fetch.EmbeddedTrustedRoot()
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(rt *rapid.T) {
		u := pbtest.GenUniverse().Draw(rt, "universe")
		proxy := pbtest.NewProxyServer(rt, u.AllProxySpecs()...)
		sb := pbtest.NewSandbox(rt)
		clientOpts := proxy.ClientOptions(rt)

		// Materialize local-directory replacements under `<BaseDir>/vendor/mod<i>` (`../vendor/mod<i>` from `<WorkDir>`)
		// so they never sit inside a standalone `root: .` include root!
		replaceMap := make(map[string]config.ReplaceTarget)
		for idx, lr := range u.LocalReplaced {
			modPath := u.Mods[idx].Path
			absVendor := filepath.Join(sb.BaseDir, "vendor", fmt.Sprintf("mod%d", idx))
			pbtest.WriteFilesIn(rt, absVendor, lr.Spec.Files)
			if !lr.Spec.Synthesized {
				vm := &config.Manifest{
					Module: modPath,
					Root:   lr.Spec.Root,
					Deps:   lr.Spec.Deps,
				}
				vmb, fErr := config.FormatManifest(vm)
				if fErr != nil {
					rt.Fatal(fErr)
				}
				if wErr := os.MkdirAll(absVendor, 0o755); wErr != nil {
					rt.Fatal(wErr)
				}
				if wErr := os.WriteFile(filepath.Join(absVendor, config.ManifestFileName), vmb, 0o644); wErr != nil {
					rt.Fatal(wErr)
				}
			}
			replaceMap[modPath] = config.ReplaceTarget{Dir: "../vendor/" + fmt.Sprintf("mod%d", idx)}
		}
		for idx, vr := range u.VersionReplaced {
			modPath := u.Mods[idx].Path
			replaceMap[modPath] = config.ReplaceTarget{Module: vr.Path, Version: vr.Version}
		}
		if len(replaceMap) == 0 {
			replaceMap = nil
		}

		// Build primary & optional secondary member `.proto` files and initial manifests.
		writeProtoForMember := func(relFile, pkg, msg string, modIndices []int, importPeer bool) {
			var b strings.Builder
			b.WriteString("syntax = \"proto3\";\n")
			fmt.Fprintf(&b, "package %s;\n\n", pkg)
			var imps []string
			var fields []string
			tag := 2
			if importPeer {
				imps = append(imps, `import "peer/v1/peer.proto";`)
				fields = append(fields, fmt.Sprintf("  peer.v1.PeerMsg peer_val = %d;", tag))
				tag++
			}
			for _, mIdx := range modIndices {
				mv := u.Mods[mIdx].Versions[0]
				imps = append(imps, fmt.Sprintf("import %q;", mv.ProtoPath))
				fields = append(fields, fmt.Sprintf("  %s.%s f_%d = %d;", mv.PkgName, mv.MsgName, mIdx, tag))
				tag++
			}
			for _, imp := range imps {
				b.WriteString(imp + "\n")
			}
			if len(imps) > 0 {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "message %s {\n  string id = 1;\n", msg)
			for _, fl := range fields {
				b.WriteString(fl + "\n")
			}
			b.WriteString("}\n")
			sb.WriteFiles(rt, map[string]string{relFile: b.String()})
		}

		// Initial seed versions in `pb.yaml` (lowest version `v1.0.0`, plus any `StaleExtraDeps`!).
		primaryDeps := maps.Clone(u.StaleExtraDeps)
		if primaryDeps == nil && len(u.DirectImports) > 0 {
			primaryDeps = make(map[string]string)
		}
		for _, idx := range u.DirectImports {
			if primaryDeps == nil {
				primaryDeps = make(map[string]string)
			}
			primaryDeps[u.Mods[idx].Path] = u.Mods[idx].Versions[0].Spec.Version
		}
		if u.WorkspaceMode && u.CrossMemberImp {
			if primaryDeps == nil {
				primaryDeps = make(map[string]string)
			}
			primaryDeps["github.com/acme/peer"] = "v0.1.0"
		}
		if len(primaryDeps) == 0 {
			primaryDeps = nil
		}

		var lintCfg *config.LintConfig
		if u.RulesetImport >= 0 {
			rsMod := u.Mods[u.RulesetImport]
			lintCfg = &config.LintConfig{
				Rulesets: []config.RulesetImport{
					{Alias: "ext_rs", Path: rsMod.Path, Version: rsMod.Versions[0].Spec.Version},
				},
			}
		}

		primaryManifestRel := "."
		if u.WorkspaceMode {
			primaryManifestRel = "app"
			sb.WriteWork(rt, ".", &config.WorkFile{
				Use:     []string{"app", "peer"},
				Replace: replaceMap,
			})
			sb.WriteManifest(rt, "app", &config.Manifest{
				Module: "github.com/acme/app",
				Root:   u.RootSubdir,
				Deps:   primaryDeps,
				Lint:   lintCfg,
			})
			secDeps := make(map[string]string)
			for _, idx := range u.SecondaryImps {
				secDeps[u.Mods[idx].Path] = u.Mods[idx].Versions[0].Spec.Version
			}
			if len(secDeps) == 0 {
				secDeps = nil
			}
			sb.WriteManifest(rt, "peer", &config.Manifest{
				Module: "github.com/acme/peer",
				Root:   ".",
				Deps:   secDeps,
			})
			appProtoPrefix := "app/"
			if u.RootSubdir != "." {
				appProtoPrefix = "app/" + u.RootSubdir + "/"
			}
			writeProtoForMember(appProtoPrefix+"app/v1/app.proto", "app.v1", "AppMsg", u.DirectImports, u.CrossMemberImp)
			writeProtoForMember("peer/peer/v1/peer.proto", "peer.v1", "PeerMsg", u.SecondaryImps, false)
		} else {
			sb.WriteManifest(rt, ".", &config.Manifest{
				Module:  "github.com/acme/standalone",
				Root:    u.RootSubdir,
				Deps:    primaryDeps,
				Replace: replaceMap,
				Lint:    lintCfg,
			})
			protoPrefix := ""
			if u.RootSubdir != "." {
				protoPrefix = u.RootSubdir + "/"
			}
			writeProtoForMember(protoPrefix+"app/v1/app.proto", "app.v1", "AppMsg", u.DirectImports, false)
		}

		// Exercise nested `pb.yaml` boundary rules:
		// - Inside an include root (`<IncludeDir>/nested_submod/pb.yaml`), `TidyProject` MUST fail closed with `mod.ErrNestedManifest`!
		// - Outside the include root (e.g. `<ModuleDir>/nested_submod/pb.yaml` when `RootSubdir == "proto"`, or `<WorkDir>/unlisted_member/pb.yaml` in `pb.work`),
		//   `TidyProject` MUST ignore it cleanly even if it contains broken `.proto` syntax/imports!
		if u.NestedBoundary {
			insideIncludeDir := "nested_inside_inc"
			if u.WorkspaceMode {
				if u.RootSubdir != "." {
					insideIncludeDir = "app/" + u.RootSubdir + "/nested_inside_inc"
				} else {
					insideIncludeDir = "app/nested_inside_inc"
				}
			} else if u.RootSubdir != "." {
				insideIncludeDir = u.RootSubdir + "/nested_inside_inc"
			}
			sb.WriteFiles(rt, map[string]string{
				insideIncludeDir + "/pb.yaml": "module: github.com/acme/illegal_nested\n",
			})
			if _, nErr := TidyProject(rt.Context(), TidyOptions{
				WorkingDir:    sb.WorkDir,
				Cache:         sb.Cache,
				CacheDir:      sb.CacheDir,
				ClientOptions: clientOpts,
				TrustedRoot:   sharedTR,
				Getenv:        sb.Getenv,
			}); !errors.Is(nErr, mod.ErrNestedManifest) {
				rt.Fatalf("expected mod.ErrNestedManifest for %s/pb.yaml, got %v", insideIncludeDir, nErr)
			}
			if rErr := os.RemoveAll(sb.Path(insideIncludeDir)); rErr != nil {
				rt.Fatal(rErr)
			}

			// Now place an ignored non-member `pb.yaml` outside all owned include roots when layout permits (`pb.work` or `root: proto`).
			if u.WorkspaceMode || u.RootSubdir != "." {
				outsideIncDir := "ignored_submod"
				sb.WriteFiles(rt, map[string]string{
					outsideIncDir + "/pb.yaml":      "module: github.com/acme/nested_ignored\n",
					outsideIncDir + "/broken.proto": "syntax = \"proto3\";\npackage ignored.v1;\nimport \"nonexistent/ghost.proto\";\nmessage Ignored {}\n",
				})
			}
		}

		// 1. Run TidyProject!
		lf1, err := TidyProject(rt.Context(), TidyOptions{
			WorkingDir:    sb.WorkDir,
			Cache:         sb.Cache,
			CacheDir:      sb.CacheDir,
			ClientOptions: clientOpts,
			TrustedRoot:   sharedTR,
			Getenv:        sb.Getenv,
		})
		if err != nil {
			rt.Fatalf("TidyProject failed: %v", err)
		}

		// 2. Independent Two-Phase MVS + .proto Reachability Reference Oracle:
		//    Phase 1: MVS over all initial declared deps across owned manifests (`initialSelected`),
		//    Phase 2: BFS reachability from owned `.proto` imports across `u.Mods` at `initialSelected`
		//    (preserving MVS-selected versions for reachable modules while pruning unreachable modules!).
		initialSeeds := make([]oracleReq, 0, len(primaryDeps)+len(u.SecondaryImps))
		for k, v := range primaryDeps {
			if k != "github.com/acme/peer" {
				initialSeeds = append(initialSeeds, oracleReq{path: k, ver: v})
			}
		}
		if u.WorkspaceMode {
			for _, idx := range u.SecondaryImps {
				initialSeeds = append(initialSeeds, oracleReq{
					path: u.Mods[idx].Path,
					ver:  u.Mods[idx].Versions[0].Spec.Version,
				})
			}
		}
		initialSelected, _ := computeOracleBuildList(u, initialSeeds)

		// Compute `.proto`-reachable external module indices via BFS over `u.Mods` (in GenUniverse,
		// every edge in `Deps` of a version corresponds 1:1 to an `import` in that version's `item.proto`!).
		modIdxByPath := make(map[string]int, len(u.Mods))
		for i, m := range u.Mods {
			modIdxByPath[m.Path] = i
		}
		reachableIdx := make(map[int]bool)
		var bfsQueue []int
		enqueueIdx := func(i int) {
			if !reachableIdx[i] {
				reachableIdx[i] = true
				bfsQueue = append(bfsQueue, i)
			}
		}
		for _, idx := range u.DirectImports {
			enqueueIdx(idx)
		}
		if u.WorkspaceMode {
			for _, idx := range u.SecondaryImps {
				enqueueIdx(idx)
			}
		}
		for len(bfsQueue) > 0 {
			cur := bfsQueue[0]
			bfsQueue = bfsQueue[1:]
			var curDeps map[string]string
			if lr, isLocal := u.LocalReplaced[cur]; isLocal {
				curDeps = lr.Spec.Deps
			} else if vr, isVerRep := u.VersionReplaced[cur]; isVerRep {
				curDeps = vr.Deps
			} else {
				selVer := initialSelected[u.Mods[cur].Path]
				for _, mv := range u.Mods[cur].Versions {
					if mv.Spec.Version == selVer {
						curDeps = mv.Spec.Deps
						break
					}
				}
			}
			for depModPath := range curDeps {
				if j, ok := modIdxByPath[depModPath]; ok {
					enqueueIdx(j)
				}
			}
		}

		// Compute expected minimized `Deps` for each owned member purely from `(u, initialSelected)`
		// (NEVER reading `TidyProject`'s mutated `pb.yaml` into the oracle!), assert exact `maps.Equal`
		// against on-disk manifests, and derive `finalRootSeeds` strictly from the oracle's expected `Deps`!
		wantPrimaryDeps := computeOracleMinimalDeps(
			u,
			u.DirectImports,
			u.WorkspaceMode && u.CrossMemberImp,
			u.SecondaryImps,
			initialSelected,
		)
		tidiedPrimary, primaryBytes1 := sb.ReadManifest(rt, primaryManifestRel)
		if !maps.Equal(tidiedPrimary.Deps, wantPrimaryDeps) {
			rt.Fatalf("primary manifest Deps mismatch against independent MinimalDeps oracle:\ngot:  %v\nwant: %v",
				tidiedPrimary.Deps, wantPrimaryDeps)
		}

		finalRootSeeds := make([]oracleReq, 0, len(wantPrimaryDeps)+len(u.SecondaryImps))
		for dp, dv := range wantPrimaryDeps {
			if dp != "github.com/acme/peer" {
				finalRootSeeds = append(finalRootSeeds, oracleReq{path: dp, ver: dv})
			}
		}
		if u.WorkspaceMode {
			wantPeerDeps := computeOracleMinimalDeps(u, u.SecondaryImps, false, nil, initialSelected)
			tidiedPeer, _ := sb.ReadManifest(rt, "peer")
			if !maps.Equal(tidiedPeer.Deps, wantPeerDeps) {
				rt.Fatalf("peer manifest Deps mismatch against independent MinimalDeps oracle:\ngot:  %v\nwant: %v",
					tidiedPeer.Deps, wantPeerDeps)
			}
			for dp, dv := range wantPeerDeps {
				finalRootSeeds = append(finalRootSeeds, oracleReq{path: dp, ver: dv})
			}
		}
		oracleSelected, visitedFinalNodes := computeOracleBuildList(u, finalRootSeeds)

		// Verify `oracleSelected` equals `initialSelected` on EVERY `.proto`-reachable module!
		for idx := range reachableIdx {
			mp := u.Mods[idx].Path
			if oracleSelected[mp] != initialSelected[mp] {
				rt.Fatalf("tidied MVS selected %s@%s, want %s@%s", mp, oracleSelected[mp], mp, initialSelected[mp])
			}
		}

		var wantLockMods []string
		for _, node := range visitedFinalNodes {
			idx, ok := modIdxByPath[node.path]
			if !ok {
				continue
			}
			if _, isLocal := u.LocalReplaced[idx]; isLocal {
				continue // local directory replacements never appear in pb.lock!
			}
			if vr, isVerRep := u.VersionReplaced[idx]; isVerRep {
				wantLockMods = append(wantLockMods, vr.Path+"@"+vr.Version)
			} else {
				wantLockMods = append(wantLockMods, node.path+"@"+node.ver)
			}
		}
		slices.Sort(wantLockMods)
		wantLockMods = slices.Compact(wantLockMods)

		gotLockMods := make([]string, 0, len(lf1.Modules))
		for _, mp := range lf1.Modules {
			gotLockMods = append(gotLockMods, mp.Path+"@"+mp.Version)
		}
		if !slices.Equal(gotLockMods, wantLockMods) {
			rt.Fatalf("pb.lock.Modules mismatch against reference MVS oracle:\ngot:  %v\nwant: %v", gotLockMods, wantLockMods)
		}

		// Also verify `pb.lock.Rulesets` against oracle!
		var wantLockRulesets []string
		if u.RulesetImport >= 0 {
			if _, isLocal := u.LocalReplaced[u.RulesetImport]; !isLocal {
				if vr, isVerRep := u.VersionReplaced[u.RulesetImport]; isVerRep {
					wantLockRulesets = append(wantLockRulesets, vr.Path+"@"+vr.Version)
				} else {
					rsMod := u.Mods[u.RulesetImport]
					wantLockRulesets = append(wantLockRulesets, rsMod.Path+"@"+rsMod.Versions[0].Spec.Version)
				}
			}
		}
		gotLockRulesets := make([]string, 0, len(lf1.Rulesets))
		for _, rp := range lf1.Rulesets {
			gotLockRulesets = append(gotLockRulesets, rp.Path+"@"+rp.Version)
		}
		if !slices.Equal(gotLockRulesets, wantLockRulesets) {
			rt.Fatalf("pb.lock.Rulesets mismatch against reference oracle:\ngot:  %v\nwant: %v", gotLockRulesets, wantLockRulesets)
		}

		// 3. Second TidyProject run MUST be byte-for-byte idempotent, and `--locked` MUST pass!
		_, lockBytes1 := sb.ReadLock(rt, ".")
		if _, err := TidyProject(rt.Context(), TidyOptions{
			WorkingDir:    sb.WorkDir,
			Cache:         sb.Cache,
			CacheDir:      sb.CacheDir,
			ClientOptions: clientOpts,
			TrustedRoot:   sharedTR,
			Locked:        true,
			Getenv:        sb.Getenv,
		}); err != nil {
			rt.Fatalf("TidyProject(Locked: true) failed right after tidy: %v", err)
		}
		if _, err := TidyProject(rt.Context(), TidyOptions{
			WorkingDir:    sb.WorkDir,
			Cache:         sb.Cache,
			CacheDir:      sb.CacheDir,
			ClientOptions: clientOpts,
			TrustedRoot:   sharedTR,
			Getenv:        sb.Getenv,
		}); err != nil {
			rt.Fatalf("second TidyProject failed: %v", err)
		}
		_, primaryBytes2 := sb.ReadManifest(rt, primaryManifestRel)
		_, lockBytes2 := sb.ReadLock(rt, ".")
		if !bytes.Equal(primaryBytes1, primaryBytes2) || !bytes.Equal(lockBytes1, lockBytes2) {
			rt.Fatalf("TidyProject not byte-for-byte idempotent on second run")
		}

		// 4. End-to-end World + Compile + offline Verify!
		world, err := schema.LoadWorld(rt.Context(), schema.WorldOptions{
			WorkingDir:    sb.WorkDir,
			Cache:         sb.Cache,
			ClientOptions: clientOpts,
			TrustedRoot:   sharedTR,
			Locked:        true,
		})
		if err != nil {
			rt.Fatalf("schema.LoadWorld(Locked: true) after tidy: %v", err)
		}
		if _, err := world.Compile(rt.Context()); err != nil {
			rt.Fatalf("world.Compile after tidy: %v", err)
		}
		if err := Verify(rt.Context(), Options{
			WorkingDir:    sb.WorkDir,
			Cache:         sb.Cache,
			CacheDir:      sb.CacheDir,
			ClientOptions: clientOpts,
			TrustedRoot:   sharedTR,
			Getenv:        sb.Getenv,
		}); err != nil {
			rt.Fatalf("dep.Verify after tidy: %v", err)
		}
		pbtest.AssertNoTempResidue(rt, sb.WorkDir)
	})
}

func TestDepLifecycleStateMachineRapid(t *testing.T) {
	sharedTR, err := fetch.EmbeddedTrustedRoot()
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(rt *rapid.T) {
		sb := pbtest.NewSandbox(rt)
		proxy := pbtest.NewProxyServer(rt,
			pbtest.ModuleSpec{
				Path:    "example.com/sm/alpha",
				Version: "v1.0.0",
				Files: map[string]string{
					"alpha/v1/a.proto": "syntax = \"proto3\";\npackage alpha.v1;\nmessage A { string id = 1; }\n",
				},
			},
			pbtest.ModuleSpec{
				Path:    "example.com/sm/beta",
				Version: "v1.0.0",
				Files: map[string]string{
					"beta/v1/b.proto": "syntax = \"proto3\";\npackage beta.v1;\nmessage B { int32 count = 1; }\n",
				},
			},
			pbtest.ModuleSpec{
				Path:    "example.com/sm/pinned_fork",
				Version: "v0.5.0",
				Files: map[string]string{
					"pin/v1/p.proto": "syntax = \"proto3\";\npackage pin.v1;\nmessage P { bool ok = 1; }\n",
				},
			},
			// Also publish upstream version of `example.com/sm/replaced` (`v2.0.0`) so we prove no-args `Update` skips `<mod>@<ver>`-replaced deps!
			pbtest.ModuleSpec{
				Path:    "example.com/sm/replaced",
				Version: "v2.0.0",
				Files: map[string]string{
					"pin/v1/p.proto": "syntax = \"proto3\";\npackage pin.v1;\nmessage P { bool ok = 1; }\n",
				},
			},
		)
		clientOpts := proxy.ClientOptions(rt)

		// Shadow state model
		hasAlpha := false
		alphaVer := ""
		alphaLatestMinor := 0
		hasBeta := false
		betaVer := ""
		betaLatestMinor := 0

		rewriteAppProto := func() {
			var b strings.Builder
			b.WriteString("syntax = \"proto3\";\npackage sm.app.v1;\n\n")
			b.WriteString("import \"pin/v1/p.proto\";\n")
			if hasAlpha {
				b.WriteString("import \"alpha/v1/a.proto\";\n")
			}
			if hasBeta {
				b.WriteString("import \"beta/v1/b.proto\";\n")
			}
			b.WriteString("\nmessage App {\n  pin.v1.P p = 1;\n")
			if hasAlpha {
				b.WriteString("  alpha.v1.A a = 2;\n")
			}
			if hasBeta {
				b.WriteString("  beta.v1.B b = 3;\n")
			}
			b.WriteString("}\n")
			sb.WriteFiles(rt, map[string]string{"app/v1/app.proto": b.String()})
		}

		sb.WriteManifest(rt, ".", &config.Manifest{
			Module: "github.com/acme/sm_app",
			Root:   ".",
			Deps: map[string]string{
				"example.com/sm/replaced": "v1.0.0",
			},
			Replace: map[string]config.ReplaceTarget{
				"example.com/sm/replaced": {Module: "example.com/sm/pinned_fork", Version: "v0.5.0"},
			},
		})
		rewriteAppProto()
		if _, err := TidyProject(rt.Context(), TidyOptions{
			WorkingDir:    sb.WorkDir,
			Cache:         sb.Cache,
			CacheDir:      sb.CacheDir,
			ClientOptions: clientOpts,
			TrustedRoot:   sharedTR,
			Getenv:        sb.Getenv,
		}); err != nil {
			rt.Fatalf("initial TidyProject: %v", err)
		}

		depOpts := Options{
			WorkingDir:    sb.WorkDir,
			Cache:         sb.Cache,
			CacheDir:      sb.CacheDir,
			ClientOptions: clientOpts,
			TrustedRoot:   sharedTR,
			Getenv:        sb.Getenv,
		}

		checkInvariants := func(rt *rapid.T) {
			m, _ := sb.ReadManifest(rt, ".")
			// `<mod>@<ver>`-replaced dependency MUST stay at v1.0.0 even after no-arg Update!
			if m.Deps["example.com/sm/replaced"] != "v1.0.0" {
				rt.Fatalf("replaced dep version drifted: got %q, want v1.0.0", m.Deps["example.com/sm/replaced"])
			}
			if hasAlpha && m.Deps["example.com/sm/alpha"] != alphaVer {
				rt.Fatalf("alpha version = %q, shadow want %q", m.Deps["example.com/sm/alpha"], alphaVer)
			}
			if !hasAlpha && m.Deps["example.com/sm/alpha"] != "" {
				rt.Fatalf("unexpected alpha in deps: %v", m.Deps)
			}
			if hasBeta && m.Deps["example.com/sm/beta"] != betaVer {
				rt.Fatalf("beta version = %q, shadow want %q", m.Deps["example.com/sm/beta"], betaVer)
			}
			if !hasBeta && m.Deps["example.com/sm/beta"] != "" {
				rt.Fatalf("unexpected beta in deps: %v", m.Deps)
			}
			if err := Verify(rt.Context(), depOpts); err != nil {
				rt.Fatalf("Verify invariant failed: %v", err)
			}
			wOpts := schema.WorldOptions{
				WorkingDir:    sb.WorkDir,
				Cache:         sb.Cache,
				ClientOptions: clientOpts,
				TrustedRoot:   sharedTR,
				Locked:        true,
			}
			world, err := schema.LoadWorld(rt.Context(), wOpts)
			if err != nil {
				rt.Fatalf("LoadWorld(Locked) invariant failed: %v", err)
			}
			if _, err := world.Compile(rt.Context()); err != nil {
				rt.Fatalf("Compile invariant failed: %v", err)
			}
			if hasAlpha {
				why, wErr := Why(rt.Context(), wOpts, "example.com/sm/alpha")
				if wErr != nil || !strings.Contains(why, "example.com/sm/alpha@"+alphaVer) {
					rt.Fatalf("Why(alpha) = %q, err=%v", why, wErr)
				}
			}
			pbtest.AssertNoTempResidue(rt, sb.WorkDir)
		}

		steps := rapid.IntRange(4, 8).Draw(rt, "steps")
		for step := range steps {
			op := rapid.SampledFrom([]string{
				"addOrGetAlpha",
				"addOrGetBeta",
				"dropAlphaAndTidy",
				"removeBetaViaGetNone",
				"publishNewReleaseAndUpdateAll",
				"corruptLockFailsClosedThenRecovers",
			}).Draw(rt, fmt.Sprintf("op_%d", step))

			switch op {
			case "addOrGetAlpha":
				targetVer := fmt.Sprintf("v1.%d.0", rapid.IntRange(0, alphaLatestMinor).Draw(rt, fmt.Sprintf("av_%d", step)))
				hasAlpha = true
				alphaVer = targetVer
				rewriteAppProto()
				if err := Get(rt.Context(), depOpts, []string{"example.com/sm/alpha@" + targetVer}); err != nil {
					rt.Fatalf("Get(alpha@%s): %v", targetVer, err)
				}
			case "addOrGetBeta":
				targetVer := fmt.Sprintf("v1.%d.0", rapid.IntRange(0, betaLatestMinor).Draw(rt, fmt.Sprintf("bv_%d", step)))
				hasBeta = true
				betaVer = targetVer
				rewriteAppProto()
				if err := Get(rt.Context(), depOpts, []string{"example.com/sm/beta@" + targetVer}); err != nil {
					rt.Fatalf("Get(beta@%s): %v", targetVer, err)
				}
			case "dropAlphaAndTidy":
				if !hasAlpha {
					continue
				}
				hasAlpha = false
				alphaVer = ""
				rewriteAppProto()
				if _, err := TidyProject(rt.Context(), TidyOptions{
					WorkingDir:    sb.WorkDir,
					Cache:         sb.Cache,
					CacheDir:      sb.CacheDir,
					ClientOptions: clientOpts,
					TrustedRoot:   sharedTR,
					Getenv:        sb.Getenv,
				}); err != nil {
					rt.Fatalf("TidyProject after dropping alpha: %v", err)
				}
			case "removeBetaViaGetNone":
				if !hasBeta {
					continue
				}
				hasBeta = false
				betaVer = ""
				rewriteAppProto()
				if err := Get(rt.Context(), depOpts, []string{"example.com/sm/beta@none"}); err != nil {
					rt.Fatalf("Get(beta@none): %v", err)
				}
			case "publishNewReleaseAndUpdateAll":
				if rapid.Bool().Draw(rt, fmt.Sprintf("pubA_%d", step)) && alphaLatestMinor < 4 {
					alphaLatestMinor++
					newV := fmt.Sprintf("v1.%d.0", alphaLatestMinor)
					proxy.Publish(rt, pbtest.ModuleSpec{
						Path:    "example.com/sm/alpha",
						Version: newV,
						Files: map[string]string{
							"alpha/v1/a.proto": fmt.Sprintf("syntax = \"proto3\";\npackage alpha.v1;\nmessage A { string id = 1; int32 rev_%d = 2; }\n", alphaLatestMinor),
						},
					})
				}
				if rapid.Bool().Draw(rt, fmt.Sprintf("pubB_%d", step)) && betaLatestMinor < 4 {
					betaLatestMinor++
					newV := fmt.Sprintf("v1.%d.0", betaLatestMinor)
					proxy.Publish(rt, pbtest.ModuleSpec{
						Path:    "example.com/sm/beta",
						Version: newV,
						Files: map[string]string{
							"beta/v1/b.proto": fmt.Sprintf("syntax = \"proto3\";\npackage beta.v1;\nmessage B { int32 count = 1; int32 rev_%d = 2; }\n", betaLatestMinor),
						},
					})
				}
				if err := Update(rt.Context(), depOpts, nil); err != nil {
					rt.Fatalf("Update(nil): %v", err)
				}
				if hasAlpha {
					alphaVer = fmt.Sprintf("v1.%d.0", alphaLatestMinor)
				}
				if hasBeta {
					betaVer = fmt.Sprintf("v1.%d.0", betaLatestMinor)
				}
			case "corruptLockFailsClosedThenRecovers":
				lf, origLockBytes := sb.ReadLock(rt, ".")
				if len(lf.Modules) == 0 {
					continue
				}
				_, origManifestBytes := sb.ReadManifest(rt, ".")
				corrupt := bytes.Replace(origLockBytes, []byte(lf.Modules[0].Digest), []byte("h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="), 1)
				if err := os.WriteFile(sb.Path(config.LockFileName), corrupt, 0o644); err != nil {
					rt.Fatal(err)
				}
				if vErr := Verify(rt.Context(), depOpts); !errors.Is(vErr, os.ErrNotExist) {
					rt.Fatalf("expected offline Verify to fail with os.ErrNotExist on uncached corrupted lock digest, got %v", vErr)
				}
				if _, lErr := TidyProject(rt.Context(), TidyOptions{
					WorkingDir:    sb.WorkDir,
					Cache:         sb.Cache,
					CacheDir:      sb.CacheDir,
					ClientOptions: clientOpts,
					TrustedRoot:   sharedTR,
					Locked:        true,
					Getenv:        sb.Getenv,
				}); !errors.Is(lErr, mod.ErrDigestMismatch) {
					rt.Fatalf("expected Locked TidyProject to fail with mod.ErrDigestMismatch on corrupted lock digest, got %v", lErr)
				}
				_, afterManifestBytes := sb.ReadManifest(rt, ".")
				if !bytes.Equal(origManifestBytes, afterManifestBytes) {
					rt.Fatal("failed Locked TidyProject mutated pb.yaml")
				}
				if err := os.WriteFile(sb.Path(config.LockFileName), origLockBytes, 0o644); err != nil {
					rt.Fatal(err)
				}
			}
			checkInvariants(rt)
		}
	})
}

func TestMVSLatticeMonotonicityAndAssociativityRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		u := pbtest.GenUniverse().Draw(rt, "universe")
		modIdx := make(map[string]int, len(u.Mods))
		for i, m := range u.Mods {
			modIdx[m.Path] = i
		}
		load := func(path string, v mod.Version) ([]mod.Requirement, error) {
			i, ok := modIdx[path]
			if !ok {
				return nil, nil
			}
			for _, mv := range u.Mods[i].Versions {
				if mv.Spec.Version == v.String() {
					var out []mod.Requirement
					for dp, dv := range mv.Spec.Deps {
						pv, _ := mod.ParseVersion(dv)
						out = append(out, mod.Requirement{Path: dp, Version: pv})
					}
					return out, nil
				}
			}
			return nil, nil
		}

		drawReqs := func(label string) []mod.Requirement {
			var reqs []mod.Requirement
			for i, m := range u.Mods {
				if rapid.Bool().Draw(rt, fmt.Sprintf("%s_inc_%d", label, i)) {
					vPick := rapid.IntRange(0, len(m.Versions)-1).Draw(rt, fmt.Sprintf("%s_v_%d", label, i))
					pv, _ := mod.ParseVersion(m.Versions[vPick].Spec.Version)
					reqs = append(reqs, mod.Requirement{Path: m.Path, Version: pv})
				}
			}
			return reqs
		}

		reqsA := drawReqs("A")
		reqsB := drawReqs("B")

		blA, _, err := mod.BuildList([]mod.RootModule{{Name: "a", Requirements: reqsA}}, nil, load)
		if err != nil {
			rt.Fatal(err)
		}
		blB, _, err := mod.BuildList([]mod.RootModule{{Name: "b", Requirements: reqsB}}, nil, load)
		if err != nil {
			rt.Fatal(err)
		}
		blAB, _, err := mod.BuildList([]mod.RootModule{
			{Name: "a", Requirements: reqsA},
			{Name: "b", Requirements: reqsB},
		}, nil, load)
		if err != nil {
			rt.Fatal(err)
		}

		// Lattice homomorphism: BuildList(A ∪ B) MUST equal pointwise max(BuildList(A), BuildList(B))!
		wantMax := make(map[string]mod.Version)
		for _, r := range append(slices.Clone(blA), blB...) {
			if cur, ok := wantMax[r.Path]; !ok || mod.Compare(r.Version, cur) > 0 {
				wantMax[r.Path] = r.Version
			}
		}
		gotAB := make(map[string]mod.Version, len(blAB))
		for _, r := range blAB {
			gotAB[r.Path] = r.Version
		}
		if len(gotAB) != len(wantMax) {
			rt.Fatalf("MVS homomorphism cardinality mismatch: got %v, want %v", gotAB, wantMax)
		}
		for p, wv := range wantMax {
			if gv, ok := gotAB[p]; !ok || mod.Compare(gv, wv) != 0 {
				rt.Fatalf("MVS homomorphism violated on %s: BuildList(A∪B)=%v, max(A,B)=%v", p, gv, wv)
			}
		}
	})
}
