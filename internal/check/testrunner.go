package check

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/greatliontech/protoc-go/cst"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/provenance"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/schema"
)

// TestOptions configures `RunTests` (`pb test` — `REQ-rule-test-runner`).
type TestOptions struct {
	World             *schema.World
	WorkingDir        string
	IncludeDirs       []string
	ForceManifestFree bool
	ConfigOverride    *config.Manifest
	ConfigDir         string
	Targets           []string // optional fixture or directory targets
	RuleIDs           []string // optional rule-ID filter (e.g. from `pb lsp` CodeLens)
	Overlay           *schema.Overlay
	Cache             *fetch.Cache
	Client            *fetch.Client
	ClientOptions     *fetch.ClientOptions
	TrustedRoot       *provenance.TrustedRoot
	Locked            bool
	OfflineOnly       bool
	Getenv            func(string) string
}

// TestCaseResult records the outcome of one `*_test.proto` fixture or one `*.test.yaml` case.
type TestCaseResult struct {
	SuiteFile string
	CaseName  string
	Passed    bool
	Failures  []string
}

// TestSummary summarizes an execution of `RunTests` (`pb test`).
type TestSummary struct {
	Cases  []TestCaseResult
	Passed int
	Failed int
}

type expectedDiag struct {
	Rule         string
	Severity     Severity // empty until defaulted to rule's effective severity
	Path         string
	HasLine      bool
	Line         int
	HasColumn    bool
	Column       int
	HasEndLine   bool
	EndLine      int
	HasEndColumn bool
	EndColumn    int
	HasMessage   bool
	Message      string
	Base         bool
}

func toExpectedDiag(d config.ExpectedDiag) expectedDiag {
	return expectedDiag{
		Rule:         d.Rule,
		Severity:     Severity(d.Severity),
		Path:         d.Path,
		HasLine:      d.HasLine,
		Line:         d.Line,
		HasColumn:    d.HasColumn,
		Column:       d.Column,
		HasEndLine:   d.HasEndLine,
		EndLine:      d.EndLine,
		HasEndColumn: d.HasEndColumn,
		EndColumn:    d.EndColumn,
		HasMessage:   d.HasMessage,
		Message:      d.Message,
		Base:         d.Base,
	}
}

type discoveredTestRoot struct {
	label          string
	moduleDir      string
	includeDir     string
	perFileBaseDir bool
	ruleFiles      map[string][]byte
	allFiles       map[string]schema.OverlayFile
}

// RunTests discovers and executes all `*_test.proto` and `*.test.yaml` declarative rule test suites
// paired with local `*.rules.yaml` files under the target (`REQ-rule-test-runner`), returning
// `ErrTestFailure` when any unexpected, missing, mislocated, or mis-fixed diagnostic occurs.
func RunTests(ctx context.Context, opts TestOptions) (*TestSummary, error) {
	roots, world, err := discoverTestRoots(ctx, opts, false, 0)
	if err != nil {
		return nil, err
	}
	trustOv, repOv, err := overridesFromManifest(opts.ConfigOverride, cmp.Or(opts.ConfigDir, world.WorkingDir))
	if err != nil {
		return nil, err
	}
	if opts.Locked {
		if err := verifyProjectLockedRulesets(ctx, world, RulesetLoadOptions{
			World:                world,
			TrustOverride:        trustOv,
			ReplacementsOverride: repOv,
			Overlay:              opts.Overlay,
			Cache:                opts.Cache,
			Client:               opts.Client,
			ClientOptions:        opts.ClientOptions,
			TrustedRoot:          opts.TrustedRoot,
			Locked:               true,
			OfflineOnly:          opts.OfflineOnly,
			Getenv:               opts.Getenv,
		}, opts.ConfigOverride, opts.ConfigDir); err != nil {
			return nil, err
		}
	}

	ruleFilter := make(map[string]bool, len(opts.RuleIDs))
	for _, id := range opts.RuleIDs {
		ruleFilter[id] = true
	}

	summary := &TestSummary{}
	totalFixtures := 0
	impMemo := make(map[string]*RulesetScope)

	for _, root := range roots {
		if len(root.ruleFiles) == 0 {
			continue
		}
		ruleset, rErr := BuildRulesetFromFiles("test:"+root.includeDir, root.label, root.ruleFiles, func(imp config.RulesetImport, fromFile string) (*RulesetScope, error) {
			baseDir := root.moduleDir
			if root.perFileBaseDir && fromFile != "" {
				baseDir = filepath.Dir(filepath.Join(root.includeDir, filepath.FromSlash(fromFile)))
			}
			// Memoize per (baseDir, path, version) so repeated identical imports across
			// sibling `*.rules.yaml` files reuse one loaded scope instead of re-fetching.
			memoKey := baseDir + "\x00" + imp.Path + "\x00" + imp.Version
			if cached, ok := impMemo[memoKey]; ok {
				return cached, nil
			}
			loaded, _, lErr := LoadRulesets(ctx, RulesetLoadOptions{
				World:                world,
				BaseDir:              baseDir,
				TrustOverride:        trustOv,
				ReplacementsOverride: repOv,
				Overlay:              opts.Overlay,
				Cache:                opts.Cache,
				Client:               opts.Client,
				ClientOptions:        opts.ClientOptions,
				TrustedRoot:          opts.TrustedRoot,
				Locked:               opts.Locked,
				OfflineOnly:          opts.OfflineOnly,
				Getenv:               opts.Getenv,
			}, []config.RulesetImport{imp})
			if lErr != nil {
				return nil, lErr
			}
			impMemo[memoKey] = loaded[0].Ruleset.Scope
			return loaded[0].Ruleset.Scope, nil
		})
		if rErr != nil {
			return nil, rErr
		}

		// Index rules by declaring `.rules.yaml` file stem and rule kind (`lint` vs `breaking`)
		// for paired `<stem>_test.proto` / `<stem>.test.yaml` defaults.
		lintRulesByFile := make(map[string][]string)
		brkRulesByFile := make(map[string][]string)
		for _, rd := range ruleset.Rules {
			if rd.Kind == KindBreaking {
				brkRulesByFile[rd.File] = append(brkRulesByFile[rd.File], rd.ID)
			} else {
				lintRulesByFile[rd.File] = append(lintRulesByFile[rd.File], rd.ID)
			}
		}

		imported := []*ImportedRuleset{{Alias: "", Ruleset: ruleset}}
		relPaths := slices.Sorted(maps.Keys(root.allFiles))

		// Collect non-`*_test.proto` helper `.proto` files inside `root` so `*_test.proto` fixtures
		// can import shared fixture types without mixing sibling `*_test.proto` files together.
		sharedProtos := make(map[string][]byte)
		for _, rel := range relPaths {
			if strings.HasSuffix(rel, ".proto") && !strings.HasSuffix(rel, "_test.proto") && !schema.IsWellKnownImport(rel) {
				sharedProtos[rel] = root.allFiles[rel].Data
			}
		}

		for _, rel := range relPaths {
			f := root.allFiles[rel]
			if !matchesTestTargets(f.HostPath, rel, world.WorkingDir, opts.Targets) {
				continue
			}

			switch {
			case strings.HasSuffix(rel, "_test.proto") && len(filepath.Base(rel)) > len("_test.proto"):
				totalFixtures++
				res, runErr := runProtoFixtureCase(ctx, rel, f.Data, root, ruleset, imported, lintRulesByFile, sharedProtos, ruleFilter)
				if runErr != nil {
					return nil, runErr
				}
				if res != nil {
					summary.Cases = append(summary.Cases, *res)
					if res.Passed {
						summary.Passed++
					} else {
						summary.Failed++
					}
				}

			case strings.HasSuffix(rel, ".test.yaml") && len(filepath.Base(rel)) > len(".test.yaml"):
				totalFixtures++
				suite, pErr := parseYAMLTestSuite(f.Data, rel)
				if pErr != nil {
					return nil, pErr
				}
				pairedRuleFile := strings.TrimSuffix(rel, ".test.yaml") + ".rules.yaml"
				_, hasPairedRuleFile := root.ruleFiles[pairedRuleFile]
				results, runErr := runYAMLSuiteCases(ctx, rel, suite, hasPairedRuleFile, lintRulesByFile[pairedRuleFile], brkRulesByFile[pairedRuleFile], ruleset, imported, ruleFilter)
				if runErr != nil {
					return nil, runErr
				}
				for _, cr := range results {
					summary.Cases = append(summary.Cases, cr)
					if cr.Passed {
						summary.Passed++
					} else {
						summary.Failed++
					}
				}
			}
		}
	}

	if totalFixtures == 0 {
		return nil, fmt.Errorf("%w: no rule test fixtures (*_test.proto or *.test.yaml) paired with *.rules.yaml found", ErrTestFailure)
	}
	if summary.Failed > 0 {
		var details []string
		for _, c := range summary.Cases {
			if !c.Passed {
				for _, fl := range c.Failures {
					details = append(details, fmt.Sprintf("%s (%s): %s", c.SuiteFile, c.CaseName, fl))
				}
			}
		}
		return summary, fmt.Errorf("%w: %d/%d test case(s) failed:\n  %s",
			ErrTestFailure, summary.Failed, len(summary.Cases), strings.Join(details, "\n  "))
	}
	return summary, nil
}

