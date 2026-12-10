package format

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-yaml/lexer"
	yamltoken "github.com/goccy/go-yaml/token"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
)

func yamlCommentsNormalized(src []byte) []string {
	var out []string
	for _, tk := range lexer.Tokenize(string(src)) {
		if tk != nil && tk.Type == yamltoken.CommentType {
			out = append(out, "#"+strings.TrimRight(tk.Value, " \t\r\n"))
		}
	}
	slices.Sort(out)
	return out
}

func TestYAMLFormattingPreservesCommentsAndCanonicalizesOrder(t *testing.T) {
	t.Run("pb.yaml reorders sections, sorts maps/lists, carries elided comments, and is idempotent", func(t *testing.T) {
		in := []byte(`# File header comment

# Trust policy block
trust: # inline trust comment
  allow_local: false # elided default carries forward
  posture: require-provenance # posture inline
  modules:
    # Module trust rule
    - san: "https://github.com/acme/*"
      issuer: https://token.actions.githubusercontent.com
      prefix: github.com/acme

# Rulesets block
rulesets:
  # zeta ruleset (unsorted)
  zeta: ./rules # inline zeta
  # buf compat ruleset
  buf: github.com/greatliontech/buf-rules@v0.1.0 # inline buf ruleset

# Lint policy
lint:
  disallow_comment_ignores: false # carried from false default
  exclude: [ "buf:PACKAGE_DIRECTORY_MATCH", "buf:COMMENT_MESSAGE" ] # inline exclude
  enable:
    # rule z
    - buf:Z_RULE # inline z
    # rule a
    - buf:A_RULE # inline a
  ignore:
    # shorthand ignore entry
    - vendor/** # inline vendor
  params:
    buf:Z_RULE:
      max_len: 120 # max len
    buf:A_RULE:
      allow_empty: true

# Generation block
generate:
  overrides:
    # CEL override
    - cel: "'github.com/acme/orders/gen/' + dir(file)" # inline cel
      option: go_package
      files:
        - "**"
    - preserve: true
      option: go_package
      files:
        - legacy/**
  plugins:
    - out: gen/go
      ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12

# Dependencies
deps: # deps header
  # Second sorted dep
  github.com/zeta/two: v2.0.0 # inline two
  # First sorted dep
  github.com/alpha/one: v1.0.0 # inline one

root: . # elided default root comment
# Module identity
module: github.com/acme/orders # inline module

# Trailing EOF comment
`)
		got1, err := FormatFile("pb.yaml", in)
		if err != nil {
			t.Fatalf("FormatFile(pb.yaml): %v", err)
		}
		got2, err := FormatFile("pb.yaml", got1)
		if err != nil {
			t.Fatalf("second FormatFile(pb.yaml): %v", err)
		}
		if !bytes.Equal(got1, got2) {
			t.Fatalf("pb.yaml formatting is not idempotent:\n%s", firstDifference(got2, got1))
		}
		wantComments := yamlCommentsNormalized(in)
		gotComments := yamlCommentsNormalized(got1)
		if !slices.Equal(gotComments, wantComments) {
			t.Fatalf("YAML comments not preserved:\n got: %q\nwant: %q\nformatted:\n%s", gotComments, wantComments, got1)
		}

		mIn, err := config.ParseManifest(in)
		if err != nil {
			t.Fatal(err)
		}
		mOut, err := config.ParseManifest(got1)
		if err != nil {
			t.Fatal(err)
		}
		plainIn, err := config.FormatManifest(mIn)
		if err != nil {
			t.Fatal(err)
		}
		plainOut, err := config.FormatManifest(mOut)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(plainIn, plainOut) {
			t.Fatalf("semantic manifest changed:\n%s", firstDifference(plainOut, plainIn))
		}
		// Verify canonical key order (`module` < `deps` < `rulesets` < `lint` < `trust`)
		text := string(got1)
		if !(strings.Index(text, "module: github.com/acme/orders") < strings.Index(text, "deps:") &&
			strings.Index(text, "deps:") < strings.Index(text, "rulesets:") &&
			strings.Index(text, "rulesets:") < strings.Index(text, "lint:") &&
			strings.Index(text, "lint:") < strings.Index(text, "trust:")) {
			t.Fatalf("top-level keys not in canonical order:\n%s", text)
		}
		if !(strings.Index(text, "github.com/alpha/one") < strings.Index(text, "github.com/zeta/two")) {
			t.Fatalf("deps keys not sorted:\n%s", text)
		}
		if !(strings.Index(text, "buf: github.com/greatliontech/buf-rules@v0.1.0") < strings.Index(text, "zeta: ./rules")) {
			t.Fatalf("rulesets keys not sorted:\n%s", text)
		}
	})

	t.Run("pb.work and *.rules.yaml preserve comments and match config.Format* when uncommented", func(t *testing.T) {
		workUncommented := []byte("{ replace: { github.com/b/two: ./two, github.com/a/one: ./one }, use: [ services/billing, . ] }\n")
		gotWork, err := FormatFile("pb.work", workUncommented)
		if err != nil {
			t.Fatal(err)
		}
		wf, err := config.ParseWork(workUncommented)
		if err != nil {
			t.Fatal(err)
		}
		wantWork, err := config.FormatWork(wf)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotWork, wantWork) {
			t.Fatalf("uncommented pb.work mismatch:\n%s", firstDifference(gotWork, wantWork))
		}

		ruleCommented := []byte(`# Custom ruleset
rules:
  - # Ensure snake_case fields
    message:
      cel: '"field " + field.name + " must be snake_case"' # dynamic message
    cel: "case(field.name) == 'lower_snake'"
    severity: error
    target: field
    kind: lint
    id: FIELD_SNAKE # rule ID
    params:
      - default: 64 # max length default
        type: int
        name: max_len
    fix:
      replacement_cel: "field.name" # quick-fix
functions:
  - cel: "s.size() > 0"
    returns: bool
    params:
      - type: string
        name: s
    name: nonEmpty # helper fn
celEnv: 1 # CEL environment version
`)
		gotRule1, err := FormatFile("custom.rules.yaml", ruleCommented)
		if err != nil {
			t.Fatalf("FormatFile(custom.rules.yaml): %v", err)
		}
		gotRule2, err := FormatFile("custom.rules.yaml", gotRule1)
		if err != nil {
			t.Fatalf("second FormatFile(custom.rules.yaml): %v", err)
		}
		if !bytes.Equal(gotRule1, gotRule2) {
			t.Fatalf("*.rules.yaml formatting not idempotent:\n%s", firstDifference(gotRule2, gotRule1))
		}
		if !slices.Equal(yamlCommentsNormalized(gotRule1), yamlCommentsNormalized(ruleCommented)) {
			t.Fatalf("*.rules.yaml comments lost:\n got: %q\nwant: %q", yamlCommentsNormalized(gotRule1), yamlCommentsNormalized(ruleCommented))
		}
	})

	t.Run("empty YAML document, blank-line mapping sequences, multiline scalar inline comments, and flow closing comments", func(t *testing.T) {
		emptyWithComments := []byte("# Header comment\n{}\n# Footer comment\n")
		gotEmpty1, err := FormatFile("pb.yaml", emptyWithComments)
		if err != nil {
			t.Fatalf("FormatFile(empty pb.yaml): %v", err)
		}
		gotEmpty2, err := FormatFile("pb.yaml", gotEmpty1)
		if err != nil {
			t.Fatalf("second FormatFile(empty pb.yaml): %v", err)
		}
		if !bytes.Equal(gotEmpty1, gotEmpty2) {
			t.Fatalf("empty pb.yaml with comments not idempotent:\n%s", firstDifference(gotEmpty2, gotEmpty1))
		}
		if !slices.Equal(yamlCommentsNormalized(gotEmpty1), yamlCommentsNormalized(emptyWithComments)) {
			t.Fatalf("empty pb.yaml comments lost:\n got: %q\nwant: %q\nformatted:\n%s",
				yamlCommentsNormalized(gotEmpty1), yamlCommentsNormalized(emptyWithComments), gotEmpty1)
		}

		seqSpaced := []byte(`celEnv: 1
rules:
  - id: FIRST_RULE
    kind: lint
    target: message
    severity: error
    message: "first"
    cel: | # inline on block header
      true

  # Comment before second mapping item after blank line
  - kind: lint

    id: SECOND_RULE
    target: field
    severity: warning
    message: "multi
      line quoted" # inline after multiline string
    cel: "true"
`)
		gotSeq1, err := FormatFile("spaced.rules.yaml", seqSpaced)
		if err != nil {
			t.Fatalf("FormatFile(spaced.rules.yaml): %v", err)
		}
		if strings.Contains(string(gotSeq1), "\n\n\n") || strings.Contains(string(gotSeq1), "after blank line\n\n  - id: SECOND_RULE") {
			t.Fatalf("unexpected blank lines in sequence of mappings:\n%s", gotSeq1)
		}
		gotSeq2, err := FormatFile("spaced.rules.yaml", gotSeq1)
		if err != nil {
			t.Fatalf("second FormatFile(spaced.rules.yaml): %v", err)
		}
		if !bytes.Equal(gotSeq1, gotSeq2) {
			t.Fatalf("spaced.rules.yaml not idempotent:\n%s", firstDifference(gotSeq2, gotSeq1))
		}
		if !slices.Equal(yamlCommentsNormalized(gotSeq1), yamlCommentsNormalized(seqSpaced)) {
			t.Fatalf("spaced.rules.yaml comments lost:\n got: %q\nwant: %q\nformatted:\n%s",
				yamlCommentsNormalized(gotSeq1), yamlCommentsNormalized(seqSpaced), gotSeq1)
		}

		flowClosing := []byte(`{
  deps: {
    github.com/z/two: v2.0.0,
    github.com/a/one: v1.0.0 # comment before inner close
  },
  module: github.com/acme/flow # comment before outer close
}
`)
		gotFlow1, err := FormatFile("pb.yaml", flowClosing)
		if err != nil {
			t.Fatalf("FormatFile(flow pb.yaml): %v", err)
		}
		gotFlow2, err := FormatFile("pb.yaml", gotFlow1)
		if err != nil {
			t.Fatalf("second FormatFile(flow pb.yaml): %v", err)
		}
		if !bytes.Equal(gotFlow1, gotFlow2) {
			t.Fatalf("flow pb.yaml not idempotent:\n%s", firstDifference(gotFlow2, gotFlow1))
		}
		if !slices.Equal(yamlCommentsNormalized(gotFlow1), yamlCommentsNormalized(flowClosing)) {
			t.Fatalf("flow pb.yaml comments lost:\n got: %q\nwant: %q\nformatted:\n%s",
				yamlCommentsNormalized(gotFlow1), yamlCommentsNormalized(flowClosing), gotFlow1)
		}

		// Multi-comment pre-`}` order, post-`}` placement after sorted map entries,
		// empty flow `{ # c1 \n } # c2` order, and same-line `{lint: {}, module: ...} # outer` isolation.
		flowOrderCases := []struct {
			name     string
			in       string
			wantText string
		}{
			{
				name:     "multiple pre-brace comments keep exact order",
				in:       "deps: {\n  github.com/a/one: v1.0.0\n  # first\n  # second\n}\n",
				wantText: "deps:\n  github.com/a/one: v1.0.0\n# first\n# second\n",
			},
			{
				name:     "post-brace comment stays after sorted map entries",
				in:       "deps: {\n  github.com/z/two: v2.0.0,\n  github.com/a/one: v1.0.0 # inline-a\n} # after-deps\n",
				wantText: "deps:\n  github.com/a/one: v1.0.0 # inline-a\n  github.com/z/two: v2.0.0\n# after-deps\n",
			},
			{
				name:     "empty flow collection with opening and closing comments preserves order",
				in:       "lint: { # c1\n} # c2\n",
				wantText: "lint: {} # c1\n# c2\n",
			},
			{
				name:     "empty flow collection does not steal same-line outer comment",
				in:       "{lint: {}, module: github.com/acme/foo} # outer\n",
				wantText: "module: github.com/acme/foo\nlint: {}\n# outer\n",
			},
		}
		for _, tc := range flowOrderCases {
			got1, err := FormatFile("pb.yaml", []byte(tc.in))
			if err != nil {
				t.Fatalf("%s: FormatFile: %v", tc.name, err)
			}
			if string(got1) != tc.wantText {
				t.Fatalf("%s:\n got:\n%s\nwant:\n%s", tc.name, got1, tc.wantText)
			}
			got2, err := FormatFile("pb.yaml", got1)
			if err != nil {
				t.Fatalf("%s: second FormatFile: %v", tc.name, err)
			}
			if !bytes.Equal(got1, got2) {
				t.Fatalf("%s: not idempotent:\n%s", tc.name, firstDifference(got2, got1))
			}
		}
	})
}

