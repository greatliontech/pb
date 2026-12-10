package mod_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest"
	"pgregory.net/rapid"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

func mustVer(t testing.TB, s string) mod.Version {
	t.Helper()
	v, err := mod.ParseVersion(s)
	if err != nil {
		t.Fatalf("ParseVersion(%q): %v", s, err)
	}
	return v
}

func unescapePathOracle(escaped string) (string, error) {
	if escaped == "" {
		return "", errors.New("empty escaped path")
	}
	var b strings.Builder
	b.Grow(len(escaped))
	for i := 0; i < len(escaped); i++ {
		c := escaped[i]
		if c >= 'A' && c <= 'Z' {
			return "", fmt.Errorf("unescaped uppercase byte %q in %q", c, escaped)
		}
		if c != '!' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(escaped) {
			return "", fmt.Errorf("trailing '!' in %q", escaped)
		}
		next := escaped[i]
		if next >= 'a' && next <= 'z' {
			b.WriteByte(next - ('a' - 'A'))
		} else {
			return "", fmt.Errorf("invalid escape '!%c' in %q", next, escaped)
		}
	}
	return b.String(), nil
}

func TestPathSyntaxAndEscapeProperty(t *testing.T) {
	// REQ-mod-path-syntax: /v2, /v3, etc. are valid ordinary segments; uppercase hosts, ports, schemes, leading/trailing dots rejected.
	for _, valid := range []string{
		"github.com/acme/weather",
		"github.com/acme/weather/v2",
		"corp.example.com/Services/Billing_v1.git/proto~1",
	} {
		if err := mod.ValidatePath(valid); err != nil {
			t.Fatalf("ValidatePath(%q) unexpected error: %v", valid, err)
		}
	}
	for _, bad := range []string{
		"", "localhost/foo", "GitHub.com/acme/a", "https://github.com/acme/a",
		"github.com:8443/acme/a", "github.com//a", "github.com/.acme/a",
		"github.com/acme./a", "-bad.com/a", "bad-.com/a", "github.com/acme/a?x=1",
	} {
		if err := mod.ValidatePath(bad); err == nil {
			t.Fatalf("ValidatePath(%q) succeeded, expected failure", bad)
		}
	}
	if _, err := mod.EscapePath("github.com/acme!bad/a"); err == nil {
		t.Fatal("EscapePath accepted '!'")
	}
	if _, err := unescapePathOracle("github.com/acme!!bad/a"); err == nil {
		t.Fatal("unescapePathOracle accepted '!!'")
	}
	// SafeCacheDigest must be lowercase-only and remain distinct under case folding even when Base64 differs only by ASCII case.
	dUpper := "h1:" + strings.Repeat("B", 42) + "A="
	dLower := "h1:" + strings.Repeat("b", 42) + "A="
	safeUpper, err := mod.SafeCacheDigest(dUpper)
	if err != nil {
		t.Fatalf("SafeCacheDigest(%q): %v", dUpper, err)
	}
	safeLower, err := mod.SafeCacheDigest(dLower)
	if err != nil {
		t.Fatalf("SafeCacheDigest(%q): %v", dLower, err)
	}
	if strings.ToLower(safeUpper) != safeUpper || strings.EqualFold(safeUpper, safeLower) {
		t.Fatalf("SafeCacheDigest collided or emitted uppercase: %q vs %q", safeUpper, safeLower)
	}
	if _, err := mod.SafeCacheDigest("sha256:bad"); err == nil {
		t.Fatal("SafeCacheDigest accepted non-h1 digest")
	}

	rapid.Check(t, func(rt *rapid.T) {
		rawHash := rapid.SliceOfN(rapid.Byte(), 32, 32).Draw(rt, "rawHash")
		h1 := "h1:" + base64.StdEncoding.EncodeToString(rawHash)
		safe, err := mod.SafeCacheDigest(h1)
		if err != nil || safe != "h1-"+hex.EncodeToString(rawHash) {
			rt.Fatalf("SafeCacheDigest(%q) = %q, %v", h1, safe, err)
		}
		seg := rapid.StringMatching(`[a-z]([a-z0-9-]{0,5}[a-z0-9])?\.[a-z]{2,4}/[A-Za-z0-9._~-]{1,16}`).Draw(rt, "path")
		if strings.Contains(seg, "/.") || strings.HasSuffix(seg, ".") {
			return
		}
		if err := mod.ValidatePath(seg); err != nil {
			rt.Fatalf("ValidatePath(%q): %v", seg, err)
		}
		esc, err := mod.EscapePath(seg)
		if err != nil {
			rt.Fatalf("EscapePath(%q): %v", seg, err)
		}
		if strings.ToLower(esc) != esc {
			rt.Fatalf("EscapePath(%q) = %q contains uppercase", seg, esc)
		}
		round, err := unescapePathOracle(esc)
		if err != nil || round != seg {
			rt.Fatalf("unescapePathOracle(%q) = %q, %v; want %q", esc, round, err, seg)
		}
	})
}

