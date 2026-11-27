package check

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bufbuild/protocompile/parser"
	"github.com/bufbuild/protocompile/reporter"
	"github.com/greatliontech/glob"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/greatliontech/pb/internal/config"
)

// SourceLookup reads raw `.proto` bytes by forward-slash import path for column/span calculation and `// pb:ignore`.
type SourceLookup func(importPath string) ([]byte, error)

// SuppressionConfig configures path-based and inline-comment diagnostic suppressions (`REQ-rule-suppressions`).
type SuppressionConfig struct {
	Ignore                 []config.IgnoreEntry
	IgnoreOnly             map[string][]string
	DisallowCommentIgnores bool
}

type compiledIgnoreRule struct {
	matchers []*glob.Pattern
	prefixes []string
	allRules bool
	qualIDs  map[string]bool
}

type compiledSuppressor struct {
	entries    []compiledIgnoreRule
	ignoreOnly map[string]compiledIgnoreRule // qualID -> path matchers
}

func compileSuppressor(
	kind Kind,
	rulesets []*ImportedRuleset,
	enabled []*ResolvedRule,
	cfg SuppressionConfig,
) (*compiledSuppressor, error) {
	cs := &compiledSuppressor{
		ignoreOnly: make(map[string]compiledIgnoreRule),
	}
	if len(cfg.Ignore) == 0 && len(cfg.IgnoreOnly) == 0 {
		return cs, nil
	}

	// Build rule/tag resolver across imported rulesets of `kind` (falling back to `enabled` when `rulesets` is nil,
	// e.g. programmatic rules in unit tests).
	qualToIDs := make(map[string][]string)
	bareToAliases := make(map[string]map[string][]string)

	addRule := func(alias, id string, tags []string) {
		qid := id
		if alias != "" {
			qid = alias + ":" + id
		}
		qualToIDs[qid] = []string{qid}
		if bareToAliases[id] == nil {
			bareToAliases[id] = make(map[string][]string)
		}
		bareToAliases[id][alias] = append(bareToAliases[id][alias], qid)

		for _, tg := range tags {
			qtag := tg
			if alias != "" {
				qtag = alias + ":" + tg
			}
			qualToIDs[qtag] = append(qualToIDs[qtag], qid)
			if bareToAliases[tg] == nil {
				bareToAliases[tg] = make(map[string][]string)
			}
			bareToAliases[tg][alias] = append(bareToAliases[tg][alias], qid)
		}
	}

	if len(rulesets) > 0 {
		for _, ir := range rulesets {
			for _, rd := range ir.Ruleset.Rules {
				if rd.Kind == kind {
					addRule(ir.Alias, rd.ID, rd.Tags)
				}
			}
		}
	} else {
		for _, er := range enabled {
			if er.Kind == kind {
				addRule(er.Alias, er.ID, er.Tags)
			}
		}
	}

	resolveQualIDs := func(sel, where string) ([]string, error) {
		if strings.Contains(sel, ":") {
			ids, ok := qualToIDs[sel]
			if !ok {
				return nil, fmt.Errorf("%w: %s: unknown %s rule or tag %q", ErrConfig, where, kind, sel)
			}
			return ids, nil
		}
		byAlias := bareToAliases[sel]
		if len(byAlias) == 0 {
			return nil, fmt.Errorf("%w: %s: unknown %s rule or tag %q", ErrConfig, where, kind, sel)
		}
		if len(byAlias) > 1 {
			aliases := sortedMapKeys(byAlias)
			names := make([]string, len(aliases))
			for i, a := range aliases {
				names[i] = a + ":" + sel
			}
			return nil, fmt.Errorf("%w: %s: bare selector %q is ambiguous across rulesets (%s)",
				ErrConfig, where, sel, strings.Join(names, ", "))
		}
		for _, ids := range byAlias {
			return ids, nil
		}
		return nil, nil
	}

	compilePatterns := func(pats []string, where string) ([]*glob.Pattern, []string, error) {
		var ms []*glob.Pattern
		var pfxs []string
		for _, pat := range pats {
			clean := strings.TrimPrefix(strings.TrimSpace(pat), "./")
			m, err := glob.Compile(clean)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: %s: invalid path glob %q: %v", ErrConfig, where, pat, err)
			}
			ms = append(ms, m)
			if !strings.ContainsAny(clean, "*?[") {
				pfxs = append(pfxs, strings.TrimSuffix(clean, "/")+"/")
			}
		}
		return ms, pfxs, nil
	}

	for i, ig := range cfg.Ignore {
		where := fmt.Sprintf("%s.ignore[%d]", kind, i)
		ms, pfxs, err := compilePatterns(ig.Paths, where)
		if err != nil {
			return nil, err
		}
		cir := compiledIgnoreRule{
			matchers: ms,
			prefixes: pfxs,
			allRules: len(ig.Rules) == 0,
			qualIDs:  make(map[string]bool),
		}
		for _, rSel := range ig.Rules {
			ids, err := resolveQualIDs(rSel, where+".rules")
			if err != nil {
				return nil, err
			}
			for _, qid := range ids {
				cir.qualIDs[qid] = true
			}
		}
		cs.entries = append(cs.entries, cir)
	}

	for _, sel := range sortedMapKeys(cfg.IgnoreOnly) {
		where := fmt.Sprintf("%s.ignore_only[%s]", kind, sel)
		ids, err := resolveQualIDs(sel, where)
		if err != nil {
			return nil, err
		}
		ms, pfxs, err := compilePatterns(cfg.IgnoreOnly[sel], where)
		if err != nil {
			return nil, err
		}
		for _, qid := range ids {
			prev := cs.ignoreOnly[qid]
			prev.matchers = append(prev.matchers, ms...)
			prev.prefixes = append(prev.prefixes, pfxs...)
			cs.ignoreOnly[qid] = prev
		}
	}

	return cs, nil
}