const maxCompletionRuleFileBytes = 4 << 20 // 4 MiB

// TestRuleSummary identifies one local rule discovered for `pb test --rule` completion.
type TestRuleSummary struct {
	ID     string
	Kind   string
	Target string
}

// ListTestRuleIDs discovers local `*.rules.yaml` files using the same root
// discovery rules as `RunTests` (`discoverTestRoots`), strictly offline without
// fetching external dependencies or evaluating CEL, and returns sorted unique
// rule summaries. Parse errors in individual rule files are skipped so valid
// sibling files still produce completions.
func ListTestRuleIDs(ctx context.Context, opts TestOptions) ([]TestRuleSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts.OfflineOnly = true
	opts.Locked = false
	if opts.World == nil {
		world, err := loadTestWorld(ctx, opts, true, maxCompletionRuleFileBytes)
		if err != nil {
			return nil, err
		}
		opts.World = world
	}
	roots, _, err := discoverTestRoots(ctx, opts, true, maxCompletionRuleFileBytes)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]TestRuleSummary)
	for _, root := range roots {
		for _, rel := range slices.Sorted(maps.Keys(root.ruleFiles)) {
			if ctx.Err() != nil {
				break
			}
			rf, pErr := config.ParseRuleFile(root.ruleFiles[rel])
			if pErr != nil {
				continue
			}
			for _, r := range rf.Rules {
				if r.ID == "" {
					continue
				}
				if _, exists := byID[r.ID]; !exists {
					byID[r.ID] = TestRuleSummary{
						ID:     r.ID,
						Kind:   r.Kind,
						Target: r.Target,
					}
				}
			}
		}
	}
	out := make([]TestRuleSummary, 0, len(byID))
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		out = append(out, byID[id])
	}
	return out, nil
}

func loadTestWorld(ctx context.Context, opts TestOptions, skipExternalDeps bool, maxFileBytes int64) (*schema.World, error) {
	// When explicit target files/dirs are passed outside a `pb.yaml` project, `LoadWorld` handles both
	// project discovery and manifest-free fallback cleanly.
	var worldTargets []string
	for _, t := range opts.Targets {
		if strings.HasSuffix(t, ".test.yaml") {
			worldTargets = append(worldTargets, filepath.Dir(t))
		} else {
			worldTargets = append(worldTargets, t)
		}
	}
	return schema.LoadWorld(ctx, schema.WorldOptions{
		WorkingDir:        opts.WorkingDir,
		IncludeDirs:       opts.IncludeDirs,
		ForceManifestFree: opts.ForceManifestFree,
		ConfigOverride:    opts.ConfigOverride,
		ConfigDir:         opts.ConfigDir,
		Targets:           worldTargets,
		Overlay:           opts.Overlay,
		Cache:             opts.Cache,
		Client:            opts.Client,
		ClientOptions:     opts.ClientOptions,
		TrustedRoot:       opts.TrustedRoot,
		Locked:            opts.Locked,
		OfflineOnly:       opts.OfflineOnly,
		SkipExternalDeps:  skipExternalDeps,
		MaxFileBytes:      maxFileBytes,
		Getenv:            opts.Getenv,
	})
}

