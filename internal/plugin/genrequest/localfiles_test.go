package genrequest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/glob"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"pgregory.net/rapid"
)

func putLocal(t testing.TB, root, name, data string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLocalFilesOrderedCaptureAndIsolation(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "first/a.proto", `syntax="proto3"; import "b.proto"; message A { B b=1; }`)
	putLocal(t, dir, "first/b.proto", `syntax="proto3"; message B { string first=1; }`)
	putLocal(t, dir, "second/b.proto", `invalid shadowed source`)
	putLocal(t, dir, "first/unused.proto", `invalid unselected source`)
	putLocal(t, dir, "pb.yaml", `malformed ambient module`)
	putLocal(t, dir, "first/pb.yaml", `malformed source module`)
	putLocal(t, dir, "pb.work", `malformed ambient workspace`)
	b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "first/*.proto"}, {Source: "./first/a.proto"}}, []string{"first", "second", "./first"})
	if err != nil {
		t.Fatal(err)
	}
	putLocal(t, dir, "first/b.proto", `invalid later edit`)
	jobs := map[string]SourceJob{"one": {Targets: []string{"a.proto"}}, "two": {Targets: []string{"absent*", "a.proto"}, Imports: AllImports()}, "bad": {Targets: []string{}}}
	r, err := b.Prepare(context.Background(), jobs, []string{"one", "two"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(descriptorNames(r["one"].ProtoFile), []string{"b.proto", "a.proto"}) || !slices.Equal(r["two"].FileToGenerate, []string{"a.proto", "b.proto"}) {
		t.Fatal(r)
	}
	if r["one"].ProtoFile[0].MessageType[0].Field[0].GetName() != "first" {
		t.Fatal("wrong ordered provider or live bytes")
	}
	r["one"].ProtoFile[0].MessageType[0].Name = proto.String("changed")
	again, err := b.Prepare(context.Background(), jobs, []string{"two"})
	if err != nil || !proto.Equal(again["two"], r["two"]) {
		t.Fatalf("snapshot/request isolation: %v", err)
	}
	failed, err := b.Prepare(context.Background(), jobs, nil)
	if err == nil || failed != nil || !strings.Contains(err.Error(), `job "bad"`) {
		t.Fatalf("barrier: %v %v", failed, err)
	}
}

func TestLocalFilesDefaultsAndNoAmbientImports(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "nested/a.proto", `syntax="proto3"; import "b.proto"; message A { B b=1; }`)
	putLocal(t, dir, "nested/b.proto", `syntax="proto3"; message B {}`)
	inputs := []LocalFileInput{{Source: "nested/a.proto"}}
	b, err := CaptureLocalFiles(context.Background(), dir, inputs, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Prepare(context.Background(), map[string]SourceJob{"default": {}}, nil)
	if err == nil || r != nil || !strings.Contains(err.Error(), `job "default"`) {
		t.Fatalf("input parent became include: %v %v", r, err)
	}
	b, err = CaptureLocalFiles(context.Background(), dir, inputs, []string{"nested"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = b.Prepare(context.Background(), map[string]SourceJob{"explicit": {}}, nil)
	if err != nil || !slices.Equal(r["explicit"].FileToGenerate, []string{"a.proto"}) {
		t.Fatalf("explicit root: %v %v", r, err)
	}
	putLocal(t, dir, "b.proto", `syntax="proto3"; message B {}`)
	putLocal(t, dir, "nested/b.proto", `invalid first selected provider`)
	b, err = CaptureLocalFiles(context.Background(), dir, inputs, []string{"nested", "."})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := b.Prepare(context.Background(), map[string]SourceJob{"invalid": {}}, nil); err == nil || r != nil {
		t.Fatal("invalid first root fell through")
	}
	if err := os.Remove(filepath.Join(dir, "nested", "b.proto")); err != nil {
		t.Fatal(err)
	}
	b, err = CaptureLocalFiles(context.Background(), dir, inputs, []string{"nested"})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := b.Prepare(context.Background(), map[string]SourceJob{"no-cwd": {}}, nil); err == nil || r != nil {
		t.Fatal("explicit include retained ambient CWD")
	}
}

func TestLocalFilesStandards(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "a.proto", `syntax="proto3"; import "google/protobuf/empty.proto"; message A { google.protobuf.Empty e=1; }`)
	jobs := map[string]SourceJob{"j": {Imports: MatchingImports("google/**")}}
	b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "a.proto"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Prepare(context.Background(), jobs, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"a.proto", "google/protobuf/empty.proto"}) {
		t.Fatalf("fallback: %v %v", r, err)
	}
	putLocal(t, dir, "google/protobuf/empty.proto", `syntax="proto3"; package google.protobuf; message Empty { string explicit_copy=1; }`)
	b, err = CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "a.proto"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err = b.Prepare(context.Background(), jobs, nil)
	if err != nil || len(r["j"].ProtoFile[0].MessageType[0].Field) != 1 {
		t.Fatalf("explicit standard masked: %v %v", r, err)
	}
}

func TestLocalFilesPatternsAndClassification(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.proto", "z.proto", "deep/b.proto", "literal[1].proto"} {
		putLocal(t, dir, name, `syntax="proto3";`)
	}
	for _, tt := range []struct {
		pattern string
		want    []string
	}{
		{"*.proto", []string{"a.proto", "literal[1].proto", "z.proto"}},
		{"**/*.proto", []string{"a.proto", "deep/b.proto", "literal[1].proto", "z.proto"}},
		{`literal\[1\].proto`, []string{"literal[1].proto"}},
		{"{a,z}.proto", []string{"a.proto", "z.proto"}},
	} {
		t.Run(tt.pattern, func(t *testing.T) {
			b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: tt.pattern}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
			if err != nil || !slices.Equal(r["j"].FileToGenerate, tt.want) {
				t.Fatalf("%v %v", r, err)
			}
		})
	}
	putLocal(t, dir, "unsupported.txt", "x")
	for _, input := range []LocalFileInput{{Source: "*"}, {Source: "missing*"}, {Source: "d*"}, {Source: "deep"}, {Source: "["}, {Source: "x", Format: "text"}, {Source: "example.org/m:v1"}, {Source: "-"}, {}} {
		if b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{input}, nil); err == nil || b != nil {
			t.Fatalf("accepted %v", input)
		}
	}
	if b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "a.proto"}}, []string{"deep"}); err == nil || b != nil {
		t.Fatal("source outside explicit roots accepted")
	}
	for _, local := range []string{"./x:y", "../x:y", "/x:y", "C:/x:y", "plain.proto"} {
		if publishedLocator(local) {
			t.Fatalf("local: %q", local)
		}
	}
}

