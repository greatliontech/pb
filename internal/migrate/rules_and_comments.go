package migrate

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/glob"
	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
)

var allCheckKinds = []check.Kind{check.KindLint, check.KindBreaking}

func bufDefaultCategory(kind check.Kind, version string) string {
	if kind == check.KindBreaking {
		return "FILE"
	}
	if isBufV1Family(version) {
		return "DEFAULT"
	}
	return "STANDARD"
}

func isYAML11True(v string) bool {
	switch v {
	case "y", "Y", "yes", "Yes", "YES", "on", "On", "ON", "true", "True", "TRUE":
		return true
	}
	return false
}

func isYAML11False(v string) bool {
	switch v {
	case "n", "N", "no", "No", "NO", "off", "Off", "OFF", "false", "False", "FALSE":
		return true
	}
	return false
}

func honorsComments(version string, sec *bufSection) bool {
	if isBufV1Family(version) {
		return sec != nil && isYAML11True(sec.Options["allow_comment_ignores"])
	}
	return sec == nil || !isYAML11True(sec.Options["disallow_comment_ignores"])
}

func qualifiedRuleOrTag(kind check.Kind, raw string) (string, bool) {
	s := raw
	if s == "DEFAULT" && kind == check.KindLint {
		s = "STANDARD"
	}
	if r, ok := rulesetRules[s]; ok && r.kind == kind {
		return rulesetAlias + ":" + s, true
	}
	if rulesetTags[kind][s] {
		return rulesetAlias + ":" + s, true
	}
	return "", false
}

func defaultNote(raw string) string {
	if raw == "DEFAULT" {
		return " (DEFAULT mapped to STANDARD)"
	}
	return ""
}

type kindGovernance struct {
	kind    check.Kind
	sec     *bufSection
	from    string
	version string
	dir     string // module directory relative to `cfgDir` ("." for v1/v1beta1 member files)
	own     bool
}

func isEmptyBufSection(s *bufSection) bool {
	if s == nil {
		return true
	}
	if len(s.Use) != 0 || len(s.Except) != 0 || len(s.Ignore) != 0 || len(s.IgnoreOnly) != 0 {
		return false
	}
	for _, v := range s.Options {
		if v != "" && !isYAML11False(v) {
			return false
		}
	}
	return true
}

func sectionOfKind(f *bufFile, kind check.Kind) *bufSection {
	if f == nil {
		return nil
	}
	if kind == check.KindBreaking {
		return f.Breaking
	}
	return f.Lint
}

func governanceForModule(d declaredModule, kind check.Kind, top map[check.Kind]kindGovernance, hasWork bool) kindGovernance {
	if hasWork {
		ver := "v1"
		if d.file != nil {
			ver = d.file.Version
		}
		return kindGovernance{
			kind:    kind,
			sec:     sectionOfKind(d.file, kind),
			from:    d.in + "." + string(kind),
			version: ver,
			dir:     ".",
			own:     true,
		}
	}
	sec := d.mod.Lint
	if kind == check.KindBreaking {
		sec = d.mod.Breaking
	}
	if d.version == "v2" && !isEmptyBufSection(sec) {
		return kindGovernance{
			kind:    kind,
			sec:     sec,
			from:    d.from + "." + string(kind),
			version: "v2",
			dir:     d.dir,
			own:     true,
		}
	}
	shared := top[kind]
	if shared.version == "v2" {
		shared.dir = d.dir
	} else {
		shared.dir = "."
	}
	return shared
}

type pathPlacement int

const (
	placedWithin pathPlacement = iota
	placedModuleRoot
	placedElsewhere
)

func placeIgnorePath(g kindGovernance, spelled, key string) (string, pathPlacement, error) {
	p, err := cleanRelUnder(spelled, "the configuration's directory")
	if err != nil {
		return "", placedElsewhere, fmt.Errorf("%w: %s: %v", ErrInvalidBuf, key, err)
	}
	if p == g.dir {
		return "", placedModuleRoot, nil
	}
	if !pathContains(g.dir, p) {
		if g.own {
			return "", placedElsewhere, fmt.Errorf("%w: %s: path %q lies outside module directory %q", ErrInvalidBuf, key, p, g.dir)
		}
		return "", placedElsewhere, nil
	}
	if g.dir == "." {
		return p, placedWithin, nil
	}
	return strings.TrimPrefix(p, g.dir+"/"), placedWithin, nil
}