func discoverTestRoots(ctx context.Context, opts TestOptions, rulesOnly bool, maxFileBytes int64) ([]discoveredTestRoot, *schema.World, error) {
	world := opts.World
	if world == nil {
		var err error
		world, err = loadTestWorld(ctx, opts, false, maxFileBytes)
		if err != nil {
			return nil, nil, err
		}
	}

	var shouldRead func(relSlash string, info fs.FileInfo) bool
	if rulesOnly {
		shouldRead = func(relSlash string, info fs.FileInfo) bool {
			leaf := relSlash
			if idx := strings.LastIndexByte(relSlash, '/'); idx >= 0 {
				leaf = relSlash[idx+1:]
			}
			if !config.IsRuleFileName(leaf) {
				return false
			}
			if maxFileBytes > 0 && info != nil && info.Size() > maxFileBytes {
				return false
			}
			return true
		}
	}

	var roots []discoveredTestRoot
	seenInc := make(map[string]bool)

	addWalkedRoot := func(label, moduleDir, incDir string, perFileBaseDir bool, preloadRules map[string][]byte, skipFn func(absSubdir, relSlash string) (bool, error)) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		incClean := filepath.Clean(incDir)
		if eval, eErr := config.EvalExistingPath(incClean); eErr == nil {
			incClean = eval
		}
		if seenInc[incClean] {
			return nil
		}
		st, stErr := os.Stat(incClean)
		if stErr != nil {
			if errors.Is(stErr, fs.ErrNotExist) && opts.Overlay.HasOverlayFilesUnder(incClean) {
				// allow overlay-only directory
			} else {
				return nil
			}
		} else if !st.IsDir() {
			return nil
		}
		seenInc[incClean] = true

		walked, err := opts.Overlay.WalkRegularFilesContext(ctx, incClean, func(absSubdir, relSlash string) (bool, error) {
			b := filepath.Base(absSubdir)
			if b == ".git" || b == "@v" {
				return true, nil
			}
			if skipFn != nil {
				return skipFn(absSubdir, relSlash)
			}
			return false, nil
		}, shouldRead)
		if err != nil {
			return err
		}

		rules := make(map[string][]byte, len(preloadRules))
		for k, v := range preloadRules {
			rules[k] = v
		}
		for rel, f := range walked {
			if config.IsRuleFileName(rel) && f.Data != nil {
				rules[rel] = f.Data
			}
		}
		modClean := moduleDir
		if modClean == "" {
			modClean = incClean
		}
		roots = append(roots, discoveredTestRoot{
			label:          cmp.Or(label, "."),
			moduleDir:      modClean,
			includeDir:     incClean,
			perFileBaseDir: perFileBaseDir,
			ruleFiles:      rules,
			allFiles:       walked,
		})
		return nil
	}

	skipNestedManifests := func(absSubdir, _ string) (bool, error) {
		subM := filepath.Join(absSubdir, config.ManifestFileName)
		_, hasSub, subSym, sErr := opts.Overlay.ReadRegularFile(subM)
		if sErr != nil {
			return false, sErr
		}
		return hasSub || subSym, nil
	}

	for _, src := range world.Sources {
		if !src.IsOwned() {
			continue
		}
		if world.Mode == schema.ModeWorkspace && len(opts.Targets) == 0 && world.ActiveMember != "." && src.RelDir != world.ActiveMember {
			continue
		}
		effectiveManifest := src.Manifest
		effectiveModDir := src.ModuleDir
		if opts.ConfigOverride != nil {
			effectiveManifest = opts.ConfigOverride
			effectiveModDir = cmp.Or(opts.ConfigDir, src.ModuleDir)
		}
		declaredLocal := schema.DeclaredLocalRulesetDirs(effectiveManifest, effectiveModDir, src.IncludeDir)
		localRulesetDirs := make(map[string]bool, len(declaredLocal))
		for _, d := range declaredLocal {
			localRulesetDirs[d] = true
		}
		filteredPreload, _ := schema.FilterRootRuleFiles(src.IncludeDir, src.RuleFiles, src.RuleHostPath, declaredLocal)

		skipFn := func(absSubdir, relSlash string) (bool, error) {
			subClean := filepath.Clean(absSubdir)
			if eval, eErr := config.EvalExistingPath(subClean); eErr == nil {
				subClean = eval
			}
			if localRulesetDirs[subClean] {
				return true, nil
			}
			if src.Kind == schema.SourceOwned && src.Module == "" {
				return skipNestedManifests(absSubdir, relSlash)
			}
			return false, nil
		}
		if err := addWalkedRoot(src.Label, src.ModuleDir, src.IncludeDir, false, filteredPreload, skipFn); err != nil {
			return nil, nil, err
		}

		// Also discover local directory rulesets declared in top-level `rulesets`
		// (e.g. `./rules` outside `root: proto`).
		addManifestLocalRulesets := func(imps []config.RulesetImport) error {
			for _, imp := range imps {
				if !config.IsLocalOrAbsPath(imp.Path) {
					continue
				}
				absDir := imp.Path
				if !filepath.IsAbs(absDir) {
					absDir = filepath.Join(effectiveModDir, filepath.FromSlash(imp.Path))
				}
				if eval, eErr := config.EvalExistingPath(absDir); eErr == nil {
					absDir = eval
				}
				incDir := absDir
				if mb, hasM, isSym, mErr := opts.Overlay.ReadRegularFile(filepath.Join(absDir, config.ManifestFileName)); mErr == nil && hasM && !isSym {
					if ext, pErr := config.ParseExternalManifest(mb); pErr == nil && ext.Root != "" && ext.Root != "." {
						incDir = filepath.Join(absDir, filepath.FromSlash(ext.Root))
					}
				}
				if err := addWalkedRoot(imp.Path, absDir, incDir, false, nil, skipNestedManifests); err != nil {
					return err
				}
			}
			return nil
		}
		if effectiveManifest != nil {
			if err := addManifestLocalRulesets(effectiveManifest.RulesetImports()); err != nil {
				return nil, nil, err
			}
		}

		// When `root: <subdir>` differs from `ModuleDir`, also discover local rule/test suites stored
		// elsewhere under `ModuleDir` (skipping `IncludeDir` and any already-discovered roots).
		if filepath.Clean(src.ModuleDir) != filepath.Clean(src.IncludeDir) {
			incEval := filepath.Clean(src.IncludeDir)
			if eval, eErr := config.EvalExistingPath(incEval); eErr == nil {
				incEval = eval
			}
			err := addWalkedRoot(src.Label, src.ModuleDir, src.ModuleDir, true, nil, func(absSubdir, relSlash string) (bool, error) {
				subClean := filepath.Clean(absSubdir)
				if eval, eErr := config.EvalExistingPath(subClean); eErr == nil {
					subClean = eval
				}
				if subClean == incEval || seenInc[subClean] {
					return true, nil
				}
				return skipNestedManifests(absSubdir, relSlash)
			})
			if err != nil {
				return nil, nil, err
			}
		}
	}

	// If explicit CLI targets point outside already-discovered roots, discover their containing directory too.
	for _, rawT := range opts.Targets {
		if strings.TrimSpace(rawT) == "" {
			return nil, nil, errors.New("test: target argument must not be empty")
		}
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(world.WorkingDir, rawT)
		}
		tClean := filepath.Clean(tAbs)
		if eval, eErr := config.EvalExistingPath(tClean); eErr == nil {
			tClean = eval
		}
		covered := false
		for inc := range seenInc {
			if config.IsPathInsideOrEqual(tClean, inc) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		candDir := tClean
		if st, stErr := os.Stat(tClean); stErr == nil && !st.IsDir() {
			candDir = filepath.Dir(tClean)
		} else if strings.HasSuffix(tClean, "_test.proto") || strings.HasSuffix(tClean, ".test.yaml") || strings.HasSuffix(tClean, ".rules.yaml") {
			candDir = filepath.Dir(tClean)
		}
		if err := addWalkedRoot(rawT, candDir, candDir, true, nil, skipNestedManifests); err != nil {
			return nil, nil, err
		}
	}
	return roots, world, nil
}