func TestLocalFilesDescriptorClosureCannotBorrowSources(t *testing.T) {
	dir := t.TempDir()
	data, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{Name: proto.String("binary.proto"), Syntax: proto.String("proto3"), Dependency: []string{"source.proto"}}}})
	if err != nil {
		t.Fatal(err)
	}
	putLocal(t, dir, "pool.binpb", string(data))
	putLocal(t, dir, "source.proto", `syntax="proto3";`)
	b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "pool.binpb"}, {Source: "source.proto"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := b.Prepare(context.Background(), map[string]SourceJob{"binary": {Targets: []string{"binary.proto"}}}, nil); err == nil || r != nil || !strings.Contains(err.Error(), `job "binary"`) {
		t.Fatalf("descriptor repaired from source: %v %v", r, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if b, err := CaptureLocalFiles(ctx, dir, []LocalFileInput{{Source: "pool.binpb"}}, nil); err == nil || b != nil {
		t.Fatal("cancelled capture succeeded")
	}
}

func TestLocalFilesDescriptorsAndMixedPool(t *testing.T) {
	dir := t.TempDir()
	data, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{Name: proto.String("binary.proto"), Syntax: proto.String("proto3")}}})
	if err != nil {
		t.Fatal(err)
	}
	putLocal(t, dir, "descriptors.binpb", string(data))
	putLocal(t, dir, "opaque.data", string(data))
	putLocal(t, dir, "source.proto", `syntax="proto3";`)
	b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "*.binpb"}, {Source: "./descriptors.binpb"}, {Source: "source.proto"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil); err == nil || r != nil {
		t.Fatal("descriptor defaults accepted")
	}
	r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {Targets: []string{"*.proto"}}}, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"binary.proto", "source.proto"}) {
		t.Fatalf("mixed: %v %v", r, err)
	}
	b, err = CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "opaque.data", Format: "binpb"}, {Source: "descriptors.binpb"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {Targets: []string{"binary.proto"}}}, nil); err == nil || r != nil {
		t.Fatal("distinct equal artifacts coalesced")
	}
	if b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "descriptors.binpb"}}, []string{"."}); err == nil || b != nil {
		t.Fatal("descriptor includes accepted")
	}
	putLocal(t, dir, "bad.binpb", "not protobuf")
	b, err = CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "bad.binpb"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {Targets: []string{"**"}}}, nil); err == nil || r != nil {
		t.Fatal("invalid descriptor format fell back")
	}
}