func (cs *compiledSuppressor) ignoredAllRules(importPath string) bool {
	if cs == nil || importPath == "" {
		return false
	}
	for _, e := range cs.entries {
		if !e.allRules {
			continue
		}
		for _, m := range e.matchers {
			if m.Match(importPath) {
				return true
			}
		}
		for _, pfx := range e.prefixes {
			if strings.HasPrefix(importPath, pfx) {
				return true
			}
		}
	}
	return false
}

func filterIgnoredPaths(cs *compiledSuppressor, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if !cs.ignoredAllRules(p) {
			out = append(out, p)
		}
	}
	return out
}

func (cs *compiledSuppressor) suppressed(qualID, importPath string) bool {
	if cs == nil || importPath == "" {
		return false
	}
	matchesPath := func(r compiledIgnoreRule) bool {
		for _, m := range r.matchers {
			if m.Match(importPath) {
				return true
			}
		}
		for _, pfx := range r.prefixes {
			if strings.HasPrefix(importPath, pfx) {
				return true
			}
		}
		return false
	}

	for _, e := range cs.entries {
		if (e.allRules || e.qualIDs[qualID]) && matchesPath(e) {
			return true
		}
	}
	if ioRule, ok := cs.ignoreOnly[qualID]; ok && matchesPath(ioRule) {
		return true
	}
	return false
}

// cachedProtoSource caches `ScanProtoLines` per `.proto` file during a single evaluation pass.
type cachedProtoSource struct {
	lookup SourceLookup
	cache  map[string]*parsedProtoSource
}

type parsedProtoSource struct {
	raw   []byte
	lines []ProtoLine
}

func newCachedProtoSource(lookup SourceLookup) *cachedProtoSource {
	return &cachedProtoSource{
		lookup: lookup,
		cache:  make(map[string]*parsedProtoSource),
	}
}

func (c *cachedProtoSource) get(importPath string) *parsedProtoSource {
	if importPath == "" || c.lookup == nil {
		return nil
	}
	if hit, seen := c.cache[importPath]; seen {
		return hit
	}
	raw, err := c.lookup(importPath)
	if err != nil || raw == nil {
		c.cache[importPath] = nil
		return nil
	}
	ps := &parsedProtoSource{
		raw:   raw,
		lines: ScanProtoLines(raw),
	}
	c.cache[importPath] = ps
	return ps
}

