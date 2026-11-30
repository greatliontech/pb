package format

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/cst"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/token"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"pgregory.net/rapid"
)

var update = flag.Bool("update", false, "rewrite golden files under testdata/pb from the canonical formatter")

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

// pairs loads every .proto / .golden pair under testdata/pb.
func pairs(t *testing.T) map[string][2][]byte {
	t.Helper()
	out := map[string][2][]byte{}
	err := filepath.WalkDir("testdata/pb", func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".proto") {
			return err
		}
		p = filepath.ToSlash(p)
		golden := strings.TrimSuffix(p, ".proto") + ".golden"
		in, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if *update {
			want, err := Format(p, in)
			if err != nil {
				return err
			}
			if err := os.WriteFile(golden, want, 0o644); err != nil {
				return err
			}
			out[p] = [2][]byte{in, want}
			return nil
		}
		want, err := os.ReadFile(golden)
		if err != nil {
			return fmt.Errorf("%s: %w", golden, err)
		}
		out[p] = [2][]byte{in, want}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 15 {
		t.Fatalf("expected >= 15 canonical corpus pairs, got %d", len(out))
	}
	return out
}

// Every corpus pair formats to its golden byte for byte, every golden
// to itself, and every pair's two sides compile to one descriptor
// (preserving file-level option order) and carry the same comments
// (REQ-fmt-normalization, REQ-fmt-layout-and-comments, REQ-fmt-verb).
func TestCorpus(t *testing.T) {
	ps := pairs(t)
	names := make([]string, 0, len(ps))
	for p := range ps {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		in, want := ps[p][0], ps[p][1]
		got, err := Format(p, in)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: formatted differs from the golden:\n%s", p, firstDifference(got, want))
		}
		again, err := Format(p, want)
		if err != nil || !bytes.Equal(again, want) {
			t.Errorf("%s: the golden is not a fixed point: %v\n%s", p, err, firstDifference(again, want))
		}
		if a, b := descriptor(t, p, in), descriptor(t, p, got); !proto.Equal(a, b) {
			t.Errorf("%s: the formatted file compiles to another descriptor", p)
		}
		if a, b := optionSequence(t, p, in), optionSequence(t, p, got); !slices.Equal(a, b) {
			t.Errorf("%s: option sequence changed:\n  in:  %q\n  out: %q", p, a, b)
		}
		if a, b := commentTexts(in), commentTexts(got); !slices.Equal(a, b) {
			t.Errorf("%s: the comments differ:\n  in:  %q\n  out: %q", p, a, b)
		}
	}
}

// descriptor lowers a single .proto file via protoc-go/compile (Partial mode so
// standalone corpus fixtures with synthetic unresolvable imports still lower
// cleanly), normalizing only sorted/deduplicated import sets while keeping
// file-level option order untouched so repeated custom FileOptions wire-order
// mutations fail immediately.
func descriptor(t *testing.T, name string, src []byte) *descriptorpb.FileDescriptorProto {
	t.Helper()
	virtualName := strings.TrimPrefix(filepath.ToSlash(name), "./")
	res, err := compile.Compile([]string{virtualName}, compile.Options{
		Resolver:               source.MustNewMap(map[string][]byte{virtualName: src}),
		IncludeStandardImports: true,
		IncludeSourceInfo:      false,
		RetainSourceOptions:    true,
		Partial:                true,
	})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	cf, ok := res.FileByPath(virtualName)
	if !ok || cf.SourceProto() == nil {
		t.Fatalf("%s: missing lowered SourceProto", name)
	}
	fd := cf.SourceProto()
	fd.SourceCodeInfo = nil
	for _, k := range fd.PublicDependency {
		if int(k) >= 0 && int(k) < len(fd.Dependency) {
			fd.Dependency[k] = "public " + fd.Dependency[k]
		}
	}
	for _, k := range fd.WeakDependency {
		if int(k) >= 0 && int(k) < len(fd.Dependency) {
			fd.Dependency[k] = "weak " + fd.Dependency[k]
		}
	}
	fd.PublicDependency, fd.WeakDependency = nil, nil
	sort.Strings(fd.Dependency)
	fd.Dependency = slices.Compact(fd.Dependency)
	sort.Strings(fd.OptionDependency)
	fd.OptionDependency = slices.Compact(fd.OptionDependency)
	return fd
}