func TestLocalFilesRootAliasesAndLinkMembership(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "root/actual/a.proto", `syntax="proto3";`)
	if err := os.Symlink("actual", filepath.Join(dir, "root", "alias")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink("root", filepath.Join(dir, "selected")); err != nil {
		t.Fatal(err)
	}
	if b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "selected/alias/*.proto"}}, []string{"selected"}); err == nil || b != nil {
		t.Fatal("glob traversed a discovered directory link")
	}
	b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "root/actual/a.proto"}, {Source: "selected/actual/a.proto"}}, []string{"selected"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"actual/a.proto"}) {
		t.Fatalf("root alias: %v %v", r, err)
	}
	putLocal(t, dir, "outside.proto", `syntax="proto3";`)
	if err := os.Symlink("../outside.proto", filepath.Join(dir, "root", "escape.proto")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "root", "actual", "a.proto"), filepath.Join(dir, "root", "absolute.proto")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(dir, "root", "cycle")); err != nil {
		t.Fatal(err)
	}
	b, err = CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "selected/**/*.proto"}}, []string{"selected"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"actual/a.proto"}) {
		t.Fatalf("discovered links supplied content: %v %v", r, err)
	}
}

func TestLocalFilesSelectionUnionProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		dir := t.TempDir()
		n := rapid.IntRange(1, 8).Draw(rt, "files")
		var inputs []LocalFileInput
		var want []string
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("d%d/file[%d].proto", i, i)
			putLocal(t, dir, name, `syntax="proto3";`)
			want = append(want, name)
			for range rapid.IntRange(1, 4).Draw(rt, fmt.Sprintf("repeats%d", i)) {
				inputs = append(inputs, LocalFileInput{Source: "./" + glob.Quote(name)})
			}
		}
		inputs = append(inputs, LocalFileInput{Source: "**/*.proto"})
		slices.Reverse(inputs)
		b, err := CaptureLocalFiles(context.Background(), dir, inputs, nil)
		if err != nil {
			rt.Fatal(err)
		}
		r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
		if err != nil || !slices.Equal(r["j"].FileToGenerate, want) {
			rt.Fatalf("union: %v %v", r, err)
		}
	})
}

func TestLocalFilesGlobUsesIncludeAuthority(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "root/shared/a.proto", `syntax="proto3"; message A {}`)
	if err := os.MkdirAll(filepath.Join(dir, "root", "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	putLocal(t, dir, "root/sub/a.proto", `syntax="proto3";`)
	if err := os.Symlink("../shared/a.proto", filepath.Join(dir, "root", "sub", "link.proto")); err != nil {
		t.Skip(err)
	}
	b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "root/sub/*.proto"}}, []string{"root"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"sub/a.proto"}) {
		t.Fatalf("upward contained link: %v %v", r, err)
	}
	if err := os.Symlink("root", filepath.Join(dir, "include-alias")); err != nil {
		t.Fatal(err)
	}
	b, err = CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "root/sub/*.proto"}}, []string{"include-alias"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"sub/a.proto"}) {
		t.Fatalf("aliased include authority: %v %v", r, err)
	}
}

