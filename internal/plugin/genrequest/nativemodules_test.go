package genrequest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/module/version"
	"pgregory.net/rapid"
)

func TestNativeModulesWorkspaceReuseAndSnapshot(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "pb.work", "use: [a, b]\n")
	putLocal(t, base, "a/pb.yaml", "module: example.com/a\ndeps: {example.com/b: v1.0.0}\n")
	putLocal(t, base, "a/a.proto", `syntax="proto3"; import "b.proto"; message A { B b=1; }`)
	putLocal(t, base, "a/sub/extra.proto", `syntax="proto3"; message Extra {}`)
	putLocal(t, base, "a/pb.gen.yaml", "jobs: [invalid generation syntax\n")
	putLocal(t, base, "b/pb.yaml", "module: example.com/b\n")
	putLocal(t, base, "b/b.proto", `syntax="proto3"; message B {}`)
	putLocal(t, base, "b/unrelated.proto", "invalid source outside selected job closure")
	putLocal(t, base, "a/nested/pb.yaml", "invalid nested manifest")
	putLocal(t, base, "a/nested/hidden.proto", "invalid nested source")
	factories := 0
	options := NativeModuleOptions{CWD: base, Authority: func(_ context.Context, s NativeModuleSelection) (ModuleAuthority, error) {
		factories++
		if s.Workspace != filepath.Join(base, "pb.work") || !slices.Equal(s.Main, []string{filepath.Join(base, "a"), filepath.Join(base, "b")}) {
			t.Fatalf("wrong authority selection: %+v", s)
		}
		return moduleAuthorityFunc(func(context.Context, string, version.Version) (AcceptedModule, error) {
			t.Fatal("workspace member fetched")
			return AcceptedModule{}, nil
		}), nil
	}}
	b, err := BindNativeModules(t.Context(), options, []NativeModuleInput{{Source: "a/sub"}, {Source: "b", Module: "example.com/a", Files: []string{"a.proto"}}, {Source: ".", Scope: "workspace", Files: []string{"b.proto"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if factories != 1 || len(b.contexts) != 1 || !slices.Equal(b.inputs[0].Paths, []string{"a.proto", "sub/extra.proto"}) {
		t.Fatalf("context/starting scope: factories=%d contexts=%d starts=%v", factories, len(b.contexts), b.inputs)
	}
	putLocal(t, base, "b/b.proto", "changed and invalid")
	putLocal(t, base, "pb.work", "changed and invalid")
	r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {Targets: []string{"a.proto"}}}, nil)
	if err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"a.proto"}) || len(r["job"].ProtoFile) != 2 {
		t.Fatalf("retained request: %v %v", r, err)
	}
}

func TestNativeModulesExplicitExternalAndDisabled(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "work/pb.work", "use: [../a, ../b]\n")
	putLocal(t, base, "a/pb.yaml", "module: example.com/a\ndeps: {example.com/b: v1.0.0}\n")
	putLocal(t, base, "a/a.proto", `syntax="proto3"; import "b.proto"; message A { B b=1; }`)
	putLocal(t, base, "b/pb.yaml", "module: example.com/b\n")
	putLocal(t, base, "b/b.proto", `syntax="proto3"; message B {}`)
	for _, explicit := range []bool{false, true} {
		input := NativeModuleInput{Source: "."}
		if explicit {
			input.Workfile = "../work/pb.work"
		}
		b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: filepath.Join(base, "a")}, []NativeModuleInput{input}, nil)
		if !explicit {
			if err == nil || b != nil || !strings.Contains(err.Error(), "explicit source acceptance") {
				t.Fatalf("sibling workspace discovered or legacy authority borrowed: %v %v", b, err)
			}
		} else if err != nil {
			t.Fatal(err)
		} else if _, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	putLocal(t, base, "pb.work", "use: [a, b]\n")
	input := NativeModuleInput{Source: "a", DisableWorkspace: true}
	var selections []NativeModuleSelection
	options := NativeModuleOptions{CWD: base, Authority: func(_ context.Context, s NativeModuleSelection) (ModuleAuthority, error) {
		selections = append(selections, s)
		return moduleAuthorityFunc(func(_ context.Context, p string, v version.Version) (AcceptedModule, error) {
			if p != "example.com/b" || v.String() != "v1.0.0" {
				t.Fatalf("wrong requested pair: %s@%s", p, v)
			}
			return AcceptedModule{Identity: "accepted-published-b", Sources: []SourceFile{{Path: "b.proto", Data: []byte(`syntax="proto3"; message B { string published=1; }`)}}}, nil
		}), nil
	}}
	b, err := BindNativeModules(t.Context(), options, []NativeModuleInput{input}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil)
	if err != nil || len(selections) != 1 || selections[0].Workspace != "" || r["job"].ProtoFile[0].MessageType[0].Field[0].GetName() != "published" {
		t.Fatalf("disabled selection: %v %v %v", selections, r, err)
	}
}