func sharedUnclaimedIgnoreFacts(top map[check.Kind]kindGovernance, decls []declaredModule) []Fact {
	inAnyModule := func(p string) bool {
		for _, d := range decls {
			if p == d.dir || pathContains(d.dir, p) {
				return true
			}
		}
		return false
	}
	var facts []Fact
	for _, kind := range allCheckKinds {
		g := top[kind]
		if g.sec == nil {
			continue
		}
		for _, spelled := range g.sec.Ignore {
			if p, err := cleanRelUnder(spelled, "the configuration's directory"); err == nil && !inAnyModule(p) {
				facts = append(facts, unmapped(g.from+".ignore "+spelled, "lies outside all declared modules"))
			}
		}
		for _, id := range slices.Sorted(maps.Keys(g.sec.IgnoreOnly)) {
			if _, ok := qualifiedRuleOrTag(kind, id); !ok {
				for _, spelled := range g.sec.IgnoreOnly[id] {
					facts = append(facts, unmapped(g.from+".ignore_only."+id+" "+spelled, "unknown "+string(kind)+" rule or category in "+Ruleset))
				}
				continue
			}
			for _, spelled := range g.sec.IgnoreOnly[id] {
				if p, err := cleanRelUnder(spelled, "the configuration's directory"); err == nil && !inAnyModule(p) {
					facts = append(facts, unmapped(g.from+".ignore_only."+id+" "+spelled, "lies outside all declared modules"))
				}
			}
		}
	}
	return facts
}

func setParam(params *map[string]map[string]config.ParamValue, sel, paramName string, pv config.ParamValue) {
	if *params == nil {
		*params = make(map[string]map[string]config.ParamValue)
	}
	if (*params)[sel] == nil {
		(*params)[sel] = make(map[string]config.ParamValue)
	}
	(*params)[sel][paramName] = pv
}

func validateBufOptionBools(g kindGovernance) error {
	if g.sec == nil {
		return nil
	}
	boolOpts := []string{
		"rpc_allow_same_request_response",
		"rpc_allow_google_protobuf_empty_requests",
		"rpc_allow_google_protobuf_empty_responses",
		"allow_comment_ignores",
		"disallow_comment_ignores",
		"ignore_unstable_packages",
	}
	for _, opt := range boolOpts {
		v, has := g.sec.Options[opt]
		if !has || v == "" {
			continue
		}
		if !isYAML11True(v) && !isYAML11False(v) {
			return fmt.Errorf("%w: %s.%s: invalid boolean value %q", ErrInvalidBuf, g.from, opt, v)
		}
	}
	return nil
}