func matchesTestTargets(hostPath, relSlash, workDir string, targets []string) bool {
	if len(targets) == 0 {
		return true
	}
	cleanHP := filepath.Clean(hostPath)
	for _, rawT := range targets {
		tAbs := rawT
		if !filepath.IsAbs(tAbs) {
			tAbs = filepath.Join(workDir, tAbs)
		}
		tClean := filepath.Clean(tAbs)
		if eval, err := config.EvalExistingPath(tClean); err == nil {
			tClean = eval
		}
		slashT := strings.TrimPrefix(filepath.ToSlash(rawT), "./")
		if config.IsPathInsideOrEqual(cleanHP, tClean) ||
			relSlash == slashT || strings.HasPrefix(relSlash, strings.TrimSuffix(slashT, "/")+"/") {
			return true
		}
	}
	return false
}

// --- `*_test.proto` Inline Fixture Execution ---

func runProtoFixtureCase(
	ctx context.Context,
	relPath string,
	src []byte,
	root discoveredTestRoot,
	ruleset *Ruleset,
	imported []*ImportedRuleset,
	rulesByRuleFile map[string][]string,
	sharedProtos map[string][]byte,
	ruleFilter map[string]bool,
) (*TestCaseResult, error) {
	headerRules, wants, parseErr := parseProtoTestAnnotations(relPath, src)
	if parseErr != nil {
		return nil, parseErr
	}

	enableList := headerRules
	paired := strings.TrimSuffix(relPath, "_test.proto") + ".rules.yaml"
	_, hasPairedFile := root.ruleFiles[paired]
	explicitEmptyPaired := false
	if len(enableList) == 0 && hasPairedFile {
		enableList = rulesByRuleFile[paired]
		if len(enableList) == 0 {
			explicitEmptyPaired = true
		}
	}
	if len(ruleFilter) > 0 {
		if len(enableList) > 0 || explicitEmptyPaired {
			var filtered []string
			for _, id := range enableList {
				if ruleFilter[id] {
					filtered = append(filtered, id)
				}
			}
			if len(filtered) == 0 {
				return nil, nil // skipped by explicit rule filter
			}
			enableList = filtered
			explicitEmptyPaired = false
		} else {
			for id := range ruleFilter {
				enableList = append(enableList, id)
			}
			sort.Strings(enableList)
		}
	}

	var selected []*ResolvedRule
	if !explicitEmptyPaired {
		selCfg := SelectionConfig{}
		if len(enableList) > 0 {
			selCfg.Enable = enableList
			selCfg.HasEnable = true
		}
		var err error
		selected, err = SelectRules(KindLint, imported, selCfg)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", relPath, err)
		}
	}

	// Build isolated schema map: ONLY `relPath` + non-test helper `.proto` files + embedded WKTs.
	sourceMap := make(map[string][]byte, len(sharedProtos)+1)
	for k, v := range sharedProtos {
		sourceMap[k] = v
	}
	sourceMap[relPath] = src

	linked, cErr := compileProtoByteMap(ctx, sourceMap, []string{relPath})
	if cErr != nil {
		return &TestCaseResult{
			SuiteFile: relPath,
			CaseName:  filepath.Base(relPath),
			Passed:    false,
			Failures:  []string{fmt.Sprintf("compiling fixture schema: %v", cErr)},
		}, nil
	}

	env, eErr := NewEnv(NewSet(linked), nil)
	if eErr != nil {
		return nil, fmt.Errorf("%s: %w", relPath, eErr)
	}
	srcLookup := func(p string) ([]byte, error) {
		if b, ok := sourceMap[p]; ok {
			return b, nil
		}
		return nil, fs.ErrNotExist
	}

	rep, evalErr := EvaluateLint(env, []string{relPath}, srcLookup, imported, selected, SuppressionConfig{})
	if evalErr != nil {
		return &TestCaseResult{
			SuiteFile: relPath,
			CaseName:  filepath.Base(relPath),
			Passed:    false,
			Failures:  []string{fmt.Sprintf("evaluating lint rules: %v", evalErr)},
		}, nil
	}

	// Default omitted `want.Severity` (and static `Message` when omitted) from resolved rules.
	resolvedByID := make(map[string]*ResolvedRule, len(selected))
	for _, r := range selected {
		resolvedByID[r.ID] = r
	}
	for i := range wants {
		if wants[i].Path == "" && wants[i].Line > 0 {
			wants[i].Path = relPath
		}
		if r := resolvedByID[wants[i].Rule]; r != nil {
			if wants[i].Severity == "" {
				wants[i].Severity = r.Severity
			}
			if !wants[i].HasMessage && r.Message.Text != "" {
				wants[i].HasMessage = true
				wants[i].Message = r.Message.Text
			}
		}
		// Unlocated `set` rules emit empty `Path` and `Line == 0`; `package` rules emit `Path == relPath`
		// anchored to the `package` statement line.
		if r := resolvedByID[wants[i].Rule]; r != nil {
			if r.Target == TargetSet {
				wants[i].Path = ""
				wants[i].HasLine = true
				wants[i].Line = 0
			} else if r.Target == TargetPackage {
				wants[i].Path = relPath
			}
		}
	}

	failures := compareExpectedFindings(rep.Findings, wants)

	// Optional `<name>_test.proto.golden` `--fix` golden output check (`REQ-rule-test-runner`).
	goldenRel := relPath + ".golden"
	if goldenFile, hasGolden := root.allFiles[goldenRel]; hasGolden {
		patched, fErr := convergeTestFixes(ctx, rep.Findings, sourceMap, []string{relPath}, imported, selected)
		if fErr != nil {
			failures = append(failures, fmt.Sprintf("--fix failed: %v", fErr))
		} else {
			gotBytes := src
			if b, ok := patched[relPath]; ok {
				gotBytes = b
			}
			if !bytes.Equal(gotBytes, goldenFile.Data) {
				failures = append(failures, fmt.Sprintf("--fix output did not match %s\ngot:\n%s\nwant:\n%s",
					goldenRel, string(gotBytes), string(goldenFile.Data)))
			}
		}
	}

	return &TestCaseResult{
		SuiteFile: relPath,
		CaseName:  filepath.Base(relPath),
		Passed:    len(failures) == 0,
		Failures:  failures,
	}, nil
}

