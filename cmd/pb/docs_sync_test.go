package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/format"
	"github.com/greatliontech/pb/internal/gen"
)

type titledFenceSnippet struct {
	file  string
	line  int
	lang  string
	title string
	body  string
}

var (
	fenceTitleAttrRe = regexp.MustCompile(`\btitle="([^"]+)"`)
	markdownLinkRe   = regexp.MustCompile(`!?\[[^\]]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	docLongFlagRe    = regexp.MustCompile("`--([a-z0-9][a-z0-9-]*)")
	pflagUsageLineRe = regexp.MustCompile(`^\s*(?:-([A-Za-z0-9]),\s*)?--([a-z0-9][a-z0-9-]*)\b`)
)

func extractFenceSnippets(t *testing.T, mdPath string, raw string, requireTitleOnConfigAndProto bool) []titledFenceSnippet {
	t.Helper()
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []titledFenceSnippet
	inFence := false
	fenceTicks := ""
	var cur titledFenceSnippet
	var buf strings.Builder

	for idx, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "```") {
				ticks := takeLeadingChar(trimmed, '`')
				info := strings.TrimSpace(trimmed[len(ticks):])
				lang, _, _ := strings.Cut(info, " ")
				title := ""
				if m := fenceTitleAttrRe.FindStringSubmatch(info); len(m) == 2 {
					title = m[1]
				}
				inFence = true
				fenceTicks = ticks
				cur = titledFenceSnippet{
					file:  mdPath,
					line:  idx + 1,
					lang:  strings.ToLower(lang),
					title: title,
				}
				buf.Reset()
			}
			continue
		}
		if strings.HasPrefix(trimmed, fenceTicks) && strings.Trim(trimmed, "`") == "" {
			inFence = false
			cur.body = buf.String()
			if cur.title != "" {
				out = append(out, cur)
			} else if requireTitleOnConfigAndProto {
				switch cur.lang {
				case "yaml", "yml", "proto", "protobuf":
					t.Errorf("%s:%d: %s fenced code block must carry title=\"<filename>\" so pb fmt and parser checks run on it",
						cur.file, cur.line, cur.lang)
				}
			}
			continue
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	if inFence {
		t.Fatalf("%s:%d: unclosed fenced code block", mdPath, cur.line)
	}
	return out
}

func takeLeadingChar(s string, ch byte) string {
	i := 0
	for i < len(s) && s[i] == ch {
		i++
	}
	return s[:i]
}

func stripMarkdownFences(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out strings.Builder
	inFence := false
	fenceTicks := ""
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "```") {
				inFence = true
				fenceTicks = takeLeadingChar(trimmed, '`')
				out.WriteByte('\n')
				continue
			}
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}
		if strings.HasPrefix(trimmed, fenceTicks) && strings.Trim(trimmed, "`") == "" {
			inFence = false
		}
		out.WriteByte('\n')
	}
	return out.String()
}

func githubHeadingAnchorSlug(heading string) string {
	s := strings.ToLower(strings.TrimSpace(heading))
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		case r == ' ' || r == '\t':
			b.WriteByte('-')
		}
	}
	return b.String()
}

func collectHeadingSlugs(raw string) map[string]bool {
	stripped := stripMarkdownFences(raw)
	slugs := make(map[string]bool)
	counts := make(map[string]int)
	for _, line := range strings.Split(stripped, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "#") {
			continue
		}
		hashes := len(takeLeadingChar(trimmed, '#'))
		if hashes == 0 || hashes > 6 || (len(trimmed) > hashes && trimmed[hashes] != ' ' && trimmed[hashes] != '\t') {
			continue
		}
		base := githubHeadingAnchorSlug(trimmed[hashes:])
		if base == "" {
			continue
		}
		n := counts[base]
		counts[base] = n + 1
		if n == 0 {
			slugs[base] = true
		} else {
			slugs[base+"-"+strconv.Itoa(n)] = true
		}
	}
	return slugs
}

func verifyMarkdownRelativeLinks(t *testing.T, mdPath string, raw string) {
	t.Helper()
	stripped := stripMarkdownFences(raw)
	baseDir := filepath.Dir(mdPath)
	selfSlugs := collectHeadingSlugs(raw)

	for lineIdx, line := range strings.Split(stripped, "\n") {
		for _, m := range markdownLinkRe.FindAllStringSubmatch(line, -1) {
			target := m[1]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			relPath, anchor, hasAnchor := strings.Cut(target, "#")
			if relPath == "" {
				if hasAnchor && anchor != "" && !selfSlugs[anchor] {
					t.Errorf("%s:%d: broken in-page anchor %q", mdPath, lineIdx+1, target)
				}
				continue
			}
			resolved := filepath.Join(baseDir, filepath.FromSlash(relPath))
			st, err := os.Stat(resolved)
			if err != nil {
				t.Errorf("%s:%d: broken relative link %q (%s): %v", mdPath, lineIdx+1, target, resolved, err)
				continue
			}
			if hasAnchor && anchor != "" && !st.IsDir() && strings.HasSuffix(strings.ToLower(resolved), ".md") {
				targetRaw, rErr := os.ReadFile(resolved)
				if rErr != nil {
					t.Errorf("%s:%d: reading linked markdown %s: %v", mdPath, lineIdx+1, resolved, rErr)
					continue
				}
				if !collectHeadingSlugs(string(targetRaw))[anchor] {
					t.Errorf("%s:%d: broken anchor %q in linked file %s", mdPath, lineIdx+1, anchor, resolved)
				}
			}
		}
	}
}

func verifyManifestOverrides(t *testing.T, sn titledFenceSnippet, m *config.Manifest) {
	t.Helper()
	if m == nil || m.Generate == nil {
		return
	}
	var batches [][]config.OverrideSpec
	if len(m.Generate.Overrides) > 0 {
		batches = append(batches, m.Generate.Overrides)
	}
	for _, job := range m.Generate.Jobs {
		if len(job.Overrides) > 0 {
			batches = append(batches, job.Overrides)
		}
	}
	if len(batches) == 0 {
		return
	}

	fdp := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("acme/orders/v1/order.proto"),
		Package: proto.String("acme.orders.v1"),
		Syntax:  proto.String("proto3"),
	}
	fd, err := protodesc.NewFile(fdp, nil)
	if err != nil {
		t.Fatalf("protodesc.NewFile: %v", err)
	}
	filesReg := new(protoregistry.Files)
	if err := filesReg.RegisterFile(fd); err != nil {
		t.Fatalf("RegisterFile: %v", err)
	}

	buildMods := map[string]bool{}
	ownerMod := m.Module
	if ownerMod == "" {
		ownerMod = "github.com/acme/orders"
	}
	buildMods[ownerMod] = true
	for depMod := range m.Deps {
		buildMods[depMod] = true
	}
	for _, ovs := range batches {
		for _, ov := range ovs {
			if ov.Module != "" {
				buildMods[ov.Module] = true
			}
			for _, ex := range ov.Except {
				buildMods[ex] = true
			}
		}
	}

	for _, ovs := range batches {
		inputs := &gen.CompiledInputs{
			Order:        []string{"acme/orders/v1/order.proto"},
			Protos:       map[string]*descriptorpb.FileDescriptorProto{"acme/orders/v1/order.proto": proto.Clone(fdp).(*descriptorpb.FileDescriptorProto)},
			FilesReg:     filesReg,
			FileModule:   map[string]string{"acme/orders/v1/order.proto": ownerMod},
			BuildModules: buildMods,
		}
		if err := gen.ApplyOverrides(inputs, ovs); err != nil {
			t.Errorf("%s:%d (%s): ApplyOverrides failed: %v", sn.file, sn.line, sn.title, err)
		}
	}
}

func readTestdataRulesetFiles(subDir string) (map[string][]byte, error) {
	base := filepath.Join("..", "..", "internal", "check", "testdata", subDir)
	files := make(map[string][]byte)
	for _, sub := range []string{"lint", "breaking"} {
		dir := filepath.Join(base, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() || !config.IsRuleFileName(e.Name()) {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				return nil, err
			}
			files[sub+"/"+e.Name()] = b
		}
	}
	return files, nil
}

var loadTestdataPBRuleset = sync.OnceValues(func() (*check.Ruleset, error) {
	files, err := readTestdataRulesetFiles("pb-rules")
	if err != nil {
		return nil, err
	}
	return check.BuildRulesetFromFiles("testdata:pb-rules", "github.com/greatliontech/pb-rules", files, nil)
})

var loadTestdataBufRuleset = sync.OnceValues(func() (*check.Ruleset, error) {
	pbRS, err := loadTestdataPBRuleset()
	if err != nil {
		return nil, err
	}
	files, err := readTestdataRulesetFiles("buf")
	if err != nil {
		return nil, err
	}
	return check.BuildRulesetFromFiles("testdata:buf-rules", "github.com/greatliontech/buf-rules", files, func(imp config.RulesetImport, _ string) (*check.RulesetScope, error) {
		if imp.Path == "github.com/greatliontech/pb-rules" {
			return pbRS.Scope, nil
		}
		return nil, fmt.Errorf("unexpected testdata buf-rules import %q", imp.Path)
	})
})

func resolvedRuleMatchesSelector(rr *check.ResolvedRule, sel string) bool {
	alias, bare, hasColon := strings.Cut(sel, ":")
	if hasColon {
		return rr.Alias == alias && (rr.ID == bare || slices.Contains(rr.Tags, bare))
	}
	return rr.ID == sel || slices.Contains(rr.Tags, sel)
}

