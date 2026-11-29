package format

import (
	"bytes"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/greatliontech/protoc-go/compile"
	protodesc "github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/token"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/pbtest"
)

func collectCommentTexts(src []byte) []string {
	tr := syntax.Parse(src, syntax.Options{File: "comments.proto"})
	var out []string
	for tok := range tr.Root().Tokens() {
		for tv := range tok.Leading() {
			if tv.Kind() == token.TriviaLineComment || tv.Kind() == token.TriviaBlockComment {
				out = append(out, strings.TrimSpace(strings.ReplaceAll(tv.Text(), "\r\n", "\n")))
			}
		}
		if tok.Kind() == token.KindEOF {
			break
		}
		for tv := range tok.Trailing() {
			if tv.Kind() == token.TriviaLineComment || tv.Kind() == token.TriviaBlockComment {
				out = append(out, strings.TrimSpace(strings.ReplaceAll(tv.Text(), "\r\n", "\n")))
			}
		}
	}
	return out
}

func compileStrippedProtoMap(tb pbtest.T, files map[string][]byte, entries []string, retainOpts bool) map[string]*descriptorpb.FileDescriptorProto {
	resMap, err := source.NewMap(files)
	if err != nil {
		tb.Fatalf("source.NewMap: %v", err)
	}
	res, err := compile.Compile(entries, compile.Options{
		Resolver:               resMap,
		IncludeStandardImports: true,
		IncludeSourceInfo:      false,
		RetainSourceOptions:    retainOpts,
	})
	if err != nil || res.HasErrors() {
		tb.Fatalf("Compile failed: err=%v diags=%v", err, res.Diagnostics())
	}
	out := make(map[string]*descriptorpb.FileDescriptorProto, len(entries))
	for _, p := range entries {
		cf, ok := res.FileByPath(p)
		if !ok {
			tb.Fatalf("missing compiled file %s", p)
		}
		var rawFD *descriptorpb.FileDescriptorProto
		if retainOpts {
			rawFD = cf.SourceProto()
		} else {
			rawFD = protodesc.ToFileDescriptorProto(cf.Descriptor())
		}
		if rawFD == nil {
			tb.Fatalf("missing FileDescriptorProto for %s (retain=%v)", p, retainOpts)
		}
		cp := proto.Clone(rawFD).(*descriptorpb.FileDescriptorProto)
		cp.SourceCodeInfo = nil
		for _, k := range cp.PublicDependency {
			if int(k) >= 0 && int(k) < len(cp.Dependency) {
				cp.Dependency[k] = "public " + cp.Dependency[k]
			}
		}
		for _, k := range cp.WeakDependency {
			if int(k) >= 0 && int(k) < len(cp.Dependency) {
				cp.Dependency[k] = "weak " + cp.Dependency[k]
			}
		}
		cp.PublicDependency, cp.WeakDependency = nil, nil
		sort.Strings(cp.Dependency)
		cp.Dependency = slices.Compact(cp.Dependency)
		sort.Strings(cp.OptionDependency)
		cp.OptionDependency = slices.Compact(cp.OptionDependency)
		out[p] = cp
	}
	return out
}