// parseProtoTestAnnotations extracts optional `// pb:test rules: A, B` header directives and
// all inline `// want [error|warning] <RULE>[@<col>[-<endCol>]][: <message>]` expectations.
func parseProtoTestAnnotations(relPath string, src []byte) ([]string, []expectedDiag, error) {
	lines := ScanProtoLines(src)
	var headerRules []string
	var wants []expectedDiag
	seenCode := false

	var leafStartByLine map[int]int

	for idx, ln := range lines {
		if ln.Code {
			seenCode = true
		}
		if ln.Comment < 0 {
			continue
		}
		body := strings.TrimSpace(string(src[ln.Comment+2 : ln.End]))
		if !seenCode && strings.HasPrefix(body, "pb:test") {
			rest := strings.TrimSpace(strings.TrimPrefix(body, "pb:test"))
			if after, ok := strings.CutPrefix(rest, "rules:"); ok {
				for tok := range strings.SplitSeq(after, ",") {
					t := strings.TrimSpace(tok)
					if t != "" {
						headerRules = append(headerRules, t)
					}
				}
			} else {
				return nil, nil, fmt.Errorf("%w: %s:%d: invalid pb:test directive %q (expected `// pb:test rules: <ID>, ...`)",
					ErrTestFailure, relPath, idx+1, body)
			}
			continue
		}

		if body != "want" && !strings.HasPrefix(body, "want ") && !strings.HasPrefix(body, "want\t") {
			continue
		}
		spec := strings.TrimSpace(body[len("want"):])
		if spec == "" {
			return nil, nil, fmt.Errorf("%w: %s:%d: empty `// want` annotation", ErrTestFailure, relPath, idx+1)
		}

		// Determine target line: same-line trailing comment attaches to `idx+1`,
		// standalone `// want` attaches to the next non-blank code line (or `idx+1` if none follows),
		// and any continuation line inside a multi-line leaf declaration (such as an option block)
		// remaps to the leaf declaration's start line.
		targetLine := idx + 1
		if !ln.Code {
			for next := idx + 1; next < len(lines); next++ {
				if lines[next].Blank {
					break
				}
				if lines[next].Code {
					targetLine = next + 1
					break
				}
			}
		}
		if leafStartByLine == nil {
			leafStartByLine = buildLeafDeclStartLines(src, relPath)
		}
		if startLine, ok := leafStartByLine[targetLine]; ok {
			targetLine = startLine
		}

		parsed, err := parseInlineWantSpec(spec, relPath, targetLine, idx+1)
		if err != nil {
			return nil, nil, err
		}
		wants = append(wants, parsed)
	}
	return headerRules, wants, nil
}

func buildLeafDeclStartLines(src []byte, relPath string) map[int]int {
	out := make(map[int]int)
	tr := syntax.Parse(src, syntax.Options{File: relPath})
	li := span.NewLineIndex(src)
	lineForOff := func(off int) int {
		pos, ok := li.OffsetToPos(off)
		if !ok {
			return 0
		}
		return pos.Line + 1
	}
	var walk func(n cst.Node)
	walk = func(n cst.Node) {
		switch n.Kind() {
		case cst.KindPackageDecl, cst.KindFieldDecl, cst.KindEnumValueDecl, cst.KindMethodDecl:
			sp := n.Span()
			if sp.End > sp.Start {
				sLine := lineForOff(sp.Start)
				eLine := lineForOff(sp.End - 1)
				if sLine > 0 && eLine > sLine {
					for l := sLine + 1; l <= eLine; l++ {
						out[l] = sLine
					}
				}
			}
			return
		}
		for ch := range n.ChildNodes() {
			walk(ch)
		}
	}
	walk(tr.Root())
	return out
}

func parseInlineWantSpec(spec, relPath string, targetLine, commentLine int) (expectedDiag, error) {
	var msgPart string
	hasMsg := false
	head := spec
	if colonIdx := findWantMessageColon(spec); colonIdx >= 0 {
		head = strings.TrimSpace(spec[:colonIdx])
		msgPart = strings.TrimSpace(spec[colonIdx+1:])
		hasMsg = true
	}

	fields := strings.Fields(head)
	if len(fields) == 0 || len(fields) > 2 {
		return expectedDiag{}, fmt.Errorf("%w: %s:%d: invalid `// want` syntax %q (expected `// want [error|warning] <RULE>[@<col>[-<endCol>]][: <message>]`)",
			ErrTestFailure, relPath, commentLine, spec)
	}

	var sev Severity
	ruleAndSpan := fields[0]
	if len(fields) == 2 {
		parsedSev, ok := parseSeverity(fields[0])
		if !ok {
			return expectedDiag{}, fmt.Errorf("%w: %s:%d: invalid severity %q in `// want`",
				ErrTestFailure, relPath, commentLine, fields[0])
		}
		sev = parsedSev
		ruleAndSpan = fields[1]
	}

	ruleID := ruleAndSpan
	var hasCol, hasEndCol bool
	var col, endCol int
	line := targetLine

	if atRule, spanStr, hasAt := strings.Cut(ruleAndSpan, "@"); hasAt {
		ruleID = atRule
		if spanStr == "0" {
			line = 0
			hasCol = true
			col = 0
		} else if startStr, endStr, hasDash := strings.Cut(spanStr, "-"); hasDash {
			c1, err1 := strconv.Atoi(startStr)
			c2, err2 := strconv.Atoi(endStr)
			if err1 != nil || err2 != nil || c1 <= 0 || c2 < c1 {
				return expectedDiag{}, fmt.Errorf("%w: %s:%d: invalid column span %q in `// want`",
					ErrTestFailure, relPath, commentLine, spanStr)
			}
			hasCol, col = true, c1
			hasEndCol, endCol = true, c2
		} else {
			c1, err1 := strconv.Atoi(spanStr)
			if err1 != nil || c1 <= 0 {
				return expectedDiag{}, fmt.Errorf("%w: %s:%d: invalid column %q in `// want`",
					ErrTestFailure, relPath, commentLine, spanStr)
			}
			hasCol, col = true, c1
		}
	}
	if ruleID == "" {
		return expectedDiag{}, fmt.Errorf("%w: %s:%d: missing rule ID in `// want`", ErrTestFailure, relPath, commentLine)
	}

	return expectedDiag{
		Rule:         ruleID,
		Severity:     sev,
		Path:         relPath,
		HasLine:      true,
		Line:         line,
		HasColumn:    hasCol,
		Column:       col,
		HasEndColumn: hasEndCol,
		EndColumn:    endCol,
		HasMessage:   hasMsg,
		Message:      msgPart,
	}, nil
}

