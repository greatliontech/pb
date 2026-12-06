package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

func verifyMarkdownTitledSnippets(t *testing.T, mdPath string, raw string, requireTitleOnConfigAndProto bool) []titledFenceSnippet {
	t.Helper()
	snippets := extractFenceSnippets(t, mdPath, raw, requireTitleOnConfigAndProto)
	stubScopes := make(map[string]*check.RulesetScope)
	resolveStubImport := func(imp config.RulesetImport, _ string) (*check.RulesetScope, error) {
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
      - uses: actions/checkout@v5
      - uses: greatliontech/pb-action@main
        with:
          generate: check
          token: ${{ secrets.ORG_TOKEN }}
`)
	if probs := checkGitHubWorkflowYAML(valid); len(probs) != 0 {
		t.Fatalf("expected valid workflow to pass, got %v", probs)
	}

	fragmentMissingTopKeys := []byte(`steps:
  - uses: greatliontech/pb-action@main
`)
	if probs := checkGitHubWorkflowYAML(fragmentMissingTopKeys); len(probs) < 2 {
		t.Fatalf("expected missing 'on' and 'jobs' errors on fragment, got %v", probs)
	}

	badPBActionInput := []byte(`on: [push]
jobs:
  proto:
    runs-on: ubuntu-latest
    steps:
      - uses: greatliontech/pb-action@main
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
	case "buf.yaml", "buf.work.yaml", "buf.lock", "buf.gen.yaml", ".gitlab-ci.yml":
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
			} else if c.Runnable() {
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