func translateUseAndOptions(g kindGovernance, reportFacts bool) (enable []string, exclude []string, params map[string]map[string]config.ParamValue, disallowComments bool, facts []Fact, err error) {
	if err := validateBufOptionBools(g); err != nil {
		return nil, nil, nil, false, nil, err
	}
	note := func(f Fact) {
		if reportFacts {
			facts = append(facts, f)
		}
	}

	var use, except []string
	if g.sec != nil {
		use, except = g.sec.Use, g.sec.Except
	}
	if len(use) == 0 {
		def := bufDefaultCategory(g.kind, g.version)
		qName, _ := qualifiedRuleOrTag(g.kind, def)
		why := "no use"
		if g.sec == nil {
			why = "no " + string(g.kind) + " section"
		}
		note(mapped(g.from, string(g.kind)+".enable: ["+qName+"] (Buf default, "+why+")"))
		enable = []string{qName}
	} else {
		for _, s := range use {
			qName, ok := qualifiedRuleOrTag(g.kind, s)
			if !ok {
				note(unmapped(g.from+".use "+s, "unknown "+string(g.kind)+" rule or category in "+Ruleset))
				continue
			}
			enable = append(enable, qName)
			note(mapped(g.from+".use "+s, string(g.kind)+".enable: "+qName+defaultNote(s)))
		}
	}
	for _, s := range except {
		qName, ok := qualifiedRuleOrTag(g.kind, s)
		if !ok {
			note(unmapped(g.from+".except "+s, "unknown "+string(g.kind)+" rule or category in "+Ruleset))
			continue
		}
		exclude = append(exclude, qName)
		note(mapped(g.from+".except "+s, string(g.kind)+".exclude: "+qName+defaultNote(s)))
	}

	slices.Sort(enable)
	enable = slices.Compact(enable)
	slices.Sort(exclude)
	exclude = slices.Compact(exclude)

	if g.sec == nil {
		if g.kind == check.KindLint && isBufV1Family(g.version) {
			note(mapped(g.from, "suppression comments left untouched (v1 default without allow_comment_ignores)"))
		}
		return enable, exclude, nil, false, facts, nil
	}

	optKey := func(k string) string { return g.from + "." + k + " " + g.sec.Options[k] }

	switch g.kind {
	case check.KindLint:
		if v, has := g.sec.Options["enum_zero_value_suffix"]; has {
			if v == "" || v == "_UNSPECIFIED" {
				note(mapped(optKey("enum_zero_value_suffix"), "buf:ENUM_ZERO_VALUE_SUFFIX default suffix _UNSPECIFIED"))
			} else {
				setParam(&params, "buf:ENUM_ZERO_VALUE_SUFFIX", "suffix", config.ParamValue{Kind: config.ParamString, Str: v})
				note(mapped(optKey("enum_zero_value_suffix"), "lint.params.buf:ENUM_ZERO_VALUE_SUFFIX.suffix: "+v))
			}
		}
		if v, has := g.sec.Options["service_suffix"]; has {
			if v == "" || v == "Service" {
				note(mapped(optKey("service_suffix"), "buf:SERVICE_SUFFIX default suffix Service"))
			} else {
				setParam(&params, "buf:SERVICE_SUFFIX", "suffix", config.ParamValue{Kind: config.ParamString, Str: v})
				note(mapped(optKey("service_suffix"), "lint.params.buf:SERVICE_SUFFIX.suffix: "+v))
			}
		}
		if v, has := g.sec.Options["rpc_allow_same_request_response"]; has {
			if isYAML11True(v) {
				setParam(&params, "buf:RPC_REQUEST_RESPONSE_UNIQUE", "allow_same", config.ParamValue{Kind: config.ParamBool, Bool: true})
				note(mapped(optKey("rpc_allow_same_request_response"), "lint.params.buf:RPC_REQUEST_RESPONSE_UNIQUE.allow_same: true"))
			} else {
				note(mapped(optKey("rpc_allow_same_request_response"), "buf:RPC_REQUEST_RESPONSE_UNIQUE default allow_same: false"))
			}
		}
		if v, has := g.sec.Options["rpc_allow_google_protobuf_empty_requests"]; has {
			if isYAML11True(v) {
				setParam(&params, "buf:RPC_REQUEST_STANDARD_NAME", "allow_empty", config.ParamValue{Kind: config.ParamBool, Bool: true})
				setParam(&params, "buf:RPC_REQUEST_RESPONSE_UNIQUE", "allow_empty_requests", config.ParamValue{Kind: config.ParamBool, Bool: true})
				note(mapped(optKey("rpc_allow_google_protobuf_empty_requests"), "lint.params.{buf:RPC_REQUEST_STANDARD_NAME.allow_empty, buf:RPC_REQUEST_RESPONSE_UNIQUE.allow_empty_requests}: true"))
			} else {
				note(mapped(optKey("rpc_allow_google_protobuf_empty_requests"), "default false"))
			}
		}
		if v, has := g.sec.Options["rpc_allow_google_protobuf_empty_responses"]; has {
			if isYAML11True(v) {
				setParam(&params, "buf:RPC_RESPONSE_STANDARD_NAME", "allow_empty", config.ParamValue{Kind: config.ParamBool, Bool: true})
				setParam(&params, "buf:RPC_REQUEST_RESPONSE_UNIQUE", "allow_empty_responses", config.ParamValue{Kind: config.ParamBool, Bool: true})
				note(mapped(optKey("rpc_allow_google_protobuf_empty_responses"), "lint.params.{buf:RPC_RESPONSE_STANDARD_NAME.allow_empty, buf:RPC_REQUEST_RESPONSE_UNIQUE.allow_empty_responses}: true"))
			} else {
				note(mapped(optKey("rpc_allow_google_protobuf_empty_responses"), "default false"))
			}
		}

		if isBufV1Family(g.version) {
			if v, has := g.sec.Options["allow_comment_ignores"]; has {
				if isYAML11True(v) {
					note(mapped(optKey("allow_comment_ignores"), "suppression comments enabled and rewritten to pb:ignore"))
				} else {
					disallowComments = true
					note(mapped(optKey("allow_comment_ignores"), "lint.disallow_comment_ignores: true"))
				}
			} else {
				note(mapped(g.from, "suppression comments left untouched (v1 default without allow_comment_ignores)"))
			}
		} else {
			if v, has := g.sec.Options["disallow_comment_ignores"]; has {
				if isYAML11True(v) {
					disallowComments = true
					note(mapped(optKey("disallow_comment_ignores"), "lint.disallow_comment_ignores: true"))
				} else {
					note(mapped(optKey("disallow_comment_ignores"), "suppression comments enabled"))
				}
			}
		}

	case check.KindBreaking:
		if v, has := g.sec.Options["ignore_unstable_packages"]; has {
			if isYAML11True(v) {
				for _, sel := range enable {
					setParam(&params, sel, "ignore_unstable_packages", config.ParamValue{Kind: config.ParamBool, Bool: true})
				}
				if len(enable) > 0 {
					note(mapped(optKey("ignore_unstable_packages"), "breaking.params["+strings.Join(enable, ", ")+"].ignore_unstable_packages: true"))
				} else {
					note(mapped(optKey("ignore_unstable_packages"), "nothing: no breaking rules enabled"))
				}
			} else {
				note(mapped(optKey("ignore_unstable_packages"), "default false"))
			}
		}
	}

	return enable, exclude, params, disallowComments, facts, nil
}

