package check

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/greatliontech/glob"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/syntax"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/greatliontech/pb/internal/config"
)

// SourceLookup reads raw `.proto` bytes by forward-slash import path for column/span calculation and `// pb:ignore`.
type SourceLookup func(importPath string) ([]byte, error)

// SuppressionConfig configures path-based and inline-comment diagnostic suppressions (`REQ-rule-suppressions`).
type SuppressionConfig struct {
	Ignore                 []config.IgnoreEntry
	DisallowCommentIgnores bool
}

type compiledIgnoreRule struct {
	matchers []*glob.Pattern
	prefixes []string
	allRules bool
	qualIDs  map[string]bool
}

type compiledSuppressor struct {
	entries         []compiledIgnoreRule
	hasRuleSpecific bool
}

// ruleSelectorIndex is the single canonical selector index shared by `compileSuppressor`
// (for `lint.ignore` / `breaking.ignore`) and `commentSuppressed` (for `// pb:ignore`).
// Bare `<ID>` and `<TAG>` selectors are resolved by distinct ruleset alias so a bare tag
// matching multiple rules within a single ruleset is unambiguous, while matching >1 distinct
// ruleset aliases fails closed (`REQ-rule-suppressions`).
type ruleSelectorIndex struct {
	qualToIDs     map[string][]string
	bareToAliases map[string]map[string][]string
}

func buildRuleSelectorIndex(kind Kind, rulesets []*ImportedRuleset, rules []*ResolvedRule, useRulesets bool) *ruleSelectorIndex {
	idx := &ruleSelectorIndex{
		qualToIDs:     make(map[string][]string),
		bareToAliases: make(map[string]map[string][]string),
	}
	appendUnique := func(dst []string, v string) []string {
		if slices.Contains(dst, v) {
			return dst
		}
		return append(dst, v)
	}
	addBare := func(sel, alias, qid string) {
		if sel == "" {
			return
		}
		if idx.bareToAliases[sel] == nil {
			idx.bareToAliases[sel] = make(map[string][]string)
		}
		idx.bareToAliases[sel][alias] = appendUnique(idx.bareToAliases[sel][alias], qid)
	}
	addRule := func(alias, id string, tags []string) {
		qid := id
		if alias != "" {
			qid = alias + ":" + id
		}
		idx.qualToIDs[qid] = appendUnique(idx.qualToIDs[qid], qid)
		addBare(id, alias, qid)
		for _, tg := range tags {
			qtag := tg
			if alias != "" {
				qtag = alias + ":" + tg
			}
			idx.qualToIDs[qtag] = appendUnique(idx.qualToIDs[qtag], qid)
			addBare(tg, alias, qid)
		}
	}

	if useRulesets && len(rulesets) > 0 {
		for _, ir := range rulesets {
			for _, rd := range ir.Ruleset.Rules {
				if rd.Kind == kind {
					addRule(ir.Alias, rd.ID, rd.Tags)
				}
			}
		}
	} else {
		for _, er := range rules {
			if er.Kind == kind {
				addRule(er.Alias, er.ID, er.Tags)
			}
		}
	}
	return idx
}

func (idx *ruleSelectorIndex) resolveConfigSelector(sel, where string, kind Kind) ([]string, error) {
	if strings.Contains(sel, ":") {
		ids, ok := idx.qualToIDs[sel]
		if !ok {
			return nil, fmt.Errorf("%w: %s: unknown %s rule or tag %q", ErrConfig, where, kind, sel)
		}
		return ids, nil
	}
	byAlias := idx.bareToAliases[sel]
	if len(byAlias) == 0 {
		return nil, fmt.Errorf("%w: %s: unknown %s rule or tag %q", ErrConfig, where, kind, sel)
	}
	if len(byAlias) > 1 {
		aliases := slices.Sorted(maps.Keys(byAlias))
		names := make([]string, len(aliases))
		for i, a := range aliases {
			if a != "" {
				names[i] = a + ":" + sel
			} else {
				names[i] = sel
			}
		}
		return nil, fmt.Errorf("%w: %s: bare selector %q is ambiguous across rulesets (%s)",
			ErrConfig, where, sel, strings.Join(names, ", "))
	}
	for _, ids := range byAlias {
		return ids, nil
	}
	return nil, nil
}