func TestVersionsAndPseudoVersionsProperty(t *testing.T) {
	ts := time.Date(2026, 5, 10, 14, 30, 5, 0, time.UTC)
	commit := "0123456789abcdef0123456789abcdef01234567"

	// Shape 1: no ancestor release -> v0.0.0-<ts>-<12hex>.
	p0, err := mod.PseudoVersion(nil, ts, commit)
	if err != nil || p0.String() != "v0.0.0-20260510143005-0123456789ab" {
		t.Fatalf("PseudoVersion(nil) = %s, %v", p0, err)
	}
	if err := mod.VerifyPseudoBase(p0, ts, commit, nil); err != nil {
		t.Fatalf("VerifyPseudoBase(nil): %v", err)
	}

	// Shape 2: release tag v1.2.9 -> v1.2.10-0.<ts>-<12hex>.
	rel := mustVer(t, "v1.2.9")
	pRel, err := mod.PseudoVersion(&rel, ts, commit)
	if err != nil || pRel.String() != "v1.2.10-0.20260510143005-0123456789ab" {
		t.Fatalf("PseudoVersion(v1.2.9) = %s, %v", pRel, err)
	}
	if mod.Compare(rel, pRel) >= 0 || mod.Compare(pRel, mustVer(t, "v1.2.10")) >= 0 {
		t.Fatalf("pseudo-version %s must sort strictly between v1.2.9 and v1.2.10", pRel)
	}
	// Forged higher base when ancestor is v1.2.9 MUST fail VerifyPseudoBase!
	forged := mustVer(t, "v2.0.1-0.20260510143005-0123456789ab")
	if err := mod.VerifyPseudoBase(forged, ts, commit, &rel); err == nil {
		t.Fatal("VerifyPseudoBase accepted forged base v2.0.1 over ancestor v1.2.9")
	}

	// Shape 3: prerelease v1.3.0-rc.1 -> v1.3.0-rc.1.0.<ts>-<12hex>.
	pre := mustVer(t, "v1.3.0-rc.1")
	pPre, err := mod.PseudoVersion(&pre, ts, commit)
	if err != nil || pPre.String() != "v1.3.0-rc.1.0.20260510143005-0123456789ab" {
		t.Fatalf("PseudoVersion(prerelease) = %s, %v", pPre, err)
	}
	// Chained double pseudo-versions MUST NOT classify as canonical pseudo-versions.
	for _, chained := range []string{
		"v0.0.0-20260101000000-0123456789ab.0.20260510143005-0123456789ab",
		"v1.2.3-0.20260101000000-0123456789ab.0.20260510143005-0123456789ab",
	} {
		cv := mustVer(t, chained)
		if cv.IsPseudo() {
			t.Fatalf("chained pseudo-version %s classified as IsPseudo() == true", chained)
		}
	}

	// Property: Compare is a strict total order (irreflexive, antisymmetric, transitive).
	rapid.Check(t, func(rt *rapid.T) {
		drawV := func(label string) mod.Version {
			maj := rapid.IntRange(0, 20).Draw(rt, label+".maj")
			min := rapid.IntRange(0, 20).Draw(rt, label+".min")
			pat := rapid.IntRange(0, 20).Draw(rt, label+".pat")
			s := fmt.Sprintf("v%d.%d.%d", maj, min, pat)
			if rapid.Bool().Draw(rt, label+".hasPre") {
				s += "-" + rapid.SampledFrom([]string{"alpha.1", "alpha.2", "beta.10", "0.20260101000000-abcdef012345"}).Draw(rt, label+".pre")
			}
			v, err := mod.ParseVersion(s)
			if err != nil {
				rt.Fatal(err)
			}
			return v
		}
		a, b, c := drawV("a"), drawV("b"), drawV("c")
		if (mod.Compare(a, b) == 0) != (a.String() == b.String()) {
			rt.Fatalf("totality violated for %s vs %s", a, b)
		}
		if mod.Compare(a, b) != -mod.Compare(b, a) {
			rt.Fatalf("antisymmetry violated for %s vs %s", a, b)
		}
		if mod.Compare(a, b) < 0 && mod.Compare(b, c) < 0 && mod.Compare(a, c) >= 0 {
			rt.Fatalf("transitivity violated for %s < %s < %s", a, b, c)
		}
	})
}