func (ps *parsedProtoSource) resolvePos(zeroLine, tabCol int) (line1 int, col1 int, byteOff int, ok bool) {
	if ps == nil || zeroLine < 0 || zeroLine >= len(ps.lines) {
		return zeroLine + 1, tabCol + 1, 0, false
	}
	ln := ps.lines[zeroLine]
	curTab := 0
	codePoints := 0
	i := ln.Start
	for i < ln.End && curTab < tabCol {
		if ps.raw[i] == '\t' {
			curTab += 8 - curTab%8
			codePoints++
			i++
			continue
		}
		_, width := utf8.DecodeRune(ps.raw[i:ln.End])
		if width <= 0 {
			width = 1
		}
		curTab++
		codePoints++
		i += width
	}
	return zeroLine + 1, codePoints + 1, i, true
}

// suppressActivation evaluates configuration `ignore` / `ignore_only` suppressions against `act`.
// For multi-file `TargetPackage` activations (`len(act.Paths) > 1`), the package finding is suppressed
// iff every file in `act.Paths` is suppressed; otherwise the first unsuppressed file path is returned.
func suppressActivation(cs *compiledSuppressor, qualID string, act EntityActivation) (effectivePath string, suppressed bool) {
	if len(act.Paths) > 1 {
		for _, p := range act.Paths {
			if !cs.suppressed(qualID, p) {
				return p, false
			}
		}
		return "", true
	}
	if cs.suppressed(qualID, act.Path) {
		return "", true
	}
	return act.Path, false
}

// commentSuppressed checks `// pb:ignore <RULE> [reason]` on `f.Line` and its contiguous leading
// `//` comment block (`REQ-rule-suppressions`), scanning the entire block before returning so any
// ambiguous bare `<ID>`/`<TAG>` in the block fails closed even alongside another matching directive.
func commentSuppressed(
	ps *parsedProtoSource,
	f Finding,
	rule *ResolvedRule,
	enabledByBareSelector map[string][]string,
) (bool, error) {
	if ps == nil || f.Base || f.Line <= 0 || f.Line > len(ps.lines) {
		return false, nil
	}
	qualID := rule.QualifiedID()
	matched := false
	for line1 := f.Line; line1 >= 1; line1-- {
		ln := ps.lines[line1-1]
		if line1 < f.Line && (ln.Code || ln.Blank) {
			break
		}
		if ln.Comment < 0 {
			continue
		}
		commentBody := string(ps.raw[ln.Comment+2 : ln.End])
		fields := strings.Fields(commentBody)
		if len(fields) < 2 || fields[0] != "pb:ignore" {
			continue
		}
		selector := fields[1]
		if strings.Contains(selector, ":") {
			if selector == qualID {
				matched = true
				continue
			}
			if rule.Alias != "" {
				for _, tg := range rule.Tags {
					if selector == rule.Alias+":"+tg {
						matched = true
						break
					}
				}
			}
			continue
		}
		// Bare `<ID>` or `<TAG>` selector: fail closed if it matches multiple enabled rules (`REQ-rule-suppressions`).
		if matches := enabledByBareSelector[selector]; len(matches) > 1 {
			return false, fmt.Errorf("%w: %s:%d: pb:ignore %s matches multiple enabled rules (%s)",
				ErrSuppression, f.Path, line1, selector, strings.Join(matches, ", "))
		}
		if selector == rule.ID || slices.Contains(rule.Tags, selector) {
			matched = true
		}
	}
	return matched, nil
}

func buildEnabledBareSelectorMap(rules []*ResolvedRule) map[string][]string {
	m := make(map[string][]string)
	add := func(sel, qid string) {
		if sel != "" && !slices.Contains(m[sel], qid) {
			m[sel] = append(m[sel], qid)
		}
	}
	for _, r := range rules {
		qid := r.QualifiedID()
		add(r.ID, qid)
		for _, tg := range r.Tags {
			add(tg, qid)
		}
	}
	for k := range m {
		sort.Strings(m[k])
	}
	return m
}