func TestNativeModulesReplacementAnchorsAndReachability(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "pb.work", "use: [a, b]\nreplace: {example.com/dep: ./workdep}\n")
	for _, name := range []string{"a", "b"} {
		putLocal(t, base, name+"/pb.yaml", fmt.Sprintf("module: example.com/%s\ndeps: {example.com/dep: v1.0.0}\nreplace: {example.com/dep: ../%sdep, example.com/unused: ../missing}\n", name, name))
		putLocal(t, base, name+"/"+name+".proto", "syntax=\"proto3\";")
	}
	putLocal(t, base, "adep/pb.yaml", "module: example.com/local\nreplace: {example.com/irrelevant: ./missing}\n")
	putLocal(t, base, "adep/standalone.proto", "syntax=\"proto3\";")
	putLocal(t, base, "workdep/pb.yaml", "module: example.com/local\n")
	putLocal(t, base, "workdep/workspace.proto", "syntax=\"proto3\";")
	for _, standalone := range []bool{false, true} {
		b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "a", DisableWorkspace: standalone, Module: "example.com/dep"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := "workspace.proto"
		if standalone {
			want = "standalone.proto"
		}
		r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil)
		if err != nil || !slices.Equal(r["job"].FileToGenerate, []string{want}) {
			t.Fatalf("anchor: %v %v", r, err)
		}
	}
	// Only effective replacements conflict; absent overridden targets were not read.
	putLocal(t, base, "pb.work", "use: [a, b]\n")
	if b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "a"}}, nil); err == nil || b != nil || !strings.Contains(err.Error(), "conflicting main replacements") {
		t.Fatalf("conflict not diagnosed: %v %v", b, err)
	}
}

func TestNativeModulesDistinctSelectionsAndAliases(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "pb.work", "use: [a]\n")
	putLocal(t, base, "other.work", "use: [a]\n")
	putLocal(t, base, "a/pb.yaml", "module: example.com/a\n")
	putLocal(t, base, "a/a.proto", "syntax=\"proto3\";")
	if err := os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "alias")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "alias"}, {Source: "a", Workfile: "pb.work"}}, nil)
	if err != nil || len(b.contexts) != 1 {
		t.Fatalf("alias context reuse: %v %v", b, err)
	}
	if _, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, second := range []NativeModuleInput{{Source: "a", Workfile: "other.work"}, {Source: "a", DisableWorkspace: true}} {
		b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "a"}, second}, nil)
		if err != nil || len(b.contexts) != 2 {
			t.Fatalf("independent contexts collapsed: %v %v", b, err)
		}
		if r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err == nil || r != nil {
			t.Fatalf("independent equal provider accepted: %v %v", r, err)
		}
	}
}

func TestNativeModulesDiscoveryRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, work string
		input                NativeModuleInput
		includes             []string
	}{
		{"missing workfile", "module: example.com/a", "use: [a]", NativeModuleInput{Source: "a", Workfile: "missing.work"}, nil},
		{"disabled plus explicit", "module: example.com/a", "use: [a]", NativeModuleInput{Source: "a", Workfile: "pb.work", DisableWorkspace: true}, nil},
		{"unknown manifest key", "module: example.com/a\nunknown: true", "use: [a]", NativeModuleInput{Source: "a"}, nil},
		{"unknown workspace key", "module: example.com/a", "use: [a]\nunknown: true", NativeModuleInput{Source: "a"}, nil},
		{"duplicate key", "module: example.com/a", "use: [a]\nuse: [a]", NativeModuleInput{Source: "a"}, nil},
		{"empty use", "module: example.com/a", "use: []", NativeModuleInput{Source: "a"}, nil},
		{"duplicate member", "module: example.com/a", "use: [a, ./a]", NativeModuleInput{Source: "a"}, nil},
		{"nonmember", "module: example.com/a", "use: [b]", NativeModuleInput{Source: "a"}, nil},
		{"nonmember module selector", "module: example.com/a", "use: [b]", NativeModuleInput{Source: "a", Module: "example.com/b"}, nil},
		{"nonmember workspace selector", "module: example.com/a", "use: [b]", NativeModuleInput{Source: "a", Scope: "workspace"}, nil},
		{"workspace only default", "module: example.com/a", "use: [a]", NativeModuleInput{Source: "."}, nil},
		{"nonmodule directory", "module: example.com/a", "use: [a]", NativeModuleInput{Source: ".", DisableWorkspace: true}, nil},
		{"absent module", "module: example.com/a", "use: [a]", NativeModuleInput{Source: "a", Module: "example.com/absent"}, nil},
		{"unmatched individual file", "module: example.com/a", "use: [a]", NativeModuleInput{Source: "a", Files: []string{"a.proto", "missing.proto"}}, nil},
		{"empty files", "module: example.com/a", "use: [a]", NativeModuleInput{Source: "a", Files: []string{}}, nil},
		{"includes", "module: example.com/a", "use: [a]", NativeModuleInput{Source: "a"}, []string{"."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			putLocal(t, base, "pb.work", tc.work+"\n")
			putLocal(t, base, "a/pb.yaml", tc.manifest+"\n")
			putLocal(t, base, "a/a.proto", "syntax=\"proto3\";")
			putLocal(t, base, "b/pb.yaml", "module: example.com/b\n")
			putLocal(t, base, "b/b.proto", "syntax=\"proto3\";")
			b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{tc.input}, tc.includes)
			if err == nil || b != nil {
				t.Fatalf("invalid selection accepted: %v %v", b, err)
			}
		})
	}
}

func TestNativeModulesNestedMarkerAndCancellation(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "pb.yaml", "module: example.com/a\n")
	putLocal(t, base, "a.proto", "syntax=\"proto3\";")
	putLocal(t, base, "nested/child/a.proto", "syntax=\"proto3\";")
	if err := os.Symlink(filepath.Join(base, "absent"), filepath.Join(base, "nested/pb.yaml")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "nested/child"}}, nil); err == nil || b != nil || !strings.Contains(err.Error(), "ordinary file") {
		t.Fatalf("nested marker fell back: %v %v", b, err)
	}
	b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "."}}, nil)
	if err != nil || !slices.Equal(b.inputs[0].Paths, []string{"a.proto"}) {
		t.Fatalf("nested marker did not exclude subtree: %v %v", b, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if b, err := BindNativeModules(ctx, NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "."}}, nil); !errors.Is(err, context.Canceled) || b != nil {
		t.Fatalf("cancellation: %v %v", b, err)
	}
}

func TestNativeModulesNearestWorkspaceBoundary(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "pb.yaml", "invalid outer module must not govern inner workspace")
	putLocal(t, base, "pb.work", "invalid outer workspace")
	putLocal(t, base, "inner/pb.work", "use: [a]\n")
	putLocal(t, base, "inner/a/pb.yaml", "module: example.com/a\n")
	putLocal(t, base, "inner/a/a.proto", "syntax=\"proto3\";")
	b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "inner", Scope: "workspace"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"a.proto"}) {
		t.Fatalf("nearest boundary: %v %v", r, err)
	}
}

func TestNativeModulesSelectionUnionProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		base, err := os.MkdirTemp("", "pb-native-modules-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(base)
		count := rapid.IntRange(1, 6).Draw(t, "members")
		var members, want []string
		var inputs []NativeModuleInput
		for i := 0; i < count; i++ {
			name := fmt.Sprintf("m%d", i)
			members = append(members, name)
			if err := os.MkdirAll(filepath.Join(base, name, "sub"), 0700); err != nil {
				t.Fatal(err)
			}
			for file, content := range map[string]string{"pb.yaml": "module: example.com/" + name + "\n", name + ".proto": "syntax=\"proto3\";"} {
				if err := os.WriteFile(filepath.Join(base, name, file), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			want = append(want, name+".proto")
			for j := 0; j < rapid.IntRange(1, 4).Draw(t, "repetitions"); j++ {
				input := NativeModuleInput{Source: name + "/sub"}
				if rapid.Bool().Draw(t, "explicit") {
					input.Workfile = "pb.work"
				}
				inputs = append(inputs, input)
			}
		}
		if err := os.WriteFile(filepath.Join(base, "pb.work"), []byte("use: ["+strings.Join(members, ", ")+"]\n"), 0600); err != nil {
			t.Fatal(err)
		}
		b, err := BindNativeModules(context.Background(), NativeModuleOptions{CWD: base}, inputs, nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := b.Prepare(context.Background(), map[string]SourceJob{"job": {}}, nil)
		if err != nil || len(b.contexts) != 1 || !slices.Equal(r["job"].FileToGenerate, want) {
			t.Fatalf("union: %v %v contexts=%d", r, err, len(b.contexts))
		}
	})
}

func TestNativeModulesTransitiveAuthorityAndLocalReplacement(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "a/pb.yaml", "module: example.com/a\ndeps: {example.com/bridge: v1.0.0}\nreplace: {example.com/leaf: ../leaf}\n")
	putLocal(t, base, "a/a.proto", `syntax="proto3"; import "leaf.proto"; message A { Leaf l=1; }`)
	putLocal(t, base, "leaf/pb.yaml", "module: example.com/local\nreplace: {example.com/bridge: ./absent}\n")
	putLocal(t, base, "leaf/leaf.proto", `syntax="proto3"; message Leaf {}`)
	calls := 0
	options := NativeModuleOptions{CWD: base, Authority: func(_ context.Context, s NativeModuleSelection) (ModuleAuthority, error) {
		if s.Workspace != "" || !slices.Equal(s.Main, []string{filepath.Join(base, "a")}) {
			t.Fatalf("wrong source acceptance owner: %+v", s)
		}
		return moduleAuthorityFunc(func(_ context.Context, name string, v version.Version) (AcceptedModule, error) {
			calls++
			if name != "example.com/bridge" || v.String() != "v1.0.0" {
				t.Fatalf("local content fetched: %s@%s", name, v)
			}
			return AcceptedModule{Identity: "verified-bridge", Manifest: &ModuleManifest{Path: name, Dependencies: map[string]string{"example.com/leaf": "v1.0.0"}}}, nil
		}), nil
	}}
	b, err := BindNativeModules(t.Context(), options, []NativeModuleInput{{Source: "a"}, {Source: "a", Module: "example.com/leaf"}}, nil)
	if err != nil || calls != 1 {
		t.Fatalf("transitive capture: %v %v calls=%d", b, err, calls)
	}
	if r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"a.proto", "leaf.proto"}) {
		t.Fatalf("transitive request: %v %v", r, err)
	}
	refusal := errors.New("source acceptance refused")
	options.Authority = func(context.Context, NativeModuleSelection) (ModuleAuthority, error) {
		return moduleAuthorityFunc(func(context.Context, string, version.Version) (AcceptedModule, error) {
			return AcceptedModule{}, refusal
		}), nil
	}
	if b, err := BindNativeModules(t.Context(), options, []NativeModuleInput{{Source: "a"}}, nil); b != nil || !errors.Is(err, refusal) {
		t.Fatalf("acceptance refusal lost: %v %v", b, err)
	}
	// Discovery alone must not read or write module/workspace acceptance records.
	for _, name := range []string{"a/pb.lock", "pb.work.lock", "pb.gen.lock"} {
		if _, err := os.Lstat(filepath.Join(base, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected acceptance effect at %s: %v", name, err)
		}
	}
}