func selectorMatchesSelectedRule(sel string, selected []*check.ResolvedRule) bool {
	for _, rr := range selected {
		if resolvedRuleMatchesSelector(rr, sel) {
			return true
		}
	}
	return false
}

func selectorMatchesSelectedRuleWithParam(sel string, paramName string, selected []*check.ResolvedRule) bool {
	for _, rr := range selected {
		if !resolvedRuleMatchesSelector(rr, sel) {
			continue
		}
		if slices.ContainsFunc(rr.ParamDefs, func(pd check.RuleParamDef) bool { return pd.Name == paramName }) {
			return true
		}
	}
	return false
}

func rulesetDefinesRuleOrTag(rs *check.Ruleset, kind check.Kind, bare string) bool {
	if rs == nil {
		return false
	}
	for _, rd := range rs.Rules {
		if rd.Kind != kind {
			continue
		}
		if rd.ID == bare || slices.Contains(rd.Tags, bare) {
			return true
		}
	}
	return false
}

func verifyManifestRuleSelection(t *testing.T, sn titledFenceSnippet, m *config.Manifest, pbRS, bufRS *check.Ruleset) {
	t.Helper()
	for _, problem := range checkManifestRuleSelection(m, pbRS, bufRS) {
		t.Errorf("%s:%d (%s): %s", sn.file, sn.line, sn.title, problem)
	}
}

func checkManifestRuleSelection(m *config.Manifest, pbRS, bufRS *check.Ruleset) []string {
	if m == nil || (pbRS == nil && bufRS == nil) {
		return nil
	}
	var problems []string
	checkSection := func(
		kind check.Kind,
		imports []config.RulesetImport,
		selCfg check.SelectionConfig,
		ignores []config.IgnoreEntry,
	) {
		var imported []*check.ImportedRuleset
		declaredAliases := make(map[string]bool)
		knownAliases := make(map[string]bool)
		hasOtherImports := false
		for _, imp := range imports {
			declaredAliases[imp.Alias] = true
			switch {
			case imp.Path == "github.com/greatliontech/pb-rules" && pbRS != nil:
				imported = append(imported, &check.ImportedRuleset{
					Alias:   imp.Alias,
					Ruleset: pbRS,
				})
				knownAliases[imp.Alias] = true
			case imp.Path == "github.com/greatliontech/buf-rules" && bufRS != nil:
				imported = append(imported, &check.ImportedRuleset{
					Alias:   imp.Alias,
					Ruleset: bufRS,
				})
				knownAliases[imp.Alias] = true
			default:
				hasOtherImports = true
			}
		}

		checkBareAmbiguity := func(fieldLabel, sel string) {
			if strings.Contains(sel, ":") {
				return
			}
			definers := 0
			for _, imp := range imported {
				if rulesetDefinesRuleOrTag(imp.Ruleset, kind, sel) {
					definers++
				}
			}
			if definers > 1 {
				problems = append(problems, fieldLabel+" bare rule selector "+strconv.Quote(sel)+" is ambiguous across imported rulesets")
			}
		}

		evalCfg := selCfg
		evalIgnores := ignores
		if hasOtherImports {
			checkDeclaredAlias := func(fieldLabel, sel string) {
				if alias, _, ok := strings.Cut(sel, ":"); ok && !declaredAliases[alias] {
					problems = append(problems, fieldLabel+" references undeclared ruleset alias "+strconv.Quote(alias))
				}
			}
			for _, sel := range selCfg.Enable {
				checkDeclaredAlias(string(kind)+".enable", sel)
				checkBareAmbiguity(string(kind)+".enable", sel)
			}
			for _, sel := range selCfg.Exclude {
				checkDeclaredAlias(string(kind)+".exclude", sel)
				checkBareAmbiguity(string(kind)+".exclude", sel)
			}
			for sel := range selCfg.Severity {
				checkDeclaredAlias(string(kind)+".severity["+strconv.Quote(sel)+"]", sel)
				checkBareAmbiguity(string(kind)+".severity["+strconv.Quote(sel)+"]", sel)
			}
			for sel := range selCfg.Params {
				checkDeclaredAlias(string(kind)+".params["+strconv.Quote(sel)+"]", sel)
				checkBareAmbiguity(string(kind)+".params["+strconv.Quote(sel)+"]", sel)
			}
			for idx, ig := range ignores {
				for _, sel := range ig.Rules {
					label := string(kind) + ".ignore[" + strconv.Itoa(idx) + "]"
					checkDeclaredAlias(label, sel)
					checkBareAmbiguity(label, sel)
				}
			}
			if len(imported) == 0 {
				return
			}
			// If `enable` or `exclude` contains unprefixed bare selectors alongside custom rulesets,
			// skip partial projection; otherwise validate all known-ruleset `<alias>:`-prefixed selectors.
			for _, sel := range append(slices.Clone(selCfg.Enable), selCfg.Exclude...) {
				if !strings.Contains(sel, ":") {
					return
				}
			}
			hasKnownSelector := func(sel string) bool {
				alias, _, ok := strings.Cut(sel, ":")
				return ok && knownAliases[alias]
			}
			evalCfg = check.SelectionConfig{
				HasEnable: selCfg.HasEnable,
				Severity:  make(map[string]string),
				Params:    make(map[string]map[string]config.ParamValue),
			}
			for _, sel := range selCfg.Enable {
				if hasKnownSelector(sel) {
					evalCfg.Enable = append(evalCfg.Enable, sel)
				}
			}
			for _, sel := range selCfg.Exclude {
				if hasKnownSelector(sel) {
					evalCfg.Exclude = append(evalCfg.Exclude, sel)
				}
			}
			for sel, sev := range selCfg.Severity {
				if hasKnownSelector(sel) {
					evalCfg.Severity[sel] = sev
				}
			}
			for sel, pm := range selCfg.Params {
				if hasKnownSelector(sel) {
					evalCfg.Params[sel] = pm
				}
			}
			evalIgnores = make([]config.IgnoreEntry, len(ignores))
			for i, ig := range ignores {
				var knownRules []string
				for _, sel := range ig.Rules {
					if hasKnownSelector(sel) {
						knownRules = append(knownRules, sel)
					}
				}
				evalIgnores[i] = config.IgnoreEntry{Paths: ig.Paths, Rules: knownRules}
			}
		}

		selected, err := check.SelectRules(kind, imported, evalCfg)
		if err != nil {
			problems = append(problems, string(kind)+" SelectRules failed: "+err.Error())
			return
		}
		for sel := range evalCfg.Severity {
			if !selectorMatchesSelectedRule(sel, selected) {
				problems = append(problems, string(kind)+".severity["+strconv.Quote(sel)+"] is inert (matches zero selected rules; add it to "+string(kind)+".enable)")
			}
		}
		for sel, pm := range evalCfg.Params {
			for pName := range pm {
				if !selectorMatchesSelectedRuleWithParam(sel, pName, selected) {
					problems = append(problems, string(kind)+".params["+strconv.Quote(sel)+"]["+strconv.Quote(pName)+"] is inert (matches zero selected rules declaring "+strconv.Quote(pName)+")")
				}
			}
		}
		for idx, ig := range evalIgnores {
			for _, sel := range ig.Rules {
				if !hasOtherImports {
					checkBareAmbiguity(string(kind)+".ignore["+strconv.Itoa(idx)+"]", sel)
				}
				if !selectorMatchesSelectedRule(sel, selected) {
					problems = append(problems, string(kind)+".ignore["+strconv.Itoa(idx)+"] rule "+strconv.Quote(sel)+" matches zero selected rules")
				}
			}
		}
	}

	imports := m.RulesetImports()
	for _, imp := range imports {
		_, hasReplace := m.Replace[imp.Path]
		if !config.IsLocalOrAbsPath(imp.Path) && imp.Version == "" && m.Module != imp.Path && !hasReplace {
			problems = append(problems, "rulesets["+strconv.Quote(imp.Alias)+"] ("+strconv.Quote(imp.Path)+") is missing required version")
		}
	}
	if m.Lint != nil {
		checkSection(check.KindLint, imports, check.SelectionConfig{
			Enable:    m.Lint.Enable,
			HasEnable: m.Lint.HasEnable,
			Exclude:   m.Lint.Exclude,
			Severity:  m.Lint.Severity,
			Params:    m.Lint.Params,
		}, m.Lint.Ignore)
	}
	if m.Breaking != nil {
		checkSection(check.KindBreaking, imports, check.SelectionConfig{
			Enable:    m.Breaking.Enable,
			HasEnable: m.Breaking.HasEnable,
			Exclude:   m.Breaking.Exclude,
			Severity:  m.Breaking.Severity,
			Params:    m.Breaking.Params,
		}, m.Breaking.Ignore)
	}
	if m.Lint == nil && m.Breaking == nil && len(imports) > 0 {
		checkSection(check.KindLint, imports, check.SelectionConfig{}, nil)
	}
	return problems
}