func TestReplacementsMVSMinimalDepsAndGet(t *testing.T) {
	// 1. Replacement composition (`REQ-mod-replacements`): pb.work overrides conflicting members; unoverridden conflicts fail; self-replace fails.
	rootDir := "/workspace"
	members := []config.MemberManifest{
		{
			UseDir: "svc-a",
			Manifest: &config.Manifest{
				Module: "github.com/acme/svc-a",
				Replace: map[string]config.ReplaceTarget{
					"github.com/acme/shared": {Dir: "../shared-v1"},
				},
			},
		},
		{
			UseDir: "svc-b",
			Manifest: &config.Manifest{
				Module: "github.com/acme/svc-b",
				Replace: map[string]config.ReplaceTarget{
					"github.com/acme/shared": {Dir: "../shared-v2"},
				},
			},
		},
	}
	if _, err := mod.ComposeReplacements(rootDir, &config.WorkFile{Use: []string{"svc-a", "svc-b"}}, members); !errors.Is(err, mod.ErrReplaceConflict) {
		t.Fatalf("expected ErrReplaceConflict without pb.work override, got %v", err)
	}
	wfOverride := &config.WorkFile{
		Use: []string{"svc-a", "svc-b"},
		Replace: map[string]config.ReplaceTarget{
			"github.com/acme/shared": {Dir: "./vendor/shared"},
		},
	}
	composed, err := mod.ComposeReplacements(rootDir, wfOverride, members)
	wantSharedAbs, _ := filepath.Abs("/workspace/vendor/shared")
	if evalShared, eErr := config.EvalExistingPath(wantSharedAbs); eErr == nil {
		wantSharedAbs = evalShared
	}
	if err != nil || composed["github.com/acme/shared"].AbsDir != wantSharedAbs {
		t.Fatalf("ComposeReplacements with pb.work override: %+v (want %q), err=%v", composed, wantSharedAbs, err)
	}

	// 2. Pure MVS (`REQ-mod-pure-mvs`): major-version crossings succeed without artificial failure gates!
	graph := map[string][]mod.Requirement{
		"github.com/acme/b@v1.0.0": {{Path: "github.com/acme/c", Version: mustVer(t, "v1.2.0")}},
		"github.com/acme/d@v1.0.0": {{Path: "github.com/acme/c", Version: mustVer(t, "v2.1.0")}},
		"github.com/acme/c@v1.2.0": nil,
		"github.com/acme/c@v2.1.0": nil,
		"github.com/acme/c@v2.5.0": nil,
	}
	loader := func(p string, v mod.Version) ([]mod.Requirement, error) {
		return graph[p+"@"+v.String()], nil
	}
	roots := []mod.RootModule{{
		Name: "github.com/acme/app",
		Requirements: []mod.Requirement{
			{Path: "github.com/acme/b", Version: mustVer(t, "v1.0.0")},
			{Path: "github.com/acme/d", Version: mustVer(t, "v1.0.0")},
		},
	}}
	list, edges, err := mod.BuildList(roots, nil, loader)
	if err != nil {
		t.Fatalf("BuildList failed across major versions: %v", err)
	}
	selected := map[string]mod.Version{}
	for _, r := range list {
		selected[r.Path] = r.Version
	}
	if selected["github.com/acme/c"].String() != "v2.1.0" {
		t.Fatalf("expected c@v2.1.0 selected by pure MVS, got %s", selected["github.com/acme/c"])
	}

	// 3. MinimalDeps (`REQ-mod-minimal-deps`):
	// Suppose app directly imports ONLY b and d. Because d@v1.0.0 already selects c@v2.1.0,
	// MinimalDeps omits c completely (zero indirect clutter!).
	min1, err := mod.MinimalDeps("github.com/acme/app", []string{"github.com/acme/b", "github.com/acme/d"}, selected, nil, nil, loader)
	if err != nil {
		t.Fatalf("MinimalDeps (no raised transitive): %v", err)
	}
	if _, hasC := min1["github.com/acme/c"]; hasC || len(min1) != 2 {
		t.Fatalf("MinimalDeps should omit routine transitive c, got %+v", min1)
	}
	// Now raise transitive c explicitly to v2.5.0 (above d's v2.1.0): MinimalDeps MUST retain c: v2.5.0!
	selected["github.com/acme/c"] = mustVer(t, "v2.5.0")
	min2, err := mod.MinimalDeps("github.com/acme/app", []string{"github.com/acme/b", "github.com/acme/d"}, selected, nil, nil, loader)
	if err != nil || min2["github.com/acme/c"] != "v2.5.0" {
		t.Fatalf("MinimalDeps should retain raised transitive floor c@v2.5.0, got %+v (err=%v)", min2, err)
	}

	// 4. ApplyGet (`REQ-mod-minimal-deps`):
	// Downgrading c from v2.5.0 -> v2.1.0 succeeds!
	curReqs := []mod.Requirement{
		{Path: "github.com/acme/b", Version: mustVer(t, "v1.0.0")},
		{Path: "github.com/acme/d", Version: mustVer(t, "v1.0.0")},
		{Path: "github.com/acme/c", Version: mustVer(t, "v2.5.0")},
	}
	directUsed := map[string]bool{"github.com/acme/b": true, "github.com/acme/d": true}
	downOK, err := mod.ApplyGet("github.com/acme/app", curReqs, directUsed, []mod.GetRequest{
		{Path: "github.com/acme/c", Version: mustVer(t, "v2.1.0")},
	}, nil, loader)
	if err != nil {
		t.Fatalf("ApplyGet downgrade to v2.1.0 failed: %v", err)
	}
	// Downgrading c below v2.1.0 (e.g. v1.2.0) while direct dep d@v1.0.0 requires c@v2.1.0 MUST fail naming d@v1.0.0!
	_, err = mod.ApplyGet("github.com/acme/app", downOK, directUsed, []mod.GetRequest{
		{Path: "github.com/acme/c", Version: mustVer(t, "v1.2.0")},
	}, nil, loader)
	var blocked *mod.DowngradeBlockedError
	if !errors.As(err, &blocked) || !slices.Contains(blocked.Chain, "github.com/acme/d@v1.0.0") {
		t.Fatalf("expected DowngradeBlockedError naming d@v1.0.0, got %v", err)
	}

	// 5. GraphLines & WhyChain (`pb dep graph` / `pb dep why`).
	why := mod.WhyChain([]string{"github.com/acme/app"}, edges, "github.com/acme/c")
	wantWhy := []string{"github.com/acme/app", "github.com/acme/b@v1.0.0", "github.com/acme/c@v1.2.0"}
	if !slices.Equal(why, wantWhy) {
		t.Fatalf("WhyChain = %v, want %v", why, wantWhy)
	}

	// 6. ApplyGet `@none` prunes unused indirect floor `d@v1.0.0` (requiring `c@v2.1.0`) first
	// and reports `Actual == v1.2.0` matching `b@v1.0.0 -> c@v1.2.0`, and formats empty ownerName as ".".
	onlyBUsed := map[string]bool{"github.com/acme/b": true}
	prunedFloor, err := mod.ApplyGet("", []mod.Requirement{
		{Path: "github.com/acme/b", Version: mustVer(t, "v1.0.0")},
		{Path: "github.com/acme/d", Version: mustVer(t, "v1.0.0")},
	}, onlyBUsed, []mod.GetRequest{{Path: "github.com/acme/c", Version: mustVer(t, "v1.2.0")}}, nil, loader)
	if err != nil {
		t.Fatalf("ApplyGet should prune unused d@v1.0.0 when downgrading c to v1.2.0: %v", err)
	}
	for _, r := range prunedFloor {
		if r.Path == "github.com/acme/d" {
			t.Fatalf("expected unused floor d pruned, got %v", prunedFloor)
		}
	}
	_, err = mod.ApplyGet("", []mod.Requirement{
		{Path: "github.com/acme/b", Version: mustVer(t, "v1.0.0")},
		{Path: "github.com/acme/d", Version: mustVer(t, "v1.0.0")},
	}, onlyBUsed, []mod.GetRequest{{Path: "github.com/acme/c", None: true}}, nil, loader)
	if !errors.As(err, &blocked) || blocked.Actual.String() != "v1.2.0" || blocked.Chain[0] != "." || blocked.Chain[len(blocked.Chain)-1] != "github.com/acme/c@v1.2.0" {
		t.Fatalf("unexpected @none DowngradeBlockedError after pruning d: %+v (err=%v)", blocked, err)
	}

	// 7. VerifyGetAcrossRoots catches workspace sibling blocking downgrade and `@none`, and succeeds when all roots agree.
	wsRootsBlocked := []mod.RootModule{
		{Name: "github.com/acme/app-a", Requirements: []mod.Requirement{{Path: "github.com/acme/c", Version: mustVer(t, "v1.2.0")}}},
		{Name: "github.com/acme/app-b", Requirements: []mod.Requirement{{Path: "github.com/acme/d", Version: mustVer(t, "v1.0.0")}}},
	}
	err = mod.VerifyGetAcrossRoots(wsRootsBlocked, []mod.GetRequest{{Path: "github.com/acme/c", Version: mustVer(t, "v1.2.0")}}, nil, loader)
	if !errors.As(err, &blocked) || blocked.Actual.String() != "v2.1.0" || blocked.Chain[0] != "github.com/acme/app-b" || blocked.Chain[len(blocked.Chain)-1] != "github.com/acme/c@v2.1.0" {
		t.Fatalf("VerifyGetAcrossRoots downgrade expected sibling block, got %+v (err=%v)", blocked, err)
	}
	wsRootsNoneBlocked := []mod.RootModule{
		{Name: "github.com/acme/app-a", Requirements: nil},
		{Name: "github.com/acme/app-b", Requirements: []mod.Requirement{{Path: "github.com/acme/b", Version: mustVer(t, "v1.0.0")}}},
	}
	err = mod.VerifyGetAcrossRoots(wsRootsNoneBlocked, []mod.GetRequest{{Path: "github.com/acme/c", None: true}}, nil, loader)
	if !errors.As(err, &blocked) || blocked.Wanted != "none" || blocked.Actual.String() != "v1.2.0" || blocked.Chain[0] != "github.com/acme/app-b" {
		t.Fatalf("VerifyGetAcrossRoots @none expected sibling block, got %+v (err=%v)", blocked, err)
	}
	wsRootsOK := []mod.RootModule{
		{Name: "github.com/acme/app-a", Requirements: []mod.Requirement{{Path: "github.com/acme/c", Version: mustVer(t, "v1.2.0")}}},
		{Name: "github.com/acme/app-b", Requirements: []mod.Requirement{{Path: "github.com/acme/b", Version: mustVer(t, "v1.0.0")}}},
	}
	if err := mod.VerifyGetAcrossRoots(wsRootsOK, []mod.GetRequest{{Path: "github.com/acme/c", Version: mustVer(t, "v1.2.0")}}, nil, loader); err != nil {
		t.Fatalf("VerifyGetAcrossRoots should allow matching downgrade across roots, got %v", err)
	}
}