func TestNativeModulesWorkspaceRequirementUnion(t *testing.T) {
	base := t.TempDir()
	putLocal(t, base, "work/pb.work", fmt.Sprintf("use: [../a, %q]\nreplace: {example.com/requested: example.com/fork@v3.0.0}\n", filepath.ToSlash(filepath.Join(base, "b"))))
	putLocal(t, base, "a/pb.yaml", "module: example.com/a\ndeps: {example.com/requested: v1.0.0}\n")
	putLocal(t, base, "a/a.proto", "syntax=\"proto3\";")
	putLocal(t, base, "b/pb.yaml", "module: example.com/b\ndeps: {example.com/requested: v2.0.0}\n")
	putLocal(t, base, "b/b.proto", "unselected invalid source")
	var calls []string
	options := NativeModuleOptions{CWD: base, Authority: func(context.Context, NativeModuleSelection) (ModuleAuthority, error) {
		return moduleAuthorityFunc(func(_ context.Context, p string, v version.Version) (AcceptedModule, error) {
			calls = append(calls, p+"@"+v.String())
			return AcceptedModule{Identity: "accepted-fork", Manifest: &ModuleManifest{Path: "example.com/requested"}}, nil
		}), nil
	}}
	input := NativeModuleInput{Source: "a", Workfile: "work/pb.work"}
	b, err := BindNativeModules(t.Context(), options, []NativeModuleInput{input, input}, nil)
	if err != nil || !slices.Equal(calls, []string{"example.com/fork@v3.0.0"}) {
		t.Fatalf("replacement source acquisition: %v %v %v", b, err, calls)
	}
	if !strings.Contains(b.contexts[0].Roots[2].Identity, "v2.0.0") {
		t.Fatalf("unselected member's requirement omitted: %+v", b.contexts[0].Roots)
	}
	if r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"a.proto"}) {
		t.Fatalf("workspace broadened starts: %v %v", r, err)
	}
	putLocal(t, base, "b/pb.yaml", "invalid participating manifest")
	calls = nil
	if b, err := BindNativeModules(t.Context(), options, []NativeModuleInput{input}, nil); err == nil || b != nil || len(calls) != 0 {
		t.Fatalf("invalid participating manifest ignored: %v %v %v", b, err, calls)
	}
}

func TestNativeModulesEmptyWorkspace(t *testing.T) {
	for _, content := range []string{"", "# only a comment\n", "---\n", "---\n# no body\n"} {
		t.Run(fmt.Sprintf("%q", content), func(t *testing.T) {
			base := t.TempDir()
			putLocal(t, base, "pb.work", content)
			putLocal(t, base, "a/pb.yaml", "module: example.com/a\n")
			putLocal(t, base, "a/a.proto", "syntax=\"proto3\";")
			for _, explicit := range []bool{false, true} {
				input := NativeModuleInput{Source: "a"}
				if explicit {
					input.Workfile = "pb.work"
				}
				options := NativeModuleOptions{CWD: base, Authority: func(context.Context, NativeModuleSelection) (ModuleAuthority, error) {
					t.Fatal("invalid workfile reached source authority")
					return nil, nil
				}}
				if b, err := BindNativeModules(t.Context(), options, []NativeModuleInput{input}, nil); err == nil || b != nil || !strings.Contains(err.Error(), "pb.work") {
					t.Fatalf("empty workspace did not return a configuration error: %v %v", b, err)
				}
			}
		})
	}
}

