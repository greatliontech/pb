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

	"github.com/goccy/go-yaml/ast"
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

type yamlTestSuite struct {
	Rules []string
	Cases []yamlTestCase
}

type yamlTestCase struct {
	Name          string
	Rules         []string
	Severity      map[string]string
	RawParamsNode *ast.MappingNode
	ParamsWhere   string
	Files         map[string]string
	DepsFiles     map[string]string
	OldFiles      map[string]string
	OldDepsFiles  map[string]string
	NewFiles      map[string]string
	NewDepsFiles  map[string]string
	Want          []expectedDiag
	WantFixed     map[string]string
}

type discoveredTestRoot struct {
	label      string
	moduleDir  string
	includeDir string
	ruleFiles  map[string][]byte
	allFiles   map[string]schema.OverlayFile
}

// RunTests discovers and executes all `*_test.proto` and `*.test.yaml` declarative rule test suites
// paired with local `*.rules.yaml` files under the target (`REQ-rule-test-runner`), returning
// `ErrTestFailure` when any unexpected, missing, mislocated, or mis-fixed diagnostic occurs.
func RunTests(ctx context.Context, opts TestOptions) (*TestSummary, error) {
	roots, world, err := discoverTestRoots(ctx, opts)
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
		}); err != nil {
			return nil, err
		}
	}

	ruleFilter := make(map[string]bool, len(opts.RuleIDs))
	for _, id := range opts.RuleIDs {
		ruleFilter[id] = true
	}

	summary := &TestSummary{}
	totalFixtures := 0

	for _, root := range roots {
		if len(root.ruleFiles) == 0 {
			continue
		}
		ruleset, rErr := BuildRulesetFromFiles("test:"+root.includeDir, root.label, root.ruleFiles, func(imp config.RulesetImport, _ string) (*RulesetScope, error) {
			loaded, _, lErr := LoadRulesets(ctx, RulesetLoadOptions{
				World:                world,
				BaseDir:              root.moduleDir,
				TrustOverride:        trustOv,
				ReplacementsOverride: repOv,
				Overlay:              opts.Overlay,
				Cache:                opts.Cache,
				Client:               opts.Client,
				ClientOptions:        opts.ClientOptions,
				TrustedRoot:          opts.TrustedRoot,
				Locked:               opts.Locked,
				OfflineOnly:          opts.OfflineOnly,
			}, []config.RulesetImport{imp})
			if lErr != nil {
				return nil, lErr
			}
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

func discoverTestRoots(ctx context.Context, opts TestOptions) ([]discoveredTestRoot, *schema.World, error) {
	world := opts.World
	if world == nil {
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
		var err error
		world, err = schema.LoadWorld(ctx, schema.WorldOptions{
			WorkingDir:        opts.WorkingDir,
			IncludeDirs:       opts.IncludeDirs,
			ForceManifestFree: opts.ForceManifestFree || opts.ConfigOverride != nil,
			Targets:           worldTargets,
			Overlay:           opts.Overlay,
			Cache:             opts.Cache,
			Client:            opts.Client,
			ClientOptions:     opts.ClientOptions,
			TrustedRoot:       opts.TrustedRoot,
			Locked:            opts.Locked,
			OfflineOnly:       opts.OfflineOnly,
		})
		if err != nil {
			return nil, nil, err
		}
	}

	var roots []discoveredTestRoot
	seenInc := make(map[string]bool)

	addWalkedRoot := func(label, moduleDir, incDir string, preloadRules map[string][]byte, skipFn func(absSubdir, relSlash string) (bool, error)) error {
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

		walked, err := opts.Overlay.WalkRegularFiles(incClean, func(absSubdir, relSlash string) (bool, error) {
			b := filepath.Base(absSubdir)
			if b == ".git" || b == "@v" {
				return true, nil
			}
			if skipFn != nil {
				return skipFn(absSubdir, relSlash)
			}
			return false, nil
		})
		if err != nil {
			return err
		}

		rules := make(map[string][]byte, len(preloadRules))
		for k, v := range preloadRules {
			rules[k] = v
		}
		for rel, f := range walked {
			leaf := filepath.Base(filepath.FromSlash(rel))
			if strings.HasSuffix(leaf, ".rules.yaml") && len(leaf) > len(".rules.yaml") {
				rules[rel] = f.Data
			}
		}
		modClean := moduleDir
		if modClean == "" {
			modClean = incClean
		}
		roots = append(roots, discoveredTestRoot{
			label:      cmp.Or(label, "."),
			moduleDir:  modClean,
			includeDir: incClean,
			ruleFiles:  rules,
			allFiles:   walked,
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
		localRulesetDirs := make(map[string]bool)
		noteLocalDirs := func(imps []config.RulesetImport) {
			for _, imp := range imps {
				if !config.IsLocalOrAbsPath(imp.Path) {
					continue
				}
				absDir := imp.Path
				if !filepath.IsAbs(absDir) {
					absDir = filepath.Join(effectiveModDir, filepath.FromSlash(imp.Path))
				}
				absClean := filepath.Clean(absDir)
				if eval, eErr := config.EvalExistingPath(absClean); eErr == nil {
					absClean = eval
				}
				incClean := filepath.Clean(src.IncludeDir)
				if eval, eErr := config.EvalExistingPath(incClean); eErr == nil {
					incClean = eval
				}
				if absClean != incClean {
					localRulesetDirs[absClean] = true
				}
			}
		}
		if effectiveManifest != nil {
			if effectiveManifest.Lint != nil {
				noteLocalDirs(effectiveManifest.Lint.Rulesets)
			}
			if effectiveManifest.Breaking != nil {
				noteLocalDirs(effectiveManifest.Breaking.Rulesets)
			}
		}

		filteredPreload := make(map[string][]byte, len(src.RuleFiles))
		for rel, data := range src.RuleFiles {
			absRuleDir := filepath.Dir(filepath.Join(src.IncludeDir, filepath.FromSlash(rel)))
			if eval, eErr := config.EvalExistingPath(absRuleDir); eErr == nil {
				absRuleDir = eval
			}
			skip := false
			for ldir := range localRulesetDirs {
				if absRuleDir == ldir || strings.HasPrefix(absRuleDir, ldir+string(filepath.Separator)) {
					skip = true
					break
				}
			}
			if !skip {
				filteredPreload[rel] = data
			}
		}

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
		if err := addWalkedRoot(src.Label, src.ModuleDir, src.IncludeDir, filteredPreload, skipFn); err != nil {
			return nil, nil, err
		}

		// Also discover local directory rulesets declared in `lint.rulesets` / `breaking.rulesets`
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
				if err := addWalkedRoot(imp.Path, absDir, incDir, nil, skipNestedManifests); err != nil {
					return err
				}
			}
			return nil
		}
		if effectiveManifest != nil {
			if effectiveManifest.Lint != nil {
				if err := addManifestLocalRulesets(effectiveManifest.Lint.Rulesets); err != nil {
					return nil, nil, err
				}
			}
			if effectiveManifest.Breaking != nil {
				if err := addManifestLocalRulesets(effectiveManifest.Breaking.Rulesets); err != nil {
					return nil, nil, err
				}
			}
		}

		// When `root: <subdir>` differs from `ModuleDir`, also discover local rule/test suites stored
		// elsewhere under `ModuleDir` (skipping `IncludeDir` and any already-discovered roots).
		if filepath.Clean(src.ModuleDir) != filepath.Clean(src.IncludeDir) {
			incEval := filepath.Clean(src.IncludeDir)
			if eval, eErr := config.EvalExistingPath(incEval); eErr == nil {
				incEval = eval
			}
			err := addWalkedRoot(src.Label, src.ModuleDir, src.ModuleDir, nil, func(absSubdir, relSlash string) (bool, error) {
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
	sep := string(filepath.Separator)
	for _, rawT := range opts.Targets {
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
			if tClean == inc || strings.HasPrefix(tClean, inc+sep) {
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
		if err := addWalkedRoot(rawT, candDir, candDir, nil, skipNestedManifests); err != nil {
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
	sep := string(filepath.Separator)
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
		if cleanHP == tClean || strings.HasPrefix(cleanHP, tClean+sep) ||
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
		// Unlocated `set` rules emit empty `Path`; `package` rules emit `Path == relPath` and `Line == 0`.
		if r := resolvedByID[wants[i].Rule]; r != nil {
			if r.Target == TargetSet {
				wants[i].Path = ""
				wants[i].Line = 0
			} else if r.Target == TargetPackage {
				wants[i].Path = relPath
				wants[i].Line = 0
			}
		}
	}

	failures := compareExpectedFindings(rep.Findings, wants)

	// Optional `<name>_test.proto.golden` `--fix` golden output check (`REQ-rule-test-runner`).
	goldenRel := relPath + ".golden"
	if goldenFile, hasGolden := root.allFiles[goldenRel]; hasGolden {
		patched, fErr := ComputeFixedFiles(rep.Findings, srcLookup)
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

		// Determine target line: same-line trailing comment attaches to `idx+1`; standalone `// want`
		// attaches to the next non-blank code line (or `idx+1` if none follows).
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

		parsed, err := parseInlineWantSpec(spec, relPath, targetLine, idx+1)
		if err != nil {
			return nil, nil, err
		}
		wants = append(wants, parsed)
	}
	return headerRules, wants, nil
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

func parseYAMLTestSuite(data []byte, fileLabel string) (*yamlTestSuite, error) {
	doc, err := config.Doc(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrTestFailure, fileLabel, err)
	}
	if doc == nil {
		return nil, fmt.Errorf("%w: %s: missing required key: cases", ErrTestFailure, fileLabel)
	}
	suite := &yamlTestSuite{}
	err = config.WalkMapping(doc, fileLabel, nil,
		config.Field{Name: "rules", Read: func(n ast.Node) error {
			list, lErr := config.SingleLineList(n, fileLabel+".rules", false)
			if lErr != nil {
				return lErr
			}
			suite.Rules = list
			return nil
		}},
		config.Field{Name: "cases", Required: true, Read: func(n ast.Node) error {
			seq, ok := n.(*ast.SequenceNode)
			if !ok || len(seq.Values) == 0 {
				return fmt.Errorf("%w: %s.cases must be a non-empty list", config.ErrInvalidSchema, fileLabel)
			}
			seenCase := make(map[string]bool, len(seq.Values))
			for i, item := range seq.Values {
				where := fmt.Sprintf("%s.cases[%d]", fileLabel, i)
				tc, cErr := parseYAMLTestCase(item, where)
				if cErr != nil {
					return cErr
				}
				if seenCase[tc.Name] {
					return fmt.Errorf("%w: %s: duplicate test case name %q", config.ErrInvalidSchema, where, tc.Name)
				}
				seenCase[tc.Name] = true
				suite.Cases = append(suite.Cases, tc)
			}
			return nil
		}},
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTestFailure, err)
	}
	return suite, nil
}

func parseYAMLTestCase(n ast.Node, where string) (yamlTestCase, error) {
	var tc yamlTestCase
	err := config.WalkMapping(n, where, nil,
		config.Field{Name: "name", Required: true, Read: func(v ast.Node) error {
			s, err := config.SingleLine(v, where+".name")
			if err != nil {
				return err
			}
			tc.Name = s
			return nil
		}},
		config.Field{Name: "rules", Read: func(v ast.Node) error {
			list, err := config.SingleLineList(v, where+".rules", false)
			if err != nil {
				return err
			}
			tc.Rules = list
			return nil
		}},
		config.Field{Name: "severity", Read: func(v ast.Node) error {
			m, ok := v.(*ast.MappingNode)
			if !ok {
				return fmt.Errorf("%w: %s.severity must be a mapping", config.ErrInvalidSchema, where)
			}
			tc.Severity = make(map[string]string, len(m.Values))
			for _, kv := range m.Values {
				k := kv.Key.(*ast.StringNode).Value
				sv, sErr := config.SingleLine(kv.Value, where+".severity."+k)
				if sErr != nil {
					return sErr
				}
				tc.Severity[k] = sv
			}
			return nil
		}},
		config.Field{Name: "params", Read: func(v ast.Node) error {
			m, ok := v.(*ast.MappingNode)
			if !ok {
				return fmt.Errorf("%w: %s.params must be a mapping", config.ErrInvalidSchema, where)
			}
			tc.RawParamsNode = m
			tc.ParamsWhere = where + ".params"
			return nil
		}},
		config.Field{Name: "files", Read: func(v ast.Node) error {
			fm, err := parseProtoFileMap(v, where+".files", false)
			if err != nil {
				return err
			}
			tc.Files = fm
			return nil
		}},
		config.Field{Name: "deps_files", Read: func(v ast.Node) error {
			fm, err := parseProtoFileMap(v, where+".deps_files", true)
			if err != nil {
				return err
			}
			tc.DepsFiles = fm
			return nil
		}},
		config.Field{Name: "old_files", Read: func(v ast.Node) error {
			fm, err := parseProtoFileMap(v, where+".old_files", true)
			if err != nil {
				return err
			}
			tc.OldFiles = fm
			return nil
		}},
		config.Field{Name: "old_deps_files", Read: func(v ast.Node) error {
			fm, err := parseProtoFileMap(v, where+".old_deps_files", true)
			if err != nil {
				return err
			}
			tc.OldDepsFiles = fm
			return nil
		}},
		config.Field{Name: "new_files", Read: func(v ast.Node) error {
			fm, err := parseProtoFileMap(v, where+".new_files", true)
			if err != nil {
				return err
			}
			tc.NewFiles = fm
			return nil
		}},
		config.Field{Name: "new_deps_files", Read: func(v ast.Node) error {
			fm, err := parseProtoFileMap(v, where+".new_deps_files", true)
			if err != nil {
				return err
			}
			tc.NewDepsFiles = fm
			return nil
		}},
		config.Field{Name: "want", Read: func(v ast.Node) error {
			seq, ok := v.(*ast.SequenceNode)
			if !ok {
				return fmt.Errorf("%w: %s.want must be a list", config.ErrInvalidSchema, where)
			}
			for i, item := range seq.Values {
				wd, wErr := parseYAMLWantDiag(item, fmt.Sprintf("%s.want[%d]", where, i))
				if wErr != nil {
					return wErr
				}
				tc.Want = append(tc.Want, wd)
			}
			return nil
		}},
		config.Field{Name: "want_fixed", Read: func(v ast.Node) error {
			fm, err := parseProtoFileMap(v, where+".want_fixed", false)
			if err != nil {
				return err
			}
			tc.WantFixed = fm
			return nil
		}},
	)
	if err != nil {
		return yamlTestCase{}, err
	}

	hasLintFiles := len(tc.Files) > 0
	hasBrkFiles := tc.OldFiles != nil || tc.NewFiles != nil
	if hasLintFiles == hasBrkFiles {
		return yamlTestCase{}, fmt.Errorf("%w: %s (%s): must specify either `files` (for lint) or `old_files`/`new_files` (for breaking), not both or neither",
			config.ErrInvalidSchema, where, tc.Name)
	}
	return tc, nil
}

func parseProtoFileMap(n ast.Node, where string, allowEmpty bool) (map[string]string, error) {
	m, ok := n.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a mapping of .proto paths to contents", config.ErrInvalidSchema, where)
	}
	if !allowEmpty && len(m.Values) == 0 {
		return nil, fmt.Errorf("%w: %s must not be empty", config.ErrInvalidSchema, where)
	}
	out := make(map[string]string, len(m.Values))
	for _, kv := range m.Values {
		p := kv.Key.(*ast.StringNode).Value
		if strings.TrimSpace(p) == "" || !strings.HasSuffix(p, ".proto") {
			return nil, fmt.Errorf("%w: %s: key %q must be a non-empty .proto path", config.ErrInvalidSchema, where, p)
		}
		txt, ok := config.TextScalar(kv.Value, false)
		if !ok {
			return nil, fmt.Errorf("%w: %s[%s] must be a string scalar", config.ErrInvalidSchema, where, p)
		}
		out[p] = txt
	}
	return out, nil
}

func parseYAMLWantDiag(n ast.Node, where string) (expectedDiag, error) {
	var wd expectedDiag
	err := config.WalkMapping(n, where, nil,
		config.Field{Name: "rule", Required: true, Read: func(v ast.Node) error {
			s, err := config.SingleLine(v, where+".rule")
			if err != nil {
				return err
			}
			wd.Rule = s
			return nil
		}},
		config.Field{Name: "severity", Read: func(v ast.Node) error {
			s, err := config.SingleLine(v, where+".severity")
			if err != nil {
				return err
			}
			sev, ok := parseSeverity(s)
			if !ok {
				return fmt.Errorf("%w: %s.severity: invalid severity %q", config.ErrInvalidSchema, where, s)
			}
			wd.Severity = sev
			return nil
		}},
		config.Field{Name: "path", Read: func(v ast.Node) error {
			s, ok := config.TextScalar(v, false)
			if !ok {
				return fmt.Errorf("%w: %s.path must be a string", config.ErrInvalidSchema, where)
			}
			wd.Path = s
			return nil
		}},
		config.Field{Name: "line", Read: func(v ast.Node) error {
			u, err := config.StrictUint(v, where+".line")
			if err != nil {
				return err
			}
			wd.Line = int(u)
			return nil
		}},
		config.Field{Name: "column", Read: func(v ast.Node) error {
			u, err := config.StrictUint(v, where+".column")
			if err != nil {
				return err
			}
			wd.HasColumn = true
			wd.Column = int(u)
			return nil
		}},
		config.Field{Name: "end_line", Read: func(v ast.Node) error {
			u, err := config.StrictUint(v, where+".end_line")
			if err != nil {
				return err
			}
			wd.HasEndLine = true
			wd.EndLine = int(u)
			return nil
		}},
		config.Field{Name: "end_column", Read: func(v ast.Node) error {
			u, err := config.StrictUint(v, where+".end_column")
			if err != nil {
				return err
			}
			wd.HasEndColumn = true
			wd.EndColumn = int(u)
			return nil
		}},
		config.Field{Name: "message", Required: true, Read: func(v ast.Node) error {
			s, err := config.SingleLine(v, where+".message")
			if err != nil {
				return err
			}
			wd.HasMessage = true
			wd.Message = s
			return nil
		}},
		config.Field{Name: "base", Read: func(v ast.Node) error {
			b, err := config.StrictBool(v, where+".base")
			if err != nil {
				return err
			}
			wd.Base = b
			return nil
		}},
	)
	return wd, err
}

func resolveYAMLCaseParams(
	m *ast.MappingNode,
	where string,
	enableList []string,
	kind Kind,
	ruleset *Ruleset,
) (map[string]map[string]config.ParamValue, error) {
	if m == nil || len(m.Values) == 0 {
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
	for _, kv := range m.Values {
		k := kv.Key.(*ast.StringNode).Value
		inner, isMap := kv.Value.(*ast.MappingNode)
		if !isMap {
			allValuesAreMappings = false
		}
		declParams, isSel := knownSelectors[k]
		if !isSel {
			allKeysAreKnownSelectors = false
		} else if isMap {
			for _, ikv := range inner.Values {
				ik := ikv.Key.(*ast.StringNode).Value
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
		for _, kv := range m.Values {
			k := kv.Key.(*ast.StringNode).Value
			if !singleRuleDeclaredParams[k] {
				allTopKeysAreSingleRuleParams = false
				break
			}
		}
	}

	useNested := allValuesAreMappings && allKeysAreKnownSelectors && (!allTopKeysAreSingleRuleParams || innerKeysMatchDeclaredParams)
	if useNested {
		out := make(map[string]map[string]config.ParamValue, len(m.Values))
		for _, kv := range m.Values {
			selKey := kv.Key.(*ast.StringNode).Value
			inner := kv.Value.(*ast.MappingNode)
			sub := make(map[string]config.ParamValue, len(inner.Values))
			for _, ikv := range inner.Values {
				pk := ikv.Key.(*ast.StringNode).Value
				pv, pErr := config.ParseParamValue(ikv.Value, fmt.Sprintf("%s.%s.%s", where, selKey, pk))
				if pErr != nil {
					return nil, pErr
				}
				sub[pk] = pv
			}
			out[selKey] = sub
		}
		return out, nil
	}

	// If any value is a mapping and keys are neither single-rule params nor valid selectors, decide whether
	// caller intended nested `{BAD_RULE: {...}}` (when `len(enableList) != 1`) or flat `{param: val}`.
	if len(enableList) != 1 {
		if allValuesAreMappings {
			out := make(map[string]map[string]config.ParamValue, len(m.Values))
			for _, kv := range m.Values {
				selKey := kv.Key.(*ast.StringNode).Value
				inner := kv.Value.(*ast.MappingNode)
				sub := make(map[string]config.ParamValue, len(inner.Values))
				for _, ikv := range inner.Values {
					pk := ikv.Key.(*ast.StringNode).Value
					pv, pErr := config.ParseParamValue(ikv.Value, fmt.Sprintf("%s.%s.%s", where, selKey, pk))
					if pErr != nil {
						return nil, pErr
					}
					sub[pk] = pv
				}
				out[selKey] = sub
			}
			return out, nil
		}
		return nil, fmt.Errorf("%w: %s: flat params mapping requires exactly 1 enabled rule selector, got %d",
			ErrTestFailure, where, len(enableList))
	}

	flat := make(map[string]config.ParamValue, len(m.Values))
	for _, kv := range m.Values {
		pk := kv.Key.(*ast.StringNode).Value
		pv, pErr := config.ParseParamValue(kv.Value, where+"."+pk)
		if pErr != nil {
			return nil, pErr
		}
		flat[pk] = pv
	}
	return map[string]map[string]config.ParamValue{
		enableList[0]: flat,
	}, nil
}

func runYAMLSuiteCases(
	ctx context.Context,
	suitePath string,
	suite *yamlTestSuite,
	hasPairedRuleFile bool,
	pairedLintRules []string,
	pairedBrkRules []string,
	ruleset *Ruleset,
	imported []*ImportedRuleset,
	ruleFilter map[string]bool,
) ([]TestCaseResult, error) {
	var out []TestCaseResult

	for _, tc := range suite.Cases {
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

		paramsMap, pErr := resolveYAMLCaseParams(tc.RawParamsNode, tc.ParamsWhere, enableList, kind, ruleset)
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
		var err error

		if kind == KindLint {
			srcMap, checked := buildCaseByteMap(tc.Files, tc.DepsFiles)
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
		wants := slices.Clone(tc.Want)
		for i := range wants {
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
				patched, fErr := ComputeFixedFiles(rep.Findings, newSrcLookup)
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

func compareExpectedFindings(got []Finding, want []expectedDiag) []string {
	gotSorted := slices.Clone(got)
	Sort(gotSorted)

	wantSorted := slices.Clone(want)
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
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Column, b.Column),
			strings.Compare(a.Rule, b.Rule),
			strings.Compare(a.Message, b.Message),
		)
	})

	usedGot := make([]bool, len(gotSorted))
	usedWant := make([]bool, len(wantSorted))

	matches := func(f Finding, w expectedDiag) bool {
		if f.Rule != w.Rule || f.Path != w.Path || f.Line != w.Line || f.Base != w.Base {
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

	for wi, w := range wantSorted {
		for gi, f := range gotSorted {
			if !usedGot[gi] && matches(f, w) {
				usedWant[wi] = true
				usedGot[gi] = true
				break
			}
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
		if w.Line > 0 {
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