func (idx *ruleSelectorIndex) resolveCommentSelector(sel, qualID string) (matched bool, ambiguous []string) {
	if strings.Contains(sel, ":") {
		return slices.Contains(idx.qualToIDs[sel], qualID), nil
	}
	byAlias := idx.bareToAliases[sel]
	if len(byAlias) > 1 {
		aliases := slices.Sorted(maps.Keys(byAlias))
		names := make([]string, len(aliases))
		for i, a := range aliases {
			if a != "" {
				names[i] = a + ":" + sel
			} else {
				names[i] = sel
			}
		}
		return false, names
	}
	for _, ids := range byAlias {
		return slices.Contains(ids, qualID), nil
	}
	return false, nil
}

func compileSuppressor(
	kind Kind,
	rulesets []*ImportedRuleset,
	enabled []*ResolvedRule,
	cfg SuppressionConfig,
) (*compiledSuppressor, error) {
	cs := &compiledSuppressor{}
	if len(cfg.Ignore) == 0 {
		return cs, nil
	}

	idx := buildRuleSelectorIndex(kind, rulesets, enabled, len(rulesets) > 0)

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
		if !cir.allRules {
			cs.hasRuleSpecific = true
		}
		for _, rSel := range ig.Rules {
			ids, err := idx.resolveConfigSelector(rSel, where+".rules", kind)
			if err != nil {
				return nil, err
			}
			for _, qid := range ids {
				cir.qualIDs[qid] = true
			}
		}
		cs.entries = append(cs.entries, cir)
	}

	return cs, nil
}