func translateIgnoresForModule(g kindGovernance, d declaredModule) (ignore []config.IgnoreEntry, extraExclude []string, disabled bool, facts []Fact, err error) {
	if g.sec == nil {
		return nil, nil, false, nil, nil
	}
	for _, spelled := range g.sec.Ignore {
		key := g.from + ".ignore " + spelled
		_, at, pErr := placeIgnorePath(g, spelled, key)
		if pErr != nil {
			return nil, nil, false, nil, pErr
		}
		if at == placedModuleRoot {
			facts = append(facts, mapped(key, string(g.kind)+".enable: [] ("+string(g.kind)+" disabled for "+d.dir+")"))
			return nil, nil, true, facts, nil
		}
	}

	for _, spelled := range g.sec.Ignore {
		key := g.from + ".ignore " + spelled
		rel, at, pErr := placeIgnorePath(g, spelled, key)
		if pErr != nil {
			return nil, nil, false, nil, pErr
		}
		if at != placedWithin {
			continue
		}
		pat := bufSubpathGlob(rel)
		if _, gErr := glob.Compile(pat); gErr != nil {
			return nil, nil, false, nil, fmt.Errorf("%s: %w", key, gErr)
		}
		ignore = append(ignore, config.IgnoreEntry{Paths: []string{pat}})
		facts = append(facts, mapped(key, string(g.kind)+".ignore: ["+pat+"]"))
	}

	var byRulePaths map[string][]string
	for _, id := range slices.Sorted(maps.Keys(g.sec.IgnoreOnly)) {
		qSel, ok := qualifiedRuleOrTag(g.kind, id)
		bare := strings.TrimPrefix(qSel, rulesetAlias+":")
		isSingleRule := false
		if ok {
			_, isSingleRule = rulesetRules[bare]
		}
		for _, spelled := range g.sec.IgnoreOnly[id] {
			key := g.from + ".ignore_only." + id + " " + spelled
			if !ok {
				if g.own {
					facts = append(facts, unmapped(key, "unknown "+string(g.kind)+" rule or category in "+Ruleset))
				}
				continue
			}
			rel, at, pErr := placeIgnorePath(g, spelled, key)
			if pErr != nil {
				return nil, nil, false, nil, pErr
			}
			if at == placedElsewhere {
				continue
			}
			if at == placedModuleRoot {
				// Module-wide ignore_only: for a TargetSet rule, `exclude` suppresses it across the module;
				// for tags containing TargetSet rules, add those TargetSet rules to `exclude` AND emit `"**"`.
				if isSingleRule && targetSetRule(bare) {
					extraExclude = append(extraExclude, qSel)
					facts = append(facts, mapped(key, string(g.kind)+".exclude: "+qSel))
					continue
				}
				if !isSingleRule {
					for _, taggedID := range rulesetTagged[g.kind][bare] {
						if targetSetRule(taggedID) {
							extraExclude = append(extraExclude, rulesetAlias+":"+taggedID)
						}
					}
				}
				if byRulePaths == nil {
					byRulePaths = make(map[string][]string)
				}
				if !slices.Contains(byRulePaths[qSel], "**") {
					byRulePaths[qSel] = append(byRulePaths[qSel], "**")
				}
				facts = append(facts, mapped(key, string(g.kind)+".ignore: {paths: [**], rules: ["+qSel+"]}"))
				continue
			}

			// Subpath ignore_only (`at == placedWithin`): `TargetSet` rules carry no single file path.
			if isSingleRule && targetSetRule(bare) {
				facts = append(facts, unmapped(key, qSel+" targets the whole schema set (no per-file path): exclude the rule or ignore at the module root"))
				continue
			}
			if !isSingleRule {
				var setRulesInTag []string
				for _, taggedID := range rulesetTagged[g.kind][bare] {
					if targetSetRule(taggedID) {
						setRulesInTag = append(setRulesInTag, rulesetAlias+":"+taggedID)
					}
				}
				if len(setRulesInTag) > 0 {
					facts = append(facts, unmapped(key, qSel+" includes set-targeted rule(s) "+strings.Join(setRulesInTag, ", ")+" whose findings carry no file path"))
				}
			}
			pat := bufSubpathGlob(rel)
			if _, gErr := glob.Compile(pat); gErr != nil {
				return nil, nil, false, nil, fmt.Errorf("%s: %w", key, gErr)
			}
			if byRulePaths == nil {
				byRulePaths = make(map[string][]string)
			}
			if !slices.Contains(byRulePaths[qSel], pat) {
				byRulePaths[qSel] = append(byRulePaths[qSel], pat)
			}
			facts = append(facts, mapped(key, string(g.kind)+".ignore: {paths: ["+pat+"], rules: ["+qSel+"]}"))
		}
	}
	for _, qSel := range slices.Sorted(maps.Keys(byRulePaths)) {
		paths := slices.Clone(byRulePaths[qSel])
		slices.Sort(paths)
		ignore = append(ignore, config.IgnoreEntry{
			Paths: paths,
			Rules: []string{qSel},
		})
	}
	return ignore, extraExclude, false, facts, nil
}

