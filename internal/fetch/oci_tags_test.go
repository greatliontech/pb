package fetch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"pgregory.net/rapid"
)

func TestSplitOCIPluginRef(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ref      string
		wantRepo string
		wantTag  string
		wantErr  bool
	}{
		{
			ref:      "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
			wantRepo: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go",
			wantTag:  "v1.36.12",
		},
		{
			ref:      "localhost:5000/acme/protoc-gen-custom:v0.1.0-rc.1",
			wantRepo: "localhost:5000/acme/protoc-gen-custom",
			wantTag:  "v0.1.0-rc.1",
		},
		{
			ref:      "docker.io/library/plugin:latest",
			wantRepo: "docker.io/library/plugin",
			wantTag:  "latest",
		},
		{
			ref:      "registry.example.com:8443/team/sub/plugin:v2.4",
			wantRepo: "registry.example.com:8443/team/sub/plugin",
			wantTag:  "v2.4",
		},
		{ref: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go", wantErr: true},
		{ref: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", wantErr: true},
		{ref: "docker.io/plugin:v1.0.0", wantErr: true},
		{ref: "localhost:5000/org/plugin", wantErr: true},
		{ref: "ghcr.io/org/plugin:", wantErr: true},
		{ref: "ghcr.io/org/plugin:v1.0.0+build", wantErr: true},
		{ref: "", wantErr: true},
	}
	for _, tc := range cases {
		repo, tag, err := SplitOCIPluginRef(tc.ref)
		if tc.wantErr {
			if err == nil {
				t.Errorf("SplitOCIPluginRef(%q) = (%q, %q, nil), want error", tc.ref, repo, tag)
			}
			continue
		}
		if err != nil {
			t.Errorf("SplitOCIPluginRef(%q) unexpected error: %v", tc.ref, err)
			continue
		}
		if repo != tc.wantRepo || tag != tc.wantTag {
			t.Errorf("SplitOCIPluginRef(%q) = (%q, %q), want (%q, %q)", tc.ref, repo, tag, tc.wantRepo, tc.wantTag)
		}
	}
}

func TestPluginVersionTagParsingAndOrderingTable(t *testing.T) {
	t.Parallel()
	stableWant := map[string]bool{
		"v0.0.0":                          true,
		"v1.2":                            true,
		"v1.36.12":                        true,
		"v1.2.3.4":                        true,
		"v99999999999999999999999999.0.1": true,
		"v1.36.12-rc.1":                   false,
		"v1.36.12-0.20260101000000-abc":   false,
		"v1":                              false,
		"1.2.3":                           false,
		"v01.2.3":                         false,
		"v1.02.3":                         false,
		"v1.2.3-01":                       false,
		"v1.2.3-":                         false,
		"v1.2.3-a..b":                     false,
		"v1.2.3-.a":                       false,
		"v1.2.3.sig":                      false,
		"v1.2.3+meta":                     false,
		"latest":                          false,
		"sha256-deadbeef.sig":             false,
		"":                                false,
	}
	for tag, want := range stableWant {
		if got := IsStablePluginVersionTag(tag); got != want {
			t.Errorf("IsStablePluginVersionTag(%q) = %v, want %v", tag, got, want)
		}
	}
	versionWant := map[string]bool{
		"v1.36.12":                      true,
		"v1.2":                          true,
		"v1.36.12-rc.1":                 true,
		"v1.0.0-0a":                     true,
		"v1.36.12-0.20260101000000-abc": true,
		"latest":                        false,
		"v1":                            false,
		"v01.2.3":                       false,
		"v1.2.3-01":                     false,
		"v1.2.3.sig":                    false,
		"":                              false,
	}
	for tag, want := range versionWant {
		if got := IsPluginVersionTag(tag); got != want {
			t.Errorf("IsPluginVersionTag(%q) = %v, want %v", tag, got, want)
		}
	}

	// Strictly increasing total order across boundary shapes (including uppercase
	// and leading-zero alphanumeric prerelease identifiers per SemVer 2.0).
	ordered := []string{
		"v0.0.1-alpha",
		"v0.0.1-alpha.1",
		"v0.0.1-alpha.beta",
		"v0.0.1-beta",
		"v0.0.1-beta.2",
		"v0.0.1-beta.11",
		"v0.0.1-rc.1",
		"v0.0.1",
		"v1.0.0-01-abc",
		"v1.0.0-0a",
		"v1.0.0-RC.1",
		"v1.0.0-rc.1",
		"v1.0.0",
		"v1.2-rc.1",
		"v1.2",
		"v1.2.0-rc.1",
		"v1.2.0",
		"v1.2.1",
		"v1.9.0",
		"v1.10.0",
		"v1.36.11",
		"v1.36.12-0.20260101000000-abc",
		"v1.36.12",
		"v18446744073709551615.0.0",
		"v18446744073709551616.0.0",
	}
	for i := range ordered {
		if c, ok := ComparePluginVersionTag(ordered[i], ordered[i]); !ok || c != 0 {
			t.Fatalf("ComparePluginVersionTag(%q, %q) = (%d, %v), want (0, true)", ordered[i], ordered[i], c, ok)
		}
		for j := i + 1; j < len(ordered); j++ {
			if c, ok := ComparePluginVersionTag(ordered[i], ordered[j]); !ok || c >= 0 {
				t.Fatalf("ComparePluginVersionTag(%q, %q) = (%d, %v), want (<0, true)", ordered[i], ordered[j], c, ok)
			}
			if c, ok := ComparePluginVersionTag(ordered[j], ordered[i]); !ok || c <= 0 {
				t.Fatalf("ComparePluginVersionTag(%q, %q) = (%d, %v), want (>0, true)", ordered[j], ordered[i], c, ok)
			}
		}
	}

	// Invalid tags return ok=false.
	for _, bad := range []string{"", "latest", "v1", "v01.0.0", "v1.2.3-01", "v1.2.3-", "v1.2.3.sig", "v1.2.3+1"} {
		if _, ok := ComparePluginVersionTag(bad, "v1.0.0"); ok {
			t.Errorf("ComparePluginVersionTag(%q, v1.0.0) ok=true, want false", bad)
		}
		if _, ok := ComparePluginVersionTag("v1.0.0", bad); ok {
			t.Errorf("ComparePluginVersionTag(v1.0.0, %q) ok=true, want false", bad)
		}
	}

	// HighestPluginVersionTag ignores non-version, signature, and prerelease tags.
	if got := HighestPluginVersionTag([]string{"latest", "sha256-abc.sig", "v2.0.0-rc.1", "v1.9.0", "v1.18.1", "v1.2"}); got != "v1.18.1" {
		t.Fatalf("HighestPluginVersionTag = %q, want v1.18.1", got)
	}
	if got := HighestPluginVersionTag([]string{"latest", "v1.0.0-rc.1", "main"}); got != "" {
		t.Fatalf("HighestPluginVersionTag(no stable) = %q, want empty", got)
	}

	// ShouldAdvancePluginTag enforces strictly forward stable upgrades only.
	advCases := []struct {
		cur, latest string
		want        bool
	}{
		{"v1.36.11", "v1.36.12", true},
		{"v1.36.12", "v1.36.12", false},
		{"v1.36.13", "v1.36.12", false},
		{"v1.36.12-rc.1", "v1.36.12", true},
		{"v1.0.0-RC.1", "v1.0.0", true},
		{"v1.0.0-0a", "v1.0.0", true},
		{"v1.0.0-01-abc", "v1.0.0", true},
		{"v1.36.12-0.20260101000000-abc", "v1.36.12", true},
		{"v1.37.0-rc.1", "v1.36.12", false},
		{"v1.36.11", "v1.36.12-rc.1", false},
		{"latest", "v1.36.12", false},
		{"v1.36.11", "latest", false},
		{"v1.2", "v1.10", true},
	}
	for _, tc := range advCases {
		if got := ShouldAdvancePluginTag(tc.cur, tc.latest); got != tc.want {
			t.Errorf("ShouldAdvancePluginTag(%q, %q) = %v, want %v", tc.cur, tc.latest, got, tc.want)
		}
	}
}

func genPluginVersionTag(t *rapid.T) string {
	nCore := rapid.IntRange(2, 4).Draw(t, "nCore")
	core := make([]string, nCore)
	for i := range nCore {
		// Include small values and >uint64 decimal values.
		if rapid.Bool().Draw(t, "huge") {
			core[i] = rapid.StringMatching(`[1-9][0-9]{19,22}`).Draw(t, "bigSeg")
		} else {
			core[i] = rapid.StringMatching(`0|[1-9][0-9]{0,3}`).Draw(t, "seg")
		}
	}
	base := "v" + strings.Join(core, ".")
	if !rapid.Bool().Draw(t, "hasPre") {
		return base
	}
	nPre := rapid.IntRange(1, 3).Draw(t, "nPre")
	pre := make([]string, nPre)
	for i := range nPre {
		switch rapid.IntRange(0, 2).Draw(t, "preKind") {
		case 0:
			pre[i] = rapid.StringMatching(`0|[1-9][0-9]{0,4}`).Draw(t, "preNum")
		case 1:
			pre[i] = rapid.StringMatching(`[A-Za-z][A-Za-z0-9-]{0,5}`).Draw(t, "preAlpha")
		default:
			// Leading-zero alphanumeric prerelease identifier (valid SemVer 2.0 because it is non-numeric).
			pre[i] = "0" + rapid.StringMatching(`[0-9]{0,2}[A-Za-z-][A-Za-z0-9-]{0,3}`).Draw(t, "preZeroAlpha")
		}
	}
	return base + "-" + strings.Join(pre, ".")
}

func TestPluginVersionTagOrderingProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		a := genPluginVersionTag(t)
		b := genPluginVersionTag(t)
		c := genPluginVersionTag(t)

		// Reflexivity.
		if cmpAA, ok := ComparePluginVersionTag(a, a); !ok || cmpAA != 0 {
			t.Fatalf("reflexivity failed for %q: (%d, %v)", a, cmpAA, ok)
		}
		// Antisymmetry & equality iff identical string.
		ab, okAB := ComparePluginVersionTag(a, b)
		ba, okBA := ComparePluginVersionTag(b, a)
		if !okAB || !okBA || ab != -ba {
			t.Fatalf("antisymmetry failed for (%q, %q): ab=(%d,%v) ba=(%d,%v)", a, b, ab, okAB, ba, okBA)
		}
		if (ab == 0) != (a == b) {
			t.Fatalf("total order violation: (%q, %q) cmp=%d", a, b, ab)
		}
		// Transitivity.
		bc, okBC := ComparePluginVersionTag(b, c)
		ac, okAC := ComparePluginVersionTag(a, c)
		if !okBC || !okAC {
			t.Fatalf("compare failed on valid tags (%q, %q, %q)", a, b, c)
		}
		if ab <= 0 && bc <= 0 && ac > 0 {
			t.Fatalf("transitivity violated: %q <= %q <= %q but %q > %q", a, b, c, a, c)
		}
		if ab >= 0 && bc >= 0 && ac < 0 {
			t.Fatalf("transitivity violated: %q >= %q >= %q but %q < %q", a, b, c, a, c)
		}

		// ShouldAdvancePluginTag invariants.
		adv := ShouldAdvancePluginTag(a, b)
		if adv {
			if !IsStablePluginVersionTag(b) {
				t.Fatalf("ShouldAdvancePluginTag(%q, %q) recommended non-stable tag", a, b)
			}
			if ba <= 0 {
				t.Fatalf("ShouldAdvancePluginTag(%q, %q) recommended non-advancing tag (cmp=%d)", a, b, ba)
			}
		} else if IsStablePluginVersionTag(b) && ba > 0 {
			t.Fatalf("ShouldAdvancePluginTag(%q, %q) missed valid stable upgrade", a, b)
		}
	})

	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 12).Draw(t, "n")
		tags := make([]string, n)
		noise := []string{"latest", "main", "sha256-abc.sig", "v1", "v01.2.3", "v1.2.3.sig", "v1.2.3-"}
		for i := range n {
			if rapid.Bool().Draw(t, "isNoise") {
				tags[i] = rapid.SampledFrom(noise).Draw(t, "noise")
			} else {
				tags[i] = genPluginVersionTag(t)
			}
		}
		best := HighestPluginVersionTag(tags)
		reversed := slices.Clone(tags)
		slices.Reverse(reversed)
		if bestRev := HighestPluginVersionTag(reversed); bestRev != best {
			t.Fatalf("HighestPluginVersionTag not permutation-invariant: %q vs %q on %v", best, bestRev, tags)
		}
		var stable []string
		for _, tg := range tags {
			if IsStablePluginVersionTag(tg) {
				stable = append(stable, tg)
			}
		}
		if len(stable) == 0 {
			if best != "" {
				t.Fatalf("expected empty highest when no stable tags in %v, got %q", tags, best)
			}
			return
		}
		if !slices.Contains(stable, best) {
			t.Fatalf("highest %q not among stable tags %v", best, stable)
		}
		for _, st := range stable {
			if c, ok := ComparePluginVersionTag(best, st); !ok || c < 0 {
				t.Fatalf("highest %q < stable tag %q in %v", best, st, tags)
			}
		}
	})
}