// EvaluateLint compiles and evaluates `rules` over `checkedPaths` in `env`, applying
// configuration and inline `// pb:ignore` suppressions (`REQ-rule-selection-and-inputs`, `REQ-rule-suppressions`).
func EvaluateLint(
	env *Env,
	checkedPaths []string,
	srcLookup SourceLookup,
	rulesets []*ImportedRuleset,
	rules []*ResolvedRule,
	supCfg SuppressionConfig,
) (*Report, error) {
	if len(rules) == 0 {
		return &Report{Rules: 0}, nil
	}
	suppressor, err := compileSuppressor(KindLint, rulesets, rules, supCfg)
	if err != nil {
		return nil, err
	}

	compiled := make([]*CompiledRule, len(rules))
	for i, r := range rules {
		if r.Kind != KindLint {
			return nil, fmt.Errorf("%w: %s is a %s rule, expected lint", ErrCompile, r.QualifiedID(), r.Kind)
		}
		cr, cErr := env.CompileRule(r)
		if cErr != nil {
			return nil, cErr
		}
		compiled[i] = cr
	}

	activeChecked := filterIgnoredPaths(suppressor, checkedPaths)
	if len(activeChecked) == 0 {
		return &Report{Rules: len(compiled)}, nil
	}

	pops := make(map[Target][]EntityActivation)
	sources := newCachedProtoSource(srcLookup)
	bareSelectors := buildEnabledBareSelectorMap(rules)

	var findings []Finding
	for _, cr := range compiled {
		acts, ok := pops[cr.Rule.Target]
		if !ok {
			var pErr error
			acts, pErr = env.Population(cr.Rule.Target, activeChecked)
			if pErr != nil {
				return nil, pErr
			}
			pops[cr.Rule.Target] = acts
		}
		for _, act := range acts {
			res, eErr := cr.Eval(act)
			if eErr != nil {
				return nil, eErr
			}
			if res.Passed {
				continue
			}
			effPath, supByPath := suppressActivation(suppressor, cr.Rule.QualifiedID(), act)
			if supByPath {
				continue
			}
			act.Path = effPath
			f := locateFinding(env, sources, cr.Rule, act, res)
			if !supCfg.DisallowCommentIgnores {
				sup, sErr := commentSuppressed(sources.get(f.Path), f, cr.Rule, bareSelectors)
				if sErr != nil {
					return nil, sErr
				}
				if sup {
					continue
				}
			}
			findings = append(findings, f)
		}
	}

	Sort(findings)
	return &Report{
		Findings: findings,
		Rules:    len(compiled),
	}, nil
}

