package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
	"github.com/greatliontech/provenance"
)

// FuncParamDef is a parsed parameter of a ruleset helper function.
type FuncParamDef struct {
	Name       string
	ParsedType CELType
}

// ScopeFunction is a parsed helper function inside a `RulesetScope`.
type ScopeFunction struct {
	Name          string
	File          string
	Params        []FuncParamDef
	ParsedReturns CELType
	CEL           string
}

// RuleParamDef is a parsed typed parameter definition with default on a rule (`REQ-rule-params-and-fixes`).
type RuleParamDef struct {
	Name       string
	ParsedType CELType
	Default    config.ParamValue
}

// RulesetScope holds all helper functions and imported ruleset scopes shared across one ruleset's `*.rules.yaml` files.
type RulesetScope struct {
	Label     string
	Functions []ScopeFunction
	Imported  map[string]*RulesetScope // alias -> imported scope
}

// RuleDefinition is a parsed, ruleset-scoped rule before manifest selection and parameter overrides.
type RuleDefinition struct {
	CELEnv    int
	ID        string
	Kind      Kind
	Target    Target
	Severity  Severity
	Tags      []string
	ParamDefs []RuleParamDef
	CEL       string
	Message   config.RuleMessage
	Fix       *config.RuleFixSpec
	File      string
	Scope     *RulesetScope
}

// Ruleset holds all rules and helper functions loaded from one external or local ruleset (`REQ-rule-ruleset-loading`).
type Ruleset struct {
	Identity string // canonical identity key (`<module>@<version>` or `dir:<absPath>`)
	Label    string
	Scope    *RulesetScope
	Rules    []RuleDefinition
}

// ImportedRuleset binds a `Ruleset` under a caller-chosen alias (`<alias>:<ID>`).
type ImportedRuleset struct {
	Alias   string
	Ruleset *Ruleset
}

// ResolvedRule is an enabled rule after applying `enable`/`exclude`, `severity` overrides, and `params` overrides.
type ResolvedRule struct {
	Alias string // empty only for unaliased local rules in `pb test`
	RuleDefinition
	ParamValues map[string]any // param name -> validated native CEL value
}

// QualifiedID returns `<alias>:<ID>` (or bare `<ID>` when `Alias == ""`).
func (r *ResolvedRule) QualifiedID() string {
	if r.Alias == "" {
		return r.ID
	}
	return r.Alias + ":" + r.ID
}