func TestNewOCITagLister(t *testing.T) {
	t.Parallel()
	quietReg := func() http.Handler {
		return registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	}
	srv := httptest.NewServer(quietReg())
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	repoPath := u.Host + "/pb-plugins/protocolbuffers/go"
	for _, tag := range []string{"v1.36.11", "v1.36.12", "latest"} {
		ref, err := name.NewTag(repoPath+":"+tag, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(ref, empty.Image, remote.WithTransport(srv.Client().Transport)); err != nil {
			t.Fatalf("remote.Write(%s): %v", ref, err)
		}
	}
	lister := NewOCITagLister(srv.Client().Transport, nil, func(string) string { return "" })

	tags, err := lister(context.Background(), repoPath)
	if err != nil {
		t.Fatalf("lister returned error: %v", err)
	}
	slices.Sort(tags)
	want := []string{"latest", "v1.36.11", "v1.36.12"}
	if !slices.Equal(tags, want) {
		t.Fatalf("lister tags = %v, want %v", tags, want)
	}

	if _, err := lister(context.Background(), "not a valid repo!!"); err == nil {
		t.Fatal("expected error for invalid repository syntax")
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lister(cancelCtx, repoPath); err == nil {
		t.Fatal("expected error for canceled context")
	}

	// Authenticated registry: verify unauthenticated failure, explicit ociAuth map,
	// and getenv DOCKER_CONFIG keychain wiring.
	const authUser, authPass = "pb-ci", "secret-token"
	innerReg := quietReg()
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != authUser || pass != authPass {
			w.Header().Set("WWW-Authenticate", `Basic realm="pb-test"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		innerReg.ServeHTTP(w, r)
	}))
	t.Cleanup(authSrv.Close)
	authURL, err := url.Parse(authSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	authRepo := authURL.Host + "/acme/private-plugin"
	authRef, err := name.NewTag(authRepo+":v2.1.0", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(
		authRef,
		empty.Image,
		remote.WithTransport(authSrv.Client().Transport),
		remote.WithAuth(&authn.Basic{Username: authUser, Password: authPass}),
	); err != nil {
		t.Fatalf("remote.Write(auth): %v", err)
	}

	emptyEnv := func(string) string { return "" }
	unauthLister := NewOCITagLister(authSrv.Client().Transport, nil, emptyEnv)
	if _, err := unauthLister(context.Background(), authRepo); err == nil {
		t.Fatal("expected unauthenticated tag listing to fail against Basic-protected registry")
	}

	explicitAuthLister := NewOCITagLister(
		authSrv.Client().Transport,
		map[string]authn.AuthConfig{
			authURL.Host: {Username: authUser, Password: authPass},
		},
		emptyEnv,
	)
	gotExplicit, err := explicitAuthLister(context.Background(), authRepo)
	if err != nil || !slices.Equal(gotExplicit, []string{"v2.1.0"}) {
		t.Fatalf("explicit ociAuth lister = (%v, %v), want ([v2.1.0], nil)", gotExplicit, err)
	}

	dockerCfgDir := t.TempDir()
	cfgBody, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			authURL.Host: map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte(authUser + ":" + authPass)),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dockerCfgDir, "config.json"), cfgBody, 0o600); err != nil {
		t.Fatal(err)
	}
	envAuthLister := NewOCITagLister(authSrv.Client().Transport, nil, func(k string) string {
		if k == "DOCKER_CONFIG" {
			return dockerCfgDir
		}
		return ""
	})
	gotEnv, err := envAuthLister(context.Background(), authRepo)
	if err != nil || !slices.Equal(gotEnv, []string{"v2.1.0"}) {
		t.Fatalf("getenv DOCKER_CONFIG lister = (%v, %v), want ([v2.1.0], nil)", gotEnv, err)
	}
}