func (r compiledIgnoreRule) matchesPath(importPath string) bool {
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

func (cs *compiledSuppressor) ignoredAllRules(importPath string) bool {
	if cs == nil || importPath == "" {
		return false
	}
	for _, e := range cs.entries {
		if e.allRules && e.matchesPath(importPath) {
			return true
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
	for _, e := range cs.entries {
		if (e.allRules || e.qualIDs[qualID]) && e.matchesPath(importPath) {
			return true
		}
	}
	return false
}

// filterPathsForRule filters `activePaths` (already filtered by all-rule ignores) against
// rule-scoped `ignore` entries for `qualID`, returning `(filtered, changed)`.
func (cs *compiledSuppressor) filterPathsForRule(qualID string, activePaths []string) ([]string, bool) {
	if cs == nil || !cs.hasRuleSpecific || len(activePaths) == 0 {
		return activePaths, false
	}
	var out []string
	changed := false
	for i, p := range activePaths {
		if cs.suppressed(qualID, p) {
			if !changed {
				changed = true
				out = make([]string, 0, len(activePaths)-1)
				out = append(out, activePaths[:i]...)
			}
			continue
		}
		if changed {
			out = append(out, p)
		}
	}
	if !changed {
		return activePaths, false
	}
	return out, true
}

// cachedProtoSource caches `ScanProtoLines` per `.proto` file during a single evaluation pass.
type cachedProtoSource struct {
	lookup SourceLookup
	cache  map[string]*parsedProtoSource
}

type parsedProtoSource struct {
	raw     []byte
	lines   []ProtoLine
	lineIdx *span.LineIndex
	tree    *syntax.Tree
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
		raw:     raw,
		lines:   ScanProtoLines(raw),
		lineIdx: span.NewLineIndex(raw),
	}
	c.cache[importPath] = ps
	return ps
}

func (ps *parsedProtoSource) syntaxTree(file string) *syntax.Tree {
	if ps.tree == nil {
		ps.tree = syntax.Parse(ps.raw, syntax.Options{File: file})
	}
	return ps.tree
}

func (ps *parsedProtoSource) resolvePos(zeroLine, tabCol int) (line1 int, col1 int, byteOff int, ok bool) {
	if ps == nil || zeroLine < 0 || zeroLine >= len(ps.lines) {
		return zeroLine + 1, tabCol + 1, 0, false
	}
	ln := ps.lines[zeroLine]
	i := ps.lineIdx.ClampPosToOffset(span.Pos{Line: zeroLine, Column: tabCol})
	i = min(max(i, ln.Start), ln.End)
	codePoints := utf8.RuneCount(ps.raw[ln.Start:i])
	return zeroLine + 1, codePoints + 1, i, true
}

func (ps *parsedProtoSource) offsetToLineCol1(off int) (line1 int, col1 int, ok bool) {
	if ps == nil || off < 0 || off > len(ps.raw) || len(ps.lines) == 0 {
		return 1, 1, false
	}
	pos, posOK := ps.lineIdx.OffsetToPos(off)
	if !posOK {
		return 1, 1, false
	}
	line := min(pos.Line, len(ps.lines)-1)
	ln := ps.lines[line]
	clamped := min(max(off, ln.Start), ln.End)
	return line + 1, utf8.RuneCount(ps.raw[ln.Start:clamped]) + 1, true
}

func (ps *parsedProtoSource) spanToTextEdit(path string, sp span.Span, replacement string) (TextEdit, bool) {
	if ps == nil || !sp.IsValidFor(len(ps.raw)) {
		return TextEdit{}, false
	}
	sl, sc, okS := ps.offsetToLineCol1(sp.Start)
	el, ec, okE := ps.offsetToLineCol1(sp.End)
	if !okS || !okE {
		return TextEdit{}, false
	}
	return TextEdit{
		Path:      path,
		StartLine: sl,
		StartCol:  sc,
		EndLine:   el,
		EndCol:    ec,
		StartByte: sp.Start,
		EndByte:   sp.End,
		NewText:   replacement,
	}, true
}

func isMultiLineLeaf(target Target, desc protoreflect.Descriptor) bool {
	if fd, ok := desc.(protoreflect.FieldDescriptor); ok && fd.Kind() == protoreflect.GroupKind && fd.Syntax() == protoreflect.Proto2 {
		return false
	}
	switch target {
	case TargetPackage, TargetField, TargetExtension, TargetEnumValue, TargetMethod:
		return true
	default:
		return false
	}
}

// validateCommentDirectives scans every active `.proto` source once up front (when inline
// comment ignores are allowed) so malformed `// pb:ignore` directives and bare selectors
// ambiguous across multiple enabled rulesets fail closed symmetrically on both passing and
// failing declarations (`REQ-rule-suppressions`).
func validateCommentDirectives(sources *cachedProtoSource, activePaths []string, enabledIdx *ruleSelectorIndex) error {
	for _, p := range activePaths {
		ps := sources.get(p)
		if ps == nil {
			continue
		}
		for idx, ln := range ps.lines {
			if ln.Comment < 0 {
				continue
			}
			sel, isDir, parseErr := parsePbIgnoreDirective(string(ps.raw[ln.Comment+2 : ln.End]))
			if !isDir {
				continue
			}
			line1 := idx + 1
			if parseErr != nil {
				return fmt.Errorf("%w: %s:%d: %v", ErrSuppression, p, line1, parseErr)
			}
			if _, ambig := enabledIdx.resolveCommentSelector(sel, ""); len(ambig) > 0 {
				return fmt.Errorf("%w: %s:%d: pb:ignore %s is ambiguous across enabled rulesets (%s)",
					ErrSuppression, p, line1, sel, strings.Join(ambig, ", "))
			}
		}
	}
	return nil
}

// commentSuppressed checks `// pb:ignore <RULE> [reason]` on the declaration's line/span and its
// contiguous leading `//` comment block (`REQ-rule-suppressions`). When `scanMultiLine` is true
// (multi-line leaf declarations such as `package`, non-group `field`/`extension`, `enum-value`,
// and `method`), the entire `[line..endLine]` span is scanned so multi-line option formatting
// (`pb fmt`) preserves trailing comments, whereas container targets (`file`, `message`, `enum`,
// `service`, `oneof`, and proto2 `group` fields) scan only `line` so inner child comments never
// leak upward. Scans the full range before returning so any malformed directive or ambiguous
// bare `<ID>`/`<TAG>` fails closed even alongside another matching directive.
func commentSuppressed(
	ps *parsedProtoSource,
	importPath string,
	line, endLine int,
	scanMultiLine bool,
	rule *ResolvedRule,
	enabledIdx *ruleSelectorIndex,
) (bool, error) {
	if ps == nil || line <= 0 || line > len(ps.lines) {
		return false, nil
	}
	qualID := rule.QualifiedID()
	scanEnd := line
	if scanMultiLine && endLine > line {
		scanEnd = min(endLine, len(ps.lines))
	}
	matched := false
	for line1 := scanEnd; line1 >= 1; line1-- {
		ln := ps.lines[line1-1]
		if line1 < line && (ln.Code || ln.Blank) {
			break
		}
		if ln.Comment < 0 {
			continue
		}
		sel, isDir, parseErr := parsePbIgnoreDirective(string(ps.raw[ln.Comment+2 : ln.End]))
		if !isDir {
			continue
		}
		if parseErr != nil {
			return false, fmt.Errorf("%w: %s:%d: %v", ErrSuppression, importPath, line1, parseErr)
		}
		m, ambig := enabledIdx.resolveCommentSelector(sel, qualID)
		if len(ambig) > 0 {
			return false, fmt.Errorf("%w: %s:%d: pb:ignore %s is ambiguous across enabled rulesets (%s)",
				ErrSuppression, importPath, line1, sel, strings.Join(ambig, ", "))
		}
		if m {
			matched = true
		}
	}
	return matched, nil
}

func locatePackageSpan(ps *parsedProtoSource, fd protoreflect.FileDescriptor, importPath string) (line1, col1, endLine1, endCol1 int) {
	if fd != nil {
		loc := fd.SourceLocations().ByPath(protoreflect.SourcePath{descriptor.PathFilePackage})
		if len(loc.Path) > 0 {
			l1, c1, _, _ := ps.resolvePos(loc.StartLine, loc.StartColumn)
			el1, ec1, _, _ := ps.resolvePos(loc.EndLine, loc.EndColumn)
			return l1, c1, el1, ec1
		}
	}
	if ps != nil {
		for pkgDecl := range ps.syntaxTree(importPath).View().Packages() {
			sp := pkgDecl.Node().Span()
			if sp.IsValidFor(len(ps.raw)) {
				sl, sc, okS := ps.offsetToLineCol1(sp.Start)
				el, ec, okE := ps.offsetToLineCol1(sp.End)
				if okS && okE {
					return sl, sc, el, ec
				}
			}
		}
	}
	return 0, 0, 0, 0
}

type lintPopKey struct {
	target Target
	paths  string
}

type breakingPairsKey struct {
	target   Target
	oldPaths string
	newPaths string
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
	suppressor, err := compileSuppressor(KindLint, rulesets, rules, supCfg)
	if err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		return &Report{Rules: 0}, nil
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

	pops := make(map[lintPopKey][]EntityActivation)
	sources := newCachedProtoSource(srcLookup)
	enabledIdx := buildRuleSelectorIndex(KindLint, nil, rules, false)
	if !supCfg.DisallowCommentIgnores {
		if err := validateCommentDirectives(sources, activeChecked, enabledIdx); err != nil {
			return nil, err
		}
	}

	var findings []Finding
	for _, cr := range compiled {
		ruleChecked, changed := suppressor.filterPathsForRule(cr.Rule.QualifiedID(), activeChecked)
		if len(ruleChecked) == 0 {
			continue
		}

		cacheKey := lintPopKey{target: cr.Rule.Target}
		if changed {
			cacheKey.paths = "\x01" + strings.Join(ruleChecked, "\x00")
		}
		acts, ok := pops[cacheKey]
		if !ok {
			var pErr error
			acts, pErr = env.Population(cr.Rule.Target, ruleChecked)
			if pErr != nil {
				return nil, pErr
			}
			pops[cacheKey] = acts
		}
		for _, act := range acts {
			// On `target: package`, waive files carrying `// pb:ignore` on their `package` statement
			// strictly within that package's `packageFiles` / `Paths`, preserving uniform `files` for
			// all unrelated packages (`REQ-rule-env1-vocabulary`, `REQ-rule-suppressions`).
			if cr.Rule.Target == TargetPackage && !supCfg.DisallowCommentIgnores {
				pkgProtos, _ := act.Vars[BindPackageFiles].([]proto.Message)
				keptPaths := make([]string, 0, len(act.Paths))
				keptProtos := make([]proto.Message, 0, len(act.Paths))
				for i, p := range act.Paths {
					ps := sources.get(p)
					var fd protoreflect.FileDescriptor
					if fe := env.newSide.byPath[p]; fe != nil {
						fd = fe.fd
					}
					l1, _, el1, _ := locatePackageSpan(ps, fd, p)
					sup, sErr := commentSuppressed(ps, p, l1, el1, true, cr.Rule, enabledIdx)
					if sErr != nil {
						return nil, sErr
					}
					if sup {
						continue
					}
					keptPaths = append(keptPaths, p)
					if i < len(pkgProtos) {
						keptProtos = append(keptProtos, pkgProtos[i])
					}
				}
				if len(keptPaths) == 0 {
					continue
				}
				if len(keptPaths) < len(act.Paths) {
					varsCopy := maps.Clone(act.Vars)
					varsCopy[BindPackageFiles] = keptProtos
					act.Vars = varsCopy
					act.Paths = keptPaths
					act.Path = keptPaths[0]
					if fe := env.newSide.byPath[keptPaths[0]]; fe != nil {
						act.New = fe.fd
					}
				}
			}

			res, eErr := cr.Eval(act)
			if eErr != nil {
				return nil, eErr
			}
			if res.Passed {
				continue
			}
			f := locateFinding(sources, cr.Rule, act, res)
			if cr.Rule.Target != TargetPackage && !supCfg.DisallowCommentIgnores {
				sup, sErr := commentSuppressed(sources.get(f.Path), f.Path, f.Line, f.EndLine, isMultiLineLeaf(cr.Rule.Target, act.Located()), cr.Rule, enabledIdx)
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
	suppressor, err := compileSuppressor(KindBreaking, rulesets, rules, supCfg)
	if err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		return &Report{Rules: 0}, nil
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

	pairsByTarget := make(map[breakingPairsKey][]EntityActivation)
	newSources := newCachedProtoSource(newSrcLookup)
	oldSources := newCachedProtoSource(oldSrcLookup)
	enabledIdx := buildRuleSelectorIndex(KindBreaking, nil, rules, false)
	if !supCfg.DisallowCommentIgnores {
		if err := validateCommentDirectives(newSources, activeNew, enabledIdx); err != nil {
			return nil, err
		}
	}

	var findings []Finding
	for _, cr := range compiled {
		ruleOld, oldChanged := suppressor.filterPathsForRule(cr.Rule.QualifiedID(), activeOld)
		ruleNew, newChanged := suppressor.filterPathsForRule(cr.Rule.QualifiedID(), activeNew)
		if len(ruleOld) == 0 && len(ruleNew) == 0 {
			continue
		}
		cacheKey := breakingPairsKey{target: cr.Rule.Target}
		if oldChanged {
			cacheKey.oldPaths = "\x01" + strings.Join(ruleOld, "\x00")
		}
		if newChanged {
			cacheKey.newPaths = "\x01" + strings.Join(ruleNew, "\x00")
		}
		pairs, ok := pairsByTarget[cacheKey]
		if !ok {
			var pErr error
			pairs, pErr = env.Pairs(cr.Rule.Target, ruleOld, ruleNew)
			if pErr != nil {
				return nil, pErr
			}
			pairsByTarget[cacheKey] = pairs
		}
		for _, act := range pairs {
			res, eErr := cr.Eval(act)
			if eErr != nil {
				return nil, eErr
			}
			if res.Passed {
				continue
			}
			if !act.Base && !supCfg.DisallowCommentIgnores && cr.Rule.Target == TargetPackage {
				firstUnsup := ""
				for _, p := range act.Paths {
					ps := newSources.get(p)
					var fd protoreflect.FileDescriptor
					if fe := env.newSide.byPath[p]; fe != nil {
						fd = fe.fd
					}
					l1, _, el1, _ := locatePackageSpan(ps, fd, p)
					sup, sErr := commentSuppressed(ps, p, l1, el1, true, cr.Rule, enabledIdx)
					if sErr != nil {
						return nil, sErr
					}
					if !sup && firstUnsup == "" {
						firstUnsup = p
					}
				}
				if firstUnsup == "" {
					continue
				}
				if firstUnsup != act.Path {
					act.Path = firstUnsup
					if fe := env.newSide.byPath[firstUnsup]; fe != nil {
						act.New = fe.fd
					}
				}
			}
			srcs := newSources
			if act.Base {
				srcs = oldSources
			}
			f := locateFinding(srcs, cr.Rule, act, res)
			if !act.Base && !supCfg.DisallowCommentIgnores && cr.Rule.Target != TargetPackage {
				sup, sErr := commentSuppressed(newSources.get(f.Path), f.Path, f.Line, f.EndLine, isMultiLineLeaf(cr.Rule.Target, act.Located()), cr.Rule, enabledIdx)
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

func locateFinding(sources *cachedProtoSource, rule *ResolvedRule, act EntityActivation, res EvalResult) Finding {
	f := Finding{
		Rule:     rule.QualifiedID(),
		Severity: rule.Severity,
		Message:  res.Message,
		Path:     act.Path,
		Base:     act.Base,
	}
	ps := sources.get(act.Path)
	desc := act.Located()
	if rule.Target == TargetPackage {
		var fd protoreflect.FileDescriptor
		if desc != nil {
			fd = desc.ParentFile()
		}
		f.Line, f.Column, f.EndLine, f.EndColumn = locatePackageSpan(ps, fd, act.Path)
	} else if desc != nil {
		loc := desc.ParentFile().SourceLocations().ByDescriptor(desc)
		l1, c1, _, _ := ps.resolvePos(loc.StartLine, loc.StartColumn)
		el1, ec1, _, _ := ps.resolvePos(loc.EndLine, loc.EndColumn)
		f.Line = l1
		f.Column = c1
		f.EndLine = el1
		f.EndColumn = ec1
	}

	if res.HasFix && !act.Base {
		fixSpan := ""
		if rule.Fix != nil {
			fixSpan = rule.Fix.Span
		}
		if rule.Target == TargetPackage {
			targets := act.Paths
			if len(targets) == 0 && act.Path != "" {
				targets = []string{act.Path}
			}
			if len(targets) > 0 {
				edits := make([]TextEdit, 0, len(targets))
				allOK := true
				for _, p := range targets {
					pPS := sources.get(p)
					if pPS == nil {
						allOK = false
						break
					}
					pAct := act
					pAct.Path = p
					edit, ok := computeQuickFixEdit(pPS, rule.Target, fixSpan, pAct, res.Replacement)
					if !ok {
						allOK = false
						break
					}
					edits = append(edits, edit)
				}
				if allOK && len(edits) == len(targets) {
					first := edits[0]
					f.Fix = &first
					if len(edits) > 1 {
						f.AdditionalFixes = edits[1:]
					}
				}
			}
		} else if ps != nil && act.Path != "" {
			if edit, ok := computeQuickFixEdit(ps, rule.Target, fixSpan, act, res.Replacement); ok {
				f.Fix = &edit
			}
		}
	}
	return f
}

func resolveFixSpan(target Target, spanMode string) string {
	if spanMode != "" {
		return spanMode
	}
	switch target {
	case TargetFile:
		return config.FixSpanFile
	case TargetPackage:
		return config.FixSpanPackage
	default:
		return config.FixSpanName
	}
}

func computeQuickFixEdit(ps *parsedProtoSource, target Target, spanMode string, act EntityActivation, replacement string) (TextEdit, bool) {
	switch resolveFixSpan(target, spanMode) {
	case config.FixSpanFile:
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

	case config.FixSpanPackage:
		for pkgDecl := range ps.syntaxTree(act.Path).View().Packages() {
			q, ok := pkgDecl.Name()
			if !ok {
				return TextEdit{}, false
			}
			return ps.spanToTextEdit(act.Path, q.Node().Span(), replacement)
		}
		return TextEdit{}, false

	case config.FixSpanDeclaration:
		if target == TargetPackage {
			for pkgDecl := range ps.syntaxTree(act.Path).View().Packages() {
				return ps.spanToTextEdit(act.Path, pkgDecl.Node().Span(), replacement)
			}
			return TextEdit{}, false
		}
		desc := act.Located()
		if desc == nil {
			return TextEdit{}, false
		}
		declLoc := desc.ParentFile().SourceLocations().ByDescriptor(desc)
		if len(declLoc.Path) == 0 {
			return TextEdit{}, false
		}
		sl, sc, sb, okS := ps.resolvePos(declLoc.StartLine, declLoc.StartColumn)
		el, ec, eb, okE := ps.resolvePos(declLoc.EndLine, declLoc.EndColumn)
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

	default: // config.FixSpanName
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

const maxFixPasses = 8

type ruleEdit struct {
	rule string
	edit TextEdit
}

type fixEditGroup struct {
	rule  string
	edits []TextEdit
}

func compareTextEdits(a, b TextEdit) int {
	if c := strings.Compare(a.Path, b.Path); c != 0 {
		return c
	}
	if a.StartByte != b.StartByte {
		return a.StartByte - b.StartByte
	}
	if a.EndByte != b.EndByte {
		return a.EndByte - b.EndByte
	}
	return strings.Compare(a.NewText, b.NewText)
}

func editsOverlap(a, b TextEdit) bool {
	if a.StartByte > b.StartByte || (a.StartByte == b.StartByte && a.EndByte > b.EndByte) {
		a, b = b, a
	}
	return b.StartByte < a.EndByte || (a.StartByte == a.EndByte && b.StartByte == a.StartByte)
}

// ComputeFixedFiles applies all non-overlapping `TextEdit`s from `findings` in memory (`REQ-rule-params-and-fixes`),
// verifying that every patched `.proto` file parses cleanly and returning a map of modified import paths to patched bytes.
func ComputeFixedFiles(findings []Finding, srcLookup SourceLookup) (map[string][]byte, error) {
	patched, _, err := applyFixPass(findings, srcLookup, false)
	return patched, err
}

// applyFixPass is the canonical edit-application kernel shared by single-pass `ComputeFixedFiles`
// (`deferOverlaps == false`) and iterative fix-point convergence (`deferOverlaps == true`).
// Each finding's edit set (`f.AllFixes()`) is accepted or deferred as one atomic group so
// multi-file `target: package` fixes never split a package across files.
func applyFixPass(findings []Finding, srcLookup SourceLookup, deferOverlaps bool) (map[string][]byte, []string, error) {
	var rawGroups []fixEditGroup
	neededFiles := make(map[string]bool)
	for _, f := range findings {
		if f.Base {
			continue
		}
		rawFixes := f.AllFixes()
		if len(rawFixes) == 0 {
			continue
		}
		norm := make([]TextEdit, 0, len(rawFixes))
		allLocated := true
		for _, ed := range rawFixes {
			p := cmp.Or(ed.Path, f.Path)
			if p == "" {
				allLocated = false
				break
			}
			ed.Path = p
			norm = append(norm, ed)
		}
		if !allLocated {
			continue
		}
		for _, ed := range norm {
			neededFiles[ed.Path] = true
		}
		rawGroups = append(rawGroups, fixEditGroup{rule: f.Rule, edits: norm})
	}
	if len(rawGroups) == 0 {
		return nil, nil, nil
	}

	origByFile := make(map[string][]byte, len(neededFiles))
	for _, p := range slices.Sorted(maps.Keys(neededFiles)) {
		orig, err := srcLookup(p)
		if err != nil {
			return nil, nil, fmt.Errorf("reading %s for --fix: %w", p, err)
		}
		origByFile[p] = orig
	}

	// Validate bounds and intra-finding conflicts, deduplicate identical edits, and drop no-op edits.
	groups := make([]fixEditGroup, 0, len(rawGroups))
	for _, rg := range rawGroups {
		slices.SortFunc(rg.edits, compareTextEdits)
		var active []TextEdit
		for _, ed := range rg.edits {
			orig := origByFile[ed.Path]
			if ed.StartByte < 0 || ed.EndByte < ed.StartByte || ed.EndByte > len(orig) {
				return nil, nil, fmt.Errorf("%w: %s (%s): out-of-bounds edit [%d..%d) for %d-byte file",
					ErrFixConflict, ed.Path, rg.rule, ed.StartByte, ed.EndByte, len(orig))
			}
			if string(orig[ed.StartByte:ed.EndByte]) == ed.NewText {
				continue
			}
			if len(active) > 0 && active[len(active)-1].Path == ed.Path {
				prev := active[len(active)-1]
				if prev.StartByte == ed.StartByte && prev.EndByte == ed.EndByte && prev.NewText == ed.NewText {
					continue
				}
				if editsOverlap(prev, ed) {
					return nil, nil, fmt.Errorf("%w: %s: conflicting quick-fix edits from %s (%d:%d) and %s (%d:%d)",
						ErrFixConflict, ed.Path, rg.rule, prev.StartLine, prev.StartCol, rg.rule, ed.StartLine, ed.StartCol)
				}
			}
			active = append(active, ed)
		}
		if len(active) > 0 {
			groups = append(groups, fixEditGroup{rule: rg.rule, edits: active})
		}
	}
	if len(groups) == 0 {
		return nil, nil, nil
	}

	slices.SortFunc(groups, func(a, b fixEditGroup) int {
		if c := strings.Compare(a.edits[0].Path, b.edits[0].Path); c != 0 {
			return c
		}
		if a.edits[0].StartByte != b.edits[0].StartByte {
			return a.edits[0].StartByte - b.edits[0].StartByte
		}
		if a.edits[0].EndByte != b.edits[0].EndByte {
			return a.edits[0].EndByte - b.edits[0].EndByte
		}
		if c := strings.Compare(a.rule, b.rule); c != 0 {
			return c
		}
		if c := strings.Compare(a.edits[0].NewText, b.edits[0].NewText); c != 0 {
			return c
		}
		for i := 1; i < len(a.edits) && i < len(b.edits); i++ {
			if c := compareTextEdits(a.edits[i], b.edits[i]); c != 0 {
				return c
			}
		}
		return len(a.edits) - len(b.edits)
	})

	acceptedByFile := make(map[string][]ruleEdit)
	for _, g := range groups {
		var pending []ruleEdit
		conflicted := false
		for _, ed := range g.edits {
			dup := false
			for _, prev := range acceptedByFile[ed.Path] {
				if prev.edit.StartByte == ed.StartByte && prev.edit.EndByte == ed.EndByte && prev.edit.NewText == ed.NewText {
					dup = true
					break
				}
				if editsOverlap(prev.edit, ed) {
					if !deferOverlaps {
						return nil, nil, fmt.Errorf("%w: %s: conflicting quick-fix edits from %s (%d:%d) and %s (%d:%d)",
							ErrFixConflict, ed.Path, prev.rule, prev.edit.StartLine, prev.edit.StartCol, g.rule, ed.StartLine, ed.StartCol)
					}
					conflicted = true
					break
				}
			}
			if conflicted {
				break
			}
			if !dup {
				pending = append(pending, ruleEdit{rule: g.rule, edit: ed})
			}
		}
		if conflicted {
			continue
		}
		for _, re := range pending {
			acceptedByFile[re.edit.Path] = append(acceptedByFile[re.edit.Path], re)
		}
	}
	if len(acceptedByFile) == 0 {
		return nil, nil, nil
	}

	patched := make(map[string][]byte, len(acceptedByFile))
	appliedRuleSet := make(map[string]bool)
	for _, p := range slices.Sorted(maps.Keys(acceptedByFile)) {
		orig := origByFile[p]
		active := acceptedByFile[p]
		slices.SortFunc(active, func(a, b ruleEdit) int {
			if a.edit.StartByte != b.edit.StartByte {
				return a.edit.StartByte - b.edit.StartByte
			}
			return a.edit.EndByte - b.edit.EndByte
		})

		var buf bytes.Buffer
		cursor := 0
		fileRuleSet := make(map[string]bool, len(active))
		for _, re := range active {
			ed := re.edit
			buf.Write(orig[cursor:ed.StartByte])
			buf.WriteString(ed.NewText)
			cursor = ed.EndByte
			if re.rule != "" {
				fileRuleSet[re.rule] = true
				appliedRuleSet[re.rule] = true
			}
		}
		buf.Write(orig[cursor:])
		newBytes := buf.Bytes()

		// Verify the patched `.proto` buffer remains syntactically valid before accepting,
		// inspecting full `tr.Diagnostics()` (including aggregate-option `{...}` syntax errors).
		tr := syntax.Parse(newBytes, syntax.Options{File: p})
		var parseErrs []error
		for _, d := range tr.Diagnostics() {
			if d.Severity == diag.SeverityError {
				parseErrs = append(parseErrs, errors.New(d.Message))
			}
		}
		if len(parseErrs) > 0 {
			rulesLabel := strings.Join(slices.Sorted(maps.Keys(fileRuleSet)), ", ")
			if rulesLabel != "" {
				return nil, nil, fmt.Errorf("%w: %s (%s): quick-fix produced invalid Protobuf syntax: %v", ErrEval, p, rulesLabel, errors.Join(parseErrs...))
			}
			return nil, nil, fmt.Errorf("%w: %s: quick-fix produced invalid Protobuf syntax: %v", ErrEval, p, errors.Join(parseErrs...))
		}
		patched[p] = newBytes
	}
	if len(patched) == 0 {
		return nil, nil, nil
	}
	return patched, slices.Sorted(maps.Keys(appliedRuleSet)), nil
}

// hashFixState returns a canonical SHA-256 digest of a file map for iterative `--fix` cycle detection.
func hashFixState(files map[string][]byte) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	for _, k := range slices.Sorted(maps.Keys(files)) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(k)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(k))
		v := files[k]
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(v)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(v)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// ApplyFixesToDisk atomically writes `patched` files to their owned host paths (`hostByImport`),
// refusing symlinks and preserving file permissions (`REQ-rule-params-and-fixes`).
func ApplyFixesToDisk(patched map[string][]byte, hostByImport map[string]string) ([]string, error) {
	if len(patched) == 0 {
		return nil, nil
	}
	importPaths := slices.Sorted(maps.Keys(patched))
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
		if err := config.WriteAtomicExistingRegularFile(w.hostPath, w.data, w.perm); err != nil {
			return modified, err
		}
		modified = append(modified, w.hostPath)
	}
	sort.Strings(modified)
	return modified, nil
}