// resolveRules populates `Lint` and `Breaking` on every declared module's `config.Manifest` in `l`,
// importing `github.com/greatliontech/buf-rules` as `buf` and mapping 100% of Buf's rule options
// onto typed rule `params` (`REQ-mig-rules-and-comments`).
func resolveRules(src *bufSource, l *migLayout) ([]Fact, error) {
	decls, err := src.declarations()
	if err != nil {
		return nil, err
	}

	top := make(map[check.Kind]kindGovernance, 2)
	topFacts := make(map[check.Kind][]Fact, 2)
	topUsed := make(map[check.Kind]bool, 2)
	var sharedFacts, ownFacts []Fact

	if src.Work == nil && src.File != nil {
		for _, kind := range allCheckKinds {
			g := kindGovernance{
				kind:    kind,
				sec:     sectionOfKind(src.File, kind),
				from:    BufFileName + "." + string(kind),
				version: src.File.Version,
				dir:     ".",
			}
			top[kind] = g
			_, _, _, _, fs, tErr := translateUseAndOptions(g, true)
			if tErr != nil {
				return nil, tErr
			}
			topFacts[kind] = fs
		}
		if src.File.Version == "v2" {
			sharedFacts = append(sharedFacts, sharedUnclaimedIgnoreFacts(top, decls)...)
		} else {
			for _, kind := range allCheckKinds {
				g := top[kind]
				if g.sec == nil {
					continue
				}
				for _, id := range slices.Sorted(maps.Keys(g.sec.IgnoreOnly)) {
					if _, ok := qualifiedRuleOrTag(kind, id); !ok {
						for _, spelled := range g.sec.IgnoreOnly[id] {
							sharedFacts = append(sharedFacts, unmapped(g.from+".ignore_only."+id+" "+spelled, "unknown "+string(kind)+" rule or category in "+Ruleset))
						}
					}
				}
			}
		}
	} else if src.Work != nil && src.File != nil && src.Members["."] != src.File {
		for _, kind := range allCheckKinds {
			if sectionOfKind(src.File, kind) != nil {
				sharedFacts = append(sharedFacts, mapped(BufFileName+"."+string(kind), "nothing: beside "+BufWorkFileName+", Buf reads each workspace directory's own buf.yaml"))
			}
		}
	}

	l.HonorsComments = make(map[string]bool, len(decls))
	rsImport := []config.RulesetImport{{
		Path:    Ruleset,
		Version: l.RulesetVersion,
		Alias:   rulesetAlias,
	}}

	for _, d := range decls {
		rootedDir := src.Rooted(d.dir)
		manifest := l.manifestFor(rootedDir)

		for _, kind := range allCheckKinds {
			g := governanceForModule(d, kind, top, src.Work != nil)
			enable, exclude, params, disallowComments, selFacts, tErr := translateUseAndOptions(g, g.own)
			if tErr != nil {
				return nil, tErr
			}
			ignore, extraExclude, disabled, igFacts, iErr := translateIgnoresForModule(g, d)
			if iErr != nil {
				return nil, iErr
			}
			ownFacts = append(ownFacts, igFacts...)

			if kind == check.KindLint && honorsComments(g.version, g.sec) {
				l.HonorsComments[rootedDir] = true
			}

			if disabled {
				if kind == check.KindLint {
					manifest.Lint = &config.LintConfig{
						Enable:                 []string{},
						HasEnable:              true,
						DisallowCommentIgnores: disallowComments,
					}
				} else {
					manifest.Breaking = &config.BreakingConfig{
						Enable:    []string{},
						HasEnable: true,
					}
				}
				continue
			}

			if g.own {
				ownFacts = append(ownFacts, selFacts...)
			} else {
				topUsed[kind] = true
			}

			exclude = append(exclude, extraExclude...)
			slices.Sort(exclude)
			exclude = slices.Compact(exclude)
			if len(exclude) == 0 {
				exclude = nil
			}

			hasRuleScopedIgnore := false
			for _, ig := range ignore {
				if len(ig.Rules) > 0 {
					hasRuleScopedIgnore = true
					break
				}
			}
			needsRuleset := len(enable) > 0 || len(exclude) > 0 || len(params) > 0 || hasRuleScopedIgnore
			var rulesets []config.RulesetImport
			if needsRuleset && l.RulesetVersion != "" {
				rulesets = slices.Clone(rsImport)
			} else if needsRuleset && l.RulesetVersion == "" {
				// `Ruleset` version discovery failed and was already recorded as an unmapped fact;
				// omit unresolvable `buf:` references so the written manifest remains schema-valid for `tidy`.
				enable = []string{}
				exclude = nil
				params = nil
				kept := ignore[:0]
				for _, ig := range ignore {
					if len(ig.Rules) == 0 {
						kept = append(kept, ig)
					}
				}
				if len(kept) == 0 {
					ignore = nil
				} else {
					ignore = kept
				}
			}

			if kind == check.KindLint {
				manifest.Lint = &config.LintConfig{
					Rulesets:               rulesets,
					Enable:                 enable,
					HasEnable:              true,
					Exclude:                exclude,
					Params:                 params,
					Ignore:                 ignore,
					DisallowCommentIgnores: disallowComments,
				}
			} else {
				manifest.Breaking = &config.BreakingConfig{
					Rulesets:  rulesets,
					Enable:    enable,
					HasEnable: true,
					Exclude:   exclude,
					Params:    params,
					Ignore:    ignore,
				}
			}
		}
	}

	var facts []Fact
	for _, kind := range allCheckKinds {
		if topUsed[kind] {
			facts = append(facts, topFacts[kind]...)
		}
	}
	facts = append(facts, sharedFacts...)
	facts = append(facts, ownFacts...)
	return facts, nil
}