func TestLocalFilesGlobPrunesImpossibleDescendants(t *testing.T) {
	dir := t.TempDir()
	data, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{Name: proto.String("a.proto"), Syntax: proto.String("proto3")}}})
	if err != nil {
		t.Fatal(err)
	}
	putLocal(t, dir, "a.binpb", string(data))
	putLocal(t, dir, "nested/b.binpb", string(data))
	putLocal(t, dir, "dir.binpb/child.binpb", string(data))
	if err := os.MkdirAll(filepath.Join(dir, "unrelated"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(dir, "unrelated", "loop")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(".", filepath.Join(dir, "dir.binpb", "loop")); err != nil {
		t.Fatal(err)
	}
	for _, pattern := range []string{"*.binpb", "{a.binpb,nested/*.binpb}", "n*/b.binpb", "{nested,missing}/[b]*.binpb"} {
		t.Run(pattern, func(t *testing.T) {
			b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: pattern}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(b.artifacts) == 0 {
				t.Fatal("lost matches")
			}
		})
	}
	if _, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "dir*.binpb"}}, nil); err == nil || !strings.Contains(err.Error(), "selects no files") {
		t.Fatalf("directory became recursion: %v", err)
	}
}

func TestLocalFilesNonProtoImportCapture(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "first/a.proto", `syntax="proto3"; import "types.inc"; message A { T t=1; }`)
	putLocal(t, dir, "first/types.inc", `syntax="proto3"; import "nested/options.schema"; message T { O o=1; }`)
	putLocal(t, dir, "first/nested/options.schema", `syntax="proto3"; message O { string original=1; }`)
	putLocal(t, dir, "second/types.inc", `invalid shadowed declaration`)
	putLocal(t, dir, "first/unrelated.inc", `invalid unused declaration`)
	b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "first/*.proto"}}, []string{"first", "second"})
	if err != nil {
		t.Fatal(err)
	}
	putLocal(t, dir, "first/nested/options.schema", "invalid later edit")
	r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {Imports: AllImports()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(descriptorNames(r["j"].ProtoFile), []string{"nested/options.schema", "types.inc", "a.proto"}) {
		t.Fatal(r)
	}
	if r["j"].ProtoFile[0].MessageType[0].Field[0].GetName() != "original" {
		t.Fatal("non-proto import was not captured")
	}
}

func TestLocalFilesGlobTraversalGrammarProperty(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	for _, prefix := range []string{"", "a/", "b/", "a/a/", "a/b/", "b/a/", "b/b/", "a/a/a/"} {
		for _, name := range []string{"a.binpb", "b.binpb", "x[1].binpb"} {
			path := prefix + name
			putLocal(t, dir, path, "")
			paths = append(paths, path)
		}
	}
	for name, target := range map[string]string{"linked-file.binpb": "a.binpb", "linked-dir": "a", "cycle": ".", "absolute-file.binpb": filepath.Join(dir, "b.binpb")} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Skip(err)
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		prefix := rapid.SampledFrom([]string{"", "*/", "**/", "{a,b}/", "{a/a,b}/", "{a/{a,b},b/a}/", `{a/**,b}\/`, `{**,a}*\/`, "*{*/a,x/b}/", "{a*,b}{*/a,x/b}/"}).Draw(rt, "prefix")
		suffix := rapid.SampledFrom([]string{"*.binpb", "**", "{**,a.binpb}", "{a.binpb,b/*.binpb}", "[ab].binpb", `x\[1\].binpb`, "*{*,x}", "**{,x}"}).Draw(rt, "suffix")
		pattern := prefix + suffix
		p, err := glob.Compile(pattern)
		if err != nil {
			rt.Fatal(err)
		}
		var want []string
		for _, path := range paths {
			if p.Match(path) {
				want = append(want, filepath.Join(dir, filepath.FromSlash(path)))
			}
		}
		slices.Sort(want)
		matches, err := localMatches(context.Background(), dir, pattern, nil)
		got := localMatchPaths(matches)
		if len(want) == 0 {
			if err == nil {
				rt.Fatalf("%s accepted without files: %v", pattern, got)
			}
		} else if err != nil || !slices.Equal(got, want) {
			rt.Fatalf("%s: got=%v want=%v err=%v", pattern, got, want, err)
		}
	})
}