// BuildRulesetFromFiles parses and validates all `*.rules.yaml` files in `ruleFiles` in lexical
// forward-slash path order (`REQ-rule-ruleset-loading`), rejecting duplicate function names,
// duplicate rule IDs, rule-ID-vs-tag collisions, reserved import aliases, and ill-typed defaults.
func BuildRulesetFromFiles(
	identity, label string,
	ruleFiles map[string][]byte,
	resolveImport func(imp config.RulesetImport, fromFile string) (*RulesetScope, error),
) (*Ruleset, error) {
	paths := make([]string, 0, len(ruleFiles))
	for p := range ruleFiles {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	scope := &RulesetScope{
		Label:    label,
		Imported: make(map[string]*RulesetScope),
	}
	seenFn := make(map[string]string)     // fnName -> declaring file
	seenRuleID := make(map[string]string) // ruleID -> declaring file
	seenTag := make(map[string]string)    // tag -> first file
	impOrigins := make(map[string]string) // alias -> canonical import spec string
	var allRules []RuleDefinition

	for _, relPath := range paths {
		rf, err := config.ParseRuleFile(ruleFiles[relPath])
		if err != nil {
			return nil, fmt.Errorf("%w: %s (%s): %w", ErrRuleset, label, relPath, err)
		}
		if !ProvidesEnvironment(rf.CELEnv) {
			return nil, fmt.Errorf("%w: %s (%s): unsupported celEnv %d", ErrRuleset, label, relPath, rf.CELEnv)
		}

		for _, imp := range rf.Imports {
			if IsReservedAlias(imp.Alias) {
				return nil, fmt.Errorf("%w: %s (%s): import alias %q is a reserved celEnv: 1 binding name",
					ErrRuleset, label, relPath, imp.Alias)
			}
			if resolveImport == nil {
				return nil, fmt.Errorf("%w: %s (%s): ruleset import %q (%s) cannot be resolved without an import resolver",
					ErrRuleset, label, relPath, imp.Alias, imp.Path)
			}
			impScope, rErr := resolveImport(imp, relPath)
			if rErr != nil {
				return nil, rErr
			}
			specKey := imp.Path + "@" + imp.Version
			if prevKey, exists := impOrigins[imp.Alias]; exists {
				if prevKey != specKey || scope.Imported[imp.Alias] != impScope {
					return nil, fmt.Errorf("%w: %s (%s): conflicting imports share alias %q (%s vs %s)",
						ErrRuleset, label, relPath, imp.Alias, prevKey, specKey)
				}
			} else {
				impOrigins[imp.Alias] = specKey
				scope.Imported[imp.Alias] = impScope
			}
		}

		for _, fn := range rf.Functions {
			if prevFile, dup := seenFn[fn.Name]; dup {
				return nil, fmt.Errorf("%w: %s: duplicate function %q across %s and %s",
					ErrRuleset, label, fn.Name, prevFile, relPath)
			}
			seenFn[fn.Name] = relPath

			params := make([]FuncParamDef, len(fn.Params))
			for i, p := range fn.Params {
				pt, tErr := ParseCELType(p.Type)
				if tErr != nil {
					return nil, fmt.Errorf("%w: %s (%s): function %s param %s: %v",
						ErrRuleset, label, relPath, fn.Name, p.Name, tErr)
				}
				params[i] = FuncParamDef{Name: p.Name, ParsedType: pt}
			}
			ret, rErr := ParseCELType(fn.Returns)
			if rErr != nil {
				return nil, fmt.Errorf("%w: %s (%s): function %s return type: %v",
					ErrRuleset, label, relPath, fn.Name, rErr)
			}
			scope.Functions = append(scope.Functions, ScopeFunction{
				Name:          fn.Name,
				File:          relPath,
				Params:        params,
				ParsedReturns: ret,
				CEL:           fn.CEL,
			})
		}

		for _, rs := range rf.Rules {
			if prevFile, dup := seenRuleID[rs.ID]; dup {
				return nil, fmt.Errorf("%w: %s: duplicate rule ID %q across %s and %s",
					ErrRuleset, label, rs.ID, prevFile, relPath)
			}
			if tagFile, col := seenTag[rs.ID]; col {
				return nil, fmt.Errorf("%w: %s: rule ID %q (%s) collides with tag %q (%s)",
					ErrRuleset, label, rs.ID, relPath, rs.ID, tagFile)
			}
			seenRuleID[rs.ID] = relPath
			for _, tg := range rs.Tags {
				if idFile, col := seenRuleID[tg]; col {
					return nil, fmt.Errorf("%w: %s: tag %q (%s) collides with rule ID %q (%s)",
						ErrRuleset, label, tg, relPath, tg, idFile)
				}
				if _, ok := seenTag[tg]; !ok {
					seenTag[tg] = relPath
				}
			}

			kind, ok := ParseKind(rs.Kind)
			if !ok {
				return nil, fmt.Errorf("%w: %s (%s): rule %s: invalid kind %q", ErrRuleset, label, relPath, rs.ID, rs.Kind)
			}
			target, ok := ParseTarget(rs.Target)
			if !ok {
				return nil, fmt.Errorf("%w: %s (%s): rule %s: invalid target %q", ErrRuleset, label, relPath, rs.ID, rs.Target)
			}
			sev, ok := ParseSeverity(rs.Severity)
			if !ok {
				return nil, fmt.Errorf("%w: %s (%s): rule %s: invalid severity %q", ErrRuleset, label, relPath, rs.ID, rs.Severity)
			}

			pdefs := make([]RuleParamDef, len(rs.Params))
			for i, p := range rs.Params {
				pt, tErr := ParseCELType(p.Type)
				if tErr != nil {
					return nil, fmt.Errorf("%w: %s (%s): rule %s param %s: %v",
						ErrRuleset, label, relPath, rs.ID, p.Name, tErr)
				}
				if _, vErr := ParamValueToCEL(pt, p.Default); vErr != nil {
					return nil, fmt.Errorf("%w: %s (%s): rule %s param %s default: %v",
						ErrRuleset, label, relPath, rs.ID, p.Name, vErr)
				}
				pdefs[i] = RuleParamDef{Name: p.Name, ParsedType: pt, Default: p.Default}
			}

			allRules = append(allRules, RuleDefinition{
				CELEnv:    rf.CELEnv,
				ID:        rs.ID,
				Kind:      kind,
				Target:    target,
				Severity:  sev,
				Tags:      slices.Clone(rs.Tags),
				ParamDefs: pdefs,
				CEL:       rs.CEL,
				Message:   rs.Message,
				Fix:       rs.Fix,
				File:      relPath,
				Scope:     scope,
			})
		}
	}

	return &Ruleset{
		Identity: identity,
		Label:    label,
		Scope:    scope,
		Rules:    allRules,
	}, nil
}

// RulesetLoadOptions configures loading of external and local rulesets (`REQ-rule-ruleset-loading`).
type RulesetLoadOptions struct {
	World                *schema.World
	BaseDir              string // base directory for relative local ruleset paths (`./rules`, `../rules`)
	TrustOverride        *config.TrustConfig
	ReplacementsOverride map[string]mod.ResolvedReplace
	Overlay              *schema.Overlay
	Cache                *fetch.Cache
	Client               *fetch.Client
	ClientOptions        *fetch.ClientOptions
	TrustedRoot          *provenance.TrustedRoot
	Locked               bool
	OfflineOnly          bool
	UpdateLock           bool // when true (and !Locked && !OfflineOnly), persists newly resolved ruleset pins into LockPath
}

func overridesFromManifest(cfg *config.Manifest, cfgDir string) (*config.TrustConfig, map[string]mod.ResolvedReplace, error) {
	if cfg == nil {
		return nil, nil, nil
	}
	var reps map[string]mod.ResolvedReplace
	if len(cfg.Replace) > 0 {
		var err error
		reps, err = mod.ComposeReplacements(cfgDir, nil, []config.MemberManifest{{UseDir: ".", Manifest: cfg}})
		if err != nil {
			return nil, nil, err
		}
	}
	return cfg.Trust, reps, nil
}

// LoadRulesets loads `imports` (and their transitive `*.rules.yaml` `imports`), enforcing cycle
// rejection, `replace` directives, module cache + `provenance` verification, and `pb.lock`
// `rulesets` pinning without modifying `.proto` MVS `BuildList` (`REQ-rule-ruleset-loading`).
func LoadRulesets(ctx context.Context, opts RulesetLoadOptions, imports []config.RulesetImport) ([]*ImportedRuleset, []config.ModulePin, error) {
	if len(imports) == 0 {
		return nil, nil, nil
	}

	seenTopAlias := make(map[string]bool, len(imports))
	for _, imp := range imports {
		if IsReservedAlias(imp.Alias) {
			return nil, nil, fmt.Errorf("%w: ruleset alias %q is a reserved celEnv: 1 binding name", ErrConfig, imp.Alias)
		}
		if seenTopAlias[imp.Alias] {
			return nil, nil, fmt.Errorf("%w: duplicate ruleset alias %q", ErrConfig, imp.Alias)
		}
		seenTopAlias[imp.Alias] = true
	}

	var (
		replacements   map[string]mod.ResolvedReplace
		effectiveTrust *config.TrustConfig
		lockPath       string
		existingLock   *config.LockFile
		overlay        = opts.Overlay
	)
	if opts.World != nil {
		replacements = opts.World.Replacements
		effectiveTrust = opts.World.EffectiveTrust
		lockPath = opts.World.LockPath
		existingLock = opts.World.Lock
	}
	if opts.TrustOverride != nil {
		effectiveTrust = opts.TrustOverride
	}
	if len(opts.ReplacementsOverride) > 0 {
		merged := make(map[string]mod.ResolvedReplace, len(replacements)+len(opts.ReplacementsOverride))
		for k, v := range replacements {
			merged[k] = v
		}
		for k, v := range opts.ReplacementsOverride {
			merged[k] = v
		}
		replacements = merged
	}

	lockPinsByKey := make(map[string]config.ModulePin)
	if existingLock != nil {
		for _, p := range existingLock.Rulesets {
			lockPinsByKey[p.Path+"@"+p.Version] = p
		}
	} else if lockPath != "" {
		raw, exists, isSym, err := overlay.ReadRegularFile(lockPath)
		if err != nil {
			return nil, nil, fmt.Errorf("reading %s: %w", lockPath, err)
		}
		if isSym {
			return nil, nil, fmt.Errorf("%s must be a regular file, not a symbolic link", lockPath)
		}
		if exists {
			lf, pErr := config.ParseLock(raw)
			if pErr != nil {
				if opts.Locked {
					return nil, nil, fmt.Errorf("%w: %v", fetch.ErrLockedDrift, pErr)
				}
				return nil, nil, pErr
			}
			existingLock = lf
			for _, p := range lf.Rulesets {
				lockPinsByKey[p.Path+"@"+p.Version] = p
			}
		} else if opts.Locked {
			return nil, nil, fmt.Errorf("%w: %s does not exist (--locked requires an up-to-date lockfile)", fetch.ErrLockedDrift, lockPath)
		}
	}

	cache := opts.Cache
	client := opts.Client
	tr := opts.TrustedRoot
	if tr == nil {
		var err error
		tr, err = fetch.EmbeddedTrustedRoot()
		if err != nil {
			return nil, nil, err
		}
	}

	ensureCache := func() (*fetch.Cache, error) {
		if cache != nil {
			return cache, nil
		}
		defDir, err := config.DefaultCacheDir(runtime.GOOS, os.Getenv)
		if err != nil {
			return nil, err
		}
		c, err := fetch.NewCache(defDir)
		if err != nil {
			return nil, err
		}
		cache = c
		return cache, nil
	}
	ensureClient := func() (*fetch.Client, error) {
		if client != nil {
			return client, nil
		}
		c, err := ensureCache()
		if err != nil {
			return nil, err
		}
		var co fetch.ClientOptions
		if opts.ClientOptions != nil {
			co = *opts.ClientOptions
		}
		co.Cache = c
		if co.TrustedRoot == nil {
			co.TrustedRoot = tr
		}
		if co.TrustConfig == nil {
			co.TrustConfig = effectiveTrust
		}
		if co.Replacements == nil {
			co.Replacements = replacements
		}
		cl, err := fetch.NewClient(co)
		if err != nil {
			return nil, err
		}
		client = cl
		return client, nil
	}

	memo := make(map[string]*Ruleset)
	inProgress := make(map[string]bool)
	var stack []string
	resolvedPins := make(map[string]config.ModulePin)

	var loadOne func(imp config.RulesetImport, currentDir string) (*Ruleset, error)
	loadOne = func(imp config.RulesetImport, currentDir string) (*Ruleset, error) {
		// 1. Local directory path (`./...`, `../...`, or OS root/volume prefix).
		if config.IsLocalOrAbsPath(imp.Path) {
			if currentDir == "" {
				return nil, fmt.Errorf("%w: external ruleset cannot import local filesystem path %q", ErrRuleset, imp.Path)
			}
			absDir := imp.Path
			if !filepath.IsAbs(absDir) {
				absDir = filepath.Join(currentDir, filepath.FromSlash(imp.Path))
			}
			absDir, err := config.EvalExistingPath(absDir)
			if err != nil {
				return nil, fmt.Errorf("%w: local ruleset %q: %w", ErrRuleset, imp.Path, err)
			}
			idKey := "dir:" + absDir
			if hit, ok := memo[idKey]; ok {
				return hit, nil
			}
			if inProgress[idKey] {
				idx := slices.Index(stack, idKey)
				cycle := append(slices.Clone(stack[max(0, idx):]), idKey)
				return nil, fmt.Errorf("%w: cyclic ruleset import chain: %s", ErrRuleset, strings.Join(cycle, " -> "))
			}
			inProgress[idKey] = true
			stack = append(stack, idKey)
			defer func() {
				stack = stack[:len(stack)-1]
				delete(inProgress, idKey)
			}()

			ruleFiles, rootDir, err := readLocalRulesetDir(absDir, overlay)
			if err != nil {
				return nil, fmt.Errorf("%w: local ruleset %s: %w", ErrRuleset, imp.Path, err)
			}
			rs, err := BuildRulesetFromFiles(idKey, imp.Path, ruleFiles, func(sub config.RulesetImport, _ string) (*RulesetScope, error) {
				subRS, sErr := loadOne(sub, rootDir)
				if sErr != nil {
					return nil, sErr
				}
				return subRS.Scope, nil
			})
			if err != nil {
				return nil, err
			}
			memo[idKey] = rs
			return rs, nil
		}

		// 2. Owned workspace `use` module.
		if opts.World != nil {
			for _, src := range opts.World.Sources {
				if src.IsOwned() && src.Module != "" && src.Module == imp.Path {
					idKey := "owned:" + src.Module
					if hit, ok := memo[idKey]; ok {
						return hit, nil
					}
					if inProgress[idKey] {
						idx := slices.Index(stack, idKey)
						cycle := append(slices.Clone(stack[max(0, idx):]), idKey)
						return nil, fmt.Errorf("%w: cyclic ruleset import chain: %s", ErrRuleset, strings.Join(cycle, " -> "))
					}
					inProgress[idKey] = true
					stack = append(stack, idKey)
					defer func() {
						stack = stack[:len(stack)-1]
						delete(inProgress, idKey)
					}()

					rs, err := BuildRulesetFromFiles(idKey, src.Module, src.RuleFiles, func(sub config.RulesetImport, _ string) (*RulesetScope, error) {
						subRS, sErr := loadOne(sub, src.ModuleDir)
						if sErr != nil {
							return nil, sErr
						}
						return subRS.Scope, nil
					})
					if err != nil {
						return nil, err
					}
					memo[idKey] = rs
					return rs, nil
				}
			}
		}

		// 3. Active `replace` directive (`local dir` or `module@version` fork).
		origModPath := imp.Path
		fetchModPath := imp.Path
		fetchVerStr := imp.Version
		if rr, replaced := replacements[imp.Path]; replaced {
			if rr.IsDir() {
				absDir, err := config.EvalExistingPath(rr.AbsDir)
				if err != nil {
					return nil, fmt.Errorf("%w: replace %s => %s: %w", ErrRuleset, imp.Path, rr.RawDir, err)
				}
				idKey := "replace-dir:" + imp.Path + "=>" + absDir
				if hit, ok := memo[idKey]; ok {
					return hit, nil
				}
				if inProgress[idKey] {
					idx := slices.Index(stack, idKey)
					cycle := append(slices.Clone(stack[max(0, idx):]), idKey)
					return nil, fmt.Errorf("%w: cyclic ruleset import chain: %s", ErrRuleset, strings.Join(cycle, " -> "))
				}
				inProgress[idKey] = true
				stack = append(stack, idKey)
				defer func() {
					stack = stack[:len(stack)-1]
					delete(inProgress, idKey)
				}()

				ruleFiles, rootDir, err := readLocalRulesetDir(absDir, overlay)
				if err != nil {
					return nil, fmt.Errorf("%w: replace %s => %s: %w", ErrRuleset, imp.Path, rr.RawDir, err)
				}
				rs, err := BuildRulesetFromFiles(idKey, imp.Path+" => "+rr.RawDir, ruleFiles, func(sub config.RulesetImport, _ string) (*RulesetScope, error) {
					subRS, sErr := loadOne(sub, rootDir)
					if sErr != nil {
						return nil, sErr
					}
					return subRS.Scope, nil
				})
				if err != nil {
					return nil, err
				}
				memo[idKey] = rs
				return rs, nil
			}
			fetchModPath = rr.Module
			fetchVerStr = rr.Version.String()
		}

		// 4. External `path@version` ruleset.
		if fetchVerStr == "" {
			return nil, fmt.Errorf("%w: external ruleset %q requires an explicit version (no workspace member or local replacement matched)", ErrRuleset, imp.Path)
		}
		ver, err := mod.ParseVersion(fetchVerStr)
		if err != nil {
			return nil, fmt.Errorf("%w: ruleset %s@%s: %w", ErrRuleset, fetchModPath, fetchVerStr, err)
		}
		idKey := fetchModPath + "@" + ver.String()
		if hit, ok := memo[idKey]; ok {
			return hit, nil
		}
		if inProgress[idKey] {
			idx := slices.Index(stack, idKey)
			cycle := append(slices.Clone(stack[max(0, idx):]), idKey)
			return nil, fmt.Errorf("%w: cyclic ruleset import chain: %s", ErrRuleset, strings.Join(cycle, " -> "))
		}
		inProgress[idKey] = true
		stack = append(stack, idKey)
		defer func() {
			stack = stack[:len(stack)-1]
			delete(inProgress, idKey)
		}()

		var existingPin *config.ModulePin
		if p, ok := lockPinsByKey[idKey]; ok {
			pCopy := p
			existingPin = &pCopy
		}
		if opts.Locked && existingPin == nil {
			return nil, fmt.Errorf("%w: ruleset %s is missing from pb.lock", fetch.ErrLockedDrift, idKey)
		}

		var art *fetch.FetchedArtifact
		var extractDir string
		var finalPin config.ModulePin
		if opts.OfflineOnly || (opts.Locked && existingPin != nil) {
			if existingPin == nil {
				return nil, fmt.Errorf("%w: ruleset %s is unpinned in offline mode", ErrRuleset, idKey)
			}
			c, cErr := ensureCache()
			if cErr != nil {
				return nil, cErr
			}
			origArg := ""
			if origModPath != fetchModPath {
				origArg = origModPath
			}
			lArt, dir, lErr := c.LoadVerified(ctx, origArg, *existingPin, effectiveTrust, tr, extraOriginalPathsForRuleset(replacements, *existingPin)...)
			if lErr != nil {
				if opts.OfflineOnly && errors.Is(lErr, os.ErrNotExist) {
					return nil, fmt.Errorf("%w: ruleset %s is not cached in offline mode: %w", ErrRuleset, idKey, lErr)
				}
				if !opts.OfflineOnly && errors.Is(lErr, os.ErrNotExist) {
					// Under --locked when cache is cold, fetch from origin/proxy and verify against existingPin.
					cl, clErr := ensureClient()
					if clErr != nil {
						return nil, clErr
					}
					fArt, fDir, fPin, fErr := cl.Fetch(ctx, fetch.FetchRequest{
						ModulePath:         fetchModPath,
						OriginalModulePath: origArg,
						Version:            ver,
						ExistingPin:        existingPin,
					})
					if fErr != nil {
						return nil, fErr
					}
					art = fArt
					extractDir = fDir
					finalPin = fPin
				} else {
					return nil, lErr
				}
			} else {
				art = lArt
				extractDir = dir
				finalPin = *existingPin
			}
		} else {
			cl, clErr := ensureClient()
			if clErr != nil {
				return nil, clErr
			}
			origArg := ""
			if origModPath != fetchModPath {
				origArg = origModPath
			}
			fArt, dir, fPin, fErr := cl.Fetch(ctx, fetch.FetchRequest{
				ModulePath:         fetchModPath,
				OriginalModulePath: origArg,
				Version:            ver,
				ExistingPin:        existingPin,
			})
			if fErr != nil {
				return nil, fErr
			}
			art = fArt
			extractDir = dir
			finalPin = fPin
		}

		resolvedPins[idKey] = finalPin
		artRoot := "."
		if art != nil && art.Root != "" {
			artRoot = art.Root
		}
		ruleFiles, err := readCachedRulesetDir(extractDir, artRoot)
		if err != nil {
			return nil, fmt.Errorf("%w: ruleset %s: %w", ErrRuleset, idKey, err)
		}
		rs, err := BuildRulesetFromFiles(idKey, idKey, ruleFiles, func(sub config.RulesetImport, _ string) (*RulesetScope, error) {
			subRS, sErr := loadOne(sub, "")
			if sErr != nil {
				return nil, sErr
			}
			return subRS.Scope, nil
		})
		if err != nil {
			return nil, err
		}
		memo[idKey] = rs
		return rs, nil
	}

	baseDir := opts.BaseDir
	if baseDir == "" && opts.World != nil {
		baseDir = opts.World.WorkingDir
	}

	imported := make([]*ImportedRuleset, 0, len(imports))
	for _, imp := range imports {
		rs, err := loadOne(imp, baseDir)
		if err != nil {
			return nil, nil, err
		}
		imported = append(imported, &ImportedRuleset{
			Alias:   imp.Alias,
			Ruleset: rs,
		})
	}

	// Collect sorted external ruleset pins resolved during this call (`REQ-rule-ruleset-loading`).
	pins := make([]config.ModulePin, 0, len(resolvedPins))
	for _, p := range resolvedPins {
		pins = append(pins, p)
	}
	sortModulePins(pins)

	if opts.UpdateLock && !opts.Locked && !opts.OfflineOnly && lockPath != "" && len(resolvedPins) > 0 {
		mergedByKey := make(map[string]config.ModulePin, len(lockPinsByKey)+len(resolvedPins))
		for k, v := range lockPinsByKey {
			mergedByKey[k] = v
		}
		for k, v := range resolvedPins {
			mergedByKey[k] = v
		}
		mergedPins := make([]config.ModulePin, 0, len(mergedByKey))
		for _, p := range mergedByKey {
			mergedPins = append(mergedPins, p)
		}
		sortModulePins(mergedPins)

		lf := &config.LockFile{Version: 1}
		if existingLock != nil {
			lf.Modules = existingLock.Modules
			lf.Plugins = existingLock.Plugins
		}
		lf.Rulesets = mergedPins
		raw, err := config.FormatLock(lf)
		if err != nil {
			return nil, nil, err
		}
		if err := writeAtomicLockBytes(lockPath, raw); err != nil {
			return nil, nil, err
		}
		if opts.World != nil {
			opts.World.Lock = lf
		}
	}

	return imported, pins, nil
}

func sortModulePins(pins []config.ModulePin) {
	slices.SortFunc(pins, func(a, b config.ModulePin) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Version, b.Version)
	})
}