// EvaluateBreaking compiles and evaluates `rules` over semantically aligned `(oldChecked, newChecked)` pairs
// in `env`, applying configuration and inline `// pb:ignore` suppressions (`REQ-rule-breaking-alignment`, `REQ-rule-suppressions`).
func EvaluateBreaking(
	env *Env,
	oldChecked, newChecked []string,
	newSrcLookup, oldSrcLookup SourceLookup,
	rulesets []*ImportedRuleset,
	rules []*ResolvedRule,
	supCfg SuppressionConfig,
) (*Report, error) {
	if len(rules) == 0 {
		return &Report{Rules: 0}, nil
	}
	suppressor, err := compileSuppressor(KindBreaking, rulesets, rules, supCfg)
	if err != nil {
		return nil, err
	}

	compiled := make([]*CompiledRule, len(rules))
	for i, r := range rules {
		if r.Kind != KindBreaking {
			return nil, fmt.Errorf("%w: %s is a %s rule, expected breaking", ErrCompile, r.QualifiedID(), r.Kind)
		}
		cr, cErr := env.CompileRule(r)
		if cErr != nil {
			return nil, cErr
		}
		compiled[i] = cr
	}

	activeOld := filterIgnoredPaths(suppressor, oldChecked)
	activeNew := filterIgnoredPaths(suppressor, newChecked)
	if len(activeOld) == 0 && len(activeNew) == 0 {
		return &Report{Rules: len(compiled)}, nil
	}

	pairsByTarget := make(map[Target][]EntityActivation)
	newSources := newCachedProtoSource(newSrcLookup)
	oldSources := newCachedProtoSource(oldSrcLookup)
	bareSelectors := buildEnabledBareSelectorMap(rules)

	var findings []Finding
	for _, cr := range compiled {
		pairs, ok := pairsByTarget[cr.Rule.Target]
		if !ok {
			var pErr error
			pairs, pErr = env.Pairs(cr.Rule.Target, activeOld, activeNew)
			if pErr != nil {
				return nil, pErr
			}
			pairsByTarget[cr.Rule.Target] = pairs
		}
		for _, act := range pairs {
			res, eErr := cr.Eval(act)
			if eErr != nil {
				return nil, eErr
			}
			if res.Passed {
				continue
			}
			effPath, supByPath := suppressActivation(suppressor, cr.Rule.QualifiedID(), act)
			if supByPath {
				continue
			}
			act.Path = effPath
			srcs := newSources
			if act.Base {
				srcs = oldSources
			}
			f := locateFinding(env, srcs, cr.Rule, act, res)
			if !act.Base && !supCfg.DisallowCommentIgnores {
				sup, sErr := commentSuppressed(newSources.get(f.Path), f, cr.Rule, bareSelectors)
				if sErr != nil {
					return nil, sErr
				}
				if sup {
					continue
				}
			}
			findings = append(findings, f)
		}
	}

	Sort(findings)
	return &Report{
		Findings: findings,
		Rules:    len(compiled),
	}, nil
}

func locateFinding(env *Env, sources *cachedProtoSource, rule *ResolvedRule, act EntityActivation, res EvalResult) Finding {
	f := Finding{
		Rule:     rule.QualifiedID(),
		Severity: rule.Severity,
		Message:  res.Message,
		Path:     act.Path,
		Base:     act.Base,
	}
	ps := sources.get(act.Path)
	desc := act.Located()
	if desc != nil {
		loc := desc.ParentFile().SourceLocations().ByDescriptor(desc)
		l1, c1, _, _ := ps.resolvePos(loc.StartLine, loc.StartColumn)
		el1, ec1, _, _ := ps.resolvePos(loc.EndLine, loc.EndColumn)
		f.Line = l1
		f.Column = c1
		f.EndLine = el1
		f.EndColumn = ec1
	}

	if res.HasFix && ps != nil && act.Path != "" && !act.Base {
		if edit, ok := computeQuickFixEdit(env, ps, rule.Target, act, res.Replacement); ok {
			f.Fix = &edit
		}
	}
	return f
}