func TestCheckManifestRuleSelection(t *testing.T) {
	t.Parallel()
	pbRS, err := loadTestdataPBRuleset()
	if err != nil {
		t.Fatalf("loadTestdataPBRuleset: %v", err)
	}
	bufRS, err := loadTestdataBufRuleset()
	if err != nil {
		t.Fatalf("loadTestdataBufRuleset: %v", err)
	}

	mustParse := func(t *testing.T, yml string) *config.Manifest {
		t.Helper()
		m, pErr := config.ParseManifest([]byte(yml))
		if pErr != nil {
			t.Fatalf("ParseManifest failed: %v\n%s", pErr, yml)
		}
		return m
	}

	// 1. Inert severity on unselected rule.
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  buf: github.com/greatliontech/buf-rules@v0.3.0
lint:
  enable:
    - buf:STANDARD
  severity:
    buf:COMMENT_SERVICE: warning
`), pbRS, bufRS); len(probs) != 1 || !strings.Contains(probs[0], `lint.severity["buf:COMMENT_SERVICE"] is inert`) {
		t.Fatalf("expected inert severity error, got %v", probs)
	}

	// 2. Inert tag-keyed params when the only rule owning that param is excluded.
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  buf: github.com/greatliontech/buf-rules@v0.3.0
lint:
  enable:
    - buf:STANDARD
  exclude:
    - buf:RPC_REQUEST_RESPONSE_UNIQUE
  params:
    buf:STANDARD:
      allow_same: true
`), pbRS, bufRS); len(probs) != 1 || !strings.Contains(probs[0], `lint.params["buf:STANDARD"]["allow_same"] is inert`) {
		t.Fatalf("expected inert tag-keyed param error, got %v", probs)
	}

	// 3. Missing `rulesets` while setting `enable`.
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
lint:
  enable:
    - buf:STANDARD
`), pbRS, bufRS); len(probs) == 0 {
		t.Fatal("expected SelectRules error when rulesets is omitted with non-empty enable")
	}

	// 4. Missing `version` on external `buf-rules` import (reported once even when both lint and breaking are configured).
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  buf: github.com/greatliontech/buf-rules
lint:
  enable:
    - buf:STANDARD
breaking:
  enable:
    - buf:FILE
`), pbRS, bufRS); len(probs) != 1 || !strings.Contains(probs[0], "missing required version") {
		t.Fatalf("expected single missing version error, got %v", probs)
	}

	// 5. Ambiguous bare selector in `ignore[].rules` across two imported ruleset aliases.
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  buf: github.com/greatliontech/buf-rules@v0.3.0
  buf2: github.com/greatliontech/buf-rules@v0.3.0
