package check

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/schema"
)

func BenchmarkEvaluateLintBufCorpus(b *testing.B) {
	ctx := context.Background()
	lintDir := filepath.Join("testdata", "lint")
	world, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:        lintDir,
		ForceManifestFree: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	pop, err := ResolveInputPopulation(ctx, world, lintDir, nil, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	bufLint := mustLoadDirRulesetHelper(b, "buf", filepath.Join("testdata", "buf", "lint"))
	rulesets := []*ImportedRuleset{bufLint}
	selected, err := SelectRules(KindLint, rulesets, SelectionConfig{})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		env, err := NewEnv(pop.Set, nil)
		if err != nil {
			b.Fatal(err)
		}
		rep, err := EvaluateLint(env, pop.CheckedPaths, pop.SrcLookup, rulesets, selected, SuppressionConfig{})
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(rep)
	}
}

func BenchmarkEvaluateBreakingBufCorpus(b *testing.B) {
	ctx := context.Background()
	oldDir := filepath.Join("testdata", "breaking", "old")
	newDir := filepath.Join("testdata", "breaking", "new")
	oldWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:        oldDir,
		ForceManifestFree: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	oldPop, err := ResolveInputPopulation(ctx, oldWorld, oldDir, nil, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	newWorld, err := schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:        newDir,
		ForceManifestFree: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	newPop, err := ResolveInputPopulation(ctx, newWorld, newDir, nil, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	bufBrk := mustLoadDirRulesetHelper(b, "buf", filepath.Join("testdata", "buf", "breaking"))
	rulesets := []*ImportedRuleset{bufBrk}
	selected, err := SelectRules(KindBreaking, rulesets, SelectionConfig{})
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		env, err := NewEnv(newPop.Set, oldPop.Set)
		if err != nil {
			b.Fatal(err)
		}
		rep, err := EvaluateBreaking(env, oldPop.CheckedPaths, newPop.CheckedPaths, newPop.SrcLookup, oldPop.SrcLookup, rulesets, selected, SuppressionConfig{})
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(rep)
	}
}

func BenchmarkScanProtoLines(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("edition = \"2024\";\npackage acme.bench.v1;\n\n")
	for i := range 60 {
		sb.WriteString("// Leading documentation block for message and pb:ignore directive.\n")
		if i%5 == 0 {
			sb.WriteString("// pb:ignore FIELD_LOWER_SNAKE_CASE, MESSAGE_PASCAL_CASE\n")
		}
		sb.WriteString("message Entity {\n  string field_name = 1; // inline trailing note\n  int64 count_value = 2;\n}\n\n")
	}
	raw := []byte(sb.String())

	b.ReportAllocs()
	for b.Loop() {
		lines := ScanProtoLines(raw)
		runtime.KeepAlive(lines)
	}
}

func mustLoadDirRulesetHelper(b *testing.B, alias, dir string) *ImportedRuleset {
	b.Helper()
	res, err := schema.ReadLocalDir(dir, schema.LocalDirOptions{})
	if err != nil {
		b.Fatalf("ReadLocalDir(%s): %v", dir, err)
	}
	rs, err := BuildRulesetFromFiles("dir:"+dir, alias, res.Tree.RuleFiles, resolveTestdataRulesetImport)
	if err != nil {
		b.Fatalf("BuildRulesetFromFiles(%s): %v", dir, err)
	}
	return &ImportedRuleset{Alias: alias, Ruleset: rs}
}