func findWantMessageColon(s string) int {
	// Rule selectors inside local `pb test` fixtures are bare `<ID>` (never containing `:`),
	// so the first `:` separates the rule/span header from `: <expected message>`.
	return strings.IndexByte(s, ':')
}

// --- `*.test.yaml` Declarative Suite Parsing & Execution ---

func parseYAMLTestSuite(data []byte, fileLabel string) (*config.TestSuite, error) {
	suite, _, err := config.ParseTestSuiteWithDoc(data, fileLabel)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTestFailure, err)
	}
	return suite, nil
}

func resolveYAMLCaseParams(
	tc config.TestCase,
	where string,
	enableList []string,
	kind Kind,
	ruleset *Ruleset,
) (map[string]map[string]config.ParamValue, error) {
	if !tc.HasParams || len(tc.Params.Map) == 0 {
		return nil, nil
	}
	knownSelectors := make(map[string]map[string]bool) // selector -> declared param names
	addSelParam := func(sel, paramName string) {
		if knownSelectors[sel] == nil {
			knownSelectors[sel] = make(map[string]bool)
		}
		if paramName != "" {
			knownSelectors[sel][paramName] = true
		}
	}
	if ruleset != nil {
		for _, rd := range ruleset.Rules {
			if rd.Kind != kind {
				continue
			}
			addSelParam(rd.ID, "")
			for _, tg := range rd.Tags {
				addSelParam(tg, "")
			}
			for _, pd := range rd.ParamDefs {
				addSelParam(rd.ID, pd.Name)
				for _, tg := range rd.Tags {
					addSelParam(tg, pd.Name)
				}
			}
		}
	}

	allValuesAreMappings := true
	allKeysAreKnownSelectors := true
	innerKeysMatchDeclaredParams := true
	for k, v := range tc.Params.Map {
		isMap := v.Kind == config.ParamMap
		if !isMap {
			allValuesAreMappings = false
		}
		declParams, isSel := knownSelectors[k]
		if !isSel {
			allKeysAreKnownSelectors = false
		} else if isMap {
			for ik := range v.Map {
				if !declParams[ik] {
					innerKeysMatchDeclaredParams = false
				}
			}
		}
	}

	singleRuleDeclaredParams := map[string]bool(nil)
	if len(enableList) == 1 {
		singleRuleDeclaredParams = knownSelectors[enableList[0]]
	}
	allTopKeysAreSingleRuleParams := len(singleRuleDeclaredParams) > 0
	if allTopKeysAreSingleRuleParams {
		for k := range tc.Params.Map {
			if !singleRuleDeclaredParams[k] {
				allTopKeysAreSingleRuleParams = false
				break
			}
		}
	}

	useNested := allValuesAreMappings && allKeysAreKnownSelectors && (!allTopKeysAreSingleRuleParams || innerKeysMatchDeclaredParams)
	if useNested || (len(enableList) != 1 && allValuesAreMappings) {
		out := make(map[string]map[string]config.ParamValue, len(tc.Params.Map))
		for selKey, v := range tc.Params.Map {
			out[selKey] = maps.Clone(v.Map)
		}
		return out, nil
	}
	if len(enableList) != 1 {
		return nil, fmt.Errorf("%w: %s: flat params mapping requires exactly 1 enabled rule selector, got %d",
			ErrTestFailure, where, len(enableList))
	}

	return map[string]map[string]config.ParamValue{
		enableList[0]: maps.Clone(tc.Params.Map),
	}, nil
}