func extraOriginalPathsForRuleset(reps map[string]mod.ResolvedReplace, pin config.ModulePin) []string {
	var out []string
	for orig, rr := range reps {
		if !rr.IsDir() && rr.Module == pin.Path && rr.Version.String() == pin.Version {
			out = append(out, orig)
		}
	}
	slices.Sort(out)
	return out
}

// verifyProjectLockedRulesets enforces `--locked` drift checks against the `rulesets` section of
// `pb.lock` across all owned manifests (`lint.rulesets`, `breaking.rulesets`, and local `.rules.yaml`
// `imports`), failing with `fetch.ErrLockedDrift` if any pin is missing, modified, or stale (`REQ-mod-proxy-protocol`).
func verifyProjectLockedRulesets(ctx context.Context, world *schema.World, opts RulesetLoadOptions) error {
	if world == nil || world.Mode == schema.ModeManifestFree || world.LockPath == "" {
		return nil
	}
	raw, exists, isSym, err := opts.Overlay.ReadRegularFile(world.LockPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", world.LockPath, err)
	}
	if isSym {
		return fmt.Errorf("%s must be a regular file, not a symbolic link", world.LockPath)
	}
	if !exists {
		return fmt.Errorf("%w: %s does not exist (--locked requires an up-to-date lockfile)", fetch.ErrLockedDrift, world.LockPath)
	}
	onDiskLock, err := config.ParseLock(raw)
	if err != nil {
		return fmt.Errorf("%w: %v", fetch.ErrLockedDrift, err)
	}

	expectedByKey := make(map[string]config.ModulePin)
	for _, src := range world.Sources {
		if !src.IsOwned() {
			continue
		}
		collectPins := func(imps []config.RulesetImport, baseDir string) error {
			if len(imps) == 0 {
				return nil
			}
			subOpts := opts
			subOpts.World = world
			subOpts.BaseDir = baseDir
			subOpts.Locked = true
			subOpts.UpdateLock = false
			_, pins, lErr := LoadRulesets(ctx, subOpts, imps)
			if lErr != nil {
				return lErr
			}
			for _, p := range pins {
				expectedByKey[p.Path+"@"+p.Version] = p
			}
			return nil
		}
		coveredLocalDirs := make(map[string]bool)
		noteLocalRulesetDirs := func(imps []config.RulesetImport) {
			for _, imp := range imps {
				if !config.IsLocalOrAbsPath(imp.Path) {
					continue
				}
				absDir := imp.Path
				if !filepath.IsAbs(absDir) {
					absDir = filepath.Join(src.ModuleDir, filepath.FromSlash(imp.Path))
				}
				c := filepath.Clean(absDir)
				if eval, eErr := config.EvalExistingPath(c); eErr == nil {
					c = eval
				}
				coveredLocalDirs[c] = true
			}
		}
		if src.Manifest != nil {
			if src.Manifest.Lint != nil {
				noteLocalRulesetDirs(src.Manifest.Lint.Rulesets)
				if err := collectPins(src.Manifest.Lint.Rulesets, src.ModuleDir); err != nil {
					return err
				}
			}
			if src.Manifest.Breaking != nil {
				noteLocalRulesetDirs(src.Manifest.Breaking.Rulesets)
				if err := collectPins(src.Manifest.Breaking.Rulesets, src.ModuleDir); err != nil {
					return err
				}
			}
		}

		// Also verify `imports` declared inside owned `*.rules.yaml` files (`REQ-rule-ruleset-loading`, `REQ-mod-minimal-deps`).
		for _, relRule := range sortedMapKeys(src.RuleFiles) {
			rf, pErr := config.ParseRuleFile(src.RuleFiles[relRule])
			if pErr != nil {
				return fmt.Errorf("%w: %s: %w", ErrRuleset, relRule, pErr)
			}
			if err := collectPins(rf.Imports, src.ModuleDir); err != nil {
				return err
			}
		}
		if filepath.Clean(src.ModuleDir) != filepath.Clean(src.IncludeDir) {
			incClean := filepath.Clean(src.IncludeDir)
			if eval, eErr := config.EvalExistingPath(incClean); eErr == nil {
				incClean = eval
			}
			extraWalked, wErr := opts.Overlay.WalkRegularFiles(src.ModuleDir, func(absSubdir, _ string) (bool, error) {
				b := filepath.Base(absSubdir)
				if b == ".git" || b == "@v" {
					return true, nil
				}
				subClean := filepath.Clean(absSubdir)
				if eval, eErr := config.EvalExistingPath(subClean); eErr == nil {
					subClean = eval
				}
				if subClean == incClean || coveredLocalDirs[subClean] {
					return true, nil
				}
				subM := filepath.Join(absSubdir, config.ManifestFileName)
				_, hasSub, subSym, sErr := opts.Overlay.ReadRegularFile(subM)
				if sErr != nil {
					return false, sErr
				}
				return hasSub || subSym, nil
			})
			if wErr != nil {
				return wErr
			}
			for _, rel := range sortedMapKeys(extraWalked) {
				leaf := filepath.Base(filepath.FromSlash(rel))
				if !strings.HasSuffix(leaf, ".rules.yaml") || len(leaf) <= len(".rules.yaml") {
					continue
				}
				rf, pErr := config.ParseRuleFile(extraWalked[rel].Data)
				if pErr != nil {
					return fmt.Errorf("%w: %s: %w", ErrRuleset, rel, pErr)
				}
				if err := collectPins(rf.Imports, filepath.Dir(extraWalked[rel].HostPath)); err != nil {
					return err
				}
			}
		}
	}

	expectedPins := make([]config.ModulePin, 0, len(expectedByKey))
	for _, p := range expectedByKey {
		expectedPins = append(expectedPins, p)
	}
	sortModulePins(expectedPins)

	expectedLock := &config.LockFile{
		Version:  1,
		Modules:  onDiskLock.Modules,
		Rulesets: expectedPins,
		Plugins:  onDiskLock.Plugins,
	}
	wantBytes, err := config.FormatLock(expectedLock)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, wantBytes) {
		return fmt.Errorf("%w: %s is out of date (--locked forbids ruleset lockfile drift)", fetch.ErrLockedDrift, world.LockPath)
	}
	return nil
}