func TestLocalFilesGlobNestedPatternLimit(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "a/b.binpb", "")
	pattern := strings.Repeat("{", 1360) + "a/b.binpb" + strings.Repeat(",}", 1360)
	matches, err := localMatches(context.Background(), dir, pattern, nil)
	got := localMatchPaths(matches)
	if err != nil || !slices.Equal(got, []string{filepath.Join(dir, "a", "b.binpb")}) {
		t.Fatalf("valid nested pattern: %v %v", got, err)
	}
}

func localMatchPaths(matches []localMatch) []string {
	var paths []string
	for _, m := range matches {
		paths = append(paths, m.path)
	}
	return paths
}

func TestLocalFilesRequiredLinkImports(t *testing.T) {
	for _, target := range []string{"inside.inc", "../outside.inc", "absolute-inside", "absolute-outside"} {
		t.Run(target, func(t *testing.T) {
			dir := t.TempDir()
			putLocal(t, dir, "root/a.proto", `syntax="proto3"; import "linked.inc"; message A { T t=1; }`)
			putLocal(t, dir, "root/inside.inc", `syntax="proto3"; message T {}`)
			putLocal(t, dir, "outside.inc", `syntax="proto3"; message T {}`)
			link := target
			if target == "absolute-inside" {
				link = filepath.Join(dir, "root", "inside.inc")
			}
			if target == "absolute-outside" {
				link = filepath.Join(dir, "outside.inc")
			}
			if err := os.Symlink(link, filepath.Join(dir, "root", "linked.inc")); err != nil {
				t.Skip(err)
			}
			b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "root/*.proto"}}, []string{"root"})
			if err != nil {
				t.Fatal(err)
			}
			r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
			if err == nil || r != nil || !strings.Contains(err.Error(), "linked.inc") {
				t.Fatalf("required link import: %v %v", r, err)
			}
		})
	}
}

func TestLocalFilesMemberSubstitution(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "member.inc", "original")
	putLocal(t, dir, "other.inc", "other")
	info, err := os.Lstat(filepath.Join(dir, "member.inc"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "member.inc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other.inc", filepath.Join(dir, "member.inc")); err != nil {
		t.Skip(err)
	}
	f, err := os.Open(filepath.Join(dir, "member.inc"))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := readMemberFile(f, info); err == nil || data != nil {
		t.Fatalf("substituted content read: %q %v", data, err)
	}
	if _, err := f.Stat(); err == nil {
		t.Fatal("member handle not closed")
	}
	putLocal(t, dir, "child/a.proto", "")
	putLocal(t, dir, "other/a.proto", "")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	before, err := root.Lstat("child")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "child"), filepath.Join(dir, "saved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(dir, "child")); err != nil {
		t.Fatal(err)
	}
	if child, err := openMemberDirectory(root, "child", before); err == nil || child != nil {
		if child != nil {
			child.Close()
		}
		t.Fatalf("substituted directory admitted: %v", err)
	}
}