// --- Inline Comment Suppression Rewriting (`REQ-mig-rules-and-comments`) ---

const (
	bufLintIgnoreForm     = "buf:lint:ignore"
	bufBreakingIgnoreForm = "buf:breaking:ignore"
	pbIgnoreForm          = "pb:ignore"
)

// commentRewrite summarizes the deterministic rewrite of a `.proto` file's Buf suppression comments.
type commentRewrite struct {
	Text      []byte
	Rewritten int
	Displaced []int // 1-based lines of rewritten directives in displaced comment positions
	Block     []int // 1-based lines of `/* buf:lint:ignore ... */` block comments
	Unplaced  []int // 1-based lines of directives naming `package` or `set` rules
	Unknown   []int // 1-based lines of directives naming rules absent from `buf-rules`
	Inert     int   // count of trailing/orphaned/breaking directives Buf itself never honored
}

// rewriteComments rewrites Buf-honored `// buf:lint:ignore <ID>` leading comments in `src`
// to `// pb:ignore buf:<ID>` (`DEFAULT` -> `buf:STANDARD`) using `check.ScanProtoLines`
// (`REQ-mig-rules-and-comments`).
func rewriteComments(src []byte) commentRewrite {
	scanned := check.ScanProtoLines(src)
	firstCode := -1
	for k, ln := range scanned {
		if ln.Code {
			firstCode = k
			break
		}
	}

	var out bytes.Buffer
	out.Grow(len(src))
	var res commentRewrite
	prev := 0

	i := 0
	for i < len(scanned) {
		ln := scanned[i]
		if ln.Code || ln.Blank {
			if ln.Comment >= 0 {
				if _, _, ok := parseIgnoreDirective(src[ln.Comment:ln.End], bufLintIgnoreForm); ok {
					res.Inert++
				}
			}
			res.Inert += countBreakingDirectives(src, ln)
			i++
			continue
		}

		// Run of comment-only lines; Buf honors it as a leading comment block iff `scanned[j].Code` follows directly.
		j := i
		for j < len(scanned) && !scanned[j].Code && !scanned[j].Blank {
			j++
		}
		leading := j < len(scanned) && scanned[j].Code
		continued := leading && i > 0 && scanned[i-1].Code && !lineEndsStatement(src, scanned[i-1])
		nothing := leading && lineDeclaresNoEntity(src, scanned[j])
		atFirstCode := leading && j == firstCode

		for k := i; k < j; k++ {
			cl := scanned[k]
			res.Inert += countBreakingDirectives(src, cl)
			if hasBlockDirective(src, cl) {
				if leading {
					res.Block = append(res.Block, k+1)
				} else {
					res.Inert++
				}
			}
			if cl.Comment < 0 {
				continue
			}
			lead, id, ok := parseIgnoreDirective(src[cl.Comment:cl.End], bufLintIgnoreForm)
			if !ok {
				continue
			}
			if !leading || id == "" {
				res.Inert++
				continue
			}

			at := cl.Comment + 2 + lead
			afterForm := string(src[at+len(bufLintIgnoreForm)+1 : cl.End])
			rawIDs, trailingSuffix := parseBufIgnoreIDList(afterForm)

			allKnown := len(rawIDs) > 0
			qIDs := make([]string, 0, len(rawIDs))
			for _, rid := range rawIDs {
				if rid == "" {
					allKnown = false
					break
				}
				qID, known := qualifiedRuleOrTag(check.KindLint, rid)
				if !known {
					allKnown = false
					break
				}
				qIDs = append(qIDs, qID)
			}
			if !allKnown {
				res.Unknown = append(res.Unknown, k+1)
				continue
			}

			hasUnplaced := false
			hasDisplaced := false
			for _, qID := range qIDs {
				res.Rewritten++
				bare := strings.TrimPrefix(qID, rulesetAlias+":")
				displaced := continued
				switch {
				case positionless(bare):
					hasUnplaced = true
					displaced = false
				case fileRule(bare):
					displaced = displaced || !atFirstCode
				default:
					displaced = displaced || nothing
				}
				if displaced {
					hasDisplaced = true
				}
			}
			if hasUnplaced {
				res.Unplaced = append(res.Unplaced, k+1)
			}
			if hasDisplaced {
				res.Displaced = append(res.Displaced, k+1)
			}

			if len(qIDs) == 1 {
				out.Write(src[prev:at])
				out.WriteString(pbIgnoreForm + " " + qIDs[0] + trailingSuffix)
				prev = cl.End
			} else {
				linePrefix := string(src[cl.Start:at])
				lineEnding := "\n"
				if cl.End < len(src) && src[cl.End] == '\r' {
					lineEnding = "\r\n"
				}
				out.Write(src[prev:cl.Start])
				for idx, qID := range qIDs {
					if idx > 0 {
						out.WriteString(lineEnding)
					}
					out.WriteString(linePrefix + pbIgnoreForm + " " + qID)
					if idx == len(qIDs)-1 {
						out.WriteString(trailingSuffix)
					}
				}
				prev = cl.End
			}
		}
		i = j
	}
	out.Write(src[prev:])
	res.Text = out.Bytes()
	return res
}