func writeAtomicLockBytes(lockPath string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(lockPath), ".pb-lock-*.tmp")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	_, wErr := f.Write(raw)
	cErr := f.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpName)
		return errors.Join(wErr, cErr)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(tmpName, 0o644)
	}
	if err := os.Rename(tmpName, lockPath); err != nil {
		if runtime.GOOS == "windows" {
			_ = os.Remove(lockPath)
			if rErr := os.Rename(tmpName, lockPath); rErr == nil {
				return nil
			}
		}
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func readLocalRulesetDir(absModuleDir string, overlay *schema.Overlay) (map[string][]byte, string, error) {
	st, err := os.Stat(absModuleDir)
	if err != nil {
		if !(errors.Is(err, fs.ErrNotExist) && overlay.HasOverlayFilesUnder(absModuleDir)) {
			return nil, "", err
		}
	} else if !st.IsDir() {
		return nil, "", fmt.Errorf("%s is not a directory", absModuleDir)
	}

	normRoot := "."
	manifestPath := filepath.Join(absModuleDir, config.ManifestFileName)
	mb, hasManifest, isSym, err := overlay.ReadRegularFile(manifestPath)
	if err != nil {
		return nil, "", err
	}
	if isSym {
		return nil, "", fmt.Errorf("%s must not be a symbolic link", manifestPath)
	}
	if hasManifest {
		ext, pErr := config.ParseExternalManifest(mb)
		if pErr != nil {
			return nil, "", pErr
		}
		normRoot = ext.Root
	}

	incDir := absModuleDir
	if normRoot != "." {
		incDir = filepath.Join(absModuleDir, filepath.FromSlash(normRoot))
	}
	walked, err := overlay.WalkRegularFiles(incDir, func(absSubdir, _ string) (bool, error) {
		base := filepath.Base(absSubdir)
		if base == ".git" || base == "@v" {
			return true, nil
		}
		subM := filepath.Join(absSubdir, config.ManifestFileName)
		_, hasSub, subSym, sErr := overlay.ReadRegularFile(subM)
		if sErr != nil {
			return false, sErr
		}
		return hasSub || subSym, nil
	})
	if err != nil {
		return nil, "", err
	}

	rules := make(map[string][]byte)
	for relSlash, f := range walked {
		leaf := filepath.Base(filepath.FromSlash(relSlash))
		if strings.HasSuffix(leaf, ".rules.yaml") && len(leaf) > len(".rules.yaml") {
			rules[relSlash] = f.Data
		}
	}
	return rules, absModuleDir, nil
}

func readCachedRulesetDir(extractDir, normRoot string) (map[string][]byte, error) {
	scanDir := extractDir
	if normRoot != "" && normRoot != "." {
		scanDir = filepath.Join(extractDir, filepath.FromSlash(normRoot))
	}
	rules := make(map[string][]byte)
	if st, err := os.Stat(scanDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return rules, nil
		}
		return nil, err
	} else if !st.IsDir() {
		return nil, fmt.Errorf("ruleset root %s is not a directory", normRoot)
	}
	err := filepath.WalkDir(scanDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		leaf := d.Name()
		if strings.HasSuffix(leaf, ".rules.yaml") && len(leaf) > len(".rules.yaml") {
			rel, err := filepath.Rel(scanDir, p)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rules[filepath.ToSlash(rel)] = raw
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rules, nil
}

// --- Rule Selection, Severity Overrides & Typed `params` Resolution ---

// SelectionConfig captures `enable`, `exclude`, `severity`, and `params` for either `lint` or `breaking`.
type SelectionConfig struct {
	Enable    []string
	HasEnable bool
	Exclude   []string
	Severity  map[string]string
	Params    map[string]map[string]config.ParamValue
}

type candidateRule struct {
	alias string
	def   RuleDefinition
}

func (c candidateRule) qualID() string {
	if c.alias == "" {
		return c.def.ID
	}
	return c.alias + ":" + c.def.ID
}

// selectorMatch classifies what a selector (`<alias>:<ID>`, `<alias>:<TAG>`, or bare `<ID>`/`<TAG>`) resolved to.
type selectorMatch struct {
	isTag   bool
	indices []int // indices into `candidates`
}

// SelectRules resolves `enable`, `exclude`, `severity` overrides, and typed `params` overrides
// (`REQ-rule-selection-and-inputs`, `REQ-rule-params-and-fixes`).
func SelectRules(kind Kind, rulesets []*ImportedRuleset, cfg SelectionConfig) ([]*ResolvedRule, error) {
	if len(rulesets) == 0 {
		if cfg.HasEnable && len(cfg.Enable) > 0 {
			return nil, fmt.Errorf("%w: %s.enable names %q, but no rulesets are imported", ErrConfig, kind, cfg.Enable[0])
		}
		if len(cfg.Exclude) > 0 {
			return nil, fmt.Errorf("%w: %s.exclude names %q, but no rulesets are imported", ErrConfig, kind, cfg.Exclude[0])
		}
		if len(cfg.Severity) > 0 {
			return nil, fmt.Errorf("%w: %s.severity is non-empty, but no rulesets are imported", ErrConfig, kind)
		}
		if len(cfg.Params) > 0 {
			return nil, fmt.Errorf("%w: %s.params is non-empty, but no rulesets are imported", ErrConfig, kind)
		}
		return nil, nil
	}

	var candidates []candidateRule
	byQualID := make(map[string]int)
	byQualTag := make(map[string][]int)
	bareIDSets := make(map[string]map[string][]int)  // bareID -> alias -> []idx
	bareTagSets := make(map[string]map[string][]int) // bareTag -> alias -> []idx

	for _, ir := range rulesets {
		for _, rd := range ir.Ruleset.Rules {
			if rd.Kind != kind {
				continue
			}
			idx := len(candidates)
			c := candidateRule{alias: ir.Alias, def: rd}
			candidates = append(candidates, c)
			byQualID[c.qualID()] = idx

			if bareIDSets[rd.ID] == nil {
				bareIDSets[rd.ID] = make(map[string][]int)
			}
			bareIDSets[rd.ID][ir.Alias] = append(bareIDSets[rd.ID][ir.Alias], idx)

			for _, tg := range rd.Tags {
				qTag := tg
				if ir.Alias != "" {
					qTag = ir.Alias + ":" + tg
				}
				byQualTag[qTag] = append(byQualTag[qTag], idx)
				if bareTagSets[tg] == nil {
					bareTagSets[tg] = make(map[string][]int)
				}
				bareTagSets[tg][ir.Alias] = append(bareTagSets[tg][ir.Alias], idx)
			}
		}
	}

	resolveSelector := func(sel, where string) (selectorMatch, error) {
		if strings.Contains(sel, ":") {
			if idx, ok := byQualID[sel]; ok {
				return selectorMatch{isTag: false, indices: []int{idx}}, nil
			}
			if idxs, ok := byQualTag[sel]; ok {
				return selectorMatch{isTag: true, indices: idxs}, nil
			}
			return selectorMatch{}, fmt.Errorf("%w: %s: unknown %s rule or tag selector %q", ErrConfig, where, kind, sel)
		}
		idMap := bareIDSets[sel]
		tagMap := bareTagSets[sel]
		totalAliases := make(map[string]bool)
		for a := range idMap {
			totalAliases[a] = true
		}
		for a := range tagMap {
			totalAliases[a] = true
		}
		if len(totalAliases) == 0 {
			return selectorMatch{}, fmt.Errorf("%w: %s: unknown %s rule or tag selector %q", ErrConfig, where, kind, sel)
		}
		if len(totalAliases) > 1 {
			aliases := make([]string, 0, len(totalAliases))
			for a := range totalAliases {
				aliases = append(aliases, a+":"+sel)
			}
			sort.Strings(aliases)
			return selectorMatch{}, fmt.Errorf("%w: %s: bare selector %q is ambiguous across rulesets (%s)",
				ErrConfig, where, sel, strings.Join(aliases, ", "))
		}
		for _, idxs := range idMap {
			return selectorMatch{isTag: false, indices: idxs}, nil
		}
		for _, idxs := range tagMap {
			return selectorMatch{isTag: true, indices: idxs}, nil
		}
		return selectorMatch{}, fmt.Errorf("%w: %s: unknown selector %q", ErrConfig, where, sel)
	}

	enabled := make([]bool, len(candidates))
	if !cfg.HasEnable {
		for i := range enabled {
			enabled[i] = true
		}
	} else {
		for _, sel := range cfg.Enable {
			m, err := resolveSelector(sel, string(kind)+".enable")
			if err != nil {
				return nil, err
			}
			for _, idx := range m.indices {
				enabled[idx] = true
			}
		}
	}

	for _, sel := range cfg.Exclude {
		m, err := resolveSelector(sel, string(kind)+".exclude")
		if err != nil {
			return nil, err
		}
		for _, idx := range m.indices {
			enabled[idx] = false
		}
	}

	// Resolve `severity` overrides (tag-level first, exact rule-ID overriding tag-level).
	tagSev := make([]Severity, len(candidates))
	idSev := make([]Severity, len(candidates))
	sevKeys := sortedMapKeys(cfg.Severity)
	for _, sel := range sevKeys {
		rawSev := cfg.Severity[sel]
		parsedSev, ok := ParseSeverity(rawSev)
		if !ok {
			return nil, fmt.Errorf("%w: %s.severity[%s]: invalid severity %q", ErrConfig, kind, sel, rawSev)
		}
		m, err := resolveSelector(sel, string(kind)+".severity")
		if err != nil {
			return nil, err
		}
		if m.isTag {
			for _, idx := range m.indices {
				if tagSev[idx] != "" && tagSev[idx] != parsedSev {
					return nil, fmt.Errorf("%w: %s.severity: conflicting tag-level severities (%s vs %s) on %s",
						ErrConfig, kind, tagSev[idx], parsedSev, candidates[idx].qualID())
				}
				tagSev[idx] = parsedSev
			}
		} else {
			idx := m.indices[0]
			if idSev[idx] != "" && idSev[idx] != parsedSev {
				return nil, fmt.Errorf("%w: %s.severity: conflicting rule-ID severities (%s vs %s) on %s",
					ErrConfig, kind, idSev[idx], parsedSev, candidates[idx].qualID())
			}
			idSev[idx] = parsedSev
		}
	}

	// Resolve typed `params` overrides (`REQ-rule-params-and-fixes`):
	// exact rule-ID keys override tag-level keys and fall back to declared `default`.
	tagParamOverrides := make([]map[string]config.ParamValue, len(candidates))
	idParamOverrides := make([]map[string]config.ParamValue, len(candidates))
	paramSelKeys := sortedMapKeys(cfg.Params)
	for _, sel := range paramSelKeys {
		m, err := resolveSelector(sel, string(kind)+".params")
		if err != nil {
			return nil, err
		}
		kvMap := cfg.Params[sel]
		pNames := sortedMapKeys(kvMap)
		if m.isTag {
			for _, pName := range pNames {
				pv := kvMap[pName]
				matchedAnyDecl := false
				for _, idx := range m.indices {
					pd, hasParam := findRuleParamDef(candidates[idx].def.ParamDefs, pName)
					if !hasParam {
						continue
					}
					matchedAnyDecl = true
					if _, vErr := ParamValueToCEL(pd.ParsedType, pv); vErr != nil {
						return nil, fmt.Errorf("%w: %s.params[%s].%s (for %s): %v",
							ErrConfig, kind, sel, pName, candidates[idx].qualID(), vErr)
					}
					if tagParamOverrides[idx] == nil {
						tagParamOverrides[idx] = make(map[string]config.ParamValue)
					}
					if prev, exists := tagParamOverrides[idx][pName]; exists && !prev.Equal(pv) {
						return nil, fmt.Errorf("%w: %s.params: conflicting tag-level overrides for %s.%s",
							ErrConfig, kind, candidates[idx].qualID(), pName)
					}
					tagParamOverrides[idx][pName] = pv
				}
				if !matchedAnyDecl {
					return nil, fmt.Errorf("%w: %s.params[%s]: unknown parameter %q (no rule in tag %q declares %q)",
						ErrConfig, kind, sel, pName, sel, pName)
				}
			}
		} else {
			idx := m.indices[0]
			for _, pName := range pNames {
				pv := kvMap[pName]
				pd, hasParam := findRuleParamDef(candidates[idx].def.ParamDefs, pName)
				if !hasParam {
					return nil, fmt.Errorf("%w: %s.params[%s]: rule %s does not declare parameter %q",
						ErrConfig, kind, sel, candidates[idx].qualID(), pName)
				}
				if _, vErr := ParamValueToCEL(pd.ParsedType, pv); vErr != nil {
					return nil, fmt.Errorf("%w: %s.params[%s].%s: %v",
						ErrConfig, kind, sel, pName, vErr)
				}
				if idParamOverrides[idx] == nil {
					idParamOverrides[idx] = make(map[string]config.ParamValue)
				}
				if prev, exists := idParamOverrides[idx][pName]; exists && !prev.Equal(pv) {
					return nil, fmt.Errorf("%w: %s.params: conflicting rule-ID overrides for %s.%s",
						ErrConfig, kind, candidates[idx].qualID(), pName)
				}
				idParamOverrides[idx][pName] = pv
			}
		}
	}

	var selected []*ResolvedRule
	for i, c := range candidates {
		if !enabled[i] {
			continue
		}
		rd := c.def
		if idSev[i] != "" {
			rd.Severity = idSev[i]
		} else if tagSev[i] != "" {
			rd.Severity = tagSev[i]
		}

		paramVals := make(map[string]any, len(rd.ParamDefs))
		for _, pd := range rd.ParamDefs {
			chosen := pd.Default
			if tMap := tagParamOverrides[i]; tMap != nil {
				if v, ok := tMap[pd.Name]; ok {
					chosen = v
				}
			}
			if iMap := idParamOverrides[i]; iMap != nil {
				if v, ok := iMap[pd.Name]; ok {
					chosen = v
				}
			}
			celVal, err := ParamValueToCEL(pd.ParsedType, chosen)
			if err != nil {
				return nil, fmt.Errorf("%w: %s param %s: %v", ErrConfig, c.qualID(), pd.Name, err)
			}
			paramVals[pd.Name] = celVal
		}

		selected = append(selected, &ResolvedRule{
			Alias:          c.alias,
			RuleDefinition: rd,
			ParamValues:    paramVals,
		})
	}

	return selected, nil
}

func findRuleParamDef(defs []RuleParamDef, name string) (RuleParamDef, bool) {
	for _, d := range defs {
		if d.Name == name {
			return d, true
		}
	}
	return RuleParamDef{}, false
}

func sortedMapKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