func TestProtoImportModifiersAndEmptyRPCBraces(t *testing.T) {
	in := []byte(`syntax = "proto3";

package acme.v1;

import "a.proto";
import "a.proto";
import public "a.proto";
import weak "a.proto";

service EchoService {
  rpc Semi(Req) returns (Resp);
  rpc EmptyBraces(Req) returns (Resp) { ; } // trailing rpc comment
  rpc CommentedBraces(Req) returns (Resp) {
    // keep body comment
  }
}

message Req {}
message Resp {}
`)
	got1, err := Format("echo.proto", in)
	if err != nil {
		t.Fatalf("Format: %v", err)
	}
	got2, err := Format("echo.proto", got1)
	if err != nil {
		t.Fatalf("second Format: %v", err)
	}
	if !bytes.Equal(got1, got2) {
		t.Fatalf("proto formatting not idempotent:\n%s", firstDifference(got2, got1))
	}
	text := string(got1)
	for _, wantSub := range []string{
		`import "a.proto";`,
		`import public "a.proto";`,
		`import weak "a.proto";`,
		`rpc Semi(Req) returns (Resp);`,
		`rpc EmptyBraces(Req) returns (Resp) {} // trailing rpc comment`,
		"// keep body comment",
	} {
		if !strings.Contains(text, wantSub) {
			t.Fatalf("formatted proto missing %q:\n%s", wantSub, text)
		}
	}
	if strings.Count(text, `import "a.proto";`) != 1 {
		t.Fatalf("duplicate plain import was not collapsed:\n%s", text)
	}
}

func TestYAMLIdempotenceProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		modName := "github.com/acme/" + rapid.SampledFrom([]string{"alpha", "beta", "orders"}).Draw(rt, "mod")
		depA := "github.com/dep/" + rapid.SampledFrom([]string{"one", "two", "three"}).Draw(rt, "depA")
		depB := "github.com/dep/" + rapid.SampledFrom([]string{"four", "five", "six"}).Draw(rt, "depB")
		verA := rapid.SampledFrom([]string{"v0.1.0", "v1.2.3", "v2.0.0"}).Draw(rt, "verA")
		verB := rapid.SampledFrom([]string{"v0.2.0", "v1.0.0", "v3.1.0"}).Draw(rt, "verB")
		hasHeaderComment := rapid.Bool().Draw(rt, "hdrComment")
		hasInlineComment := rapid.Bool().Draw(rt, "inlComment")
		hasEOFComment := rapid.Bool().Draw(rt, "eofComment")
		reverseOrder := rapid.Bool().Draw(rt, "reverseOrder")

		var b strings.Builder
		if hasHeaderComment {
			b.WriteString("# generated test manifest   \r\n")
		}
		writeDeps := func() {
			b.WriteString("deps:")
			if hasInlineComment {
				b.WriteString(" # pinned deps  ")
			}
			b.WriteString("\n")
			b.WriteString("  " + depB + ": " + verB + " # dep B\n")
			b.WriteString("  " + depA + ": " + verA + "\n")
		}
		writeMod := func() {
			b.WriteString("# module owner\n")
			b.WriteString("module: " + modName + "\n")
		}
		if reverseOrder {
			writeDeps()
			b.WriteString("\n\n")
			writeMod()
		} else {
			writeMod()
			writeDeps()
		}
		if hasEOFComment {
			b.WriteString("\n# end of manifest\t\n")
		}

		src := []byte(b.String())
		got1, err := FormatFile("pb.yaml", src)
		if err != nil {
			rt.Fatalf("FormatFile failed: %v\n%s", err, src)
		}
		got2, err := FormatFile("pb.yaml", got1)
		if err != nil {
			rt.Fatalf("second FormatFile failed: %v\n%s", err, got1)
		}
		if !bytes.Equal(got1, got2) {
			rt.Fatalf("not idempotent:\n%s", firstDifference(got2, got1))
		}
		if !slices.Equal(yamlCommentsNormalized(got1), yamlCommentsNormalized(src)) {
			rt.Fatalf("comments differ:\n in: %q\nout: %q", yamlCommentsNormalized(src), yamlCommentsNormalized(got1))
		}
	})
}