// optionSequence extracts every OptionDecl and CompactOption assignment in
// pre-order CST traversal, preserving unresolved custom options and normalizing
// trivia, `<...>` -> `{...}`, and optional aggregate separators so any dropped,
// reordered, or value-mutated option is caught even when its extension import
// is synthetic.
func optionSequence(t *testing.T, name string, src []byte) []string {
	t.Helper()
	tree := syntax.Parse(src, syntax.Options{File: name})
	var out []string
	var walk func(n cst.Node)
	walk = func(n cst.Node) {
		switch n.Kind() {
		case cst.KindOptionDecl:
			if od, ok := syntax.CastOptionDecl(n); ok {
				nm, hasName := od.Name()
				val, hasVal := od.ValueElement()
				if hasName && hasVal {
					out = append(out, canonicalNodeTokens(nm.Node())+"="+canonicalElementTokens(val))
				}
			}
		case cst.KindOptionAssign:
			if oa, ok := syntax.CastOptionAssign(n); ok {
				nm, hasName := oa.Name()
				val, hasVal := oa.ValueElement()
				if hasName && hasVal {
					out = append(out, canonicalNodeTokens(nm.Node())+"="+canonicalElementTokens(val))
				}
			}
		}
		for ch := range n.ChildNodes() {
			walk(ch)
		}
	}
	walk(tree.Root())
	return out
}

func canonicalNodeTokens(n cst.Node) string {
	type part struct {
		text string
		kind token.Kind
	}
	var parts []part
	for tok := range n.Tokens() {
		txt := normalizeOptionToken(tok.Text())
		if txt == "" {
			continue
		}
		k := tok.Kind()
		if len(parts) > 0 {
			prev := &parts[len(parts)-1]
			if k != token.KindString && prev.kind != token.KindString &&
				k != token.KindFloat && prev.kind != token.KindFloat &&
				(strings.HasSuffix(prev.text, ".") || strings.HasSuffix(prev.text, "/") ||
					strings.HasPrefix(txt, ".") || strings.HasPrefix(txt, "/")) {
				prev.text += txt
				prev.kind = k
				continue
			}
		}
		parts = append(parts, part{text: txt, kind: k})
	}
	strs := make([]string, len(parts))
	for i, p := range parts {
		strs[i] = p.text
	}
	return strings.Join(strs, " ")
}

func canonicalElementTokens(el cst.Element) string {
	if tok, ok := el.AsToken(); ok {
		return normalizeOptionToken(tok.Text())
	}
	if nd, ok := el.AsNode(); ok {
		return canonicalNodeTokens(nd)
	}
	return ""
}

func normalizeOptionToken(txt string) string {
	switch txt {
	case ",", ";", ":":
		return ""
	case "<":
		return "{"
	case ">":
		return "}"
	default:
		return txt
	}
}

// commentTexts extracts every comment of a source, sorted, with line endings
// and delimiter marks normalized so any lost or duplicated comment is caught.
func commentTexts(src []byte) []string {
	var out []string
	s := strings.TrimPrefix(string(src), "\xEF\xBB\xBF")
	scan(s, func(kind byte, text string) {
		if kind != 'c' {
			return
		}
		text = strings.ReplaceAll(text, "\r\n", "\n")
		text = strings.TrimRight(text, "\r")
		text = strings.ReplaceAll(text, "\r", " ")
		if after, ok := strings.CutPrefix(text, "//"); ok {
			text = after
		} else {
			text = strings.TrimSuffix(strings.TrimPrefix(text, "/*"), "*/")
		}
		lines := strings.Split(text, "\n")
		for k := range lines {
			lines[k] = strings.TrimSpace(lines[k])
		}
		out = append(out, strings.TrimSpace(strings.Join(lines, " ")))
	})
	sort.Strings(out)
	return out
}