func TestPureMVSProperty(t *testing.T) {
	candidates := []string{"v0.1.0", "v0.9.0", "v1.0.0", "v1.2.0", "v2.0.0", "v2.3.1", "v3.0.0"}
	mods := []string{"github.com/acme/m1", "github.com/acme/m2", "github.com/acme/m3", "github.com/acme/m4"}

	rapid.Check(t, func(rt *rapid.T) {
		// Generate a random requirement graph over mods × candidates (allowing cycles & cross-major edges!).
		graph := make(map[string][]mod.Requirement)
		for _, m := range mods {
			for _, vStr := range candidates {
				var reqs []mod.Requirement
				for _, target := range mods {
					if target == m || !rapid.Bool().Draw(rt, "edge_"+m+"_"+vStr+"_"+target) {
						continue
					}
					tv := mustVer(t, rapid.SampledFrom(candidates).Draw(rt, "tv_"+m+"_"+vStr+"_"+target))
					reqs = append(reqs, mod.Requirement{Path: target, Version: tv})
				}
				graph[m+"@"+vStr] = reqs
			}
		}

		var rootReqs []mod.Requirement
		for _, m := range mods {
			if rapid.Bool().Draw(rt, "root_"+m) {
				rv := mustVer(t, rapid.SampledFrom(candidates).Draw(rt, "rv_"+m))
				rootReqs = append(rootReqs, mod.Requirement{Path: m, Version: rv})
			}
		}

		loaderA := func(p string, v mod.Version) ([]mod.Requirement, error) {
			return slices.Clone(graph[p+"@"+v.String()]), nil
		}
		loaderReversed := func(p string, v mod.Version) ([]mod.Requirement, error) {
			cp := slices.Clone(graph[p+"@"+v.String()])
			slices.Reverse(cp)
			return cp, nil
		}

		revRoot := slices.Clone(rootReqs)
		slices.Reverse(revRoot)

		listA, edgesA, err := mod.BuildList([]mod.RootModule{{Name: "github.com/acme/root", Requirements: rootReqs}}, nil, loaderA)
		if err != nil {
			rt.Fatalf("BuildList A failed: %v", err)
		}
		listB, edgesB, err := mod.BuildList([]mod.RootModule{{Name: "github.com/acme/root", Requirements: revRoot}}, nil, loaderReversed)
		if err != nil {
			rt.Fatalf("BuildList B failed: %v", err)
		}
		if !slices.Equal(listA, listB) || !slices.Equal(edgesA, edgesB) {
			rt.Fatalf("BuildList depended on requirement order: A=%v vs B=%v", listA, listB)
		}

		// Verify MVS optimality: every selected version equals the exact maximum across all reachable edges!
		wantMax := make(map[string]mod.Version)
		for _, e := range edgesA {
			if cur, ok := wantMax[e.Path]; !ok || mod.Compare(e.Version, cur) > 0 {
				wantMax[e.Path] = e.Version
			}
		}
		if len(listA) != len(wantMax) {
			rt.Fatalf("selected count %d != reachable count %d", len(listA), len(wantMax))
		}
		for _, sel := range listA {
			if wantMax[sel.Path] != sel.Version {
				rt.Fatalf("path %s selected %s, want max %s", sel.Path, sel.Version, wantMax[sel.Path])
			}
		}
	})
}

func encodeRawGitTree(t *testing.T, format mod.ObjectFormat, items []struct {
	mode string
	name string
	oid  []byte
}) (raw []byte, treeOID []byte) {
	t.Helper()
	sorted := slices.Clone(items)
	slices.SortFunc(sorted, func(a, b struct {
		mode string
		name string
		oid  []byte
	}) int {
		ka, kb := a.name, b.name
		if a.mode == "40000" {
			ka += "/"
		}
		if b.mode == "40000" {
			kb += "/"
		}
		return strings.Compare(ka, kb)
	})
	var buf bytes.Buffer
	for _, it := range sorted {
		buf.WriteString(it.mode)
		buf.WriteByte(' ')
		buf.WriteString(it.name)
		buf.WriteByte(0)
		buf.Write(it.oid)
	}
	raw = buf.Bytes()
	gf, err := format.GitFormat()
	if err != nil {
		t.Fatal(err)
	}
	id, err := object.ComputeID(context.Background(), gf, object.KindTree, object.NewBytesContent(raw))
	if err != nil {
		t.Fatal(err)
	}
	return raw, id.RawBytes()
}