func parseBufIgnoreIDList(afterForm string) (ids []string, trailing string) {
	pos := 0
	for {
		start := pos
		for pos < len(afterForm) {
			c := afterForm[pos]
			if c == ',' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				break
			}
			r, width := utf8.DecodeRuneInString(afterForm[pos:])
			if unicode.IsSpace(r) {
				break
			}
			pos += width
		}
		ids = append(ids, afterForm[start:pos])
		ws := pos
		for ws < len(afterForm) && (afterForm[ws] == ' ' || afterForm[ws] == '\t') {
			ws++
		}
		if ws < len(afterForm) && afterForm[ws] == ',' {
			pos = ws + 1
			for pos < len(afterForm) && (afterForm[pos] == ' ' || afterForm[pos] == '\t') {
				pos++
			}
			continue
		}
		return ids, afterForm[pos:]
	}
}

func hasBlockDirective(src []byte, ln check.ProtoLine) bool {
	for _, seg := range ln.Blocks {
		text := bytes.Trim(src[seg.Start:seg.End], " \t\r")
		if bytes.HasPrefix(text, []byte(bufLintIgnoreForm+" ")) || bytes.HasPrefix(text, []byte(bufLintIgnoreForm+"\t")) {
			return true
		}
	}
	return false
}

func parseIgnoreDirective(comment []byte, form string) (lead int, id string, ok bool) {
	text := comment[2:]
	for lead < len(text) && (text[lead] == ' ' || text[lead] == '\t') {
		lead++
	}
	rest := text[lead:]
	if !bytes.HasPrefix(rest, []byte(form)) || len(rest) == len(form) {
		return 0, "", false
	}
	if r, _ := utf8.DecodeRune(rest[len(form):]); !unicode.IsSpace(r) {
		return 0, "", false
	}
	fields := bytes.Fields(rest[len(form):])
	if len(fields) == 0 {
		return 0, "", false
	}
	if rest[len(form)] != ' ' || !bytes.HasPrefix(rest[len(form)+1:], fields[0]) {
		return lead, "", true
	}
	return lead, string(fields[0]), true
}