func TestNativeModulesReplacementHostApplicability(t *testing.T) {
	// Both drive-qualified spellings and slash-rooted paths are declarations on
	// every host. Which ones are native is determined by filepath, not GOOS names.
	for _, directory := range []string{"C:/pb-test-unavailable-replacement", "D:/pb-test-unavailable-replacement", "/pb-test-unavailable-replacement"} {
		for _, role := range []string{"dependency", "unused main", "overridden main", "unused workfile", "effective main", "effective workfile"} {
			t.Run(directory+"/"+role, func(t *testing.T) {
				base := t.TempDir()
				main := "module: example.com/main\n"
				dep := "module: example.com/dep\n"
				work := ""
				switch role {
				case "dependency":
					main += "deps: {example.com/dep: v1.0.0}\nreplace: {example.com/dep: ../dep}\n"
					dep += fmt.Sprintf("replace: {example.com/ignored: %q}\n", directory)
				case "unused main":
					main += fmt.Sprintf("replace: {example.com/dep: %q}\n", directory)
				case "overridden main":
					main += fmt.Sprintf("deps: {example.com/dep: v1.0.0}\nreplace: {example.com/dep: %q}\n", directory)
					work = "use: [main]\nreplace: {example.com/dep: ./dep}\n"
				case "unused workfile":
					work = fmt.Sprintf("use: [main]\nreplace: {example.com/dep: %q}\n", directory)
				case "effective main":
					main += fmt.Sprintf("deps: {example.com/dep: v1.0.0}\nreplace: {example.com/dep: %q}\n", directory)
				case "effective workfile":
					main += "deps: {example.com/dep: v1.0.0}\n"
					work = fmt.Sprintf("use: [main]\nreplace: {example.com/dep: %q}\n", directory)
				}
				putLocal(t, base, "main/pb.yaml", main)
				putLocal(t, base, "main/main.proto", "syntax=\"proto3\";")
				putLocal(t, base, "dep/pb.yaml", dep)
				putLocal(t, base, "dep/dep.proto", "syntax=\"proto3\";")
				if work != "" {
					putLocal(t, base, "pb.work", work)
				}
				b, err := BindNativeModules(t.Context(), NativeModuleOptions{CWD: base}, []NativeModuleInput{{Source: "main"}}, nil)
				if strings.HasPrefix(role, "effective") {
					if err == nil || b != nil {
						t.Fatalf("unavailable effective directory accepted: %v %v", b, err)
					}
					if !filepath.IsAbs(directory) {
						if !strings.Contains(err.Error(), "not absolute on this platform") || !strings.Contains(err.Error(), directory) {
							t.Fatalf("foreign absolute path not diagnosed: %v", err)
						}
					} else if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("native absolute path rejected before access: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("inactive replacement rejected: %v", err)
				}
				if r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"main.proto"}) {
					t.Fatalf("inactive replacement affected request: %v %v", r, err)
				}
			})
		}
	}
}

func TestNativeManifestPortableAbsoluteVolume(t *testing.T) {
	base := t.TempDir()
	for _, drive := range []string{"C:", "D:"} {
		for _, suffix := range []string{"/", "/../dep", "/a/../../dep"} {
			value := drive + suffix
			manifest, err := decodeNativeManifest([]byte(fmt.Sprintf("module: example.com/main\nreplace: {example.com/dep: %q}\n", value)), base)
			if err != nil {
				t.Fatal(err)
			}
			want := drive + "/dep"
			if suffix == "/" {
				want = drive + "/"
			}
			if filepath.IsAbs(want) {
				want = filepath.Clean(want)
			}
			if got := manifest.Replacements["example.com/dep"].Directory; got != want {
				t.Fatalf("volume changed: %q -> %q, want %q", value, got, want)
			}
		}
	}
}

func TestNativeConfigUNCNormalization(t *testing.T) {
	base := t.TempDir()
	for raw, want := range map[string]string{
		"//server/share":                    "//server/share",
		"//server/share/":                   "//server/share",
		"//server/share/a/../b":             "//server/share/b",
		"//server/share/../../other/file":   "//server/share/other/file",
		"//server/share/a/../../../":        "//server/share",
		"//other-server/other-share/a//./b": "//other-server/other-share/a/b",
	} {
		t.Run(raw, func(t *testing.T) {
			manifest, err := decodeNativeManifest([]byte(fmt.Sprintf("module: example.com/main\nreplace: {example.com/dep: %q}\n", raw)), base)
			if err != nil {
				t.Fatal(err)
			}
			members, replacements, err := decodeNativeWorkspace([]byte(fmt.Sprintf("use: [%q]\nreplace: {example.com/dep: %q}\n", raw, raw)), base)
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []string{manifest.Replacements["example.com/dep"].Directory, members[0], replacements["example.com/dep"].Directory} {
				if got != filepath.FromSlash(want) {
					t.Fatalf("UNC volume changed: %q -> %q, want %q", raw, got, want)
				}
				if nativeAbsoluteDirectory(got) != (runtime.GOOS == "windows") {
					t.Fatalf("UNC native applicability incorrect on %s: %q", runtime.GOOS, got)
				}
			}
		})
	}
	for _, raw := range []string{"//", "//server", "//server/", "///share", "//./share", "//?/C:/file", "//server/..", "//server/share\\file", "//server/share\nfile", "//server/share\rfile", "//server/share\x00file"} {
		t.Run(fmt.Sprintf("invalid-%q", raw), func(t *testing.T) {
			if _, err := decodeNativeManifest([]byte(fmt.Sprintf("module: example.com/main\nreplace: {example.com/dep: %q}\n", raw)), base); err == nil {
				t.Fatalf("invalid module replacement accepted: %q", raw)
			}
			for _, data := range []string{fmt.Sprintf("use: [%q]\n", raw), fmt.Sprintf("use: [.]\nreplace: {example.com/dep: %q}\n", raw)} {
				if _, _, err := decodeNativeWorkspace([]byte(data), base); err == nil {
					t.Fatalf("invalid workspace directory accepted: %q", raw)
				}
			}
		})
	}
}