func runYAMLSuiteCases(
	ctx context.Context,
	suitePath string,
	suite *config.TestSuite,
	hasPairedRuleFile bool,
	pairedLintRules []string,
	pairedBrkRules []string,
	ruleset *Ruleset,
	imported []*ImportedRuleset,
	ruleFilter map[string]bool,
) ([]TestCaseResult, error) {
	var out []TestCaseResult

	for caseIdx, tc := range suite.Cases {
		kind := KindLint
		if tc.OldFiles != nil || tc.NewFiles != nil {
			kind = KindBreaking
		}
		enableList := tc.Rules
		if len(enableList) == 0 {
			enableList = suite.Rules
		}
		explicitEmptyPaired := false
		if len(enableList) == 0 && hasPairedRuleFile {
			if kind == KindBreaking {
				enableList = pairedBrkRules
			} else {
				enableList = pairedLintRules
			}
			if len(enableList) == 0 {
				explicitEmptyPaired = true
			}
		}
		if len(ruleFilter) > 0 {
			if len(enableList) > 0 || explicitEmptyPaired {
				var filtered []string
				for _, r := range enableList {
					if ruleFilter[r] {
						filtered = append(filtered, r)
					}
				}
				if len(filtered) == 0 {
					continue
				}
				enableList = filtered
				explicitEmptyPaired = false
			} else {
				for id := range ruleFilter {
					enableList = append(enableList, id)
				}
				sort.Strings(enableList)
			}
		}

		paramsWhere := fmt.Sprintf("%s.cases[%d].params", suitePath, caseIdx)
		paramsMap, pErr := resolveYAMLCaseParams(tc, paramsWhere, enableList, kind, ruleset)
		if pErr != nil {
			return nil, fmt.Errorf("%w: %s (%s): %w", ErrTestFailure, suitePath, tc.Name, pErr)
		}

		var selected []*ResolvedRule
		if !explicitEmptyPaired {
			selCfg := SelectionConfig{
				Severity: tc.Severity,
				Params:   paramsMap,
			}
			if len(enableList) > 0 {
				selCfg.Enable = enableList
				selCfg.HasEnable = true
			}
			var err error
			selected, err = SelectRules(kind, imported, selCfg)
			if err != nil {
				return nil, fmt.Errorf("%w: %s (%s): %w", ErrTestFailure, suitePath, tc.Name, err)
			}
		} else if len(paramsMap) > 0 || len(tc.Severity) > 0 {
			return nil, fmt.Errorf("%w: %s (%s): paired ruleset has zero %s rules for configured severity/params",
				ErrTestFailure, suitePath, tc.Name, kind)
		}

		var rep *Report
		var newSrcLookup SourceLookup
		var lintSrcMap map[string][]byte
		var lintChecked []string
		var err error

		if kind == KindLint {
			srcMap, checked := buildCaseByteMap(tc.Files, tc.DepsFiles)
			lintSrcMap = srcMap
			lintChecked = checked
			linked, cErr := compileProtoByteMap(ctx, srcMap, checked)
			if cErr != nil {
				out = append(out, TestCaseResult{
					SuiteFile: suitePath,
					CaseName:  tc.Name,
					Passed:    false,
					Failures:  []string{fmt.Sprintf("compiling files: %v", cErr)},
				})
				continue
			}
			env, eErr := NewEnv(NewSet(linked), nil)
			if eErr != nil {
				return nil, fmt.Errorf("%s (%s): %w", suitePath, tc.Name, eErr)
			}
			newSrcLookup = func(p string) ([]byte, error) {
				if b, ok := srcMap[p]; ok {
					return b, nil
				}
				return nil, fs.ErrNotExist
			}
			rep, err = EvaluateLint(env, checked, newSrcLookup, imported, selected, SuppressionConfig{})
			if err != nil {
				out = append(out, TestCaseResult{
					SuiteFile: suitePath,
					CaseName:  tc.Name,
					Passed:    false,
					Failures:  []string{fmt.Sprintf("evaluating lint: %v", err)},
				})
				continue
			}
		} else {
			oldMap, oldChecked := buildCaseByteMap(tc.OldFiles, tc.OldDepsFiles)
			newMap, newChecked := buildCaseByteMap(tc.NewFiles, tc.NewDepsFiles)

			oldSet := NewSet(nil)
			if len(oldChecked) > 0 {
				oldLinked, cErr := compileProtoByteMap(ctx, oldMap, oldChecked)
				if cErr != nil {
					out = append(out, TestCaseResult{
						SuiteFile: suitePath,
						CaseName:  tc.Name,
						Passed:    false,
						Failures:  []string{fmt.Sprintf("compiling old_files: %v", cErr)},
					})
					continue
				}
				oldSet = NewSet(oldLinked)
			}
			newSet := NewSet(nil)
			if len(newChecked) > 0 {
				newLinked, cErr := compileProtoByteMap(ctx, newMap, newChecked)
				if cErr != nil {
					out = append(out, TestCaseResult{
						SuiteFile: suitePath,
						CaseName:  tc.Name,
						Passed:    false,
						Failures:  []string{fmt.Sprintf("compiling new_files: %v", cErr)},
					})
					continue
				}
				newSet = NewSet(newLinked)
			}

			env, eErr := NewEnv(newSet, oldSet)
			if eErr != nil {
				return nil, fmt.Errorf("%s (%s): %w", suitePath, tc.Name, eErr)
			}
			oldSrcLookup := func(p string) ([]byte, error) {
				if b, ok := oldMap[p]; ok {
					return b, nil
				}
				return nil, fs.ErrNotExist
			}
			newSrcLookup = func(p string) ([]byte, error) {
				if b, ok := newMap[p]; ok {
					return b, nil
				}
				return nil, fs.ErrNotExist
			}
			rep, err = EvaluateBreaking(env, oldChecked, newChecked, newSrcLookup, oldSrcLookup, imported, selected, SuppressionConfig{})
			if err != nil {
				out = append(out, TestCaseResult{
					SuiteFile: suitePath,
					CaseName:  tc.Name,
					Passed:    false,
					Failures:  []string{fmt.Sprintf("evaluating breaking: %v", err)},
				})
				continue
			}
		}

		resolvedByID := make(map[string]*ResolvedRule, len(selected))
		for _, r := range selected {
			resolvedByID[r.ID] = r
		}
		wants := make([]expectedDiag, len(tc.Want))
		for i, wd := range tc.Want {
			wants[i] = toExpectedDiag(wd)
			if wants[i].Severity == "" {
				if r := resolvedByID[wants[i].Rule]; r != nil {
					wants[i].Severity = r.Severity
				}
			}
		}

		failures := compareExpectedFindings(rep.Findings, wants)

		if len(tc.WantFixed) > 0 {
			if kind != KindLint {
				failures = append(failures, "want_fixed is supported only on lint test cases")
			} else {
				patched, fErr := convergeTestFixes(ctx, rep.Findings, lintSrcMap, lintChecked, imported, selected)
				if fErr != nil {
					failures = append(failures, fmt.Sprintf("--fix failed: %v", fErr))
				} else {
					for _, p := range slices.Sorted(maps.Keys(tc.WantFixed)) {
						origBytes, lookErr := newSrcLookup(p)
						if lookErr != nil {
							failures = append(failures, fmt.Sprintf("want_fixed[%s]: file is not in test case files", p))
							continue
						}
						gotBytes := origBytes
						if pb, ok := patched[p]; ok {
							gotBytes = pb
						}
						wantStr := tc.WantFixed[p]
						if string(gotBytes) != wantStr {
							failures = append(failures, fmt.Sprintf("want_fixed[%s] mismatch:\ngot:\n%s\nwant:\n%s",
								p, string(gotBytes), wantStr))
						}
					}
					for _, p := range slices.Sorted(maps.Keys(patched)) {
						if _, declared := tc.WantFixed[p]; !declared {
							origBytes, _ := newSrcLookup(p)
							if !bytes.Equal(patched[p], origBytes) {
								failures = append(failures, fmt.Sprintf("unexpected --fix modification to %s (not listed in want_fixed)", p))
							}
						}
					}
				}
			}
		}

		out = append(out, TestCaseResult{
			SuiteFile: suitePath,
			CaseName:  tc.Name,
			Passed:    len(failures) == 0,
			Failures:  failures,
		})
	}
	return out, nil
}

func buildCaseByteMap(checkedFiles, depsFiles map[string]string) (map[string][]byte, []string) {
	srcMap := make(map[string][]byte, len(checkedFiles)+len(depsFiles))
	for p, s := range depsFiles {
		srcMap[p] = []byte(s)
	}
	checked := make([]string, 0, len(checkedFiles))
	for p, s := range checkedFiles {
		srcMap[p] = []byte(s)
		checked = append(checked, p)
	}
	sort.Strings(checked)
	return srcMap, checked
}