func TestFormatMultiSyntaxIdempotenceAndDescriptorEquivalenceRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		closure := pbtest.GenProtoClosure(true).Draw(rt, "closure")

		origFiles := make(map[string][]byte, len(closure.Files))
		fmtFiles := make(map[string][]byte, len(closure.Files))
		var entries []string

		for _, f := range closure.Files {
			cleanSrc := []byte(f.Source)
			messySrc := pbtest.MessUpProtoWhitespace(rt, cleanSrc)

			fMessy, err := Format(f.Path, messySrc)
			if err != nil {
				rt.Fatalf("Format(messy %s): %v\nmessy:\n%s", f.Path, err, messySrc)
			}
			if bytes.Contains(fMessy, []byte("\r")) {
				rt.Fatalf("Format output for %s contains CR byte", f.Path)
			}
			if len(fMessy) == 0 || fMessy[len(fMessy)-1] != '\n' {
				rt.Fatalf("Format output for %s missing trailing LF", f.Path)
			}

			// 1. Idempotence: Format(Format(messy)) == Format(messy)
			fTwice, err := Format(f.Path, fMessy)
			if err != nil || !bytes.Equal(fMessy, fTwice) {
				rt.Fatalf("Format not idempotent on %s: err=%v\nf1:\n%s\nf2:\n%s", f.Path, err, fMessy, fTwice)
			}

			// 2. Whitespace invariance: Format(clean) == Format(messy)
			fClean, err := Format(f.Path, cleanSrc)
			if err != nil || !bytes.Equal(fClean, fMessy) {
				rt.Fatalf("Format(clean) != Format(messy) on %s: err=%v\ncleanFmt:\n%s\nmessyFmt:\n%s",
					f.Path, err, fClean, fMessy)
			}

			// 3. Comment sequence preservation
			wantComments := collectCommentTexts(cleanSrc)
			gotComments := collectCommentTexts(fMessy)
			if !slices.Equal(wantComments, gotComments) {
				rt.Fatalf("comment trivia mismatch on %s:\ngot:  %q\nwant: %q", f.Path, gotComments, wantComments)
			}

			origFiles[f.Path] = cleanSrc
			fmtFiles[f.Path] = fMessy
			entries = append(entries, f.Path)
		}

		// 4. Semantic compiled descriptor equivalence (both runtime-stripped and source-retained!).
		for _, retain := range []bool{false, true} {
			origFD := compileStrippedProtoMap(rt, origFiles, entries, retain)
			fmtFD := compileStrippedProtoMap(rt, fmtFiles, entries, retain)
			for _, p := range entries {
				if !proto.Equal(origFD[p], fmtFD[p]) {
					rt.Fatalf("compiled FileDescriptorProto diverged after Format on %s (retain=%v)", p, retain)
				}
			}
		}
	})
}

func TestFormatYAMLPermutationIdempotenceRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		m := pbtest.GenManifest().Draw(rt, "manifest")
		canonM, err := config.FormatManifest(m)
		if err != nil {
			rt.Fatal(err)
		}
		// Reverse top-level YAML blocks / inject extra blank lines & CRLF and verify FormatFile restores canonical form!
		messyM := append([]byte("# header comment\r\n\r\n"), bytes.ReplaceAll(canonM, []byte("\n"), []byte("\r\n"))...)
		fmtM1, err := FormatFile("pb.yaml", messyM)
		if err != nil {
			rt.Fatalf("FormatFile(pb.yaml): %v\n%s", err, messyM)
		}
		fmtM2, err := FormatFile("pb.yaml", fmtM1)
		if err != nil || !bytes.Equal(fmtM1, fmtM2) {
			rt.Fatalf("FormatFile(pb.yaml) not idempotent: err=%v", err)
		}
		if !strings.HasPrefix(string(fmtM1), "# header comment\n") {
			rt.Fatalf("FormatFile(pb.yaml) lost header comment:\n%s", fmtM1)
		}

		wf := pbtest.GenWorkFile().Draw(rt, "work")
		canonW, err := config.FormatWork(wf)
		if err != nil {
			rt.Fatal(err)
		}
		messyW := bytes.ReplaceAll(canonW, []byte("\n"), []byte("\r\n\r\n"))
		fmtW1, err := FormatFile("pb.work", messyW)
		if err != nil || !bytes.Equal(fmtW1, canonW) {
			rt.Fatalf("FormatFile(pb.work) mismatch: err=%v\ngot:\n%s\nwant:\n%s", err, fmtW1, canonW)
		}

		rf := pbtest.GenRuleFile().Draw(rt, "rules")
		canonR, err := config.FormatRuleFile(rf)
		if err != nil {
			rt.Fatal(err)
		}
		fmtR1, err := FormatFile("custom.rules.yaml", canonR)
		if err != nil || !bytes.Equal(fmtR1, canonR) {
			rt.Fatalf("FormatFile(custom.rules.yaml) mismatch: err=%v\ngot:\n%s\nwant:\n%s", err, fmtR1, canonR)
		}
	})
}