func TestArchiveValidationMaterializationAndTreeBinding(t *testing.T) {
	// 1. Path & case-collision & nested pb.yaml rules (`REQ-mod-include-root`, `REQ-mod-archive-format`).
	for _, badPath := range []string{
		"", "/abs.proto", "trailing/", "a//b.proto", "./a.proto", "../a.proto",
		"win:bad.proto", "traildot./a.proto", "trailspace /a.proto",
		"con.proto", "dir/LPT1.txt", "dir/com¹.proto", "ctrl\x07.proto",
	} {
		if err := mod.ValidatePathEntry(badPath); err == nil {
			t.Fatalf("ValidatePathEntry(%q) succeeded, expected error", badPath)
		}
	}
	if err := mod.ValidatePaths([]string{"acme/v1/User.proto", "acme/v1/user.proto"}); !errors.Is(err, mod.ErrArchiveCollision) {
		t.Fatalf("expected case-folding file collision, got %v", err)
	}
	if err := mod.ValidatePaths([]string{"acme/v1", "acme/V1/user.proto"}); !errors.Is(err, mod.ErrArchiveCollision) {
		t.Fatalf("expected file-vs-directory case collision, got %v", err)
	}
	// Nested pb.yaml / case-folded PB.yaml / directory pb.yaml/... MUST fail (`REQ-mod-include-root`, `REQ-mod-archive-format`).
	for _, badFiles := range [][]mod.ArchiveFile{
		{
			{Path: "pb.yaml", Kind: mod.KindFile, Data: []byte("module: github.com/acme/a\nroot: proto\n")},
			{Path: "proto/sub/pb.yaml", Kind: mod.KindFile, Data: []byte("module: github.com/acme/b\n")},
		},
		{
			{Path: "pb.yaml", Kind: mod.KindFile, Data: []byte("module: github.com/acme/a\nroot: proto\n")},
			{Path: "proto/sub/PB.yaml", Kind: mod.KindFile, Data: []byte("module: github.com/acme/b\n")},
		},
		{
			{Path: "pb.yaml", Kind: mod.KindFile, Data: []byte("module: github.com/acme/a\nroot: proto\n")},
			{Path: "proto/pb.yaml", Kind: mod.KindSymlink, Data: []byte("../other")},
		},
	} {
		var badZip bytes.Buffer
		if _, err := mod.WriteZip(&badZip, badFiles, "proto"); !errors.Is(err, mod.ErrNestedManifest) {
			t.Fatalf("expected ErrNestedManifest for %+v, got %v", badFiles, err)
		}
	}
	for _, badRootFiles := range [][]mod.ArchiveFile{
		{{Path: "PB.yaml", Kind: mod.KindFile, Data: []byte("module: github.com/acme/a\n")}},
		{{Path: "pb.yaml/foo.proto", Kind: mod.KindFile, Data: []byte("syntax = \"proto3\";\n")}},
	} {
		var badZip bytes.Buffer
		if _, err := mod.WriteZip(&badZip, badRootFiles, "."); !errors.Is(err, mod.ErrArchiveEntry) {
			t.Fatalf("expected ErrArchiveEntry for %+v, got %v", badRootFiles, err)
		}
	}

	// Crafted ZIPs with directory headers or non-Unix CreatorVersion MUST fail DigestZip!
	{
		var rawZip bytes.Buffer
		zw := zip.NewWriter(&rawZip)
		dirHdr := &zip.FileHeader{Name: "dir/", Method: zip.Store}
		dirHdr.SetMode(0o755 | os.ModeDir)
		_, _ = zw.CreateHeader(dirHdr)
		_ = zw.Close()
		if _, _, _, _, err := mod.DigestZip(bytes.NewReader(rawZip.Bytes()), int64(rawZip.Len())); !errors.Is(err, mod.ErrZipInvalid) {
			t.Fatalf("expected ErrZipInvalid for directory header in zip, got %v", err)
		}

		rawZip.Reset()
		zw = zip.NewWriter(&rawZip)
		dosHdr := &zip.FileHeader{Name: "a.proto", Method: zip.Store, CreatorVersion: 0}
		w, _ := zw.CreateHeader(dosHdr)
		_, _ = w.Write([]byte("syntax = \"proto3\";\n"))
		_ = zw.Close()
		if _, _, _, _, err := mod.DigestZip(bytes.NewReader(rawZip.Bytes()), int64(rawZip.Len())); !errors.Is(err, mod.ErrZipInvalid) {
			t.Fatalf("expected ErrZipInvalid for non-Unix CreatorVersion, got %v", err)
		}
	}

	// 2. MaterializeReadOnly (`REQ-mod-archive-format`): carries 120000 symlink & 160000 gitlink for tree fidelity,
	// NEVER materializes symlinks, gitlinks, or executable bits on disk!
	subOID := strings.Repeat("c", 40)
	var zbuf bytes.Buffer
	h1, err := mod.WriteZip(&zbuf, []mod.ArchiveFile{
		{Path: "pb.yaml", Kind: mod.KindFile, Data: []byte("module: github.com/acme/api\n")},
		{Path: "acme/v1/user.proto", Kind: mod.KindFile, Exec: true, Data: []byte("syntax = \"proto3\";\n")},
		{Path: "evil.proto", Kind: mod.KindSymlink, Data: []byte("/etc/passwd")},
		{Path: "vendor/sub", Kind: mod.KindSubmodule, Data: []byte(subOID)},
	}, ".")
	if err != nil {
		t.Fatalf("WriteZip: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "cache-out")
	if err := mod.MaterializeReadOnly(bytes.NewReader(zbuf.Bytes()), int64(zbuf.Len()), h1, dest); err != nil {
		t.Fatalf("MaterializeReadOnly: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "evil.proto")); !os.IsNotExist(err) {
		t.Fatalf("symlink evil.proto was materialized on disk: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "vendor", "sub")); !os.IsNotExist(err) {
		t.Fatalf("submodule vendor/sub was materialized on disk: %v", err)
	}
	st, err := os.Stat(filepath.Join(dest, "acme", "v1", "user.proto"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o111 != 0 {
		t.Fatalf("materialized file retained executable permission bits: %o", st.Mode())
	}

	// 3. End-to-end Merkle Tree-Skeleton Binding (`REQ-mod-tree-binding` & `REQ-trust-merkle-skeleton`)
	// across BOTH SHA-1 and SHA-256 for `<subpath>/pb.yaml` with `root: api/proto` AND non-proto sibling files in `<module_dir>`!
	for _, format := range []mod.ObjectFormat{mod.ObjectSHA1, mod.ObjectSHA256} {
		t.Run(string(format), func(t *testing.T) {
			modYAML := []byte("module: github.com/acme/mono/services/billing\nroot: api/proto\n")
			protoBytes := []byte("edition = \"2023\";\npackage acme.billing.v1;\n")

			var modZip bytes.Buffer
			dig, err := mod.WriteZip(&modZip, []mod.ArchiveFile{
				{Path: "pb.yaml", Kind: mod.KindFile, Data: modYAML},
				{Path: "api/proto/billing/v1/invoice.proto", Kind: mod.KindFile, Data: protoBytes},
			}, "api/proto")
			if err != nil {
				t.Fatalf("WriteZip: %v", err)
			}
			if _, _, _, err := mod.VerifyZip(bytes.NewReader(modZip.Bytes()), int64(modZip.Len()), dig); err != nil {
				t.Fatalf("VerifyZip: %v", err)
			}

			// Build authentic Git tree hierarchy:
			// <repo_root> -> services -> billing (holds pb.yaml, go.mod [unfetched!], and api) -> api -> proto -> billing/v1/invoice.proto
			pbBlobOID := mustGitBlob(t, format, modYAML)
			unfetchedGoModOID := mustGitBlob(t, format, []byte("module example.com/ignored\n"))
			protoSubtreeOID := mustBuildSubtree(t, format, []object.PathEntry{
				mustNewFilePathEntry(t, format, "billing/v1/invoice.proto", false, protoBytes),
			})

			apiTreeRaw, apiTreeOID := encodeRawGitTree(t, format, []struct {
				mode string
				name string
				oid  []byte
			}{
				{mode: "40000", name: "proto", oid: protoSubtreeOID},
			})
			billingTreeRaw, billingTreeOID := encodeRawGitTree(t, format, []struct {
				mode string
				name string
				oid  []byte
			}{
				{mode: "100644", name: "pb.yaml", oid: pbBlobOID},
				{mode: "100644", name: "go.mod", oid: unfetchedGoModOID}, // non-proto file in <module_dir> stays out of ZIP!
				{mode: "40000", name: "api", oid: apiTreeOID},
			})
			servicesTreeRaw, servicesTreeOID := encodeRawGitTree(t, format, []struct {
				mode string
				name string
				oid  []byte
			}{
				{mode: "40000", name: "billing", oid: billingTreeOID},
			})
			repoRootTreeRaw, repoRootTreeOID := encodeRawGitTree(t, format, []struct {
				mode string
				name string
				oid  []byte
			}{
				{mode: "40000", name: "services", oid: servicesTreeOID},
			})

			commitRaw := []byte("tree " + hex.EncodeToString(repoRootTreeOID) + "\nauthor Test <t@example.com> 1700000000 +0000\n\nmsg\n")
			treePath := [][]byte{repoRootTreeRaw, servicesTreeRaw, billingTreeRaw, apiTreeRaw}

			if err := mod.VerifyTreeBinding(format, commitRaw, "services/billing", "api/proto", treePath, bytes.NewReader(modZip.Bytes()), int64(modZip.Len())); err != nil {
				t.Fatalf("VerifyTreeBinding valid skeleton failed: %v", err)
			}

			// Adversarial Attack A: proxy flips `pb.yaml` mode in Git tree from `100644` to `120000` (symlink) or `100755`!
			spoofBillingRaw, spoofBillingOID := encodeRawGitTree(t, format, []struct {
				mode string
				name string
				oid  []byte
			}{
				{mode: "120000", name: "pb.yaml", oid: pbBlobOID},
				{mode: "40000", name: "api", oid: apiTreeOID},
			})
			spoofServicesRaw, spoofServicesOID := encodeRawGitTree(t, format, []struct {
				mode string
				name string
				oid  []byte
			}{
				{mode: "40000", name: "billing", oid: spoofBillingOID},
			})
			spoofRootRaw, spoofRootOID := encodeRawGitTree(t, format, []struct {
				mode string
				name string
				oid  []byte
			}{
				{mode: "40000", name: "services", oid: spoofServicesOID},
			})
			spoofCommit := []byte("tree " + hex.EncodeToString(spoofRootOID) + "\n\nmsg\n")
			if err := mod.VerifyTreeBinding(format, spoofCommit, "services/billing", "api/proto", [][]byte{spoofRootRaw, spoofServicesRaw, spoofBillingRaw, apiTreeRaw}, bytes.NewReader(modZip.Bytes()), int64(modZip.Len())); !errors.Is(err, mod.ErrTreeMismatch) {
				t.Fatalf("expected ErrTreeMismatch when pb.yaml in Git tree is symlink 120000, got %v", err)
			}

			// Adversarial Attack B: archive injects an extra `.proto` file inside `api/proto`!
			var injectedZip bytes.Buffer
			_, _ = mod.WriteZip(&injectedZip, []mod.ArchiveFile{
				{Path: "pb.yaml", Kind: mod.KindFile, Data: modYAML},
				{Path: "api/proto/billing/v1/invoice.proto", Kind: mod.KindFile, Data: protoBytes},
				{Path: "api/proto/billing/v1/evil.proto", Kind: mod.KindFile, Data: protoBytes},
			}, "api/proto")
			if err := mod.VerifyTreeBinding(format, commitRaw, "services/billing", "api/proto", treePath, bytes.NewReader(injectedZip.Bytes()), int64(injectedZip.Len())); !errors.Is(err, mod.ErrTreeMismatch) {
				t.Fatalf("expected ErrTreeMismatch on injected proto file, got %v", err)
			}

			// Adversarial Attack C: commit missing newline after tree header, leading-zero tree mode, or mismatched pb.yaml root!
			noNLCommit := []byte("tree " + hex.EncodeToString(repoRootTreeOID))
			if err := mod.VerifyTreeBinding(format, noNLCommit, "services/billing", "api/proto", treePath, bytes.NewReader(modZip.Bytes()), int64(modZip.Len())); !errors.Is(err, mod.ErrTreeMismatch) {
				t.Fatalf("expected ErrTreeMismatch on commit without newline, got %v", err)
			}
			var leadingZeroTree bytes.Buffer
			leadingZeroTree.WriteString("040000 services\x00")
			leadingZeroTree.Write(servicesTreeOID)
			gf, _ := format.GitFormat()
			lzRootID, _ := object.ComputeID(context.Background(), gf, object.KindTree, object.NewBytesContent(leadingZeroTree.Bytes()))
			lzCommit := []byte("tree " + lzRootID.String() + "\n\nmsg\n")
			if err := mod.VerifyTreeBinding(format, lzCommit, "services/billing", "api/proto", [][]byte{leadingZeroTree.Bytes(), servicesTreeRaw, billingTreeRaw, apiTreeRaw}, bytes.NewReader(modZip.Bytes()), int64(modZip.Len())); !errors.Is(err, mod.ErrTreeMismatch) {
				t.Fatalf("expected ErrTreeMismatch on leading-zero mode 040000, got %v", err)
			}

			// Adversarial Attack D: unsorted raw Git tree entries and null-OID tree entries MUST fail closed!
			var unsortedTree bytes.Buffer
			unsortedTree.WriteString("100644 zzz\x00")
			unsortedTree.Write(pbBlobOID)
			unsortedTree.WriteString("40000 services\x00")
			unsortedTree.Write(servicesTreeOID)
			unsortedID, _ := object.ComputeID(context.Background(), gf, object.KindTree, object.NewBytesContent(unsortedTree.Bytes()))
			unsortedCommit := []byte("tree " + unsortedID.String() + "\n\nmsg\n")
			if err := mod.VerifyTreeBinding(format, unsortedCommit, "services/billing", "api/proto", [][]byte{unsortedTree.Bytes(), servicesTreeRaw, billingTreeRaw, apiTreeRaw}, bytes.NewReader(modZip.Bytes()), int64(modZip.Len())); !errors.Is(err, mod.ErrTreeMismatch) {
				t.Fatalf("expected ErrTreeMismatch on unsorted Git tree entries, got %v", err)
			}

			var nullOIDTree bytes.Buffer
			nullOIDTree.WriteString("100644 a_null\x00")
			nullOIDTree.Write(bytes.Repeat([]byte{0}, gf.RawSize()))
			nullOIDTree.WriteString("40000 services\x00")
			nullOIDTree.Write(servicesTreeOID)
			nullTreeID, _ := object.ComputeID(context.Background(), gf, object.KindTree, object.NewBytesContent(nullOIDTree.Bytes()))
			nullCommit := []byte("tree " + nullTreeID.String() + "\n\nmsg\n")
			if err := mod.VerifyTreeBinding(format, nullCommit, "services/billing", "api/proto", [][]byte{nullOIDTree.Bytes(), servicesTreeRaw, billingTreeRaw, apiTreeRaw}, bytes.NewReader(modZip.Bytes()), int64(modZip.Len())); !errors.Is(err, mod.ErrTreeMismatch) {
				t.Fatalf("expected ErrTreeMismatch on null-OID Git tree entry, got %v", err)
			}
		})
	}
}

func mustGitBlob(t testing.TB, format mod.ObjectFormat, data []byte) []byte {
	t.Helper()
	gf, err := format.GitFormat()
	if err != nil {
		t.Fatal(err)
	}
	id, err := object.ComputeID(context.Background(), gf, object.KindBlob, object.NewBytesContent(data))
	if err != nil {
		t.Fatal(err)
	}
	return id.RawBytes()
}

func mustNewFilePathEntry(t testing.TB, format mod.ObjectFormat, relPath string, exec bool, data []byte) object.PathEntry {
	t.Helper()
	gf, err := format.GitFormat()
	if err != nil {
		t.Fatal(err)
	}
	blobObj, err := object.NewBlob(context.Background(), gf, object.NewBytesContent(data))
	if err != nil {
		t.Fatal(err)
	}
	mode := object.ModeRegular
	if exec {
		mode = object.ModeExecutable
	}
	pe, err := object.NewPathEntry(relPath, mode, blobObj)
	if err != nil {
		t.Fatal(err)
	}
	return pe
}

func mustBuildSubtree(t testing.TB, format mod.ObjectFormat, entries []object.PathEntry) []byte {
	t.Helper()
	gf, err := format.GitFormat()
	if err != nil {
		t.Fatal(err)
	}
	tr, err := object.PutPaths(context.Background(), gf, nil, entries...)
	if err != nil {
		t.Fatal(err)
	}
	return tr.ID().RawBytes()
}

func TestTreeBindingProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]mod.ObjectFormat{mod.ObjectSHA1, mod.ObjectSHA256}).Draw(rt, "format")
		subpath := rapid.SampledFrom([]string{"", "proto", "services/billing"}).Draw(rt, "subpath")
		root := rapid.SampledFrom([]string{".", "proto", "api/v1"}).Draw(rt, "root")
		execManifest := rapid.Bool().Draw(rt, "execManifest")
		protoBody := []byte(rapid.StringMatching(`[a-z0-9_;\n ]{1,48}`).Draw(rt, "protoBody"))
		protoRel := rapid.SampledFrom([]string{"a.proto", "v1/user.proto", "acme/v1/order.proto"}).Draw(rt, "protoRel")

		modYAML := []byte("module: github.com/acme/test\n")
		if root != "." {
			modYAML = []byte("module: github.com/acme/test\nroot: " + root + "\n")
		}

		archProtoPath := protoRel
		if root != "." {
			archProtoPath = root + "/" + protoRel
		}
		var zipBuf bytes.Buffer
		_, err := mod.WriteZip(&zipBuf, []mod.ArchiveFile{
			{Path: "pb.yaml", Kind: mod.KindFile, Exec: execManifest, Data: modYAML},
			{Path: archProtoPath, Kind: mod.KindFile, Data: protoBytesClone(protoBody)},
		}, root)
		if err != nil {
			rt.Fatalf("WriteZip: %v", err)
		}

		// Build matching Git commit & Merkle treePath from bottom (<root>) up to <repo_root>.
		leafEntries := []object.PathEntry{
			mustNewFilePathEntry(t, format, protoRel, false, protoBody),
		}
		if root == "." {
			leafEntries = append(leafEntries, mustNewFilePathEntry(t, format, "pb.yaml", execManifest, modYAML))
		}
		curOID := mustBuildSubtree(t, format, leafEntries)

		segs, err := mod.AncestorSegments(subpath, root)
		if err != nil {
			rt.Fatal(err)
		}
		var modDirIdx = -1
		if root != "." {
			if subpath == "" {
				modDirIdx = 0
			} else {
				modDirIdx = len(strings.Split(subpath, "/"))
			}
		}

		treePath := make([][]byte, len(segs))
		for i := len(segs) - 1; i >= 0; i-- {
			items := []struct {
				mode string
				name string
				oid  []byte
			}{
				{mode: "40000", name: segs[i], oid: curOID},
			}
			if i == modDirIdx {
				pbMode := "100644"
				if execManifest {
					pbMode = "100755"
				}
				items = append(items, struct {
					mode string
					name string
					oid  []byte
				}{mode: pbMode, name: "pb.yaml", oid: mustGitBlob(t, format, modYAML)})
			}
			rawTree, parentOID := encodeRawGitTree(t, format, items)
			treePath[i] = rawTree
			curOID = parentOID
		}

		commitRaw := []byte("tree " + hex.EncodeToString(curOID) + "\n\nmsg\n")
		if err := mod.VerifyTreeBinding(format, commitRaw, subpath, root, treePath, bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len())); err != nil {
			rt.Fatalf("VerifyTreeBinding rejected authentic tree: %v", err)
		}

		// Mutating protoBody by 1 byte in the archive MUST always fail VerifyTreeBinding!
		tampered := append(protoBytesClone(protoBody), '!')
		var badZip bytes.Buffer
		_, _ = mod.WriteZip(&badZip, []mod.ArchiveFile{
			{Path: "pb.yaml", Kind: mod.KindFile, Exec: execManifest, Data: modYAML},
			{Path: archProtoPath, Kind: mod.KindFile, Data: tampered},
		}, root)
		if err := mod.VerifyTreeBinding(format, commitRaw, subpath, root, treePath, bytes.NewReader(badZip.Bytes()), int64(badZip.Len())); !errors.Is(err, mod.ErrTreeMismatch) {
			rt.Fatalf("VerifyTreeBinding accepted tampered archive: %v", err)
		}
	})
}