// convergeTestFixes runs the same iterative fix-point convergence loop (`maxFixPasses` passes)
// as `pb lint --fix` over an in-memory test case byte map, returning only modified files.
func convergeTestFixes(
	ctx context.Context,
	initialFindings []Finding,
	origSrcMap map[string][]byte,
	checked []string,
	imported []*ImportedRuleset,
	selected []*ResolvedRule,
) (map[string][]byte, error) {
	curMap := maps.Clone(origSrcMap)
	dirtyMap := make(map[string][]byte)
	seenStates := map[[32]byte]bool{hashFixState(nil): true}
	allAppliedRules := make(map[string]bool)

	curLookup := func(p string) ([]byte, error) {
		if b, ok := curMap[p]; ok {
			return b, nil
		}
		return nil, fs.ErrNotExist
	}

	curFindings := initialFindings
	for pass := 1; pass <= maxFixPasses; pass++ {
		patchedPass, applied, err := applyFixPass(curFindings, curLookup, true)
		if err != nil {
			return nil, err
		}
		if len(patchedPass) == 0 {
			return dirtyMap, nil
		}
		for _, r := range applied {
			allAppliedRules[r] = true
		}
		for p, newBytes := range patchedPass {
			curMap[p] = newBytes
			if bytes.Equal(newBytes, origSrcMap[p]) {
				delete(dirtyMap, p)
			} else {
				dirtyMap[p] = newBytes
			}
		}
		stateHash := hashFixState(dirtyMap)
		if seenStates[stateHash] {
			return nil, fmt.Errorf("%w: quick-fix oscillated/cycled on pass %d (%s)",
				ErrFixConflict, pass, strings.Join(slices.Sorted(maps.Keys(allAppliedRules)), ", "))
		}
		seenStates[stateHash] = true

		rulesLabel := strings.Join(slices.Sorted(maps.Keys(allAppliedRules)), ", ")
		linked, cErr := compileProtoByteMap(ctx, curMap, checked)
		if cErr != nil {
			return nil, fmt.Errorf("recompiling after --fix pass %d (%s): %w", pass, rulesLabel, cErr)
		}
		env, eErr := NewEnv(NewSet(linked), nil)
		if eErr != nil {
			return nil, fmt.Errorf("building env after --fix pass %d (%s): %w", pass, rulesLabel, eErr)
		}
		nextRep, evalErr := EvaluateLint(env, checked, curLookup, imported, selected, SuppressionConfig{})
		if evalErr != nil {
			return nil, fmt.Errorf("re-evaluating after --fix pass %d (%s): %w", pass, rulesLabel, evalErr)
		}
		curFindings = nextRep.Findings

		if pass == maxFixPasses {
			remPatched, remRules, remErr := applyFixPass(curFindings, curLookup, true)
			if remErr != nil {
				return nil, fmt.Errorf("verifying --fix convergence after pass %d (%s): %w", pass, rulesLabel, remErr)
			}
			if len(remPatched) > 0 {
				for _, r := range remRules {
					allAppliedRules[r] = true
				}
				return nil, fmt.Errorf("%w: quick-fix did not converge within %d passes (%s)",
					ErrFixConflict, maxFixPasses, strings.Join(slices.Sorted(maps.Keys(allAppliedRules)), ", "))
			}
		}
	}
	return dirtyMap, nil
}

func compareExpectedFindings(got []Finding, want []expectedDiag) []string {
	gotSorted := slices.Clone(got)
	Sort(gotSorted)

	wantSorted := slices.Clone(want)
	boolDesc := func(b bool) int {
		if b {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(wantSorted, func(a, b expectedDiag) int {
		unloc := func(p string) int {
			if p == "" {
				return 1
			}
			return 0
		}
		return cmp.Or(
			cmp.Compare(unloc(a.Path), unloc(b.Path)),
			strings.Compare(a.Path, b.Path),
			cmp.Compare(boolDesc(a.HasLine), boolDesc(b.HasLine)),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(boolDesc(a.HasColumn), boolDesc(b.HasColumn)),
			cmp.Compare(a.Column, b.Column),
			cmp.Compare(boolDesc(a.HasEndLine), boolDesc(b.HasEndLine)),
			cmp.Compare(boolDesc(a.HasEndColumn), boolDesc(b.HasEndColumn)),
			cmp.Compare(boolDesc(a.HasMessage), boolDesc(b.HasMessage)),
			strings.Compare(a.Rule, b.Rule),
			strings.Compare(a.Message, b.Message),
		)
	})

	matches := func(f Finding, w expectedDiag) bool {
		if f.Rule != w.Rule || f.Path != w.Path || f.Base != w.Base {
			return false
		}
		if w.HasLine && f.Line != w.Line {
			return false
		}
		if w.Severity != "" && f.Severity != w.Severity {
			return false
		}
		if w.HasColumn && f.Column != w.Column {
			return false
		}
		if w.HasEndLine && f.EndLine != w.EndLine {
			return false
		}
		if w.HasEndColumn && f.EndColumn != w.EndColumn {
			return false
		}
		if w.HasMessage && f.Message != w.Message {
			return false
		}
		return true
	}

	// Exact maximum bipartite matching (Kuhn's augmenting-path algorithm) guarantees finding a
	// valid 1-to-1 assignment even when sibling `want` entries carry incomparable constraints
	// (for example `{line: 3}` alongside `{column: 1}`).
	matchOfGot := make([]int, len(gotSorted))
	for i := range matchOfGot {
		matchOfGot[i] = -1
	}
	usedWant := make([]bool, len(wantSorted))
	var augment func(wi int, visited []bool) bool
	augment = func(wi int, visited []bool) bool {
		w := wantSorted[wi]
		for gi, f := range gotSorted {
			if visited[gi] || !matches(f, w) {
				continue
			}
			visited[gi] = true
			if matchOfGot[gi] == -1 || augment(matchOfGot[gi], visited) {
				matchOfGot[gi] = wi
				return true
			}
		}
		return false
	}
	for wi := range wantSorted {
		visited := make([]bool, len(gotSorted))
		if augment(wi, visited) {
			usedWant[wi] = true
		}
	}
	usedGot := make([]bool, len(gotSorted))
	for gi, wi := range matchOfGot {
		if wi >= 0 {
			usedGot[gi] = true
		}
	}

	var failures []string
	for wi, w := range wantSorted {
		if !usedWant[wi] {
			failures = append(failures, fmt.Sprintf("missing expected diagnostic: %s", formatExpectedDiag(w)))
		}
	}
	for gi, f := range gotSorted {
		if !usedGot[gi] {
			failures = append(failures, fmt.Sprintf("unexpected diagnostic: %s (end %d:%d)", f.String(), f.EndLine, f.EndColumn))
		}
	}
	return failures
}

func formatExpectedDiag(w expectedDiag) string {
	var b strings.Builder
	if w.Path != "" {
		b.WriteString(w.Path)
		if w.HasLine && w.Line > 0 {
			b.WriteString(":" + strconv.Itoa(w.Line))
			if w.HasColumn {
				b.WriteString(":" + strconv.Itoa(w.Column))
			}
		}
		b.WriteString(": ")
	}
	if w.Severity != "" {
		b.WriteString(string(w.Severity) + " ")
	}
	b.WriteString(w.Rule)
	if w.HasMessage {
		b.WriteString(": " + w.Message)
	}
	if w.Base {
		b.WriteString(" [base]")
	}
	return b.String()
}