lint:
  enable:
    - buf:STANDARD
  ignore:
    - paths:
        - legacy/**
      rules:
        - FIELD_LOWER_SNAKE_CASE
`), pbRS, bufRS); len(probs) == 0 || !strings.Contains(probs[0], "ambiguous") {
		t.Fatalf("expected ambiguous bare ignore rule error, got %v", probs)
	}

	// 6. Mixed `buf-rules` + local `./rules` import still catches inert `buf:*` severity and preserves `ignore[<idx>]` indices!
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  acme: ./rules
  buf: github.com/greatliontech/buf-rules@v0.3.0
lint:
  enable:
    - acme:SERVICE_DOC_REQUIRED
    - buf:STANDARD
  severity:
    buf:COMMENT_SERVICE: warning
  ignore:
    - paths:
        - first/**
      rules:
        - acme:SERVICE_DOC_REQUIRED
    - paths:
        - second/**
      rules:
        - buf:COMMENT_SERVICE
`), pbRS, bufRS); len(probs) != 2 || !strings.Contains(probs[0], `lint.severity["buf:COMMENT_SERVICE"] is inert`) || !strings.Contains(probs[1], `lint.ignore[1]`) {
		t.Fatalf("expected mixed-ruleset inert buf severity and lint.ignore[1] errors, got %v", probs)
	}

	// 7. Native `pb-rules` catches inert severity and inert tag-keyed params (including when excluded).
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - pb:EDITIONS
    - pb:STYLE
  exclude:
    - pb:EDITION_REQUIRED
  severity:
    pb:COMMENT_SERVICE: warning
  params:
    pb:EDITIONS:
      min_edition: "2024"
`), pbRS, bufRS); len(probs) != 2 || !strings.Contains(probs[0], `lint.severity["pb:COMMENT_SERVICE"] is inert`) || !strings.Contains(probs[1], `lint.params["pb:EDITIONS"]["min_edition"] is inert`) {
		t.Fatalf("expected pb-rules inert severity and param errors, got %v", probs)
	}

	// 8. Combined `pb-rules` + `buf-rules` in the same manifest validates qualified selectors cleanly
	//    and catches ambiguous bare selectors.
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  buf: github.com/greatliontech/buf-rules@v0.3.0
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - pb:EDITIONS
    - buf:STANDARD
`), pbRS, bufRS); len(probs) != 0 {
		t.Fatalf("expected valid combined pb-rules + buf-rules selection, got %v", probs)
	}
	if probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  buf: github.com/greatliontech/buf-rules@v0.3.0
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - pb:STYLE
    - buf:STANDARD
  ignore:
    - paths:
        - legacy/**
      rules:
        - FIELD_LOWER_SNAKE_CASE
`), pbRS, bufRS); len(probs) == 0 || !strings.Contains(probs[0], "ambiguous") {
		t.Fatalf("expected ambiguous bare ignore rule across pb-rules + buf-rules, got %v", probs)
	}

	// 9. Mixed local `./rules` + `pb-rules` + `buf-rules` catches undeclared aliases and bare ambiguity under hasOtherImports.
	probs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  acme: ./rules
  buf: github.com/greatliontech/buf-rules@v0.3.0
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - acme:CUSTOM
    - pbb:STYLE
    - pb:STYLE
    - buf:STANDARD
  severity:
    FIELD_LOWER_SNAKE_CASE: warning
    ghost:COMMENT_SERVICE: warning
`), pbRS, bufRS)
	joined := strings.Join(probs, "\n")
	for _, want := range []string{
		`lint.enable references undeclared ruleset alias "pbb"`,
		`lint.severity["ghost:COMMENT_SERVICE"] references undeclared ruleset alias "ghost"`,
		`lint.severity["FIELD_LOWER_SNAKE_CASE"] bare rule selector "FIELD_LOWER_SNAKE_CASE" is ambiguous`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in problems, got:\n%s", want, joined)
		}
	}

	// 10. Mixed local `./rules` + `pb-rules` + `buf-rules` also catches ambiguous bare selectors in `enable` and `exclude` before early return.
	bareProbs := checkManifestRuleSelection(mustParse(t, `
module: github.com/acme/orders
rulesets:
  acme: ./rules
  buf: github.com/greatliontech/buf-rules@v0.3.0
  pb: github.com/greatliontech/pb-rules@v0.1.1
lint:
  enable:
    - FIELD_LOWER_SNAKE_CASE
  exclude:
    - ENUM_ZERO_VALUE_SUFFIX
`), pbRS, bufRS)
	bareJoined := strings.Join(bareProbs, "\n")
	for _, want := range []string{
		`lint.enable bare rule selector "FIELD_LOWER_SNAKE_CASE" is ambiguous`,
		`lint.exclude bare rule selector "ENUM_ZERO_VALUE_SUFFIX" is ambiguous`,
	} {
		if !strings.Contains(bareJoined, want) {
			t.Fatalf("expected %q in problems, got:\n%s", want, bareJoined)
		}
	}
}

func verifyMarkdownTitledSnippets(t *testing.T, mdPath string, raw string, requireTitleOnConfigAndProto bool) []titledFenceSnippet {
	t.Helper()
	snippets := extractFenceSnippets(t, mdPath, raw, requireTitleOnConfigAndProto)
	pbRS, err := loadTestdataPBRuleset()
	if err != nil {
		t.Fatalf("loadTestdataPBRuleset: %v", err)
	}
	bufRS, err := loadTestdataBufRuleset()
	if err != nil {
		t.Fatalf("loadTestdataBufRuleset: %v", err)
	}
	stubScopes := make(map[string]*check.RulesetScope)
	resolveStubImport := func(imp config.RulesetImport, _ string) (*check.RulesetScope, error) {
		if imp.Path == "github.com/greatliontech/pb-rules" {
			return pbRS.Scope, nil
		}
		if imp.Path == "github.com/greatliontech/buf-rules" {
			return bufRS.Scope, nil
		}
		key := imp.Path + "@" + imp.Version
		if s, ok := stubScopes[key]; ok {
			return s, nil
		}
		rs, err := check.BuildRulesetFromFiles("stub:"+key, imp.Path, map[string][]byte{
			"stub.rules.yaml": []byte("celEnv: 1\nrules: []\n"),
		}, nil)
		if err != nil {
			return nil, err
		}
		stubScopes[key] = rs.Scope
		return rs.Scope, nil
	}

	for _, sn := range snippets {
		src := []byte(sn.body)
		switch {
		case filepath.Base(sn.title) == config.LockFileName:
			lf, err := config.ParseLock(src)
			if err != nil {
				t.Errorf("%s:%d (%s): ParseLock failed: %v", sn.file, sn.line, sn.title, err)
				continue
			}
			formatted, err := config.FormatLock(lf)
			if err != nil {
				t.Errorf("%s:%d (%s): FormatLock failed: %v", sn.file, sn.line, sn.title, err)
				continue
			}
			if string(formatted) != sn.body {
				t.Errorf("%s:%d (%s): pb.lock snippet is not canonically formatted:\ngot:\n%s\nwant:\n%s",
					sn.file, sn.line, sn.title, sn.body, string(formatted))
			}

		case format.IsSupportedFile(sn.title):
			formatted, err := format.FormatFile(sn.title, src)
			if err != nil {
				t.Errorf("%s:%d (%s): FormatFile failed: %v", sn.file, sn.line, sn.title, err)
				continue
			}
			if string(formatted) != sn.body {
				t.Errorf("%s:%d (%s): snippet is not pb fmt canonical:\ngot:\n%s\nwant:\n%s",
					sn.file, sn.line, sn.title, sn.body, string(formatted))
			}
			if filepath.Base(sn.title) == config.ManifestFileName {
				m, err := config.ParseManifest(src)
				if err != nil {
					t.Errorf("%s:%d (%s): ParseManifest failed: %v", sn.file, sn.line, sn.title, err)
					continue
				}
				verifyManifestOverrides(t, sn, m)
				verifyManifestRuleSelection(t, sn, m, pbRS, bufRS)
			}
			if config.IsRuleFileName(sn.title) {
				if _, err := config.ParseRuleFile(src); err != nil {
					t.Errorf("%s:%d (%s): ParseRuleFile failed: %v", sn.file, sn.line, sn.title, err)
					continue
				}
				rs, err := check.BuildRulesetFromFiles("doc:"+sn.title, sn.title, map[string][]byte{sn.title: src}, resolveStubImport)
				if err != nil {
					t.Errorf("%s:%d (%s): BuildRulesetFromFiles failed: %v", sn.file, sn.line, sn.title, err)
					continue
				}
				env, err := check.NewEnv(check.NewSet(nil), check.NewSet(nil))
				if err != nil {
					t.Fatalf("check.NewEnv: %v", err)
				}
				imp := []*check.ImportedRuleset{{Alias: "doc", Ruleset: rs}}
				for _, kind := range []check.Kind{check.KindLint, check.KindBreaking} {
					selected, sErr := check.SelectRules(kind, imp, check.SelectionConfig{})
					if sErr != nil {
						t.Errorf("%s:%d (%s): SelectRules(%s): %v", sn.file, sn.line, sn.title, kind, sErr)
						continue
					}
					for _, rr := range selected {
						if _, cErr := env.CompileRule(rr); cErr != nil {
							t.Errorf("%s:%d (%s): CompileRule(%s): %v", sn.file, sn.line, sn.title, rr.ID, cErr)
						}
					}
				}
			}

		case isAllowedExternalYAMLTitle(sn.title):
			// Explicit non-pb YAML examples in guides (Buf migration inputs and CI workflows):
			// verify valid strict UTF-8 YAML mapping without allowing mistitled pb YAML files to bypass pb fmt.
			if isGitHubWorkflowTitle(sn.title) {
				verifyGitHubWorkflowYAML(t, sn.file+":"+strconv.Itoa(sn.line)+" ("+sn.title+")", src)
			} else if _, err := config.Doc(src); err != nil {
				t.Errorf("%s:%d (%s): invalid YAML snippet: %v", sn.file, sn.line, sn.title, err)
			}

		default:
			t.Errorf("%s:%d: unsupported snippet title %q", sn.file, sn.line, sn.title)
		}
	}
	return snippets
}

var pbActionAllowedInputs = map[string]bool{
	"against":           true,
	"cache":             true,
	"check":             true,
	"config":            true,
	"fmt":               true,
	"generate":          true,
	"include":           true,
	"job":               true,
	"locked":            true,
	"pb-path":           true,
	"runner":            true,
	"setup-only":        true,
	"targets":           true,
	"test":              true,
	"token":             true,
	"verify-deps":       true,
	"version":           true,
	"working-directory": true,
}

func isGitHubWorkflowTitle(title string) bool {
	slash := filepath.ToSlash(title)
	return strings.HasPrefix(slash, ".github/workflows/") &&
		(strings.HasSuffix(slash, ".yml") || strings.HasSuffix(slash, ".yaml"))
}

func verifyGitHubWorkflowYAML(t *testing.T, label string, src []byte) {
	t.Helper()
	for _, problem := range checkGitHubWorkflowYAML(src) {
		t.Errorf("%s: %s", label, problem)
	}
}

func checkGitHubWorkflowYAML(src []byte) []string {
	if _, err := config.DocWithOptions(src, true); err != nil {
		return []string{"invalid GitHub workflow YAML: " + err.Error()}
	}
	var wf map[string]any
	if err := yaml.Unmarshal(src, &wf); err != nil {
		return []string{"yaml.Unmarshal failed: " + err.Error()}
	}
	var problems []string
	if _, hasOn := wf["on"]; !hasOn {
		problems = append(problems, "GitHub workflow is missing top-level 'on' trigger")
	}
	jobs, ok := wf["jobs"].(map[string]any)
	if !ok || len(jobs) == 0 {
		problems = append(problems, "GitHub workflow is missing non-empty top-level 'jobs' map")
		return problems
	}
	for jobName, rawJob := range jobs {
		jobMap, ok := rawJob.(map[string]any)
		if !ok {
			problems = append(problems, "job "+strconv.Quote(jobName)+" is not a mapping")
			continue
		}
		if rawSteps, hasSteps := jobMap["steps"]; hasSteps {
			steps, ok := rawSteps.([]any)
			if !ok {
				problems = append(problems, "job "+strconv.Quote(jobName)+" steps is not a sequence")
				continue
			}
			for idx, rawStep := range steps {
				stepMap, ok := rawStep.(map[string]any)
				if !ok {
					problems = append(problems, "job "+strconv.Quote(jobName)+" step "+strconv.Itoa(idx)+" is not a mapping")
					continue
				}
				uses, _ := stepMap["uses"].(string)
				if !strings.HasPrefix(uses, "greatliontech/pb-action@") && !strings.HasPrefix(uses, "greatliontech/pb-action/") {
					continue
				}
				rawWith, hasWith := stepMap["with"]
				if !hasWith {
					continue
				}
				withMap, ok := rawWith.(map[string]any)
				if !ok {
					problems = append(problems, "job "+strconv.Quote(jobName)+" step "+strconv.Itoa(idx)+" 'with' is not a mapping")
					continue
				}
				for k := range withMap {
					if !pbActionAllowedInputs[k] {
						problems = append(problems, "job "+strconv.Quote(jobName)+" step "+strconv.Itoa(idx)+" ("+uses+") specifies unknown pb-action input "+strconv.Quote(k))
					}
				}
			}
		}
	}
	return problems
}

func TestCheckGitHubWorkflowYAML(t *testing.T) {
	t.Parallel()

	valid := []byte(`name: CI
on: [push, pull_request]
jobs:
  proto:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: greatliontech/pb-action@v0
        with:
          generate: check
          token: ${{ secrets.ORG_TOKEN }}
`)
	if probs := checkGitHubWorkflowYAML(valid); len(probs) != 0 {
		t.Fatalf("expected valid workflow to pass, got %v", probs)
	}

	fragmentMissingTopKeys := []byte(`steps:
  - uses: greatliontech/pb-action@v0
`)
	if probs := checkGitHubWorkflowYAML(fragmentMissingTopKeys); len(probs) < 2 {
		t.Fatalf("expected missing 'on' and 'jobs' errors on fragment, got %v", probs)
	}

	badPBActionInput := []byte(`on: [push]
jobs:
  proto:
    runs-on: ubuntu-latest
    steps:
      - uses: greatliontech/pb-action@v0
        with:
          github-token: ${{ secrets.GH_TOKEN }}
          noproxy: github.com/acme/*
`)
	probs := checkGitHubWorkflowYAML(badPBActionInput)
	if len(probs) != 2 {
		t.Fatalf("expected 2 unknown pb-action input errors, got %v", probs)
	}
}

func isAllowedExternalYAMLTitle(title string) bool {
	slash := filepath.ToSlash(title)
	base := filepath.Base(slash)
	switch base {
	case "buf.yaml", "buf.work.yaml", "buf.lock", "buf.gen.yaml", ".gitlab-ci.yml", ".pre-commit-config.yaml":
		return true
	}
	if strings.HasPrefix(base, "buf.gen.") && strings.HasSuffix(base, ".yaml") {
		return true
	}
	return isGitHubWorkflowTitle(title)
}

func readRepoDoc(t *testing.T, relFromRepoRoot string) (string, string) {
	t.Helper()
	p := filepath.Join("..", "..", filepath.FromSlash(relFromRepoRoot))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("reading %s: %v", p, err)
	}
	return p, string(b)
}

// commandSection extracts the Markdown section starting at `### `pb <cmd>` or `#### `pb <cmd>`
// up to the next heading of equal or shallower depth, ignoring `#` comments inside fenced blocks.
func commandSection(cliDoc string, cmdPath string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(cliDoc, "\r\n", "\n"), "\n")
	wantHeadingSuffix := "`" + cmdPath + "`"
	startIdx := -1
	startHashes := 0
	inFence := false
	fenceTicks := ""

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "```") {
				inFence = true
				fenceTicks = takeLeadingChar(trimmed, '`')
				continue
			}
			if !strings.HasPrefix(trimmed, "#") {
				continue
			}
			hashes := len(takeLeadingChar(trimmed, '#'))
			title := strings.TrimSpace(trimmed[hashes:])
			if startIdx < 0 {
				if title == wantHeadingSuffix {
					startIdx = i
					startHashes = hashes
				}
			} else if hashes <= startHashes {
				return strings.Join(lines[startIdx:i], "\n"), true
			}
			continue
		}
		if strings.HasPrefix(trimmed, fenceTicks) && strings.Trim(trimmed, "`") == "" {
			inFence = false
		}
	}
	if startIdx < 0 {
		return "", false
	}
	return strings.Join(lines[startIdx:], "\n"), true
}

type parsedCLIFlag struct {
	short string
	long  string
}

func parseCommandLocalFlags(c *cobra.Command) []parsedCLIFlag {
	usages := c.NonInheritedFlags().FlagUsages()
	var out []parsedCLIFlag
	for _, line := range strings.Split(usages, "\n") {
		m := pflagUsageLineRe.FindStringSubmatch(line)
		if len(m) != 3 || m[2] == "help" {
			continue
		}
		out = append(out, parsedCLIFlag{short: m[1], long: m[2]})
	}
	return out
}

func collectSchemaPropertyKeys(node any, out map[string]struct{}) {
	m, ok := node.(map[string]any)
	if !ok {
		return
	}
	if props, ok := m["properties"].(map[string]any); ok {
		for k, sub := range props {
			out[k] = struct{}{}
			collectSchemaPropertyKeys(sub, out)
		}
	}
	for k, v := range m {
		if k == "properties" {
			continue
		}
		switch sub := v.(type) {
		case map[string]any:
			collectSchemaPropertyKeys(sub, out)
		case []any:
			for _, elem := range sub {
				collectSchemaPropertyKeys(elem, out)
			}
		}
	}
}

func TestReferenceDocsSurfaceSyncAndFormattedSnippets(t *testing.T) {
	t.Parallel()

	docsIndexPath, docsIndex := readRepoDoc(t, "docs/README.md")
	cliDocPath, cliDoc := readRepoDoc(t, "docs/reference/cli.md")
	cfgDocPath, cfgDoc := readRepoDoc(t, "docs/reference/configuration.md")
	celDocPath, celDoc := readRepoDoc(t, "docs/reference/cel-env-1.md")

	// 1. Verify relative links (including #anchors), mandatory titles on YAML/.proto blocks,
	//    canonical formatting, overrides CEL/options, and ruleset compilation across docs/reference/*.md.
	var cfgSnippets []titledFenceSnippet
	totalSnippets := 0
	for _, doc := range []struct {
		path string
		raw  string
	}{
		{docsIndexPath, docsIndex},
		{cliDocPath, cliDoc},
		{cfgDocPath, cfgDoc},
		{celDocPath, celDoc},
	} {
		verifyMarkdownRelativeLinks(t, doc.path, doc.raw)
		snips := verifyMarkdownTitledSnippets(t, doc.path, doc.raw, true)
		if doc.path == cfgDocPath {
			cfgSnippets = snips
		}
		totalSnippets += len(snips)
		if strings.Contains(doc.raw, "pb migrate --config") {
			t.Errorf("%s documents removed flag 'pb migrate --config' (use --dir)", doc.path)
		}
	}
	if totalSnippets < 8 {
		t.Fatalf("expected at least 8 verified titled config/.proto snippets across docs/reference/*.md, got %d", totalSnippets)
	}

	// Verify repository `.github/workflows/*.{yml,yaml}` files as well.
	wfDir := filepath.Join("..", "..", ".github", "workflows")
	wfEntries, err := os.ReadDir(wfDir)
	if err != nil {
		t.Fatalf("reading %s: %v", wfDir, err)
	}
	for _, e := range wfEntries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		wfPath := filepath.Join(wfDir, e.Name())
		wfBytes, rErr := os.ReadFile(wfPath)
		if rErr != nil {
			t.Fatalf("reading %s: %v", wfPath, rErr)
		}
		verifyGitHubWorkflowYAML(t, wfPath, wfBytes)
	}

	// Execute `acme.rules.yaml` + `acme.test.yaml` + `status_test.proto` from `docs/reference/configuration.md`
	// via `check.RunTests` so the documented rule fixtures and spans are proven end-to-end!
	suiteDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(suiteDir, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suiteDir, "shared", "stub.rules.yaml"), []byte("celEnv: 1\nrules: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suiteDir, "file_no_delete.rules.yaml"), []byte(`celEnv: 1
rules:
  - id: FILE_NO_DELETE
    kind: breaking
    target: file
    severity: error
    cel: new != null
    message:
      cel: "\"file \" + old.name + \" was deleted\""
`), 0o644); err != nil {
		t.Fatal(err)
	}
	wroteSuiteFiles := 0
	for _, sn := range cfgSnippets {
		switch sn.title {
		case "acme.rules.yaml", "acme.test.yaml", "status_test.proto":
			if err := os.WriteFile(filepath.Join(suiteDir, sn.title), []byte(sn.body), 0o644); err != nil {
				t.Fatal(err)
			}
			wroteSuiteFiles++
		}
	}
	if wroteSuiteFiles != 3 {
		t.Fatalf("expected acme.rules.yaml, acme.test.yaml, and status_test.proto in configuration.md, found %d", wroteSuiteFiles)
	}
	summary, err := check.RunTests(context.Background(), check.TestOptions{WorkingDir: suiteDir})
	if err != nil || summary == nil || summary.Failed != 0 || summary.Passed < 3 {
		t.Fatalf("configuration.md rule test fixtures failed pb test: summary=%+v err=%v", summary, err)
	}

	// 2. Verify two-way parity between the live Cobra command tree and `docs/reference/cli.md`.
	root := rootCmdWithEnv(nil)
	if strings.TrimSpace(root.Long) == "" || strings.TrimSpace(root.Example) == "" {
		t.Fatal("root pb command must have non-empty Long and Example help")
	}

	var walkCmd func(c *cobra.Command)
	walkCmd = func(c *cobra.Command) {
		if c.Hidden || c.Name() == "help" {
			return
		}
		if c != root {
			cmdPath := c.CommandPath()
			if strings.TrimSpace(c.Short) == "" || strings.TrimSpace(c.Long) == "" {
				t.Errorf("command %q is missing Short or Long help description", cmdPath)
			}
			if c.Runnable() && strings.TrimSpace(c.Example) == "" {
				t.Errorf("runnable command %q is missing Example help", cmdPath)
			}
			sec, ok := commandSection(cliDoc, cmdPath)
			if !ok {
				t.Errorf("docs/reference/cli.md is missing heading section for `%s`", cmdPath)
			} else if c.Runnable() && !c.HasSubCommands() {
				localFlags := parseCommandLocalFlags(c)
				knownLong := map[string]bool{"help": true}
				for _, f := range localFlags {
					knownLong[f.long] = true
					longCode := "`--" + f.long
					if !strings.Contains(sec, longCode) && !strings.Contains(sec, "[--"+f.long+"]") && !strings.Contains(sec, "--"+f.long+" ") {
						t.Errorf("docs/reference/cli.md section `%s` is missing flag `--%s`", cmdPath, f.long)
					}
					if f.short != "" {
						shortCode := "`-" + f.short + "`"
						if !strings.Contains(sec, shortCode) {
							t.Errorf("docs/reference/cli.md section `%s` is missing backticked shorthand %s for --%s", cmdPath, shortCode, f.long)
						}
					}
				}
				// Reverse check: every `--<flag>` documented in a runnable leaf command's prose/table
				// (outside fenced shell examples, which may pass flags to plugins or list cross-references)
				// must exist on that Cobra command!
				strippedSec := stripMarkdownFences(sec)
				for _, m := range docLongFlagRe.FindAllStringSubmatch(strippedSec, -1) {
					docFlag := m[1]
					if !knownLong[docFlag] {
						t.Errorf("docs/reference/cli.md section `%s` documents unknown/stale flag `--%s`", cmdPath, docFlag)
					}
				}
			}
		}
		for _, sub := range c.Commands() {
			walkCmd(sub)
		}
	}
	walkCmd(root)

	for _, envVar := range []string{
		"PBPROXY",
		"PBNOPROXY",
		"PBCACHE",
		"PBTRUSTEDROOT",
		"PBNETRC",
		"PBSSH",
		"PBRUNNER",
		"PBPLUGINPULL",
		"SSH_AUTH_SOCK",
		"SSH_KNOWN_HOSTS",
		"DOCKER_AUTH_CONFIG",
		"DOCKER_CONFIG",
		"REGISTRY_AUTH_FILE",
	} {
		if !strings.Contains(cliDoc, "`"+envVar+"`") {
			t.Errorf("docs/reference/cli.md is missing environment variable `%s`", envVar)
		}
	}

	// 3. Verify every JSON Schema property key (across all 5 schemas) and every pb.lock key is documented in docs/reference/configuration.md.
	schemaKeys := make(map[string]struct{})
	for _, schemaFile := range []string{
		"pb.schema.json",
		"pb.work.schema.json",
		"pb.rules.schema.json",
		"pb.test.schema.json",
		"pb.config.schema.json",
	} {
		rawSchema, err := os.ReadFile(filepath.Join("..", "..", "schemas", schemaFile))
		if err != nil {
			t.Fatalf("reading schema %s: %v", schemaFile, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(rawSchema, &parsed); err != nil {
			t.Fatalf("unmarshaling %s: %v", schemaFile, err)
		}
		collectSchemaPropertyKeys(parsed, schemaKeys)
	}
	for _, lockKey := range []string{
		"version", "modules", "rulesets", "plugins",
		"path", "digest", "modfile", "provenance", "ref", "scheme",
		"type", "objectFormat", "object", "repo", "subtree", "root",
		"identity", "issuer", "san", "key", "kind", "fingerprint",
	} {
		schemaKeys[lockKey] = struct{}{}
	}
	var sortedKeys []string
	for k := range schemaKeys {
		sortedKeys = append(sortedKeys, k)
	}
	slices.Sort(sortedKeys)
	for _, k := range sortedKeys {
		if !strings.Contains(cfgDoc, "`"+k+"`") {
			t.Errorf("docs/reference/configuration.md is missing backticked schema/lockfile key `%s`", k)
		}
	}

	// 4. Verify every celEnv: 1 target, bound/reserved variable, built-in helper, and DescriptorProto type in docs/reference/cel-env-1.md.
	for _, tgt := range check.Targets() {
		if !strings.Contains(celDoc, "`"+string(tgt)+"`") {
			t.Errorf("docs/reference/cel-env-1.md is missing target `%s`", tgt)
		}
	}
	for _, boundVar := range []string{
		check.BindFile,
		check.BindFiles,
		check.BindPackage,
		"package",
		"message",
		"field",
		"oneof",
		"enum",
		"enumValue",
		"service",
		"method",
		"extension",
		"set",
		check.BindParams,
		check.BindOld,
		check.BindNew,
		check.BindOldFile,
		check.BindNewFile,
		check.BindOldFiles,
		check.BindNewFiles,
		check.BindOldPkg,
		check.BindNewPkg,
	} {
		if !strings.Contains(celDoc, "`"+boundVar+"`") {
			t.Errorf("docs/reference/cel-env-1.md is missing bound/reserved variable `%s`", boundVar)
		}
	}
	for _, fnName := range []string{
		"comments", "parent", "file", "fullName",
		"messages", "enums", "extensions", "services",
		"resolve", "fileByName", "imports", "visible", "references",
		"features", "syntax", "dir", "unique", "options",
		"words", "case", "packageCycles", "matches",
	} {
		if !strings.Contains(celDoc, "`"+fnName+"`") {
			t.Errorf("docs/reference/cel-env-1.md is missing celEnv: 1 helper function `%s`", fnName)
		}
	}
	for _, descType := range []string{
		"google.protobuf.FileDescriptorProto",
		"google.protobuf.DescriptorProto",
		"google.protobuf.FieldDescriptorProto",
		"google.protobuf.OneofDescriptorProto",
		"google.protobuf.EnumDescriptorProto",
		"google.protobuf.EnumValueDescriptorProto",
		"google.protobuf.ServiceDescriptorProto",
		"google.protobuf.MethodDescriptorProto",
		"google.protobuf.FeatureSet",
	} {
		if !strings.Contains(celDoc, "`"+descType+"`") {
			t.Errorf("docs/reference/cel-env-1.md is missing descriptor type `%s`", descType)
		}
	}
}

func TestPreCommitHooksSync(t *testing.T) {
	t.Parallel()
	_, raw := readRepoDoc(t, ".pre-commit-hooks.yaml")
	type preCommitHook struct {
		ID            string `yaml:"id"`
		Name          string `yaml:"name"`
		Description   string `yaml:"description"`
		Entry         string `yaml:"entry"`
		Language      string `yaml:"language"`
		Files         string `yaml:"files"`
		PassFilenames *bool  `yaml:"pass_filenames"`
	}
	var hooks []preCommitHook
	if err := yaml.UnmarshalWithOptions([]byte(raw), &hooks, yaml.DisallowUnknownField()); err != nil {
		t.Fatalf("parse .pre-commit-hooks.yaml: %v", err)
	}
	if len(hooks) == 0 {
		t.Fatalf(".pre-commit-hooks.yaml contains no hooks")
	}

	editorsPath, editorsDoc := readRepoDoc(t, "docs/guides/editors-and-ci.md")
	seen := make(map[string]bool, len(hooks))
	byID := make(map[string]preCommitHook, len(hooks))

	alwaysRejected := []string{
		"README.md",
		"notpb.yaml",
		"dir/notpb.yaml",
		"buf.yaml",
		"foo.yaml",
		"foo.rules.yaml.bak",
		"pb.yaml.bak",
		"mypb.work",
		"dir/mypb.work",
		"mypb.lock",
		"dir/mypb.lock",
		"pb/config.yaml",
		"a_test.proto.golden.bak",
		"a.binpb.bak",
		".proto",
		"dir/.proto",
		".rules.yaml",
		"dir/.rules.yaml",
		".test.yaml",
		"dir/.test.yaml",
		"_test.proto.golden",
		"dir/_test.proto.golden",
		".binpb",
		"dir/.binpb",
	}

	for _, h := range hooks {
		if h.ID == "" || h.Name == "" || h.Description == "" || h.Entry == "" || h.Files == "" || h.PassFilenames == nil {
			t.Fatalf("hook %q missing required field: %+v", h.ID, h)
		}
		if seen[h.ID] {
			t.Fatalf("duplicate hook id %q in .pre-commit-hooks.yaml", h.ID)
		}
		seen[h.ID] = true
		byID[h.ID] = h
		wantLang := "golang"
		if strings.HasSuffix(h.ID, "-system") {
			wantLang = "system"
		}
		if h.Language != wantLang {
			t.Errorf("hook %q language = %q, want %q", h.ID, h.Language, wantLang)
		}
		if strings.Contains(h.Description, ";") {
			t.Errorf("hook %q description contains semicolon: %q", h.ID, h.Description)
		}

		// Verify entry resolves to a runnable leaf cobra subcommand with valid flags,
		// zero leftover positional args, required flags satisfied, and args policy
		// compatible with `pass_filenames`.
		fields := strings.Fields(h.Entry)
		if len(fields) < 2 || fields[0] != "pb" {
			t.Fatalf("hook %q entry %q must invoke `pb <subcommand>`", h.ID, h.Entry)
		}
		freshRoot := rootCmdWithEnv(nil)
		freshCmd, flagArgs, err := freshRoot.Find(fields[1:])
		if err != nil || freshCmd == nil || freshCmd == freshRoot {
			t.Fatalf("hook %q entry %q did not match a pb subcommand: cmd=%v err=%v", h.ID, h.Entry, freshCmd, err)
		}
		if !freshCmd.Runnable() || freshCmd.HasSubCommands() {
			t.Errorf("hook %q entry %q resolved to non-leaf/non-runnable command %q", h.ID, h.Entry, freshCmd.CommandPath())
		}
		if err := freshCmd.ParseFlags(flagArgs); err != nil {
			t.Errorf("hook %q entry %q has invalid flags (%v): %v", h.ID, h.Entry, flagArgs, err)
		} else {
			if extra := freshCmd.Flags().Args(); len(extra) != 0 {
				t.Errorf("hook %q entry %q left unparsed positional args %v (unknown subcommand?)", h.ID, h.Entry, extra)
			}
			if err := freshCmd.ValidateRequiredFlags(); err != nil {
				t.Errorf("hook %q entry %q failed required flag validation: %v", h.ID, h.Entry, err)
			}
			var posArgs []string
			if *h.PassFilenames {
				posArgs = []string{"a.proto"}
			}
			if err := freshCmd.ValidateArgs(posArgs); err != nil {
				t.Errorf("hook %q entry %q ValidateArgs(%v) failed for pass_filenames=%v: %v", h.ID, h.Entry, posArgs, *h.PassFilenames, err)
			}
		}

		// Verify `files:` regex compiles and rejects unrelated files and stemless dotfiles.
		re, err := regexp.Compile(h.Files)
		if err != nil {
			t.Fatalf("hook %q invalid files regex %q: %v", h.ID, h.Files, err)
		}
		for _, bad := range alwaysRejected {
			if re.MatchString(bad) {
				t.Errorf("hook %q files regex %q unexpectedly matched %q", h.ID, h.Files, bad)
			}
		}
	}

	// Parse Markdown table rows in docs/guides/editors-and-ci.md so each hook pair's
	// documented IDs, command (`entry`), and `pass_filenames` are verified in its own row.
	type docTableRow struct {
		ids           string
		command       string
		passFilenames string
	}
	var docRows []docTableRow
	for _, line := range strings.Split(strings.ReplaceAll(editorsDoc, "\r\n", "\n"), "\n") {
		trim := strings.TrimSpace(line)
		if !strings.HasPrefix(trim, "|") || !strings.HasSuffix(trim, "|") {
			continue
		}
		parts := strings.Split(trim[1:len(trim)-1], "|")
		if len(parts) < 4 {
			continue
		}
		docRows = append(docRows, docTableRow{
			ids:           strings.TrimSpace(parts[0]),
			command:       strings.TrimSpace(parts[1]),
			passFilenames: strings.TrimSpace(parts[2]),
		})
	}

	// Verify exact 1:1 parity between every `<id>` (`golang`) and `<id>-system` (`system`) pair,
	// plus positive and negative path matrices for all 7 hook families.
	type hookMatrix struct {
		passFilenames bool
		isFmt         bool
		match         []string
		noMatch       []string
	}
	wantHooks := map[string]hookMatrix{
		"pb-fmt": {
			passFilenames: true,
			isFmt:         true,
			match:         []string{"a.proto", "proto/a/v1/a.proto", "pb.yaml", "svc/pb.yaml", "pb.work", "ws/pb.work", "a.rules.yaml", "rules/a.rules.yaml", "a.test.yaml", "rules/a.test.yaml"},
			noMatch:       []string{"pb.lock", "svc/pb.lock", "api.binpb", "vendor/api.binpb", "a_test.proto.golden", "rules/a_test.proto.golden"},
		},
		"pb-fmt-check": {
			passFilenames: true,
			isFmt:         true,
			match:         []string{"a.proto", "proto/a/v1/a.proto", "pb.yaml", "svc/pb.yaml", "pb.work", "ws/pb.work", "a.rules.yaml", "rules/a.rules.yaml", "a.test.yaml", "rules/a.test.yaml"},
			noMatch:       []string{"pb.lock", "svc/pb.lock", "api.binpb", "vendor/api.binpb", "a_test.proto.golden", "rules/a_test.proto.golden"},
		},
		"pb-lint": {
			passFilenames: false,
			match:         []string{"a.proto", "proto/a/v1/a.proto", "pb.yaml", "svc/pb.yaml", "pb.work", "ws/pb.work", "pb.lock", "svc/pb.lock", "a.rules.yaml", "rules/a.rules.yaml", "api.binpb", "vendor/api.binpb"},
			noMatch:       []string{"a.test.yaml", "rules/a.test.yaml", "a_test.proto.golden", "rules/a_test.proto.golden"},
		},
		"pb-breaking": {
			passFilenames: false,
			match:         []string{"a.proto", "proto/a/v1/a.proto", "pb.yaml", "svc/pb.yaml", "pb.work", "ws/pb.work", "pb.lock", "svc/pb.lock", "a.rules.yaml", "rules/a.rules.yaml", "api.binpb", "vendor/api.binpb"},
			noMatch:       []string{"a.test.yaml", "rules/a.test.yaml", "a_test.proto.golden", "rules/a_test.proto.golden"},
		},
		"pb-dep-tidy": {
			passFilenames: false,
			match:         []string{"a.proto", "proto/a/v1/a.proto", "pb.yaml", "svc/pb.yaml", "pb.work", "ws/pb.work", "pb.lock", "svc/pb.lock", "a.rules.yaml", "rules/a.rules.yaml", "api.binpb", "vendor/api.binpb"},
			noMatch:       []string{"a.test.yaml", "rules/a.test.yaml", "a_test.proto.golden", "rules/a_test.proto.golden"},
		},
		"pb-test": {
			passFilenames: false,
			match:         []string{"a.rules.yaml", "rules/a.rules.yaml", "a.test.yaml", "rules/a.test.yaml", "a_test.proto", "rules/a_test.proto", "a_test.proto.golden", "rules/a_test.proto.golden", "pb.yaml", "svc/pb.yaml", "pb.work", "ws/pb.work", "pb.lock", "svc/pb.lock"},
			noMatch:       []string{"proto/order.proto", "_test.proto", "dir/_test.proto", "api.binpb", "vendor/api.binpb"},
		},
		"pb-generate-check": {
			passFilenames: false,
			match:         []string{"a.proto", "proto/a/v1/a.proto", "pb.yaml", "svc/pb.yaml", "pb.work", "ws/pb.work", "pb.lock", "svc/pb.lock", "api.binpb", "vendor/api.binpb"},
			noMatch:       []string{"a.rules.yaml", "rules/a.rules.yaml", "a.test.yaml", "rules/a.test.yaml", "a_test.proto.golden", "rules/a_test.proto.golden"},
		},
	}
	if len(byID) != 2*len(wantHooks) {
		t.Fatalf("hook count = %d, want %d (%d golang + %d system)", len(byID), 2*len(wantHooks), len(wantHooks), len(wantHooks))
	}
	for id, spec := range wantHooks {
		h, ok := byID[id]
		if !ok {
			t.Fatalf("missing expected hook %q", id)
		}
		if *h.PassFilenames != spec.passFilenames {
			t.Errorf("hook %q pass_filenames = %v, want %v", id, *h.PassFilenames, spec.passFilenames)
		}
		sysID := id + "-system"
		sh, ok := byID[sysID]
		if !ok {
			t.Fatalf("missing expected system hook %q", sysID)
		}
		if sh.Entry != h.Entry || sh.Files != h.Files || *sh.PassFilenames != *h.PassFilenames {
			t.Errorf("hook %q drifted from %q: got (%q, %q, %v), want (%q, %q, %v)",
				sysID, id, sh.Entry, sh.Files, *sh.PassFilenames, h.Entry, h.Files, *h.PassFilenames)
		}
		matchedRows := 0
		wantCmdCell := "`" + h.Entry + "`"
		wantPFCell := "`" + strconv.FormatBool(*h.PassFilenames) + "`"
		for _, row := range docRows {
			if strings.Contains(row.ids, "`"+id+"`") && strings.Contains(row.ids, "`"+sysID+"`") {
				matchedRows++
				if row.command != wantCmdCell {
					t.Errorf("docs/guides/editors-and-ci.md row for %s/%s command = %q, want %q", id, sysID, row.command, wantCmdCell)
				}
				if row.passFilenames != wantPFCell {
					t.Errorf("docs/guides/editors-and-ci.md row for %s/%s pass_filenames = %q, want %q", id, sysID, row.passFilenames, wantPFCell)
				}
			}
		}
		if matchedRows != 1 {
			t.Errorf("docs/guides/editors-and-ci.md expected exactly 1 table row for %s/%s, found %d", id, sysID, matchedRows)
		}
		re := regexp.MustCompile(h.Files)
		for _, p := range spec.match {
			if !re.MatchString(p) {
				t.Errorf("%s files regex missed %q", id, p)
			}
			if spec.isFmt {
				if !format.IsSupportedFile(p) || !format.IsDirectoryWalkSupportedFile(p) {
					t.Errorf("%s matched %q, which format does not support", id, p)
				}
			}
		}
		for _, p := range spec.noMatch {
			if re.MatchString(p) {
				t.Errorf("%s files regex unexpectedly matched %q", id, p)
			}
		}
	}
	// Sanity-check that stemless dotfiles rejected above are also rejected by format.IsSupportedFile,
	// and that host `pb/config.yaml` is intentionally excluded from directory-walk formatting and hooks.
	for _, dot := range []string{".proto", "dir/.proto", ".rules.yaml", "dir/.rules.yaml", ".test.yaml", "dir/.test.yaml"} {
		if format.IsSupportedFile(dot) {
			t.Errorf("format.IsSupportedFile(%q) = true, want false", dot)
		}
	}
	if !format.IsSupportedFile("pb/config.yaml") || format.IsDirectoryWalkSupportedFile("pb/config.yaml") {
		t.Errorf("expected format.IsSupportedFile(\"pb/config.yaml\")=true and IsDirectoryWalkSupportedFile=false")
	}

	// Validate the consumer `.pre-commit-config.yaml` example in docs/guides/editors-and-ci.md:
	// forbid consumer-level overrides rejected by `pre-commit validate-config` (like `language`,
	// `entry`, `pass_filenames`) and verify every referenced hook ID exists in `.pre-commit-hooks.yaml`.
	type remoteHookRef struct {
		ID           string   `yaml:"id"`
		Name         string   `yaml:"name"`
		Alias        string   `yaml:"alias"`
		Args         []string `yaml:"args"`
		Files        string   `yaml:"files"`
		Exclude      string   `yaml:"exclude"`
		Types        []string `yaml:"types"`
		TypesOr      []string `yaml:"types_or"`
		ExcludeTypes []string `yaml:"exclude_types"`
		Stages       []string `yaml:"stages"`
		Verbose      bool     `yaml:"verbose"`
		AlwaysRun    bool     `yaml:"always_run"`
		FailFast     bool     `yaml:"fail_fast"`
		LogFile      string   `yaml:"log_file"`
	}
	type remoteRepoEntry struct {
		Repo  string          `yaml:"repo"`
		Rev   string          `yaml:"rev"`
		Hooks []remoteHookRef `yaml:"hooks"`
	}
	type preCommitConfig struct {
		Repos []remoteRepoEntry `yaml:"repos"`
	}
	snippets := extractFenceSnippets(t, editorsPath, editorsDoc, false)
	foundCfg := false
	for _, sn := range snippets {
		if sn.title != ".pre-commit-config.yaml" {
			continue
		}
		foundCfg = true
		var cfg preCommitConfig
		if err := yaml.UnmarshalWithOptions([]byte(sn.body), &cfg, yaml.DisallowUnknownField()); err != nil {
			t.Fatalf("%s:%d: invalid .pre-commit-config.yaml snippet: %v", sn.file, sn.line, err)
		}
		if len(cfg.Repos) == 0 {
			t.Fatalf("%s:%d: .pre-commit-config.yaml snippet has no repos", sn.file, sn.line)
		}
		for _, repo := range cfg.Repos {
			if repo.Repo != "https://github.com/greatliontech/pb" {
				t.Errorf("%s:%d: unexpected repo %q", sn.file, sn.line, repo.Repo)
			}
			if repo.Rev == "" {
				t.Errorf("%s:%d: missing rev in .pre-commit-config.yaml snippet", sn.file, sn.line)
			}
			if len(repo.Hooks) == 0 {
				t.Errorf("%s:%d: repo %q has no hooks", sn.file, sn.line, repo.Repo)
			}
			for _, href := range repo.Hooks {
				if _, ok := byID[href.ID]; !ok {
					t.Errorf("%s:%d: .pre-commit-config.yaml references unknown hook id %q", sn.file, sn.line, href.ID)
				}
			}
		}
	}
	if !foundCfg {
		t.Fatalf("docs/guides/editors-and-ci.md missing `title=\".pre-commit-config.yaml\"` example")
	}
}

func TestPackagingSync(t *testing.T) {
	t.Parallel()

	// 1. Validate Scoop manifest template JSON, placeholders, checkver, and autoupdate.
	_, scoopRaw := readRepoDoc(t, "packaging/scoop/pb.json")
	type scoopArch struct {
		URL  string `json:"url"`
		Hash string `json:"hash"`
	}
	type scoopAutoArch struct {
		URL string `json:"url"`
	}
	var scoop struct {
		Version      string               `json:"version"`
		Description  string               `json:"description"`
		Homepage     string               `json:"homepage"`
		License      string               `json:"license"`
		Bin          string               `json:"bin"`
		Architecture map[string]scoopArch `json:"architecture"`
		Checkver     struct {
			Github string `json:"github"`
		} `json:"checkver"`
		Autoupdate struct {
			Architecture map[string]scoopAutoArch `json:"architecture"`
			Hash         struct {
				URL   string `json:"url"`
				Regex string `json:"regex"`
			} `json:"hash"`
		} `json:"autoupdate"`
	}
	if err := json.Unmarshal([]byte(scoopRaw), &scoop); err != nil {
		t.Fatalf("parse packaging/scoop/pb.json: %v", err)
	}
	if scoop.Version != "VERSION" || scoop.License != "Apache-2.0" || scoop.Bin != "pb.exe" {
		t.Errorf("unexpected scoop metadata: version=%q license=%q bin=%q", scoop.Version, scoop.License, scoop.Bin)
	}
	if scoop.Description == "" || scoop.Homepage != "https://github.com/greatliontech/pb" {
		t.Errorf("unexpected scoop description/homepage: desc=%q homepage=%q", scoop.Description, scoop.Homepage)
	}
	if scoop.Checkver.Github != "https://github.com/greatliontech/pb" {
		t.Errorf("scoop checkver.github = %q, want repo URL", scoop.Checkver.Github)
	}
	if len(scoop.Architecture) != 2 || len(scoop.Autoupdate.Architecture) != 2 {
		t.Errorf("scoop architecture counts = (%d, %d), want (2, 2)", len(scoop.Architecture), len(scoop.Autoupdate.Architecture))
	}
	for archKey, want := range map[string]struct {
		url     string
		autoURL string
		hash    string
	}{
		"64bit": {
			url:     "https://github.com/greatliontech/pb/releases/download/vVERSION/pb-windows-amd64.exe#/pb.exe",
			autoURL: "https://github.com/greatliontech/pb/releases/download/v$version/pb-windows-amd64.exe#/pb.exe",
			hash:    "CHECKSUM_WINDOWS_AMD64",
		},
		"arm64": {
			url:     "https://github.com/greatliontech/pb/releases/download/vVERSION/pb-windows-arm64.exe#/pb.exe",
			autoURL: "https://github.com/greatliontech/pb/releases/download/v$version/pb-windows-arm64.exe#/pb.exe",
			hash:    "CHECKSUM_WINDOWS_ARM64",
		},
	} {
		entry, ok := scoop.Architecture[archKey]
		if !ok {
			t.Fatalf("packaging/scoop/pb.json missing architecture %q", archKey)
		}
		if entry.URL != want.url || entry.Hash != want.hash {
			t.Errorf("scoop architecture %q = (%q, %q), want (%q, %q)",
				archKey, entry.URL, entry.Hash, want.url, want.hash)
		}
		autoEntry, ok := scoop.Autoupdate.Architecture[archKey]
		if !ok || autoEntry.URL != want.autoURL {
			t.Errorf("scoop autoupdate.architecture %q = %q, want %q", archKey, autoEntry.URL, want.autoURL)
		}
	}
	if scoop.Autoupdate.Hash.URL != "$baseurl/checksums.txt" || !strings.Contains(scoop.Autoupdate.Hash.Regex, "$sha256") || !strings.Contains(scoop.Autoupdate.Hash.Regex, "$basename") {
		t.Errorf("unexpected scoop autoupdate.hash: %+v", scoop.Autoupdate.Hash)
	}

	// 2. Validate standalone nFPM config for .deb and .rpm packaging (including deb/rpm Zsh completion split and modes).
	_, nfpmRaw := readRepoDoc(t, "packaging/nfpm/nfpm.yaml")
	type nfpmFileInfo struct {
		Mode uint64 `yaml:"mode"`
	}
	type nfpmContent struct {
		Src      string       `yaml:"src"`
		Dst      string       `yaml:"dst"`
		Packager string       `yaml:"packager"`
		FileInfo nfpmFileInfo `yaml:"file_info"`
	}
	var nfpm struct {
		Name        string            `yaml:"name"`
		Arch        string            `yaml:"arch"`
		Platform    string            `yaml:"platform"`
		Version     string            `yaml:"version"`
		Section     string            `yaml:"section"`
		Priority    string            `yaml:"priority"`
		Maintainer  string            `yaml:"maintainer"`
		Description string            `yaml:"description"`
		Homepage    string            `yaml:"homepage"`
		License     string            `yaml:"license"`
		Contents    []nfpmContent     `yaml:"contents"`
		Deb         map[string]string `yaml:"deb"`
		RPM         map[string]string `yaml:"rpm"`
	}
	if err := yaml.UnmarshalWithOptions([]byte(nfpmRaw), &nfpm, yaml.DisallowUnknownField()); err != nil {
		t.Fatalf("parse packaging/nfpm/nfpm.yaml: %v", err)
	}
	if nfpm.Name != "pb" || nfpm.Platform != "linux" || nfpm.License != "Apache-2.0" || nfpm.Arch != "${GOARCH}" || nfpm.Version != "${VERSION}" {
		t.Errorf("unexpected nfpm metadata: %+v", nfpm)
	}
	if nfpm.Deb["compression"] != "xz" || nfpm.RPM["compression"] != "xz" {
		t.Errorf("expected xz compression for deb/rpm, got deb=%v rpm=%v", nfpm.Deb, nfpm.RPM)
	}
	type wantNFPMContent struct {
		src      string
		dst      string
		packager string
		mode     uint64
	}
	gotContents := make(map[wantNFPMContent]bool, len(nfpm.Contents))
	for _, c := range nfpm.Contents {
		gotContents[wantNFPMContent{src: c.Src, dst: c.Dst, packager: c.Packager, mode: c.FileInfo.Mode}] = true
	}
	wantContents := []wantNFPMContent{
		{"./dist/pb", "/usr/bin/pb", "", 0o755},
		{"./completions/pb.bash", "/usr/share/bash-completion/completions/pb", "", 0o644},
		{"./completions/pb.zsh", "/usr/share/zsh/vendor-completions/_pb", "deb", 0o644},
		{"./completions/pb.zsh", "/usr/share/zsh/site-functions/_pb", "rpm", 0o644},
		{"./completions/pb.fish", "/usr/share/fish/vendor_completions.d/pb.fish", "", 0o644},
		{"./LICENSE", "/usr/share/licenses/pb/LICENSE", "", 0o644},
	}
	if len(nfpm.Contents) != len(wantContents) {
		t.Errorf("nfpm contents count = %d, want %d", len(nfpm.Contents), len(wantContents))
	}
	for _, wc := range wantContents {
		if !gotContents[wc] {
			t.Errorf("packaging/nfpm/nfpm.yaml missing expected entry %+v", wc)
		}
	}

	// 3. Validate Nix flake & lockfile presence and non-placeholder vendorHash.
	_, flakeRaw := readRepoDoc(t, "flake.nix")
	for _, want := range []string{`"cmd/pb"`, "overlays.default", "callPackage", "installShellCompletion", `grep -qxF "pb ${finalAttrs.version}"`} {
		if !strings.Contains(flakeRaw, want) {
			t.Errorf("flake.nix missing expected token %q", want)
		}
	}
	if strings.Contains(flakeRaw, "fakeHash") || strings.Contains(flakeRaw, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=") {
		t.Errorf("flake.nix still contains placeholder vendorHash")
	}
	_, lockRaw := readRepoDoc(t, "flake.lock")
	var lockJSON map[string]any
	if err := json.Unmarshal([]byte(lockRaw), &lockJSON); err != nil {
		t.Fatalf("parse flake.lock: %v", err)
	}

	// 4. Verify all downstream packaging workflows reuse the shared release-resolution workflow
	// and place queued concurrency on the gated publish job rather than the workflow level.
	_, _ = readRepoDoc(t, ".github/workflows/_resolve-release.yaml")
	for wf, pubJob := range map[string]string{
		".github/workflows/homebrew.yaml": "homebrew",
		".github/workflows/scoop.yaml":    "scoop",
		".github/workflows/gemfury.yaml":  "gemfury",
	} {
		_, wfRaw := readRepoDoc(t, wf)
		if !strings.Contains(wfRaw, "uses: ./.github/workflows/_resolve-release.yaml") {
			t.Errorf("%s must call shared ./.github/workflows/_resolve-release.yaml", wf)
		}
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(wfRaw), &doc); err != nil {
			t.Fatalf("parse %s: %v", wf, err)
		}
		if _, hasTopConc := doc["concurrency"]; hasTopConc {
			t.Errorf("%s must not set workflow-level concurrency (skipped runs would cancel pending publishes)", wf)
		}
		jobs, _ := doc["jobs"].(map[string]any)
		pj, _ := jobs[pubJob].(map[string]any)
		conc, ok := pj["concurrency"].(map[string]any)
		if !ok {
			t.Errorf("%s job %q missing concurrency block", wf, pubJob)
			continue
		}
		if conc["group"] != pubJob || conc["cancel-in-progress"] != false || conc["queue"] != "max" {
			t.Errorf("%s job %q concurrency = %+v, want group=%q cancel-in-progress=false queue=max", wf, pubJob, conc, pubJob)
		}
	}
}