func TestRunVerbModesAndSafety(t *testing.T) {
	t.Run("stdin to stdout, diff, and check", func(t *testing.T) {
		unformatted := []byte("syntax=\"proto3\";\nmessage   Foo { string   id = 1 ; }\n")
		want, err := Format("<stdin>.proto", unformatted)
		if err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		err = Run(Options{
			Paths: []string{"-"},
			Stdin: bytes.NewReader(unformatted),
		}, &out)
		if err != nil {
			t.Fatalf("Run(-): %v", err)
		}
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("stdin->stdout mismatch:\n%s", firstDifference(out.Bytes(), want))
		}

		// Stdin --diff --check returns ErrUnformatted and writes unified diff.
		out.Reset()
		err = Run(Options{
			Paths: []string{"-"},
			Stdin: bytes.NewReader(unformatted),
			Diff:  true,
			Check: true,
		}, &out)
		if !errors.Is(err, ErrUnformatted) {
			t.Fatalf("expected ErrUnformatted, got %v", err)
		}
		if !strings.HasPrefix(out.String(), "--- <stdin>\n+++ <stdin>\n") {
			t.Fatalf("expected unified diff header, got %q", out.String())
		}

		// Already-formatted stdin passes --check cleanly.
		out.Reset()
		err = Run(Options{
			Paths: []string{"-"},
			Stdin: bytes.NewReader(want),
			Check: true,
		}, &out)
		if err != nil {
			t.Fatalf("expected nil on formatted stdin, got %v", err)
		}
		if out.Len() != 0 {
			t.Fatalf("expected empty check output, got %q", out.String())
		}

		// Reject '-' combined with --write or extra file paths.
		if err := Run(Options{Paths: []string{"-"}, Stdin: bytes.NewReader(want), Write: true}, &out); err == nil {
			t.Fatal("expected error combining '-' with --write")
		}
		if err := Run(Options{Paths: []string{"-", "a.proto"}, Stdin: bytes.NewReader(want)}, &out); err == nil {
			t.Fatal("expected error combining '-' with file path")
		}
	})

	t.Run("default dot target, mode-preserving write, external cache skip, and check", func(t *testing.T) {
		dir := t.TempDir()
		cacheDir := filepath.Join(dir, ".pb-cache")
		if err := os.MkdirAll(filepath.Join(cacheDir, "github.com", "acme", "dep", "@v", "v1.0.0.h1_abc.dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		cachedProto := filepath.Join(cacheDir, "github.com", "acme", "dep", "@v", "v1.0.0.h1_abc.dir", "unformatted.proto")
		cachedContent := []byte("syntax=\"proto3\";message   Cached{string x=1;}\n")
		if err := os.WriteFile(cachedProto, cachedContent, 0o444); err != nil {
			t.Fatal(err)
		}

		protoPath := filepath.Join(dir, "api", "service.proto")
		if err := os.MkdirAll(filepath.Dir(protoPath), 0o755); err != nil {
			t.Fatal(err)
		}
		rawProto := []byte("syntax=\"proto3\";\npackage acme.v1;\nmessage   Order { string id=1; }\n")
		if err := os.WriteFile(protoPath, rawProto, 0o640); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(protoPath, 0o640); err != nil {
				t.Fatal(err)
			}
		}

		yamlPath := filepath.Join(dir, "pb.yaml")
		rawYAML := []byte("# header\nroot: .\nmodule:   github.com/acme/orders  \n")
		if err := os.WriteFile(yamlPath, rawYAML, 0o644); err != nil {
			t.Fatal(err)
		}

		// List + --check without modifying disk.
		var out bytes.Buffer
		err := Run(Options{
			WorkingDir: dir,
			CacheDir:   cacheDir,
			Check:      true,
		}, &out)
		if !errors.Is(err, ErrUnformatted) {
			t.Fatalf("expected ErrUnformatted, got %v", err)
		}
		if got := out.String(); got != "api/service.proto\npb.yaml\n" {
			t.Fatalf("listed paths = %q, want %q", got, "api/service.proto\npb.yaml\n")
		}

		// Write in place preserving mode 0640 on service.proto and skipping cacheDir.
		out.Reset()
		if err := Run(Options{
			WorkingDir: dir,
			CacheDir:   cacheDir,
			Write:      true,
		}, &out); err != nil {
			t.Fatalf("Run(--write): %v", err)
		}
		if out.Len() != 0 {
			t.Fatalf("expected silent stdout on --write without --diff, got %q", out.String())
		}
		if runtime.GOOS != "windows" {
			st, err := os.Stat(protoPath)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o640 {
				t.Fatalf("file mode changed to %04o, want 0640", st.Mode().Perm())
			}
		}
		afterCached, err := os.ReadFile(cachedProto)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterCached, cachedContent) {
			t.Fatal("external cache file was unexpectedly modified")
		}

		// Second --check passes with zero unformatted files.
		if err := Run(Options{
			WorkingDir: dir,
			CacheDir:   cacheDir,
			Check:      true,
		}, &out); err != nil {
			t.Fatalf("second Run(--check): %v", err)
		}
	})

	t.Run("all-or-nothing pre-verification leaves disk untouched on parse failure", func(t *testing.T) {
		dir := t.TempDir()
		goodPath := filepath.Join(dir, "a_good.proto")
		badPath := filepath.Join(dir, "z_bad.proto")
		origGood := []byte("syntax=\"proto3\";message   Good{int32 x=1;}\n")
		origBad := []byte("syntax = \"proto3\";\nmessage Broken {")
		if err := os.WriteFile(goodPath, origGood, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(badPath, origBad, 0o644); err != nil {
			t.Fatal(err)
		}

		err := Run(Options{WorkingDir: dir, Write: true}, nil)
		if !errors.Is(err, ErrParse) {
			t.Fatalf("expected ErrParse, got %v", err)
		}
		diskGood, err := os.ReadFile(goodPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(diskGood, origGood) {
			t.Fatalf("a_good.proto was rewritten despite parse failure in z_bad.proto:\n%s", diskGood)
		}
	})

	t.Run("refuses symbolic links before modifying disk", func(t *testing.T) {
		dir := t.TempDir()
		realFile := filepath.Join(dir, "real.txt")
		if err := os.WriteFile(realFile, []byte("syntax=\"proto3\";message Sym{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		goodFile := filepath.Join(dir, "a.proto")
		origGood := []byte("syntax=\"proto3\";message   Good{}")
		if err := os.WriteFile(goodFile, origGood, 0o644); err != nil {
			t.Fatal(err)
		}
		linkFile := filepath.Join(dir, "z_link.proto")
		if err := os.Symlink(realFile, linkFile); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		err := Run(Options{WorkingDir: dir, Write: true}, nil)
		if !errors.Is(err, ErrSymlink) {
			t.Fatalf("expected ErrSymlink, got %v", err)
		}
		diskGood, err := os.ReadFile(goodFile)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(diskGood, origGood) {
			t.Fatal("a.proto was modified despite symlink target refusal")
		}
		st, err := os.Lstat(linkFile)
		if err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Fatal("z_link.proto ceased to be a symlink")
		}
	})

	t.Run("skips explicit file arguments inside external cache and preserves relative sibling display paths", func(t *testing.T) {
		base := t.TempDir()
		cfgHome := filepath.Join(base, "xdg-cfg")
		t.Setenv("HOME", cfgHome)
		t.Setenv("USERPROFILE", cfgHome)
		t.Setenv("XDG_CONFIG_HOME", cfgHome)
		t.Setenv("AppData", cfgHome)
		machineCfgPath, hasCfg, cErr := config.DefaultMachineConfigPath(runtime.GOOS, os.Getenv)
		if cErr != nil || !hasCfg {
			t.Fatalf("DefaultMachineConfigPath: path=%q has=%v err=%v", machineCfgPath, hasCfg, cErr)
		}
		if err := os.MkdirAll(filepath.Dir(machineCfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		configuredCache := filepath.Join(base, "configured-cache")
		if err := os.MkdirAll(configuredCache, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgContent := "cache: " + config.Spell(configuredCache) + "\n"
		if err := os.WriteFile(machineCfgPath, []byte(cfgContent), 0o644); err != nil {
			t.Fatal(err)
		}

		cachedFile := filepath.Join(configuredCache, "cached.proto")
		origCached := []byte("syntax=\"proto3\";message   Cached{int32 x=1;}\n")
		if err := os.WriteFile(cachedFile, origCached, 0o444); err != nil {
			t.Fatal(err)
		}

		workDir := filepath.Join(base, "work")
		siblingDir := filepath.Join(base, "sibling")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(siblingDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sibProto := filepath.Join(siblingDir, "sib.proto")
		if err := os.WriteFile(sibProto, []byte("syntax=\"proto3\";message   Sib{int32 x=1;}\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Explicit cached file argument must be skipped without error or modification.
		var out bytes.Buffer
		if err := Run(Options{
			WorkingDir: workDir,
			Paths:      []string{cachedFile},
			Write:      true,
		}, &out); err != nil {
			t.Fatalf("Run(explicit cached file): %v", err)
		}
		afterCached, err := os.ReadFile(cachedFile)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterCached, origCached) {
			t.Fatal("explicit file inside configured external cache was modified")
		}

		// Relative `../sibling` target emits `../sibling/sib.proto` in --check output.
		out.Reset()
		err = Run(Options{
			WorkingDir: workDir,
			Paths:      []string{"../sibling"},
			Check:      true,
		}, &out)
		if !errors.Is(err, ErrUnformatted) {
			t.Fatalf("expected ErrUnformatted, got %v", err)
		}
		if got := out.String(); got != "../sibling/sib.proto\n" {
			t.Fatalf("relative sibling check output = %q, want %q", got, "../sibling/sib.proto\n")
		}
	})
}

func TestFormatTestSuiteAndExplicitMachineConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// 1. Unformatted `*.test.yaml` inside project tree IS formatted during directory walk,
	//    preserving `#` comments, block-literal `|` `.proto` files, and empty `new_files: {}`!
	suitePath := filepath.Join(dir, "rules", "naming.test.yaml")
	if err := os.MkdirAll(filepath.Dir(suitePath), 0o755); err != nil {
		t.Fatal(err)
	}
	rawSuite := []byte(`# suite comment
cases:
  - want:
      - message: "bad msg"
        line: 2
        rule: NO_BAD
    files:
      b.proto: | # proto comment
        syntax = "proto3";
        message Bad {}
      a.proto: "syntax = \"proto3\";\nmessage Ok {}\n"
    params: {z_key: 1, a_key: true}
    severity: {Z_RULE: warning, A_RULE: error}
    rules: [NO_BAD]
    name: lint_case
  - new_files: {}
    old_files:
      gone.proto: |
        syntax = "proto3";
        message Gone {}
    name: breaking_empty_new
rules: [NO_BAD]
`)
	if err := os.WriteFile(suitePath, rawSuite, 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. An unformatted `sub/pb/config.yaml` inside the walked directory MUST be skipped by directory walk,
	//    and formatted ONLY when targeted explicitly (or via `--stdin-name pb/config.yaml`)!
	nestedCfgPath := filepath.Join(dir, "sub", "pb", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(nestedCfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	rawCfg := []byte("# machine settings\nssh: github.com/acme/*=ssh.github.com:443\nproxy: direct # default\n")
	if err := os.WriteFile(nestedCfgPath, rawCfg, 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := Run(Options{WorkingDir: dir, Check: true}, &out); !errors.Is(err, ErrUnformatted) {
		t.Fatalf("expected ErrUnformatted for rules/naming.test.yaml, got %v", err)
	}
	if got := out.String(); got != "rules/naming.test.yaml\n" {
		t.Fatalf("directory walk listed %q, want ONLY rules/naming.test.yaml (skipping sub/pb/config.yaml)", got)
	}

	if err := Run(Options{WorkingDir: dir, Write: true}, nil); err != nil {
		t.Fatalf("Run(Write dir): %v", err)
	}
	afterNestedCfg, err := os.ReadFile(nestedCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterNestedCfg, rawCfg) {
		t.Fatal("directory walk unexpectedly modified sub/pb/config.yaml")
	}

	formattedSuite, err := os.ReadFile(suitePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, wantSub := range []string{
		"rules:\n  - NO_BAD\n# suite comment\ncases:\n",
		"      a.proto: |\n        syntax = \"proto3\";\n        message Ok {}\n",
		"      b.proto: | # proto comment\n",
		"    new_files: {}\n",
	} {
		if !strings.Contains(string(formattedSuite), wantSub) {
			t.Fatalf("formatted *.test.yaml missing %q:\n%s", wantSub, formattedSuite)
		}
	}

	// 3. Explicit `config.yaml` target from inside `sub/pb` (`WorkingDir: sub/pb, Paths: ["config.yaml"]`)
	//    AND `--stdin-name pb/config.yaml` format `pb/config.yaml` canonically!
	if err := Run(Options{
		WorkingDir: filepath.Dir(nestedCfgPath),
		Paths:      []string{"config.yaml"},
		Write:      true,
	}, nil); err != nil {
		t.Fatalf("Run(explicit pb/config.yaml from parent dir): %v", err)
	}
	formattedCfg, err := os.ReadFile(nestedCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	wantCfg := "proxy: direct # default\n# machine settings\nssh: github.com/acme/*=ssh.github.com:443\n"
	if string(formattedCfg) != wantCfg {
		t.Fatalf("formatted pb/config.yaml =\n%s\nwant:\n%s", formattedCfg, wantCfg)
	}

	out.Reset()
	if err := Run(Options{
		Paths:     []string{"-"},
		Stdin:     bytes.NewReader(rawCfg),
		StdinName: "pb/config.yaml",
	}, &out); err != nil {
		t.Fatalf("Run(--stdin-name pb/config.yaml): %v", err)
	}
	if err := Run(Options{WorkingDir: dir, Paths: []string{""}}, &out); !errors.Is(err, ErrParse) {
		t.Fatalf("Run(empty path arg) = %v, want ErrParse", err)
	}
	if out.String() != wantCfg {
		t.Fatalf("stdin pb/config.yaml =\n%s\nwant:\n%s", out.String(), wantCfg)
	}
}