func protoBytesClone(b []byte) []byte { return slices.Clone(b) }

func TestGraphUnsortedInputsDoNotMutateCallerSlices(t *testing.T) {
	v1 := mustVer(t, "v1.0.0")
	v2 := mustVer(t, "v1.2.0")

	rootBReqs := []mod.Requirement{
		{Path: "example.com/mod/z", Version: v2},
		{Path: "example.com/mod/a", Version: v1},
	}
	rootAReqs := []mod.Requirement{
		{Path: "example.com/mod/m", Version: v1},
	}
	roots := []mod.RootModule{
		{Name: "example.com/root/b", Requirements: rootBReqs},
		{Name: "example.com/root/a", Requirements: rootAReqs},
	}
	depAReqs := []mod.Requirement{
		{Path: "example.com/mod/z", Version: v1},
		{Path: "example.com/mod/c", Version: v1},
	}

	edges, err := mod.Graph(roots, map[string]bool{
		"example.com/root/a": true,
		"example.com/root/b": true,
	}, func(p string, v mod.Version) ([]mod.Requirement, error) {
		if p == "example.com/mod/a" && v == v1 {
			return depAReqs, nil
		}
		return nil, nil
	})
	if err != nil {
		t.Fatalf("Graph: %v", err)
	}

	// Caller slices must remain in their original unsorted order.
	if roots[0].Name != "example.com/root/b" || rootBReqs[0].Path != "example.com/mod/z" || depAReqs[0].Path != "example.com/mod/z" {
		t.Fatalf("Graph mutated caller slices: roots=%+v rootBReqs=%+v depAReqs=%+v", roots, rootBReqs, depAReqs)
	}

	// Emitted BFS edges must be deterministically sorted by root name and requirement path/version.
	want := []mod.Edge{
		{Requirer: "example.com/root/a", Path: "example.com/mod/m", Version: v1},
		{Requirer: "example.com/root/b", Path: "example.com/mod/a", Version: v1},
		{Requirer: "example.com/root/b", Path: "example.com/mod/z", Version: v2},
		{Requirer: "example.com/mod/a@v1.0.0", Path: "example.com/mod/c", Version: v1},
		{Requirer: "example.com/mod/a@v1.0.0", Path: "example.com/mod/z", Version: v1},
	}
	if !slices.Equal(edges, want) {
		t.Fatalf("Graph edges = %+v, want %+v", edges, want)
	}
}