func scan(s string, visit func(kind byte, text string)) {
	for k := 0; k < len(s); {
		c := s[k]
		switch {
		case c == '"' || c == '\'':
			q, from := c, k
			for k++; k < len(s); k++ {
				if s[k] == '\\' && k+1 < len(s) {
					k++
				} else if s[k] == q || s[k] == '\n' {
					break
				}
			}
			k++
			visit('s', s[from:min(k, len(s))])
		case c == '/' && k+1 < len(s) && s[k+1] == '/':
			from := k
			for k < len(s) && s[k] != '\n' {
				k++
			}
			visit('c', s[from:k])
		case c == '/' && k+1 < len(s) && s[k+1] == '*':
			end := strings.Index(s[k+2:], "*/")
			if end < 0 {
				visit('c', s[k:])
				return
			}
			visit('c', s[k:k+2+end+2])
			k += 2 + end + 2
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			from := k
			for k < len(s) && (s[k] == ' ' || s[k] == '\t' || s[k] == '\n' || s[k] == '\r') {
				k++
			}
			visit('w', s[from:k])
		default:
			from := k
			for k < len(s) && !strings.ContainsRune("\"'/ \t\n\r", rune(s[k])) {
				k++
			}
			if k == from {
				k++
			}
			visit('o', s[from:k])
		}
	}
}

func firstDifference(got, want []byte) string {
	gl, wl := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for k := 0; k < len(gl) || k < len(wl); k++ {
		var g, w string
		if k < len(gl) {
			g = gl[k]
		}
		if k < len(wl) {
			w = wl[k]
		}
		if g != w {
			from := max(k-2, 0)
			return "line " + strconv.Itoa(k+1) + ":\n  got:  " + strings.Join(gl[from:min(k+3, len(gl))], "\n        ") + "\n  want: " + strings.Join(wl[from:min(k+3, len(wl))], "\n        ")
		}
	}
	return "lengths differ"
}

// A file that does not parse is refused naming it (REQ-fmt-verb).
func TestParseError(t *testing.T) {
	_, err := Format("x.proto", []byte("syntax = \"proto3\";\nmessage {"))
	if err == nil || !errors.Is(err, ErrParse) || !strings.Contains(err.Error(), "x.proto") {
		t.Fatalf("a file that does not parse: %v", err)
	}
}

// The canonical form is a pure function of the tokens and comments
// (REQ-fmt-verb): over every corpus input, the whitespace between
// tokens outside comments and strings redrawn at random with the
// blank-line facts kept, the form is the same; the form of the form
// is itself; and the form compiles to the input's descriptor and
// carries its comments (REQ-fmt-normalization, REQ-fmt-layout-and-comments).
func TestPureProperty(t *testing.T) {
	ps := pairs(t)
	names := make([]string, 0, len(ps))
	for p := range ps {
		names = append(names, p)
	}
	sort.Strings(names)
	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.SampledFrom(names).Draw(rt, "pair")
		in := ps[name][0]
		redrawn := redrawSpaces(rt, string(in))
		want, err := Format(name, in)
		if err != nil {
			rt.Fatal(err)
		}
		got, err := Format(name, []byte(redrawn))
		if err != nil {
			rt.Fatalf("%s redrawn: %v\n%s", name, err, redrawn)
		}
		if !bytes.Equal(got, want) {
			rt.Fatalf("%s redrawn formats otherwise:\n%s", name, firstDifference(got, want))
		}
		again, err := Format(name, got)
		if err != nil || !bytes.Equal(again, got) {
			rt.Fatalf("%s: not idempotent: %v\n%s", name, err, firstDifference(again, got))
		}
		if a, b := descriptor(t, name, []byte(redrawn)), descriptor(t, name, got); !proto.Equal(a, b) {
			rt.Fatalf("%s redrawn: the form compiles to another descriptor", name)
		}
		if a, b := optionSequence(t, name, []byte(redrawn)), optionSequence(t, name, got); !slices.Equal(a, b) {
			rt.Fatalf("%s redrawn: option sequence changed:\n  in:  %q\n  out: %q", name, a, b)
		}
		if a, b := commentTexts([]byte(redrawn)), commentTexts(got); !slices.Equal(a, b) {
			rt.Fatalf("%s redrawn: the comments differ:\n  in:  %q\n  out: %q", name, a, b)
		}
	})
}