func TestLocalFilesExplicitSourcesRequireOrdinaryMembers(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "root/ordinary/a.proto", `syntax="proto3"; message A {}`)
	putLocal(t, dir, "other/linked.proto", `syntax="proto3";`)
	for name, target := range map[string]string{
		"root/linked.proto":   "ordinary/a.proto",
		"root/absolute.proto": filepath.Join(dir, "root", "ordinary", "a.proto"),
		"root/linked-dir":     "ordinary",
		"selected":            "root",
		"outside-alias.proto": "root/ordinary/a.proto",
		"outside-dir":         "root/ordinary",
	} {
		if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			t.Skip(err)
		}
	}
	for _, source := range []string{"root/linked.proto", "root/absolute.proto", "root/linked-dir/a.proto"} {
		t.Run(source, func(t *testing.T) {
			b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: source}}, []string{"other", "root"})
			if err == nil || b != nil || !strings.Contains(err.Error(), "source input") || !strings.Contains(err.Error(), "ordinary member") {
				t.Fatalf("linked input did not fail binding: %v %v", b, err)
			}
		})
	}
	for _, source := range []string{"outside-alias.proto", "outside-dir/a.proto", "outside-dir/*.proto"} {
		if b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: source}}, []string{"root"}); err == nil || b != nil {
			t.Fatalf("unselected alias added source: %s", source)
		}
	}
	for _, source := range []string{"selected/ordinary/a.proto", "root/ordinary/a.proto"} {
		b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: source}}, []string{"selected"})
		if err != nil {
			t.Fatal(err)
		}
		r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
		if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"ordinary/a.proto"}) {
			t.Fatalf("selected root alias: %v %v", r, err)
		}
	}
}

func TestLocalFilesExplicitDescriptorAlias(t *testing.T) {
	dir := t.TempDir()
	data, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{Name: proto.String("a.proto"), Syntax: proto.String("proto3")}}})
	if err != nil {
		t.Fatal(err)
	}
	putLocal(t, dir, "actual.binpb", string(data))
	if err := os.Symlink("actual.binpb", filepath.Join(dir, "selected.binpb")); err != nil {
		t.Skip(err)
	}
	b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: "selected.binpb"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {Targets: []string{"a.proto"}}}, nil)
	if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"a.proto"}) {
		t.Fatalf("descriptor selection changed: %v %v", r, err)
	}
}

func TestLocalFilesEnclosingRootAndSelectedAlias(t *testing.T) {
	dir := t.TempDir()
	putLocal(t, dir, "actual/a.proto", `syntax="proto3"; message A { string selected=1; }`)
	if err := os.Symlink("actual", filepath.Join(dir, "selected")); err != nil {
		t.Skip(err)
	}
	for _, source := range []string{"actual/a.proto", "actual/*.proto"} {
		b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: source}}, []string{".", "actual"})
		if err != nil {
			t.Fatal(err)
		}
		r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
		if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"actual/a.proto"}) {
			t.Fatalf("ordinary enclosing membership lost: %v %v", r, err)
		}
	}
	for _, source := range []string{"selected/a.proto", "selected/*.proto"} {
		b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: source}}, []string{".", "selected"})
		if err != nil {
			t.Fatal(err)
		}
		r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
		if err != nil || !slices.Equal(r["j"].FileToGenerate, []string{"a.proto"}) {
			t.Fatalf("explicit root alias lost to enclosing root: %s %v %v", source, r, err)
		}
		if r["j"].ProtoFile[0].MessageType[0].Field[0].GetName() != "selected" {
			t.Fatal("wrong provider")
		}
	}
	putLocal(t, dir, "a.proto", `syntax="proto3"; message A { string first=1; }`)
	for _, source := range []string{"selected/a.proto", "selected/*.proto"} {
		b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: source}}, []string{".", "selected"})
		if err != nil {
			t.Fatal(err)
		}
		r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil)
		if err != nil || r["j"].ProtoFile[0].MessageType[0].Field[0].GetName() != "first" {
			t.Fatalf("first ordinary provider lost: %v %v", r, err)
		}
	}
	putLocal(t, dir, "a.proto", `invalid first ordinary provider`)
	for _, source := range []string{"selected/a.proto", "selected/*.proto"} {
		b, err := CaptureLocalFiles(context.Background(), dir, []LocalFileInput{{Source: source}}, []string{".", "selected"})
		if err != nil {
			t.Fatal(err)
		}
		if r, err := b.Prepare(context.Background(), map[string]SourceJob{"j": {}}, nil); err == nil || r != nil {
			t.Fatal("later alias repaired invalid first source")
		}
	}
}