func computeQuickFixEdit(env *Env, ps *parsedProtoSource, target Target, act EntityActivation, replacement string) (TextEdit, bool) {
	switch target {
	case TargetFile:
		endLine := len(ps.lines)
		endCol := 1
		if endLine > 0 {
			last := ps.lines[endLine-1]
			endCol = utf8.RuneCount(ps.raw[last.Start:last.End]) + 1
		} else {
			endLine = 1
		}
		return TextEdit{
			Path:      act.Path,
			StartLine: 1,
			StartCol:  1,
			EndLine:   endLine,
			EndCol:    endCol,
			StartByte: 0,
			EndByte:   len(ps.raw),
			NewText:   replacement,
		}, true

	case TargetPackage:
		fe := env.newSide.byPath[act.Path]
		if fe == nil {
			return TextEdit{}, false
		}
		loc := fe.fd.SourceLocations().ByPath(protoreflect.SourcePath{2})
		if len(loc.Path) == 0 {
			return TextEdit{}, false
		}
		sl, sc, sb, okS := ps.resolvePos(loc.StartLine, loc.StartColumn)
		el, ec, eb, okE := ps.resolvePos(loc.EndLine, loc.EndColumn)
		if !okS || !okE || eb < sb {
			return TextEdit{}, false
		}
		orig := string(ps.raw[sb:eb])
		// If `SourcePath{2}` covers `package foo.bar;` while `replacement` is just the identifier `foo.bar`,
		// narrow the byte/column span to the package identifier token itself.
		if strings.HasPrefix(orig, "package") && !strings.HasPrefix(strings.TrimSpace(replacement), "package") {
			inner := orig[len("package"):]
			leadWS := len(inner) - len(strings.TrimLeft(inner, " \t"))
			trimmed := strings.TrimRight(inner[leadWS:], " \t;")
			idStart := sb + len("package") + leadWS
			idEnd := idStart + len(trimmed)
			if idEnd <= eb {
				sc += utf8.RuneCountInString(orig[:idStart-sb])
				ec = sc + utf8.RuneCountInString(trimmed)
				el = sl
				sb = idStart
				eb = idEnd
			}
		}
		return TextEdit{
			Path:      act.Path,
			StartLine: sl,
			StartCol:  sc,
			EndLine:   el,
			EndCol:    ec,
			StartByte: sb,
			EndByte:   eb,
			NewText:   replacement,
		}, true

	default:
		desc := act.Located()
		if desc == nil {
			return TextEdit{}, false
		}
		declLoc := desc.ParentFile().SourceLocations().ByDescriptor(desc)
		nameLoc := desc.ParentFile().SourceLocations().ByPath(append(slices.Clone(declLoc.Path), 1))
		useLoc := nameLoc
		if len(useLoc.Path) == 0 {
			useLoc = declLoc
		}
		if len(useLoc.Path) == 0 {
			return TextEdit{}, false
		}
		sl, sc, sb, okS := ps.resolvePos(useLoc.StartLine, useLoc.StartColumn)
		el, ec, eb, okE := ps.resolvePos(useLoc.EndLine, useLoc.EndColumn)
		if !okS || !okE || eb < sb {
			return TextEdit{}, false
		}
		return TextEdit{
			Path:      act.Path,
			StartLine: sl,
			StartCol:  sc,
			EndLine:   el,
			EndCol:    ec,
			StartByte: sb,
			EndByte:   eb,
			NewText:   replacement,
		}, true
	}
}

// ComputeFixedFiles applies all non-overlapping `TextEdit`s from `findings` in memory (`REQ-rule-params-and-fixes`),
// verifying that every patched `.proto` file parses cleanly and returning a map of modified import paths to patched bytes.
func ComputeFixedFiles(findings []Finding, srcLookup SourceLookup) (map[string][]byte, error) {
	byFile := make(map[string][]TextEdit)
	for _, f := range findings {
		if f.Fix == nil || f.Base || f.Path == "" {
			continue
		}
		byFile[f.Path] = append(byFile[f.Path], *f.Fix)
	}
	if len(byFile) == 0 {
		return nil, nil
	}

	patched := make(map[string][]byte)
	for _, p := range sortedMapKeys(byFile) {
		orig, err := srcLookup(p)
		if err != nil {
			return nil, fmt.Errorf("reading %s for --fix: %w", p, err)
		}
		edits := byFile[p]
		slices.SortFunc(edits, func(a, b TextEdit) int {
			if a.StartByte != b.StartByte {
				return a.StartByte - b.StartByte
			}
			if a.EndByte != b.EndByte {
				return a.EndByte - b.EndByte
			}
			return strings.Compare(a.NewText, b.NewText)
		})

		// Filter no-op edits and deduplicate identical edits; reject overlapping conflicting edits.
		var active []TextEdit
		for _, ed := range edits {
			if ed.StartByte < 0 || ed.EndByte < ed.StartByte || ed.EndByte > len(orig) {
				return nil, fmt.Errorf("%w: %s: out-of-bounds edit [%d..%d) for %d-byte file",
					ErrFixConflict, p, ed.StartByte, ed.EndByte, len(orig))
			}
			if string(orig[ed.StartByte:ed.EndByte]) == ed.NewText {
				continue
			}
			if len(active) > 0 {
				prev := active[len(active)-1]
				if prev.StartByte == ed.StartByte && prev.EndByte == ed.EndByte && prev.NewText == ed.NewText {
					continue
				}
				if ed.StartByte < prev.EndByte {
					return nil, fmt.Errorf("%w: %s: conflicting quick-fix edits at %d:%d and %d:%d",
						ErrFixConflict, p, prev.StartLine, prev.StartCol, ed.StartLine, ed.StartCol)
				}
			}
			active = append(active, ed)
		}
		if len(active) == 0 {
			continue
		}

		var buf bytes.Buffer
		cursor := 0
		for _, ed := range active {
			buf.Write(orig[cursor:ed.StartByte])
			buf.WriteString(ed.NewText)
			cursor = ed.EndByte
		}
		buf.Write(orig[cursor:])
		newBytes := buf.Bytes()

		// Verify the patched `.proto` buffer remains syntactically valid before accepting!
		var parseErrs []error
		h := reporter.NewHandler(reporter.NewReporter(
			func(e reporter.ErrorWithPos) error { parseErrs = append(parseErrs, e); return nil },
			func(reporter.ErrorWithPos) {},
		))
		if _, pErr := parser.Parse(p, bytes.NewReader(newBytes), h); pErr != nil || len(parseErrs) > 0 {
			if len(parseErrs) > 0 {
				pErr = errors.Join(parseErrs...)
			}
			return nil, fmt.Errorf("%w: %s: quick-fix produced invalid Protobuf syntax: %v", ErrEval, p, pErr)
		}
		patched[p] = newBytes
	}
	return patched, nil
}