func redrawSpaces(rt *rapid.T, s string) string {
	var b strings.Builder
	run := rapid.SampledFrom([]string{"", " ", "  ", "\t", " \t "})
	scan(s, func(kind byte, text string) {
		if kind != 'w' {
			b.WriteString(text)
			return
		}
		newlines := strings.Count(text, "\n")
		if newlines > 1 {
			newlines = rapid.IntRange(2, 4).Draw(rt, "blank lines")
		}
		if newlines == 0 {
			b.WriteString(rapid.SampledFrom([]string{" ", "  ", "\t", " \t "}).Draw(rt, "run"))
			return
		}
		for range newlines {
			b.WriteString(run.Draw(rt, "before"))
			b.WriteString("\n")
		}
		b.WriteString(run.Draw(rt, "after"))
	})
	return b.String()
}

func TestFormatYAMLCommentBlankLineInvariance(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "pb.yaml",
			raw:  "module: example.com/acme/api\n\n\nroot: proto\n\n\ndeps:\n  example.com/ext/common: v1.0.0\n",
		},
		{
			name: "pb.work",
			raw:  "use:\n  - .\n\n\nreplace:\n  example.com/ext/common: ../common\n",
		},
		{
			name: "style.rules.yaml",
			raw:  "celEnv: 1\n\n\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: ok\n",
		},
	}

	for _, tc := range cases {
		withoutComment, err := FormatFile(tc.name, []byte(tc.raw))
		if err != nil {
			t.Fatalf("%s (no comment): %v", tc.name, err)
		}
		withHeaderComment, err := FormatFile(tc.name, []byte("# header\n"+tc.raw))
		if err != nil {
			t.Fatalf("%s (with header comment): %v", tc.name, err)
		}
		stripped := strings.TrimPrefix(string(withHeaderComment), "# header\n")
		if stripped != string(withoutComment) {
			t.Fatalf("%s blank-line drift when header comment is added:\n--- without comment ---\n%s--- with header comment (stripped) ---\n%s",
				tc.name, withoutComment, stripped)
		}
	}

	// Verify blank line immediately preceding an actual `# comment` IS preserved (collapsed to 1 blank line).
	withSectionComment, err := FormatFile("pb.yaml", []byte("module: example.com/acme/api\n\n\n# section\nroot: proto\n"))
	if err != nil {
		t.Fatal(err)
	}
	wantSection := "module: example.com/acme/api\n\n# section\nroot: proto\n"
	if string(withSectionComment) != wantSection {
		t.Fatalf("got:\n%s\nwant:\n%s", withSectionComment, wantSection)
	}

	// Verify a `# comment` WITHOUT a preceding blank line stays tight (no spurious blank line inserted).
	withTightComment, err := FormatFile("pb.yaml", []byte("module: example.com/acme/api\n# tight-comment\nroot: proto\n"))
	if err != nil {
		t.Fatal(err)
	}
	wantTight := "module: example.com/acme/api\n# tight-comment\nroot: proto\n"
	if string(withTightComment) != wantTight {
		t.Fatalf("got:\n%s\nwant:\n%s", withTightComment, wantTight)
	}

	// Verify comment-only `pb.yaml` keeps leading header comments ABOVE `{}`.
	commentOnly, err := FormatFile("pb.yaml", []byte("# project header\n"))
	if err != nil {
		t.Fatal(err)
	}
	wantCommentOnly := "# project header\n{}\n"
	if string(commentOnly) != wantCommentOnly {
		t.Fatalf("comment-only pb.yaml got:\n%s\nwant:\n%s", commentOnly, wantCommentOnly)
	}
	commentOnlyAgain, err := FormatFile("pb.yaml", commentOnly)
	if err != nil || string(commentOnlyAgain) != wantCommentOnly {
		t.Fatalf("comment-only pb.yaml not idempotent: %q (err=%v)", commentOnlyAgain, err)
	}
}
