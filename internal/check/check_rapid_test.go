package check

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/source"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/pbtest"
)

func compileCheckSet(tb pbtest.T, files map[string][]byte, entries []string) *Set {
	res, err := compile.Compile(entries, compile.Options{
		Resolver:               source.MustNewMap(files),
		IncludeStandardImports: true,
		IncludeImports:         true,
		IncludeSourceInfo:      true,
		RetainSourceOptions:    true,
	})
	if err != nil || res.HasErrors() {
		tb.Fatalf("compileCheckSet failed: err=%v diags=%v", err, res.Diagnostics())
	}
	return NewSet(res.Set())
}

func TestCheckLatticePrecedenceSuppressionsAndFixesRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		alias := pbtest.GenRulesetAlias().Draw(rt, "alias")

		alphaDeclSev := rapid.SampledFrom([]string{"warning", "error"}).Draw(rt, "alphaDeclSev")
		betaDeclSev := rapid.SampledFrom([]string{"warning", "error"}).Draw(rt, "betaDeclSev")
		gammaDeclSev := rapid.SampledFrom([]string{"warning", "error"}).Draw(rt, "gammaDeclSev")

		// Remember: in CEL env 1, rule `cel` evaluates to `true` when VALID and `false` when VIOLATED!
		rf := &config.RuleFile{
			CELEnv: 1,
			Rules: []config.RuleSpec{
				{
					ID:       "RULE_ALPHA",
					Kind:     "lint",
					Target:   "message",
					Severity: alphaDeclSev,
					Tags:     []string{"STYLE", "CORE"},
					Params: []config.RuleParamSpec{
						{Name: "min_fields", Type: "int", Default: config.ParamValue{Kind: config.ParamInt, Int: 3}},
					},
					CEL:     "size(message.field) >= params.min_fields",
					Message: config.RuleMessage{Text: "message has fewer than min_fields"},
				},
				{
					ID:       "RULE_BETA",
					Kind:     "lint",
					Target:   "field",
					Severity: betaDeclSev,
					Tags:     []string{"STYLE"},
					Params: []config.RuleParamSpec{
						{Name: "bad_prefix", Type: "string", Default: config.ParamValue{Kind: config.ParamString, Str: "bad_"}},
					},
					CEL:     "!field.name.startsWith(params.bad_prefix)",
					Message: config.RuleMessage{Text: "field uses forbidden prefix"},
					Fix: &config.RuleFixSpec{
						ReplacementCEL: `"clean_" + field.name.substring(size(params.bad_prefix))`,
					},
				},
				{
					ID:       "RULE_GAMMA",
					Kind:     "lint",
					Target:   "file",
					Severity: gammaDeclSev,
					Tags:     []string{"NAMING"},
					CEL:      `!file.package.startsWith("legacy.")`,
					Message:  config.RuleMessage{Text: "legacy package namespace"},
				},
			},
		}
		rfBytes, err := config.FormatRuleFile(rf)
		if err != nil {
			rt.Fatalf("FormatRuleFile: %v", err)
		}
		rs, err := BuildRulesetFromFiles("test:"+alias, alias, map[string][]byte{"suite.rules.yaml": rfBytes}, nil)
		if err != nil {
			rt.Fatalf("BuildRulesetFromFiles: %v", err)
		}
		imported := []*ImportedRuleset{{Alias: alias, Ruleset: rs}}

		// Generate two `.proto` files:
		// - `api/v1/alpha.proto` (package `api.v1`, 2 fields: `id` and `bad_name` or `ugly_name`, optional `// pb:ignore` on field 2)
		// - `legacy/v1/beta.proto` (package `legacy.v1`, 4 fields so min_fields<=4 passes!)
		fieldPrefix := rapid.SampledFrom([]string{"bad_", "ugly_"}).Draw(rt, "fieldPrefix")
		ignoreCommentMode := rapid.IntRange(0, 3).Draw(rt, "ignoreCommentMode")
		var commentLine string
		switch ignoreCommentMode {
		case 1:
			commentLine = "  // pb:ignore " + alias + ":RULE_BETA\n"
		case 2:
			commentLine = "  // pb:ignore RULE_BETA\n"
		case 3:
			commentLine = "  // pb:ignore " + alias + ":STYLE\n"
		}

		alphaPath := "api/v1/alpha.proto"
		betaPath := "legacy/v1/beta.proto"
		alphaSrc := fmt.Sprintf("syntax = \"proto3\";\npackage api.v1;\n\nmessage Alpha {\n  string id = 1;\n%s  string %stoken = 2;\n}\n",
			commentLine, fieldPrefix)
		betaSrc := "syntax = \"proto3\";\npackage legacy.v1;\n\nmessage Beta {\n  string f1 = 1;\n  string f2 = 2;\n  string f3 = 3;\n  string f4 = 4;\n}\n"

		files := map[string][]byte{
			alphaPath: []byte(alphaSrc),
			betaPath:  []byte(betaSrc),
		}
		entries := []string{alphaPath, betaPath}

		// Draw SelectionConfig & SuppressionConfig permutations!
		qualSel := func(bare string) string {
			if rapid.Bool().Draw(rt, "qual_"+bare) {
				return alias + ":" + bare
			}
			return bare
		}

		var selCfg SelectionConfig
		enableMode := rapid.IntRange(0, 3).Draw(rt, "enableMode")
		// Independent oracle for initial enablement before exclude:
		wantEnabled := map[string]bool{"RULE_ALPHA": true, "RULE_BETA": true, "RULE_GAMMA": true}
		switch enableMode {
		case 1: // explicit empty enable list -> nothing enabled!
			selCfg.HasEnable = true
			selCfg.Enable = nil
			wantEnabled = map[string]bool{}
		case 2: // enable STYLE tag -> ALPHA & BETA
			selCfg.HasEnable = true
			selCfg.Enable = []string{qualSel("STYLE")}
			wantEnabled = map[string]bool{"RULE_ALPHA": true, "RULE_BETA": true}
		case 3: // enable CORE + NAMING -> ALPHA & GAMMA
			selCfg.HasEnable = true
			selCfg.Enable = []string{qualSel("CORE"), qualSel("NAMING")}
			wantEnabled = map[string]bool{"RULE_ALPHA": true, "RULE_GAMMA": true}
		}

		if rapid.Bool().Draw(rt, "exclAlpha") {
			selCfg.Exclude = append(selCfg.Exclude, qualSel("RULE_ALPHA"))
			delete(wantEnabled, "RULE_ALPHA")
		}
		if rapid.Bool().Draw(rt, "exclNaming") {
			selCfg.Exclude = append(selCfg.Exclude, qualSel("NAMING"))
			delete(wantEnabled, "RULE_GAMMA")
		}

		// Severity overrides: tag-level STYLE vs exact rule-ID RULE_ALPHA / RULE_BETA!
		wantSev := map[string]string{
			"RULE_ALPHA": alphaDeclSev,
			"RULE_BETA":  betaDeclSev,
			"RULE_GAMMA": gammaDeclSev,
		}
		selCfg.Severity = make(map[string]string)
		if rapid.Bool().Draw(rt, "hasTagSev") {
			ts := rapid.SampledFrom([]string{"warning", "error"}).Draw(rt, "tagSev")
			selCfg.Severity[qualSel("STYLE")] = ts
			wantSev["RULE_ALPHA"] = ts
			wantSev["RULE_BETA"] = ts
		}
		if rapid.Bool().Draw(rt, "hasIDSev") {
			is := rapid.SampledFrom([]string{"warning", "error"}).Draw(rt, "idSev")
			selCfg.Severity[qualSel("RULE_ALPHA")] = is
			wantSev["RULE_ALPHA"] = is
		}

		// Params overrides: tag-level STYLE vs exact rule-ID RULE_ALPHA / RULE_BETA!
		effectiveMinFields := int64(3) // Alpha has 2 fields (<3 violates; <=2 passes!), Beta has 4 fields (>=4 passes; 5 violates!)
		effectiveBadPrefix := "bad_"
		selCfg.Params = make(map[string]map[string]config.ParamValue)
		if rapid.Bool().Draw(rt, "hasTagParam") {
			tm := int64(rapid.SampledFrom([]int{2, 5}).Draw(rt, "tagMin"))
			tp := rapid.SampledFrom([]string{"bad_", "ugly_"}).Draw(rt, "tagPfx")
			selCfg.Params[qualSel("STYLE")] = map[string]config.ParamValue{
				"min_fields": {Kind: config.ParamInt, Int: tm},
				"bad_prefix": {Kind: config.ParamString, Str: tp},
			}
			effectiveMinFields = tm
			effectiveBadPrefix = tp
		}
		if rapid.Bool().Draw(rt, "hasIDParam") {
			im := int64(rapid.SampledFrom([]int{1, 3, 5}).Draw(rt, "idMin"))
			selCfg.Params[qualSel("RULE_ALPHA")] = map[string]config.ParamValue{
				"min_fields": {Kind: config.ParamInt, Int: im},
			}
			effectiveMinFields = im
		}

		disallowCommentIgnores := rapid.Bool().Draw(rt, "disallowCmt")
		ignoreMode := rapid.IntRange(0, 2).Draw(rt, "ignoreMode")
		supCfg := SuppressionConfig{
			DisallowCommentIgnores: disallowCommentIgnores,
		}
		switch ignoreMode {
		case 1: // blanket path ignore on legacy/**
			supCfg.Ignore = []config.IgnoreEntry{{Paths: []string{"legacy/**"}}}
		case 2: // rule-scoped path ignore on legacy/** for NAMING only
			supCfg.Ignore = []config.IgnoreEntry{{Paths: []string{"legacy/**"}, Rules: []string{qualSel("NAMING")}}}
		}

		resolved, err := SelectRules(KindLint, imported, selCfg)
		if err != nil {
			rt.Fatalf("SelectRules: %v", err)
		}

		set := compileCheckSet(rt, files, entries)
		env, err := NewEnv(set, nil)
		if err != nil {
			rt.Fatalf("NewEnv: %v", err)
		}
		lookup := func(p string) ([]byte, error) {
			return files[p], nil
		}
		rep, err := EvaluateLint(env, entries, lookup, imported, resolved, supCfg)
		if err != nil {
			rt.Fatalf("EvaluateLint: %v", err)
		}

		// --- Independent Reference Oracle ---
		var wantTuples []string
		addWant := func(path, bareID string) {
			wantTuples = append(wantTuples, fmt.Sprintf("%s|%s:%s|%s", path, alias, bareID, wantSev[bareID]))
		}
		// 1. RULE_ALPHA (`size(message.field) >= min_fields`):
		//    - Alpha has 2 fields (violates iff 2 < effectiveMinFields; Note: comment ignore mode 3 `STYLE` sits on field line, NOT message line!)
		//    - Beta has 4 fields (violates iff 4 < effectiveMinFields AND ignoreMode != 1)
		if wantEnabled["RULE_ALPHA"] {
			if 2 < effectiveMinFields {
				addWant(alphaPath, "RULE_ALPHA")
			}
			if 4 < effectiveMinFields && ignoreMode != 1 {
				addWant(betaPath, "RULE_ALPHA")
			}
		}
		// 2. RULE_BETA (`!field.name.startsWith(bad_prefix)`):
		//    Only Alpha's field 2 (`<fieldPrefix>token`) can match `effectiveBadPrefix`.
		//    Suppressed iff `!disallowCommentIgnores && ignoreCommentMode in {1, 2, 3}`!
		if wantEnabled["RULE_BETA"] && fieldPrefix == effectiveBadPrefix {
			suppressedByComment := !disallowCommentIgnores && ignoreCommentMode > 0
			if !suppressedByComment {
				addWant(alphaPath, "RULE_BETA")
			}
		}
		// 3. RULE_GAMMA (`!file.package.startsWith("legacy.")`):
		//    Fires on `legacy/v1/beta.proto` unless `ignoreMode in {1, 2}`!
		if wantEnabled["RULE_GAMMA"] && ignoreMode == 0 {
			addWant(betaPath, "RULE_GAMMA")
		}
		slices.Sort(wantTuples)

		gotTuples := make([]string, 0, len(rep.Findings))
		hasBetaFix := false
		for _, f := range rep.Findings {
			gotTuples = append(gotTuples, fmt.Sprintf("%s|%s|%s", f.Path, f.Rule, f.Severity))
			if f.Rule == alias+":RULE_BETA" {
				if f.Fix == nil {
					rt.Fatalf("expected quick-fix edit on %s finding", f.Rule)
				}
				hasBetaFix = true
			}
		}
		slices.Sort(gotTuples)

		if !slices.Equal(gotTuples, wantTuples) {
			rt.Fatalf("lint findings mismatch against reference oracle:\ngot:  %v\nwant: %v", gotTuples, wantTuples)
		}

		// 4. Quick-fix convergence oracle: applying ComputeFixedFiles must compile cleanly and eliminate RULE_BETA!
		if hasBetaFix {
			patched, fErr := ComputeFixedFiles(rep.Findings, lookup)
			if fErr != nil {
				rt.Fatalf("ComputeFixedFiles: %v", fErr)
			}
			if !strings.Contains(string(patched[alphaPath]), "string clean_token = 2;") {
				rt.Fatalf("unexpected patched %s:\n%s", alphaPath, patched[alphaPath])
			}
			afterFiles := map[string][]byte{
				alphaPath: patched[alphaPath],
				betaPath:  files[betaPath],
			}
			afterSet := compileCheckSet(rt, afterFiles, entries)
			afterEnv, err := NewEnv(afterSet, nil)
			if err != nil {
				rt.Fatalf("NewEnv(afterFix): %v", err)
			}
			afterRep, err := EvaluateLint(afterEnv, entries, func(p string) ([]byte, error) { return afterFiles[p], nil }, imported, resolved, supCfg)
			if err != nil {
				rt.Fatalf("EvaluateLint(afterFix): %v", err)
			}
			for _, f := range afterRep.Findings {
				if f.Rule == alias+":RULE_BETA" {
					rt.Fatalf("RULE_BETA still fired after applying quick-fix: %+v", f)
				}
			}
		}
	})
}