func lineDeclaresNoEntity(src []byte, ln check.ProtoLine) bool {
	if ln.First < 0 {
		return false
	}
	code := src[ln.First:ln.End]
	if bytes.HasPrefix(code, []byte("}")) {
		return true
	}
	for _, word := range []string{"option", "reserved", "extensions", "import", "package", "syntax", "edition"} {
		if !bytes.HasPrefix(code, []byte(word)) {
			continue
		}
		if len(code) == len(word) {
			return true
		}
		switch code[len(word)] {
		case ' ', '\t', '(', '/':
			return true
		}
	}
	return false
}

func lineEndsStatement(src []byte, ln check.ProtoLine) bool {
	code := src[ln.Start:ln.End]
	if ln.Comment >= 0 {
		code = src[ln.Start:ln.Comment]
	}
	code = bytes.TrimRight(code, " \t\r")
	if len(code) == 0 {
		return true
	}
	switch code[len(code)-1] {
	case ';', '{', '}':
		return true
	}
	return false
}

func countBreakingDirectives(src []byte, ln check.ProtoLine) int {
	if ln.Comment < 0 {
		return 0
	}
	if _, _, ok := parseIgnoreDirective(src[ln.Comment:ln.End], bufBreakingIgnoreForm); ok {
		return 1
	}
	return 0
}