func TestNativeModulesUNCDoesNotConsumeLocalSentinel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("UNC is native on Windows; pure normalization tests cover that host without network access")
	}
	base := t.TempDir()
	sentinel := filepath.Join(base, "sentinel")
	putLocal(t, sentinel, "pb.yaml", "module: example.com/wrong-local-content\n")
	putLocal(t, sentinel, "wrong.proto", "syntax=\"proto3\"; message WrongLocalContent {}")
	// On Unix this spelling names the sentinel if UNC classification is lost.
	unc := "/" + filepath.ToSlash(sentinel)
	for _, role := range []string{"dependency", "unused main", "overridden main", "unused workfile", "effective main", "effective workfile", "member", "source", "workfile", "cwd"} {
		t.Run(role, func(t *testing.T) {
			root := t.TempDir()
			main := "module: example.com/main\n"
			dep := "module: example.com/dep\n"
			work := ""
			input := NativeModuleInput{Source: "main"}
			options := NativeModuleOptions{CWD: root}
			refuse := false
			switch role {
			case "dependency":
				main += "deps: {example.com/dep: v1.0.0}\nreplace: {example.com/dep: ../dep}\n"
				dep += fmt.Sprintf("replace: {example.com/unused: %q}\n", unc)
			case "unused main":
				main += fmt.Sprintf("replace: {example.com/dep: %q}\n", unc)
			case "overridden main":
				main += fmt.Sprintf("deps: {example.com/dep: v1.0.0}\nreplace: {example.com/dep: %q}\n", unc)
				work = "use: [main]\nreplace: {example.com/dep: ./dep}\n"
			case "unused workfile":
				work = fmt.Sprintf("use: [main]\nreplace: {example.com/dep: %q}\n", unc)
			case "effective main":
				main += fmt.Sprintf("deps: {example.com/dep: v1.0.0}\nreplace: {example.com/dep: %q}\n", unc)
				input.Module, refuse = "example.com/dep", true
			case "effective workfile":
				main += "deps: {example.com/dep: v1.0.0}\n"
				work = fmt.Sprintf("use: [main]\nreplace: {example.com/dep: %q}\n", unc)
				input.Module, refuse = "example.com/dep", true
			case "member":
				work = fmt.Sprintf("use: [%q]\n", unc)
				input.Source, input.Scope, refuse = ".", "workspace", true
			case "source":
				input.Source, refuse = unc, true
			case "workfile":
				putLocal(t, sentinel, "selected.work", "use: [.]\n")
				input.Source, input.Scope, input.Workfile, refuse = ".", "workspace", unc+"/selected.work", true
			case "cwd":
				options.CWD, input.Source, refuse = unc, ".", true
			}
			putLocal(t, root, "main/pb.yaml", main)
			putLocal(t, root, "main/main.proto", "syntax=\"proto3\";")
			putLocal(t, root, "dep/pb.yaml", dep)
			putLocal(t, root, "dep/dep.proto", "syntax=\"proto3\";")
			if work != "" {
				putLocal(t, root, "pb.work", work)
			}
			b, err := BindNativeModules(t.Context(), options, []NativeModuleInput{input}, nil)
			if refuse {
				if b != nil || err == nil || !strings.Contains(err.Error(), "absolute") {
					t.Fatalf("UNC consumed or failed without applicability diagnostic: %v %v", b, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("inactive UNC declaration rejected: %v", err)
			}
			if r, err := b.Prepare(t.Context(), map[string]SourceJob{"job": {}}, nil); err != nil || !slices.Equal(r["job"].FileToGenerate, []string{"main.proto"}) {
				t.Fatalf("inactive UNC changed request: %v %v", r, err)
			}
		})
	}
}