func TestComposeReplacementsSymlinkCanonicalizationAndMaterializeSinglePass(t *testing.T) {
	wsRoot := t.TempDir()
	realVendor := filepath.Join(wsRoot, "vendor", "common")
	if err := os.MkdirAll(realVendor, 0o755); err != nil {
		t.Fatal(err)
	}
	linkVendor := filepath.Join(wsRoot, "vendor_link")
	if err := os.Symlink(realVendor, linkVendor); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	otherVendor := filepath.Join(wsRoot, "vendor", "other")
	if err := os.MkdirAll(otherVendor, 0o755); err != nil {
		t.Fatal(err)
	}

	mA, err := config.ParseManifest([]byte("module: example.com/acme/a\nreplace:\n  example.com/ext/common: ../vendor/common\n"))
	if err != nil {
		t.Fatal(err)
	}
	mB, err := config.ParseManifest([]byte("module: example.com/acme/b\nreplace:\n  example.com/ext/common: ../vendor_link\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(wsRoot, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	resolved, err := mod.ComposeReplacements(wsRoot, &config.WorkFile{Use: []string{"a", "b"}}, []config.MemberManifest{
		{UseDir: "a", Manifest: mA},
		{UseDir: "b", Manifest: mB},
	})
	if err != nil {
		t.Fatalf("ComposeReplacements rejected symlink-equivalent member replacements: %v", err)
	}
	canonVendor, _ := config.EvalExistingPath(realVendor)
	if got := resolved["example.com/ext/common"].AbsDir; got != canonVendor {
		t.Fatalf("resolved AbsDir = %q, want %q", got, canonVendor)
	}

	// Distinct physical directories must still fail closed with ErrReplaceConflict.
	mC, err := config.ParseManifest([]byte("module: example.com/acme/c\nreplace:\n  example.com/ext/common: ../vendor/other\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsRoot, "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := mod.ComposeReplacements(wsRoot, &config.WorkFile{Use: []string{"a", "c"}}, []config.MemberManifest{
		{UseDir: "a", Manifest: mA},
		{UseDir: "c", Manifest: mC},
	}); !errors.Is(err, mod.ErrReplaceConflict) {
		t.Fatalf("expected ErrReplaceConflict on distinct directories, got %v", err)
	}

	// Single-pass MaterializeReadOnly must reject mismatched digests BEFORE creating destDir,
	// and materialize regular files read-only while skipping symlinks and gitlinks.
	var zipBuf bytes.Buffer
	h1, err := mod.WriteZip(&zipBuf, []mod.ArchiveFile{
		{Path: "pb.yaml", Kind: mod.KindFile, Data: []byte("module: example.com/ext/common\n")},
		{Path: "v1/a.proto", Kind: mod.KindFile, Exec: true, Data: []byte("syntax = \"proto3\";\n")},
		{Path: "v1/link.proto", Kind: mod.KindSymlink, Data: []byte("a.proto")},
		{Path: "v1/sub", Kind: mod.KindSubmodule, Data: []byte("0123456789abcdef0123456789abcdef01234567")},
	}, ".")
	if err != nil {
		t.Fatal(err)
	}

	badDest := filepath.Join(wsRoot, "should_not_exist")
	wrongH1 := "h1:" + strings.Repeat("A", 43) + "="
	if err := mod.MaterializeReadOnly(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()), wrongH1, badDest); !errors.Is(err, mod.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch, got %v", err)
	}
	if _, err := os.Lstat(badDest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MaterializeReadOnly created destDir on digest failure: stat err=%v", err)
	}

	goodDest := filepath.Join(wsRoot, "extracted")
	if err := mod.MaterializeReadOnly(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()), h1, goodDest); err != nil {
		t.Fatalf("MaterializeReadOnly(valid): %v", err)
	}
	st, err := os.Lstat(filepath.Join(goodDest, "v1", "a.proto"))
	if err != nil || st.Mode().Perm()&0o111 != 0 {
		t.Fatalf("expected non-executable regular file v1/a.proto, stat=%v err=%v", st, err)
	}
	for _, skipped := range []string{"v1/link.proto", "v1/sub"} {
		if _, err := os.Lstat(filepath.Join(goodDest, filepath.FromSlash(skipped))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s not materialized, got err=%v", skipped, err)
		}
	}
}