// ApplyFixesToDisk atomically writes `patched` files to their owned host paths (`hostByImport`),
// refusing symlinks and preserving file permissions (`REQ-rule-params-and-fixes`).
func ApplyFixesToDisk(patched map[string][]byte, hostByImport map[string]string) ([]string, error) {
	if len(patched) == 0 {
		return nil, nil
	}
	importPaths := sortedMapKeys(patched)
	type pendingWrite struct {
		hostPath string
		perm     fs.FileMode
		data     []byte
	}
	writes := make([]pendingWrite, 0, len(importPaths))

	// Phase 1: Pre-verify all destination host files are regular owned files (never symlinks).
	for _, imp := range importPaths {
		hp := hostByImport[imp]
		if hp == "" {
			return nil, fmt.Errorf("cannot apply --fix to non-owned file %s", imp)
		}
		info, err := os.Lstat(hp)
		if err != nil {
			return nil, fmt.Errorf("--fix %s: %w", hp, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("--fix %s: refusing to overwrite symbolic link", hp)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("--fix %s: destination is not a regular file", hp)
		}
		writes = append(writes, pendingWrite{
			hostPath: hp,
			perm:     info.Mode().Perm(),
			data:     patched[imp],
		})
	}

	// Phase 2: Atomic mode-preserving temp-file + rename in each destination parent directory.
	modified := make([]string, 0, len(writes))
	for _, w := range writes {
		if err := writeAtomicFixFile(w.hostPath, w.perm, w.data); err != nil {
			return modified, err
		}
		modified = append(modified, w.hostPath)
	}
	sort.Strings(modified)
	return modified, nil
}

func writeAtomicFixFile(destPath string, perm fs.FileMode, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(destPath), ".pb-fix-*.tmp")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	_, wErr := f.Write(data)
	cErr := f.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpName)
		return errors.Join(wErr, cErr)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmpName, perm); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
	}
	infoAfter, err := os.Lstat(destPath)
	if err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if infoAfter.Mode()&fs.ModeSymlink != 0 {
		_ = os.Remove(tmpName)
		return fmt.Errorf("refusing to overwrite symbolic link %s", destPath)
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		if runtime.GOOS == "windows" {
			_ = os.Remove(destPath)
			if rErr := os.Rename(tmpName, destPath); rErr == nil {
				return nil
			}
		}
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
