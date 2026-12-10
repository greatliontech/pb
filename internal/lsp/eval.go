package lsp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"
	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/workspace"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/gen"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

type publishedFixEdit struct {
	uri  uri.URI
	edit check.TextEdit
}

// publishedDiagnostic pairs a published `protocol.Diagnostic` with check/project metadata
// used by `textDocument/codeAction` (`REQ-editor-refactoring-and-actions`).
type publishedDiagnostic struct {
	diag             protocol.Diagnostic
	rule             string
	fixes            []publishedFixEdit
	projectRoot      string
	canCommentIgnore bool
}

type diagCollector struct {
	snap  *Snapshot
	enc   protocol.PositionEncodingKind
	diags map[uri.URI][]publishedDiagnostic
}

func newDiagCollector(snap *Snapshot) *diagCollector {
	var enc protocol.PositionEncodingKind
	if snap != nil {
		enc = snap.enc
	}
	return &diagCollector{
		snap:  snap,
		enc:   enc,
		diags: make(map[uri.URI][]publishedDiagnostic),
	}
}

func (dc *diagCollector) normalizeURI(u uri.URI) uri.URI {
	cu := uri.Canonicalize(string(u))
	if dc != nil && dc.snap != nil {
		if doc, ok := dc.snap.openByURI[cu]; ok && doc.absPath != "" {
			return dc.snap.fileURI(doc.absPath)
		}
		if abs, ok := uriToFilePath(cu); ok {
			return dc.snap.fileURI(abs)
		}
	}
	return cu
}

func (dc *diagCollector) hasPath(absPath string) bool {
	if dc == nil {
		return false
	}
	if dc.snap != nil {
		return len(dc.diags[dc.snap.fileURI(absPath)]) > 0
	}
	return len(dc.diags[filePathToURI(absPath)]) > 0
}

func (dc *diagCollector) add(u uri.URI, pd publishedDiagnostic) {
	if u == "" {
		return
	}
	cu := dc.normalizeURI(u)
	// Deduplicate identical diagnostics on the same URI.
	for _, existing := range dc.diags[cu] {
		if existing.diag.Range == pd.diag.Range &&
			existing.diag.Severity == pd.diag.Severity &&
			fmt.Sprint(existing.diag.Code) == fmt.Sprint(pd.diag.Code) &&
			fmt.Sprint(existing.diag.Message) == fmt.Sprint(pd.diag.Message) {
			return
		}
	}
	dc.diags[cu] = append(dc.diags[cu], pd)
}

func (s *Server) triggerEvaluation() {
	s.mu.Lock()
	if s.state != stateServing {
		s.mu.Unlock()
		return
	}
	s.gen++
	gen := s.gen
	snap := s.takeSnapshotLocked()
	if s.evalCancel != nil {
		s.evalCancel()
	}
	prevDone := s.evalDone
	evalCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.evalCancel = cancel
	s.evalDone = done
	s.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			if prevDone != nil {
				<-prevDone
			}
			close(done)
		}()
		s.runEvaluation(evalCtx, gen, snap)
	}()
}

var yamlLineColRe = regexp.MustCompile(`\[(\d+):(\d+)\]`)

func cleanYAMLDiagnosticMessage(err error) (int, int, string) {
	msg := err.Error()
	line1, col1 := 1, 1
	if m := yamlLineColRe.FindStringSubmatch(msg); len(m) == 3 {
		if l, lErr := strconv.Atoi(m[1]); lErr == nil && l > 0 {
			line1 = l
		}
		if c, cErr := strconv.Atoi(m[2]); cErr == nil && c > 0 {
			col1 = c
		}
	}
	// Strip verbose multi-line source snippet appended by `goccy/go-yaml` when present.
	if idx := strings.Index(msg, "\n"); idx >= 0 {
		msg = strings.TrimSpace(msg[:idx])
	}
	return line1, col1, msg
}

func rangeFrom1BasedUTF32(text []byte, startLine, startCol, endLine, endCol int, enc protocol.PositionEncodingKind) protocol.Range {
	if startLine <= 0 {
		return protocol.Range{}
	}
	if startCol <= 0 {
		startCol = 1
	}
	startB := protocol.PositionToByteOffset(text, protocol.Position{
		Line:      uint32(startLine - 1),
		Character: uint32(startCol - 1),
	}, protocol.PositionEncodingKindUTF32)

	var endB int
	if endLine >= startLine && (endLine > startLine || endCol > startCol) {
		endB = protocol.PositionToByteOffset(text, protocol.Position{
			Line:      uint32(endLine - 1),
			Character: uint32(max(0, endCol-1)),
		}, protocol.PositionEncodingKindUTF32)
	} else {
		// Highlight until end of token or line when only a start position was reported.
		endB = startB
		for endB < len(text) && text[endB] != '\n' && text[endB] != '\r' {
			endB++
		}
	}
	return protocol.ByteRange(text, startB, endB, enc)
}

func substringRangeInBytes(text []byte, needle string, enc protocol.PositionEncodingKind) protocol.Range {
	if needle != "" {
		if idx := bytes.Index(text, []byte(needle)); idx >= 0 {
			return protocol.ByteRange(text, idx, idx+len(needle), enc)
		}
	}
	return protocol.Range{}
}

func resolveSnapshotConfigOverride(rawConfigPath string, overlay *schema.Overlay) (*config.Manifest, string, string, []byte, error) {
	trimmed := strings.TrimSpace(rawConfigPath)
	if trimmed == "" {
		return nil, "", "", nil, nil
	}
	absCfg, cErr := canonicalFilePath(trimmed)
	if cErr != nil {
		return nil, "", "", nil, fmt.Errorf("--config %s: %w", rawConfigPath, cErr)
	}
	cfgDir := filepath.Dir(absCfg)
	raw, exists, isSym, rErr := overlay.ReadRegularFile(absCfg)
	switch {
	case rErr != nil:
		return nil, absCfg, cfgDir, nil, fmt.Errorf("--config %s: %w", rawConfigPath, rErr)
	case isSym:
		return nil, absCfg, cfgDir, nil, fmt.Errorf("--config %s: must be a regular file, not a symbolic link", rawConfigPath)
	case !exists:
		return nil, absCfg, cfgDir, nil, fmt.Errorf("--config %s: file does not exist", rawConfigPath)
	}
	m, pErr := config.ParseManifest(raw)
	if pErr != nil {
		return nil, absCfg, cfgDir, raw, pErr
	}
	return m, absCfg, cfgDir, raw, nil
}

func (s *Server) runEvaluation(ctx context.Context, gen uint64, snap *Snapshot) {
	overlay, err := snap.BuildOverlay()
	if err != nil || ctx.Err() != nil {
		return
	}

	dc := newDiagCollector(snap)

	cfgOverride, cfgPath, cfgDir, cfgRaw, cfgErr := resolveSnapshotConfigOverride(snap.configPath, overlay)
	cfgOverrideFailed := cfgErr != nil
	if cfgErr != nil && cfgPath != "" {
		l1, c1, msg := cleanYAMLDiagnosticMessage(cfgErr)
		var rng protocol.Range
		if cfgRaw != nil {
			rng = rangeFrom1BasedUTF32(cfgRaw, l1, c1, 0, 0, snap.enc)
		}
		dc.add(filePathToURI(cfgPath), publishedDiagnostic{
			diag: protocol.Diagnostic{
				Range:    rng,
				Severity: protocol.DiagnosticSeverityError,
				Source:   protocol.NewOptional("pb config"),
				Message:  protocol.String(msg),
			},
			projectRoot: cfgDir,
		})
	}

	specs := discoverEvalContexts(snap, overlay, s.cacheDir)

	s.mu.Lock()
	prevContexts := make(map[string]*contextState, len(s.contexts))
	maps.Copy(prevContexts, s.contexts)
	s.mu.Unlock()

	nextContexts := make(map[string]*contextState, len(specs))
	checkedRuleFiles := make(map[string]bool)

	type loadedSpec struct {
		spec evalContextSpec
		cs   *contextState
	}
	loaded := make([]loadedSpec, 0, len(specs))
	explicitRoots := make(map[string]bool, len(snap.workspaceFolders))
	for _, wf := range snap.workspaceFolders {
		if cf := canonicalDirPath(wf); cf != "" {
			explicitRoots[cf] = true
		}
	}
	ownedInAny := make(map[string]bool)
	unownedInAny := make(map[string]bool)
	ownedInExplicitRoot := make(map[string]bool)

	for _, spec := range specs {
		if ctx.Err() != nil {
			return
		}
		cs := s.loadContextWorld(ctx, overlay, spec, prevContexts[spec.key()], cfgOverride, cfgOverrideFailed, cfgPath, cfgDir, dc)
		if cs != nil && cs.world != nil {
			isExplicit := explicitRoots[canonicalDirPath(spec.rootDir)]
			for _, src := range cs.world.Sources {
				for _, hp := range src.ProtoHostPath {
					clean, cErr := canonicalFilePath(hp)
					if cErr != nil {
						continue
					}
					if src.IsOwned() {
						ownedInAny[clean] = true
						if isExplicit {
							ownedInExplicitRoot[clean] = true
						}
					} else {
						unownedInAny[clean] = true
					}
				}
			}
		}
		loaded = append(loaded, loadedSpec{spec: spec, cs: cs})
	}

	editableHostPaths := make(map[string]bool, len(ownedInAny))
	for clean := range ownedInAny {
		if !unownedInAny[clean] || ownedInExplicitRoot[clean] {
			editableHostPaths[clean] = true
		}
	}

	for _, item := range loaded {
		if ctx.Err() != nil {
			return
		}
		cs := s.evaluateLoadedContext(ctx, snap, overlay, item.cs, prevContexts[item.spec.key()], editableHostPaths, cfgOverride, cfgPath, cfgDir, dc, checkedRuleFiles)
		if cs != nil {
			nextContexts[item.spec.key()] = cs
		}
	}

	// Also check any standalone `*.rules.yaml` files inside workspace folders or open buffers
	// that were not already part of an evaluated project's ruleset, plus `*.test.yaml` suites
	// and machine `pb/config.yaml`.
	s.checkStandaloneRuleFiles(ctx, snap, overlay, cfgOverride, cfgDir, dc, checkedRuleFiles)
	var ownedProjectDirs []string
	for _, item := range loaded {
		if item.cs != nil && item.cs.world != nil {
			for _, src := range item.cs.world.Sources {
				if src.IsOwned() {
					if src.ModuleDir != "" {
						ownedProjectDirs = append(ownedProjectDirs, src.ModuleDir)
					}
					if src.IncludeDir != "" && src.IncludeDir != src.ModuleDir {
						ownedProjectDirs = append(ownedProjectDirs, src.IncludeDir)
					}
				}
			}
		}
	}
	s.validateTestSuiteAndMachineConfigFiles(snap, overlay, ownedProjectDirs, dc)

	if ctx.Err() != nil {
		return
	}

	if s.opts.HoldBeforePublish != nil {
		s.opts.HoldBeforePublish(gen)
	}

	s.pubMu.Lock()
	s.mu.Lock()
	if ctx.Err() != nil || gen != s.gen || s.state != stateServing || s.client == nil {
		s.mu.Unlock()
		s.pubMu.Unlock()
		return
	}

	s.contexts = nextContexts
	client := s.client
	serveCtx := s.serveCtx
	if serveCtx == nil {
		serveCtx = context.Background()
	}

	nextPublished := make(map[uri.URI][]protocol.Diagnostic, len(dc.diags))
	nextFixes := make(map[uri.URI][]publishedDiagnostic, len(dc.diags))
	for u, pds := range dc.diags {
		if len(pds) == 0 {
			continue
		}
		slices.SortStableFunc(pds, func(a, b publishedDiagnostic) int {
			return cmp.Or(
				cmp.Compare(a.diag.Range.Start.Line, b.diag.Range.Start.Line),
				cmp.Compare(a.diag.Range.Start.Character, b.diag.Range.Start.Character),
				strings.Compare(fmt.Sprint(a.diag.Code), fmt.Sprint(b.diag.Code)),
				strings.Compare(fmt.Sprint(a.diag.Message), fmt.Sprint(b.diag.Message)),
			)
		})
		rawDiags := make([]protocol.Diagnostic, len(pds))
		for i, pd := range pds {
			rawDiags[i] = pd.diag
		}
		nextPublished[u] = rawDiags
		nextFixes[u] = pds
	}

	// Compute all URIs to publish (newly non-empty URIs + previously non-empty URIs now cleared -> `[]`).
	var toPublish []protocol.PublishDiagnosticsParams
	allURIs := make(map[uri.URI]bool, len(s.published)+len(nextPublished))
	for u := range s.published {
		allURIs[u] = true
	}
	for u := range nextPublished {
		allURIs[u] = true
	}
	for _, u := range slices.SortedFunc(maps.Keys(allURIs), func(a, b uri.URI) int {
		return strings.Compare(string(a), string(b))
	}) {
		diags := nextPublished[u]
		if diags == nil {
			diags = []protocol.Diagnostic{}
		}
		var ver protocol.Optional[int32]
		if doc, ok := s.openDocs[u]; ok {
			ver = protocol.NewOptional(doc.version)
		}
		toPublish = append(toPublish, protocol.PublishDiagnosticsParams{
			URI:         u,
			Version:     ver,
			Diagnostics: diags,
		})
	}

	s.published = nextPublished
	s.diagFixes = nextFixes
	s.mu.Unlock()

	for i := range toPublish {
		_ = client.PublishDiagnostics(serveCtx, &toPublish[i])
	}
	s.pubMu.Unlock()

	if s.opts.OnEvaluated != nil {
		s.opts.OnEvaluated(gen)
	}
}

func (s *Server) loadContextWorld(
	ctx context.Context,
	overlay *schema.Overlay,
	spec evalContextSpec,
	prev *contextState,
	cfgOverride *config.Manifest,
	cfgOverrideFailed bool,
	cfgPath string,
	cfgDir string,
	dc *diagCollector,
) *contextState {
	cs := &contextState{
		spec: spec,
	}
	if prev != nil {
		cs.lastCompiling = prev.lastCompiling
		cs.lastProto = cmp.Or(prev.latest, prev.lastCompiling, prev.current, prev.lastProto)
		cs.lastWorld = prev.effectiveWorld()
	}
	if cfgOverrideFailed {
		return cs
	}

	wOpts := schema.WorldOptions{
		WorkingDir:        spec.rootDir,
		IncludeDirs:       spec.includeDirs,
		ForceManifestFree: spec.kind == ctxManifestFree,
		ConfigOverride:    cfgOverride,
		ConfigDir:         cfgDir,
		Overlay:           overlay,
		Cache:             s.modCache,
		TrustedRoot:       s.trustedRoot,
		OfflineOnly:       true,
		Getenv:            s.getenv,
	}
	world, err := schema.LoadWorld(ctx, wOpts)
	if err != nil {
		// Validate `pb.work`, `pb.yaml`, and `pb.lock` directly so syntax/schema errors on multiple
		// config files are reported on their exact files without double-parsing valid manifests.
		if spec.kind == ctxProject {
			s.validateProjectConfigFiles(spec.rootDir, overlay, dc)
		}
		s.recordWorldLoadError(spec.rootDir, cfgPath, cfgDir, overlay, err, dc)
		return cs
	}
	cs.world = world
	cs.lastWorld = world
	return cs
}

func (s *Server) evaluateLoadedContext(
	ctx context.Context,
	snap *Snapshot,
	overlay *schema.Overlay,
	cs *contextState,
	prev *contextState,
	editableHostPaths map[string]bool,
	cfgOverride *config.Manifest,
	cfgPath string,
	cfgDir string,
	dc *diagCollector,
	checkedRuleFiles map[string]bool,
) *contextState {
	if cs == nil || cs.world == nil {
		return cs
	}
	world := cs.world

	// Surface `unpinned` diagnostics on `pb.yaml` (or `pb.work` / `--config`) when declared requirements lack `pb.lock` / cache entries (`REQ-editor-snapshot-overlays`).
	for _, unp := range world.Unpinned {
		targetAbs := s.findDeclaringConfigForDep(world, cfgPath, unp.Path)
		raw, _, _, _ := overlay.ReadRegularFile(targetAbs)
		msg := fmt.Sprintf("dependency %s@%s is not pinned in pb.lock or cached locally (run `pb dep tidy` or `pb dep download`)", unp.Path, unp.Version)
		dc.add(filePathToURI(targetAbs), publishedDiagnostic{
			diag: protocol.Diagnostic{
				Range:    substringRangeInBytes(raw, unp.Path, snap.enc),
				Severity: protocol.DiagnosticSeverityError,
				Code:     protocol.String("unpinned"),
				Source:   protocol.NewOptional("pb mod"),
				Message:  protocol.String(msg),
			},
			rule:        "unpinned",
			projectRoot: cmp.Or(world.RootDir, cfgDir),
		})
	}

	// Validate owned `*.rules.yaml` files (YAML schema + `celEnv: 1` compile/type errors).
	s.validateWorldRuleFiles(ctx, world, overlay, cfgOverride, cfgDir, snap.enc, dc, checkedRuleFiles)

	// Compile `.proto` closure incrementally via `protoc-go/workspace` and collect diagnostics (`REQ-editor-diagnostics`).
	providers, ambErr := world.Providers()
	if ambErr != nil {
		var amb *schema.AmbiguousImportError
		if errors.As(ambErr, &amb) {
			for _, a := range amb.Paths {
				for _, src := range world.Sources {
					if hp := src.ProtoHostPath[a.Path]; hp != "" && src.IsOwned() {
						dc.add(filePathToURI(hp), publishedDiagnostic{
							diag: protocol.Diagnostic{
								Range:    protocol.Range{},
								Severity: protocol.DiagnosticSeverityError,
								Source:   protocol.NewOptional("pb compile"),
								Message:  protocol.String(fmt.Sprintf("ambiguous import path %q provided by %s", a.Path, strings.Join(a.Providers, " and "))),
							},
							projectRoot: world.RootDir,
						})
					}
				}
			}
		}
		return cs
	}

	var entries []string
	seenEntry := make(map[string]bool)
	for _, src := range world.Sources {
		if !src.IsOwned() {
			continue
		}
		for _, imp := range src.SortedProtos() {
			if !seenEntry[imp] {
				seenEntry[imp] = true
				entries = append(entries, imp)
			}
		}
	}
	slices.Sort(entries)

	descSet, descSig := schema.LoadManifestDescriptorSet(world, overlay, providers, cfgOverride, cfgDir)
	ws, wsSnap, roSig, wsErr := buildOrUpdateWorkspace(prev, world, providers, entries, editableHostPaths, descSet, descSig)
	if wsErr == nil {
		cs.ws = ws
		cs.wsSnap = wsSnap
		cs.readOnlySig = roSig
		cs.current = buildProtoContext(snap, world, wsSnap, editableHostPaths, s.wkt, snap.enc)
		cs.lastProto = cs.current
	}

	if len(entries) == 0 {
		cs.latest = cs.current
		cs.lastCompiling = cs.current
		s.validateWorldManifestOverridesCEL(ctx, world, overlay, cfgOverride, cfgPath, cfgDir, snap.enc, dc)
		s.runLiveLint(ctx, world, overlay, cfgOverride, cfgDir, providers, nil, snap.enc, dc)
		return cs
	}

	compRes, compileOK := s.compileEntriesForDiagnostics(ctx, world, wsSnap, descSet, providers, entries, snap.enc, dc)
	if !compileOK {
		s.validateWorldManifestOverridesCEL(ctx, world, overlay, cfgOverride, cfgPath, cfgDir, snap.enc, dc)
		if world.Mode == schema.ModeWorkspace && cfgOverride == nil {
			s.runLiveLint(ctx, world, overlay, cfgOverride, cfgDir, providers, nil, snap.enc, dc)
		}
		return cs
	}

	cs.latest = cs.current
	cs.lastCompiling = cs.current

	s.validateWorldManifestOverridesCEL(ctx, world, overlay, cfgOverride, cfgPath, cfgDir, snap.enc, dc)

	var precompiledSet *check.Set
	if compRes != nil && descSet == nil && world.Mode != schema.ModeWorkspace {
		if lintEntries, lErr := check.DefaultOwnedImportPaths(world); lErr == nil {
			precompiledSet = check.NewSetFromWorkspaceCompile(lintEntries, compRes)
		}
	}

	// Run live `pb lint` over the compiled world (`REQ-editor-diagnostics`).
	s.runLiveLint(ctx, world, overlay, cfgOverride, cfgDir, providers, precompiledSet, snap.enc, dc)

	return cs
}

func (s *Server) validateProjectConfigFiles(rootDir string, overlay *schema.Overlay, dc *diagCollector) {
	enc := dc.enc
	workPath := filepath.Join(rootDir, config.WorkFileName)
	if raw, exists, _, err := overlay.ReadRegularFile(workPath); err == nil && exists {
		wf, pErr := config.ParseWork(raw)
		if pErr != nil {
			l1, c1, msg := cleanYAMLDiagnosticMessage(pErr)
			dc.add(filePathToURI(workPath), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb config"),
					Message:  protocol.String(msg),
				},
				projectRoot: rootDir,
			})
		} else {
			for _, u := range wf.Use {
				memManifest := filepath.Join(rootDir, filepath.FromSlash(u), config.ManifestFileName)
				if mRaw, mExists, _, mErr := overlay.ReadRegularFile(memManifest); mErr == nil && mExists {
					if _, mpErr := config.ParseManifest(mRaw); mpErr != nil {
						l1, c1, msg := cleanYAMLDiagnosticMessage(mpErr)
						dc.add(filePathToURI(memManifest), publishedDiagnostic{
							diag: protocol.Diagnostic{
								Range:    rangeFrom1BasedUTF32(mRaw, l1, c1, 0, 0, enc),
								Severity: protocol.DiagnosticSeverityError,
								Source:   protocol.NewOptional("pb config"),
								Message:  protocol.String(msg),
							},
							projectRoot: rootDir,
						})
					}
				}
			}
		}
	} else {
		manifestPath := filepath.Join(rootDir, config.ManifestFileName)
		if raw, exists, _, err := overlay.ReadRegularFile(manifestPath); err == nil && exists {
			if _, pErr := config.ParseManifest(raw); pErr != nil {
				l1, c1, msg := cleanYAMLDiagnosticMessage(pErr)
				dc.add(filePathToURI(manifestPath), publishedDiagnostic{
					diag: protocol.Diagnostic{
						Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, enc),
						Severity: protocol.DiagnosticSeverityError,
						Source:   protocol.NewOptional("pb config"),
						Message:  protocol.String(msg),
					},
					projectRoot: rootDir,
				})
			}
		}
	}

	lockPath := filepath.Join(rootDir, config.LockFileName)
	if raw, exists, _, err := overlay.ReadRegularFile(lockPath); err == nil && exists {
		if _, pErr := config.ParseLock(raw); pErr != nil {
			l1, c1, msg := cleanYAMLDiagnosticMessage(pErr)
			dc.add(filePathToURI(lockPath), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb config"),
					Message:  protocol.String(msg),
				},
				projectRoot: rootDir,
			})
		}
	}
}

func (s *Server) validateWorldManifestOverridesCEL(
	ctx context.Context,
	world *schema.World,
	overlay *schema.Overlay,
	cfgOverride *config.Manifest,
	cfgPath string,
	cfgDir string,
	enc protocol.PositionEncodingKind,
	dc *diagCollector,
) {
	if world == nil {
		return
	}
	type manifestUnit struct {
		absPath        string
		baseDir        string
		manifest       *config.Manifest
		ownedRelDir    string
		hasOwnedRelDir bool
		multiUnit      bool
	}
	var units []manifestUnit
	seenPath := make(map[string]bool)
	addUnit := func(u manifestUnit) {
		clean, err := canonicalFilePath(u.absPath)
		if err != nil {
			return
		}
		if seenPath[clean] {
			return
		}
		seenPath[clean] = true
		u.absPath = clean
		units = append(units, u)
	}

	if cfgPath != "" {
		addUnit(manifestUnit{
			absPath:  cfgPath,
			baseDir:  cmp.Or(cfgDir, filepath.Dir(cfgPath)),
			manifest: cfgOverride,
		})
	} else if world.Mode != schema.ModeManifestFree {
		isWS := world.Mode == schema.ModeWorkspace
		for _, src := range world.Sources {
			if src.Kind == schema.SourceOwned && src.ModuleDir != "" {
				addUnit(manifestUnit{
					absPath:        filepath.Join(src.ModuleDir, config.ManifestFileName),
					baseDir:        src.ModuleDir,
					manifest:       src.Manifest,
					ownedRelDir:    src.RelDir,
					hasOwnedRelDir: isWS,
					multiUnit:      isWS,
				})
			}
		}
		if world.RootDir != "" {
			addUnit(manifestUnit{
				absPath:   filepath.Join(world.RootDir, config.ManifestFileName),
				baseDir:   world.RootDir,
				multiUnit: isWS,
			})
		}
	}

	hasCELOverride := func(overrides []config.OverrideSpec) bool {
		for _, ov := range overrides {
			if ov.CEL != "" {
				return true
			}
		}
		return false
	}

	for _, u := range units {
		m := u.manifest
		var raw []byte
		if m == nil {
			rBytes, exists, _, err := overlay.ReadRegularFile(u.absPath)
			if err != nil || !exists {
				continue
			}
			parsedM, pErr := config.ParseManifest(rBytes)
			if pErr != nil || parsedM == nil {
				continue
			}
			m = parsedM
			raw = rBytes
		}
		if m.Generate == nil {
			continue
		}
		checkJob := func(where string, job config.GenerateJob) {
			if !hasCELOverride(job.Overrides) {
				return
			}
			var compIn *gen.CompiledInputs
			if len(world.Unpinned) == 0 {
				if resolved, rErr := gen.ResolveInputs(ctx, gen.InputOptions{
					World:              world,
					BaseDir:            u.baseDir,
					Manifest:           m,
					Inputs:             job.Inputs,
					Overlay:            overlay,
					OwnedRelDir:        u.ownedRelDir,
					HasOwnedRelDir:     u.hasOwnedRelDir,
					MultiUnitWorkspace: u.multiUnit,
				}); rErr == nil {
					compIn = resolved
				}
			}
			errs := gen.ValidateOverridesCEL(compIn, job.Overrides)
			if len(errs) == 0 {
				return
			}
			if raw == nil {
				raw, _, _, _ = overlay.ReadRegularFile(u.absPath)
			}
			projRoot := world.RootDir
			if projRoot == "" {
				projRoot = u.baseDir
			}
			for _, i := range slices.Sorted(maps.Keys(errs)) {
				ov := job.Overrides[i]
				needle := strings.TrimSpace(ov.CEL)
				if nl := strings.IndexByte(needle, '\n'); nl >= 0 {
					needle = strings.TrimSpace(needle[:nl])
				}
				if needle == "" {
					needle = "overrides"
				}
				dc.add(filePathToURI(u.absPath), publishedDiagnostic{
					diag: protocol.Diagnostic{
						Range:    substringRangeInBytes(raw, needle, enc),
						Severity: protocol.DiagnosticSeverityError,
						Source:   protocol.NewOptional("pb config"),
						Message:  protocol.String(fmt.Sprintf("%s[%d].cel: %v", where, i, errs[i])),
					},
					projectRoot: projRoot,
				})
			}
		}
		checkJob("generate.overrides", m.Generate.GenerateJob)
		for _, jobName := range slices.Sorted(maps.Keys(m.Generate.Jobs)) {
			checkJob("generate.jobs."+jobName+".overrides", m.Generate.Jobs[jobName])
		}
	}
}

func (s *Server) recordWorldLoadError(rootDir, cfgPath, cfgDir string, overlay *schema.Overlay, err error, dc *diagCollector) {
	// If `validateProjectConfigFiles` already attached the exact YAML parse error, avoid duplicating on a fallback URI unless needed.
	projRoot := cmp.Or(cfgDir, rootDir)
	var candidates []string
	if cfgPath != "" {
		if cfgDir != "" {
			candidates = append(candidates, filepath.Join(cfgDir, config.LockFileName))
		}
		candidates = append(candidates, cfgPath)
	}
	candidates = append(candidates,
		filepath.Join(rootDir, config.WorkFileName),
		filepath.Join(rootDir, config.ManifestFileName),
		filepath.Join(rootDir, config.LockFileName),
	)
	errStr := err.Error()
	for _, cand := range candidates {
		if strings.Contains(errStr, cand) {
			if dc.hasPath(cand) {
				return
			}
			raw, _, _, _ := overlay.ReadRegularFile(cand)
			l1, c1, msg := cleanYAMLDiagnosticMessage(err)
			dc.add(filePathToURI(cand), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, dc.enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb config"),
					Message:  protocol.String(msg),
				},
				projectRoot: projRoot,
			})
			return
		}
	}
	if cfgPath != "" {
		if dc.hasPath(cfgPath) {
			return
		}
		if raw, exists, _, rErr := overlay.ReadRegularFile(cfgPath); rErr == nil && exists {
			l1, c1, msg := cleanYAMLDiagnosticMessage(err)
			dc.add(filePathToURI(cfgPath), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, dc.enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb config"),
					Message:  protocol.String(msg),
				},
				projectRoot: projRoot,
			})
			return
		}
	}
	for _, cand := range candidates {
		if raw, exists, _, rErr := overlay.ReadRegularFile(cand); rErr == nil && exists {
			if dc.hasPath(cand) {
				return
			}
			l1, c1, msg := cleanYAMLDiagnosticMessage(err)
			dc.add(filePathToURI(cand), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, dc.enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb config"),
					Message:  protocol.String(msg),
				},
				projectRoot: projRoot,
			})
			return
		}
	}
}

func (s *Server) findDeclaringConfigForDep(world *schema.World, cfgPath, modPath string) string {
	if cfgPath != "" {
		return cfgPath
	}
	for _, src := range world.Sources {
		if !src.IsOwned() || src.Manifest == nil {
			continue
		}
		if _, ok := src.Manifest.Deps[modPath]; ok {
			return filepath.Join(src.ModuleDir, config.ManifestFileName)
		}
	}
	for _, src := range world.Sources {
		if src.IsOwned() {
			p := filepath.Join(src.ModuleDir, config.ManifestFileName)
			if worldOverlayRegularExists(world, p) {
				return p
			}
		}
	}
	if world.Work != nil {
		return filepath.Join(world.RootDir, config.WorkFileName)
	}
	return filepath.Join(world.RootDir, config.ManifestFileName)
}

func worldOverlayRegularExists(world *schema.World, absPath string) bool {
	if world == nil {
		return false
	}
	for _, src := range world.Sources {
		if filepath.Join(src.ModuleDir, config.ManifestFileName) == absPath && src.Manifest != nil && !src.Synthesized {
			return true
		}
	}
	return false
}

func (s *Server) validateWorldRuleFiles(
	ctx context.Context,
	world *schema.World,
	overlay *schema.Overlay,
	cfgOverride *config.Manifest,
	cfgDir string,
	enc protocol.PositionEncodingKind,
	dc *diagCollector,
	checkedRuleFiles map[string]bool,
) {
	seenLocalRulesetDirs := make(map[string]bool)
	markChecked := func(ruleHosts map[string]string) {
		for _, hp := range ruleHosts {
			if clean, err := canonicalFilePath(hp); err == nil {
				checkedRuleFiles[clean] = true
			}
		}
	}

	for _, src := range world.Sources {
		if !src.IsOwned() {
			continue
		}
		effManifest := src.Manifest
		effModDir := src.ModuleDir
		if cfgOverride != nil {
			effManifest = cfgOverride
			effModDir = cmp.Or(cfgDir, src.ModuleDir)
		}

		declaredLocalDirs := schema.DeclaredLocalRulesetDirs(effManifest, effModDir, src.IncludeDir)

		// 1. Validate the module's own `<root>` rule files (excluding any nested local ruleset directories).
		if len(src.RuleFiles) > 0 {
			ruleBytes, ruleHosts := schema.FilterRootRuleFiles(src.IncludeDir, src.RuleFiles, src.RuleHostPath, declaredLocalDirs)
			if len(ruleBytes) > 0 {
				markChecked(ruleHosts)
				s.validateRuleFileSet(ctx, world, src.ModuleDir, src.Label, false, ruleBytes, ruleHosts, overlay, cfgOverride, cfgDir, enc, dc)
			}
		}

		// 2. Validate each declared local ruleset directory (`rulesets`) in its own scope.
		for _, absDir := range declaredLocalDirs {
			if seenLocalRulesetDirs[absDir] {
				continue
			}
			seenLocalRulesetDirs[absDir] = true
			res, rErr := schema.ReadLocalDir(absDir, schema.LocalDirOptions{Overlay: overlay})
			if rErr != nil || res == nil || len(res.Tree.RuleFiles) == 0 {
				continue
			}
			markChecked(res.Tree.RuleHostPath)
			s.validateRuleFileSet(ctx, world, res.ModuleDir, res.ModuleDir, false, res.Tree.RuleFiles, res.Tree.RuleHostPath, overlay, cfgOverride, cfgDir, enc, dc)
		}

		// 3. Validate extra-module `*.rules.yaml` files outside `<root>` grouped by directory (`perFileBaseDir = true`).
		if extraRules, eErr := schema.DiscoverExtraModuleRuleFiles(src.ModuleDir, src.IncludeDir, effManifest, effModDir, overlay); eErr == nil && len(extraRules) > 0 {
			type dirRules struct {
				bytes map[string][]byte
				hosts map[string]string
			}
			byDir := make(map[string]*dirRules)
			for _, er := range extraRules {
				dir := canonicalDirPath(er.BaseDir)
				dr := byDir[dir]
				if dr == nil {
					dr = &dirRules{
						bytes: make(map[string][]byte),
						hosts: make(map[string]string),
					}
					byDir[dir] = dr
				}
				leaf := filepath.Base(er.HostPath)
				dr.bytes[leaf] = er.Data
				dr.hosts[leaf] = er.HostPath
			}
			for _, dir := range slices.Sorted(maps.Keys(byDir)) {
				dr := byDir[dir]
				markChecked(dr.hosts)
				s.validateRuleFileSet(ctx, world, dir, dir, true, dr.bytes, dr.hosts, overlay, cfgOverride, cfgDir, enc, dc)
			}
		}
	}
}

func (s *Server) checkStandaloneRuleFiles(
	ctx context.Context,
	snap *Snapshot,
	overlay *schema.Overlay,
	cfgOverride *config.Manifest,
	cfgDir string,
	dc *diagCollector,
	checkedRuleFiles map[string]bool,
) {
	byDir := make(map[string]map[string]string) // dir -> rel -> absPath
	addCandidate := func(absFile string) {
		clean, err := canonicalFilePath(absFile)
		if err != nil || checkedRuleFiles[clean] {
			return
		}
		leaf := filepath.Base(clean)
		if !config.IsRuleFileName(leaf) {
			return
		}
		dir := canonicalDirPath(filepath.Dir(clean))
		if byDir[dir] == nil {
			byDir[dir] = make(map[string]string)
		}
		byDir[dir][leaf] = clean
		checkedRuleFiles[clean] = true
	}

	for _, absPath := range slices.Sorted(maps.Keys(snap.openDocs)) {
		addCandidate(absPath)
	}
	for _, rawFolder := range snap.workspaceFolders {
		folder := canonicalDirPath(rawFolder)
		if walked, err := overlay.WalkRegularFiles(folder, func(absSub, _ string) (bool, error) {
			b := filepath.Base(absSub)
			return b == ".git" || b == "@v" || b == "node_modules", nil
		}); err == nil {
			for rel, of := range walked {
				if config.IsRuleFileName(rel) {
					addCandidate(of.HostPath)
				}
			}
		}
	}

	for _, dir := range slices.Sorted(maps.Keys(byDir)) {
		filesMap := byDir[dir]
		ruleBytes := make(map[string][]byte, len(filesMap))
		ruleHosts := make(map[string]string, len(filesMap))
		for rel, absPath := range filesMap {
			if raw, exists, _, err := overlay.ReadRegularFile(absPath); err == nil && exists {
				ruleBytes[rel] = raw
				ruleHosts[rel] = absPath
			}
		}
		if len(ruleBytes) > 0 {
			s.validateRuleFileSet(ctx, nil, dir, dir, true, ruleBytes, ruleHosts, overlay, cfgOverride, cfgDir, snap.enc, dc)
		}
	}
}

func (s *Server) validateTestSuiteAndMachineConfigFiles(
	snap *Snapshot,
	overlay *schema.Overlay,
	ownedProjectDirs []string,
	dc *diagCollector,
) {
	cleanCache := canonicalDirPath(s.cacheDir)
	isUnderCache := func(dir string) bool {
		if cleanCache == "" {
			return false
		}
		rel, err := filepath.Rel(cleanCache, dir)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}

	testFiles := make(map[string]bool)
	addTestCandidate := func(absFile string) {
		clean, err := canonicalFilePath(absFile)
		if err != nil || testFiles[clean] || isUnderCache(filepath.Dir(clean)) {
			return
		}
		if config.IsTestFileName(clean) {
			testFiles[clean] = true
		}
	}

	for _, absPath := range slices.Sorted(maps.Keys(snap.openDocs)) {
		addTestCandidate(absPath)
	}
	scanDirs := make([]string, 0, len(snap.workspaceFolders)+len(ownedProjectDirs))
	seenDir := make(map[string]bool)
	for _, rawDir := range slices.Concat(snap.workspaceFolders, ownedProjectDirs) {
		dir := canonicalDirPath(rawDir)
		if dir == "" || seenDir[dir] || isUnderCache(dir) {
			continue
		}
		seenDir[dir] = true
		scanDirs = append(scanDirs, dir)
	}
	for _, dir := range scanDirs {
		if walked, err := overlay.WalkRegularFiles(dir, func(absSub, _ string) (bool, error) {
			b := filepath.Base(absSub)
			return b == ".git" || b == "@v" || b == "node_modules" || isUnderCache(absSub), nil
		}); err == nil {
			for rel, of := range walked {
				if config.IsTestFileName(rel) {
					addTestCandidate(of.HostPath)
				}
			}
		}
	}

	for _, absFile := range slices.Sorted(maps.Keys(testFiles)) {
		raw, exists, isSym, err := overlay.ReadRegularFile(absFile)
		if err != nil || !exists || isSym {
			continue
		}
		if _, _, pErr := config.ParseTestSuiteWithDoc(raw, filepath.Base(absFile)); pErr != nil {
			l1, c1, msg := cleanYAMLDiagnosticMessage(pErr)
			dc.add(filePathToURI(absFile), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, snap.enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb config"),
					Message:  protocol.String(msg),
				},
				projectRoot: filepath.Dir(absFile),
			})
		}
	}

	machineCfgFiles := make(map[string]bool)
	if defCfg, hasDef, err := config.DefaultMachineConfigPath(runtime.GOOS, s.getenv); err == nil && hasDef {
		if cleanDef, cErr := canonicalFilePath(defCfg); cErr == nil {
			if _, isOpen := snap.openDocs[cleanDef]; isOpen {
				machineCfgFiles[cleanDef] = true
			} else {
				for _, rawFolder := range snap.workspaceFolders {
					folder := canonicalDirPath(rawFolder)
					if rel, rErr := filepath.Rel(folder, cleanDef); rErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						machineCfgFiles[cleanDef] = true
						break
					}
				}
			}
		}
	}
	for _, absPath := range slices.Sorted(maps.Keys(snap.openDocs)) {
		if !isUnderCache(filepath.Dir(absPath)) && config.IsMachineConfigPath(absPath) {
			machineCfgFiles[absPath] = true
		}
	}
	for _, absCfg := range slices.Sorted(maps.Keys(machineCfgFiles)) {
		raw, exists, isSym, err := overlay.ReadRegularFile(absCfg)
		if err != nil || !exists || isSym {
			continue
		}
		if _, _, pErr := config.ParseMachineConfigWithDoc(raw, "config file "+absCfg); pErr != nil {
			l1, c1, msg := cleanYAMLDiagnosticMessage(pErr)
			dc.add(filePathToURI(absCfg), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, snap.enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb config"),
					Message:  protocol.String(msg),
				},
				projectRoot: filepath.Dir(absCfg),
			})
		}
	}
}

func (s *Server) validateRuleFileSet(
	ctx context.Context,
	world *schema.World,
	baseDir string,
	label string,
	perFileBaseDir bool,
	ruleBytes map[string][]byte,
	ruleHosts map[string]string,
	overlay *schema.Overlay,
	cfgOverride *config.Manifest,
	cfgDir string,
	enc protocol.PositionEncodingKind,
	dc *diagCollector,
) {
	projRoot := cmp.Or(cfgDir, baseDir)
	if world != nil && world.RootDir != "" {
		projRoot = world.RootDir
	}

	// Memoize rule-file validation by `(enc, projRoot, sorted rel -> hostPath + bytes)` when no `imports` are declared.
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00", enc, projRoot)
	for _, rel := range slices.Sorted(maps.Keys(ruleBytes)) {
		raw := ruleBytes[rel]
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00", rel, ruleHosts[rel], len(raw))
		_, _ = h.Write(raw)
	}
	var memoKey [32]byte
	copy(memoKey[:], h.Sum(nil))

	if cached, ok := s.getRuleMemo(memoKey); ok {
		for u, pds := range cached {
			for _, pd := range pds {
				dc.add(u, pd)
			}
		}
		return
	}

	hasExternalImport := false
	parentDC := dc
	subDC := &diagCollector{
		enc:   enc,
		diags: make(map[uri.URI][]publishedDiagnostic),
	}
	defer func() {
		for u, pds := range subDC.diags {
			for _, pd := range pds {
				parentDC.add(u, pd)
			}
		}
		if !hasExternalImport {
			cloned := make(map[uri.URI][]publishedDiagnostic, len(subDC.diags))
			for u, pds := range subDC.diags {
				cloned[u] = slices.Clone(pds)
			}
			s.putRuleMemo(memoKey, cloned)
		}
	}()
	dc = subDC

	// Step 1: Parse each `.rules.yaml` file individually for exact YAML/schema error attribution.
	validBytes := make(map[string][]byte, len(ruleBytes))
	for _, rel := range slices.Sorted(maps.Keys(ruleBytes)) {
		raw := ruleBytes[rel]
		hp := ruleHosts[rel]
		rf, pErr := config.ParseRuleFile(raw)
		if pErr != nil {
			l1, c1, msg := cleanYAMLDiagnosticMessage(pErr)
			dc.add(filePathToURI(hp), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rangeFrom1BasedUTF32(raw, l1, c1, 0, 0, enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb rules"),
					Message:  protocol.String(msg),
				},
				projectRoot: projRoot,
			})
			continue
		}
		if len(rf.Imports) > 0 {
			hasExternalImport = true
		}
		validBytes[rel] = raw
	}
	if len(validBytes) == 0 {
		return
	}

	// Step 2: Build ruleset scope & resolve imports offline.
	var trustOv *config.TrustConfig
	var repOv map[string]mod.ResolvedReplace
	if cfgOverride != nil {
		trustOv = cfgOverride.Trust
		if len(cfgOverride.Replace) > 0 {
			repOv, _ = mod.ComposeReplacements(cmp.Or(cfgDir, baseDir), nil, []config.MemberManifest{{UseDir: ".", Manifest: cfgOverride}})
		}
	}
	var unpinnedFromFile string
	rulesetIdentity := "lsp:" + baseDir
	ruleset, bErr := check.BuildRulesetFromFiles(rulesetIdentity, label, validBytes, func(imp config.RulesetImport, fromFile string) (*check.RulesetScope, error) {
		impBaseDir := baseDir
		if perFileBaseDir && ruleHosts[fromFile] != "" {
			impBaseDir = filepath.Dir(ruleHosts[fromFile])
		}
		loaded, _, lErr := check.LoadRulesets(ctx, check.RulesetLoadOptions{
			World:                world,
			BaseDir:              impBaseDir,
			TrustOverride:        trustOv,
			ReplacementsOverride: repOv,
			Overlay:              overlay,
			Cache:                s.modCache,
			TrustedRoot:          s.trustedRoot,
			OfflineOnly:          true,
			UpdateLock:           false,
			Getenv:               s.getenv,
		}, []config.RulesetImport{imp})
		if lErr != nil {
			unpinnedFromFile = fromFile
			return nil, lErr
		}
		return loaded[0].Ruleset.Scope, nil
	})
	if bErr != nil {
		targetRel := unpinnedFromFile
		needle := ""
		var fnErr *check.FunctionCompileError
		if errors.As(bErr, &fnErr) && fnErr.ScopeIdentity == rulesetIdentity && fnErr.File != "" {
			if _, ok := ruleHosts[fnErr.File]; ok {
				targetRel = fnErr.File
				needle = fnErr.Name
			}
		}
		if targetRel == "" {
			for _, rel := range slices.Sorted(maps.Keys(validBytes)) {
				if strings.Contains(bErr.Error(), "("+rel+")") || strings.Contains(bErr.Error(), rel) {
					targetRel = rel
					break
				}
			}
		}
		if targetRel == "" {
			targetRel = slices.Sorted(maps.Keys(validBytes))[0]
		}
		hp := ruleHosts[targetRel]
		raw := validBytes[targetRel]
		isUnpinned := errors.Is(bErr, check.ErrOfflineUnpinned)
		code := protocol.ProgressToken(nil)
		ruleStr := ""
		rng := protocol.Range{}
		if isUnpinned {
			code = protocol.String("unpinned")
			ruleStr = "unpinned"
			rng = substringRangeInBytes(raw, "imports", enc)
		} else if needle != "" {
			rng = substringRangeInBytes(raw, needle, enc)
		}
		dc.add(filePathToURI(hp), publishedDiagnostic{
			diag: protocol.Diagnostic{
				Range:    rng,
				Severity: protocol.DiagnosticSeverityError,
				Code:     code,
				Source:   protocol.NewOptional("pb rules"),
				Message:  protocol.String(bErr.Error()),
			},
			rule:        ruleStr,
			projectRoot: projRoot,
		})
		return
	}

	// Step 3: Compile all helper functions and rules in `celEnv: 1` (passing empty `oldSet` too so `breaking` rules typecheck!).
	env, eErr := check.NewEnv(check.NewSet(nil), check.NewSet(nil))
	if eErr != nil {
		return
	}
	if len(ruleset.Rules) == 0 && len(ruleset.Scope.Functions) > 0 {
		// Force helper function compilation even when a `.rules.yaml` library defines only `functions:`.
		dummy := &check.ResolvedRule{
			RuleDefinition: check.RuleDefinition{
				CELEnv:   check.Version,
				ID:       "__FUNCTIONS_CHECK__",
				Kind:     check.KindLint,
				Target:   check.TargetFile,
				Severity: check.SeverityError,
				CEL:      "true",
				Message:  config.RuleMessage{Text: "ok"},
				Scope:    ruleset.Scope,
			},
		}
		if _, cErr := env.CompileRule(dummy); cErr != nil {
			targetRel := ruleset.Scope.Functions[0].File
			needle := "cel:"
			var fnErr *check.FunctionCompileError
			if errors.As(cErr, &fnErr) && fnErr.ScopeIdentity == ruleset.Identity && fnErr.File != "" {
				if _, ok := ruleHosts[fnErr.File]; ok {
					targetRel = fnErr.File
					if fnErr.Name != "" {
						needle = fnErr.Name
					}
				}
			}
			hp := ruleHosts[targetRel]
			raw := validBytes[targetRel]
			dc.add(filePathToURI(hp), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    substringRangeInBytes(raw, needle, enc),
					Severity: protocol.DiagnosticSeverityError,
					Source:   protocol.NewOptional("pb cel"),
					Message:  protocol.String(cErr.Error()),
				},
				projectRoot: projRoot,
			})
		}
		return
	}

	for _, rd := range ruleset.Rules {
		if _, cErr := env.CompileRule(&check.ResolvedRule{RuleDefinition: rd}); cErr != nil {
			targetRel := rd.File
			needle := rd.ID
			var diagCode protocol.ProgressToken = protocol.String(rd.ID)
			var fnErr *check.FunctionCompileError
			if errors.As(cErr, &fnErr) && fnErr.ScopeIdentity == ruleset.Identity && fnErr.File != "" {
				if _, ok := ruleHosts[fnErr.File]; ok {
					targetRel = fnErr.File
					if fnErr.Name != "" {
						needle = fnErr.Name
					}
					diagCode = nil
				}
			}
			hp := ruleHosts[targetRel]
			raw := validBytes[targetRel]
			dc.add(filePathToURI(hp), publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    substringRangeInBytes(raw, needle, enc),
					Severity: protocol.DiagnosticSeverityError,
					Code:     diagCode,
					Source:   protocol.NewOptional("pb cel"),
					Message:  protocol.String(cErr.Error()),
				},
				projectRoot: projRoot,
			})
		}
	}
}

func buildOrUpdateWorkspace(
	prev *contextState,
	world *schema.World,
	providers map[string]int,
	ownedEntries []string,
	editableHostPaths map[string]bool,
	descSet *descriptor.Set,
	descSig [32]byte,
) (*workspace.Workspace, *workspace.Snapshot, [32]byte, error) {
	editableSet := make(map[string]bool, len(ownedEntries))
	for _, p := range ownedEntries {
		editableSet[p] = true
	}
	var editableFiles []string
	var extEditableFiles []string
	var readOnlyFiles []string
	for imp, srcIdx := range providers {
		if schema.IsWellKnownImport(imp) {
			continue
		}
		src := world.Sources[srcIdx]
		isExtEditable := false
		if !editableSet[imp] && len(editableHostPaths) > 0 {
			if hp := src.ProtoHostPath[imp]; hp != "" {
				if clean, err := canonicalFilePath(hp); err == nil && editableHostPaths[clean] {
					isExtEditable = true
				}
			}
		}
		if editableSet[imp] || isExtEditable {
			editableSet[imp] = true
			editableFiles = append(editableFiles, imp)
			if isExtEditable {
				extEditableFiles = append(extEditableFiles, imp)
			}
		} else {
			readOnlyFiles = append(readOnlyFiles, imp)
		}
	}
	slices.Sort(editableFiles)
	slices.Sort(extEditableFiles)
	slices.Sort(readOnlyFiles)

	roHash := sha256.New()
	_, _ = roHash.Write(descSig[:])
	if descSet != nil {
		_, _ = roHash.Write([]byte{1})
	} else {
		_, _ = roHash.Write([]byte{0})
	}
	for _, imp := range extEditableFiles {
		_, _ = fmt.Fprintf(roHash, "ext-edit:%s\x00", imp)
	}
	for _, imp := range readOnlyFiles {
		raw := world.Sources[providers[imp]].ProtoFiles[imp]
		_, _ = fmt.Fprintf(roHash, "ro:%s\x00%d\x00", imp, len(raw))
		_, _ = roHash.Write(raw)
	}
	var roSig [32]byte
	copy(roSig[:], roHash.Sum(nil))

	if prev != nil && prev.ws != nil && prev.readOnlySig == roSig {
		snap := prev.ws.Snapshot()
		reusable := true
		for _, basePath := range snap.Files() {
			if !editableSet[basePath] {
				next, dErr := snap.Delete(basePath)
				if dErr != nil {
					reusable = false
					break
				}
				snap = next
			}
		}
		if reusable {
			for _, p := range editableFiles {
				raw := world.Sources[providers[p]].ProtoFiles[p]
				next, oErr := snap.Open(p, raw)
				if oErr != nil {
					reusable = false
					break
				}
				snap = next
			}
		}
		if reusable {
			return prev.ws, snap, roSig, nil
		}
	}

	baseMap := make(map[string][]byte, len(providers))
	for imp, srcIdx := range providers {
		if schema.IsWellKnownImport(imp) {
			continue
		}
		baseMap[imp] = world.Sources[srcIdx].ProtoFiles[imp]
	}
	res, err := source.NewMap(baseMap)
	if err != nil {
		return nil, nil, roSig, err
	}
	ws, err := workspace.New(workspace.Options{
		Resolver:               res,
		Files:                  editableFiles,
		ReadOnlyFiles:          readOnlyFiles,
		Descriptors:            descSet,
		IncludeStandardImports: true,
	})
	if err != nil {
		return nil, nil, roSig, err
	}
	return ws, ws.Snapshot(), roSig, nil
}

func (s *Server) compileEntriesForDiagnostics(
	ctx context.Context,
	world *schema.World,
	wsSnap *workspace.Snapshot,
	descSet *descriptor.Set,
	providers map[string]int,
	entries []string,
	enc protocol.PositionEncodingKind,
	dc *diagCollector,
) (*workspace.CompileResult, bool) {
	if ctx.Err() != nil || wsSnap == nil {
		return nil, false
	}

	// First check reachable closure for unsatisfied imports (`UnsatisfiedImportError`) using `wsSnap`'s memoized CSTs.
	queue := slices.Clone(entries)
	visited := make(map[string]bool, len(entries))
	hasUnsatisfied := false

	for head := 0; head < len(queue); head++ {
		p := queue[head]
		if visited[p] || schema.IsWellKnownImport(p) {
			continue
		}
		visited[p] = true
		srcIdx, ok := providers[p]
		if !ok {
			continue
		}
		modSrc := world.Sources[srcIdx]
		raw := modSrc.ProtoFiles[p]
		tree, tErr := wsSnap.Tree(p)
		if tErr != nil || tree == nil {
			continue
		}
		for impDecl := range tree.View().Imports() {
			impStr, okPath := impDecl.UnquotedPath()
			if !okPath || schema.IsWellKnownImport(impStr) {
				continue
			}
			_, exists := providers[impStr]
			if !exists && descSet != nil {
				if df, okD := descSet.FileByPath(impStr); okD && df != nil && !df.IsPlaceholder() {
					exists = true
				} else if fd, fErr := descSet.FindFileByPath(impStr); fErr == nil && fd != nil && !fd.IsPlaceholder() {
					exists = true
				}
			}
			if !exists {
				hasUnsatisfied = true
				hp := modSrc.ProtoHostPath[p]
				if hp != "" {
					sp := impDecl.Node().Span()
					var rng protocol.Range
					if sp.End > sp.Start && sp.Start >= 0 && sp.End <= len(raw) {
						rng = protocol.ByteRange(raw, sp.Start, sp.End, enc)
					} else {
						rng = substringRangeInBytes(raw, impStr, enc)
					}
					dc.add(filePathToURI(hp), publishedDiagnostic{
						diag: protocol.Diagnostic{
							Range:    rng,
							Severity: protocol.DiagnosticSeverityError,
							Source:   protocol.NewOptional("pb compile"),
							Message:  protocol.String(fmt.Sprintf("unsatisfied import %q: no root or dependency provides this file%s", impStr, schema.FormatUnsatisfiedImportHint(impStr))),
						},
						projectRoot: world.RootDir,
					})
				}
				continue
			}
			if !visited[impStr] {
				queue = append(queue, impStr)
			}
		}
	}

	compRes, err := wsSnap.Compile(entries, workspace.CompileOptions{
		IncludeImports:      true,
		IncludeSourceInfo:   true,
		RetainSourceOptions: true,
		Partial:             true,
	})
	if compRes == nil || compRes.HasErrors() || err != nil || hasUnsatisfied {
		if compRes != nil {
			for _, d := range compRes.Diagnostics() {
				if d.Severity != diag.SeverityError {
					continue
				}
				if hasUnsatisfied && d.Code == compile.CodeImportNotFound {
					continue
				}
				idx, ok := providers[d.File]
				if !ok {
					continue
				}
				src := world.Sources[idx]
				hp := src.ProtoHostPath[d.File]
				if hp == "" {
					continue
				}
				raw := src.ProtoFiles[d.File]
				sOff := min(max(0, d.Span.Start), len(raw))
				eOff := d.Span.End
				if eOff <= sOff && sOff < len(raw) {
					eOff = sOff + 1
				}
				eOff = min(max(sOff, eOff), len(raw))
				rng := protocol.ByteRange(raw, sOff, eOff, enc)
				dc.add(filePathToURI(hp), publishedDiagnostic{
					diag: protocol.Diagnostic{
						Range:    rng,
						Severity: protocol.DiagnosticSeverityError,
						Source:   protocol.NewOptional("pb compile"),
						Message:  protocol.String(d.Message),
					},
					projectRoot: world.RootDir,
				})
			}
		}
		return nil, false
	}
	return compRes, true
}

func (s *Server) runLiveLint(
	ctx context.Context,
	world *schema.World,
	overlay *schema.Overlay,
	cfgOverride *config.Manifest,
	cfgDir string,
	providers map[string]int,
	precompiledSet *check.Set,
	enc protocol.PositionEncodingKind,
	dc *diagCollector,
) {
	runUnit := func(targets []string, unitManifestPath string, disallow bool, pre *check.Set) {
		rep, err := check.Lint(ctx, check.LintOptions{
			World:          world,
			Targets:        targets,
			ConfigOverride: cfgOverride,
			ConfigDir:      cfgDir,
			PrecompiledSet: pre,
			Overlay:        overlay,
			Cache:          s.modCache,
			TrustedRoot:    s.trustedRoot,
			OfflineOnly:    true,
			UpdateLock:     false,
			Getenv:         s.getenv,
		})
		if err != nil {
			var compErr *compile.Error
			if errors.As(err, &compErr) || errors.Is(err, schema.ErrUnsatisfiedImport) || errors.Is(err, schema.ErrAmbiguousImport) {
				return
			}
			if unitManifestPath != "" {
				raw, exists, _, _ := overlay.ReadRegularFile(unitManifestPath)
				if exists {
					isUnpinned := errors.Is(err, check.ErrOfflineUnpinned)
					var code protocol.ProgressToken
					ruleStr := ""
					if isUnpinned {
						code = protocol.String("unpinned")
						ruleStr = "unpinned"
					}
					dc.add(filePathToURI(unitManifestPath), publishedDiagnostic{
						diag: protocol.Diagnostic{
							Range:    substringRangeInBytes(raw, "rulesets", enc),
							Severity: protocol.DiagnosticSeverityError,
							Code:     code,
							Source:   protocol.NewOptional("pb lint"),
							Message:  protocol.String(err.Error()),
						},
						rule:        ruleStr,
						projectRoot: cmp.Or(world.RootDir, cfgDir),
					})
				}
			}
			return
		}
		for _, f := range rep.Findings {
			sev := protocol.DiagnosticSeverityError
			if f.Severity == check.SeverityWarning {
				sev = protocol.DiagnosticSeverityWarning
			}
			var targetURI uri.URI
			var rng protocol.Range
			canIgnore := false
			if f.Path != "" {
				if srcIdx, ok := providers[f.Path]; ok {
					src := world.Sources[srcIdx]
					if hp := src.ProtoHostPath[f.Path]; hp != "" {
						targetURI = filePathToURI(hp)
						raw := src.ProtoFiles[f.Path]
						rng = rangeFrom1BasedUTF32(raw, f.Line, f.Column, f.EndLine, f.EndColumn, enc)
						canIgnore = !disallow && f.Line > 0 && src.IsOwned()
					}
				}
			} else if unitManifestPath != "" {
				if _, exists, _, rErr := overlay.ReadRegularFile(unitManifestPath); rErr == nil && exists {
					targetURI = filePathToURI(unitManifestPath)
				}
			}
			if targetURI == "" {
				// Fallback for unlocated `target: set` finding in manifest-free mode: attach to first owned `.proto`.
				for _, src := range world.Sources {
					if src.IsOwned() {
						for _, imp := range src.SortedProtos() {
							if hp := src.ProtoHostPath[imp]; hp != "" {
								targetURI = filePathToURI(hp)
								break
							}
						}
					}
					if targetURI != "" {
						break
					}
				}
			}
			if targetURI == "" {
				continue
			}
			var fixes []publishedFixEdit
			if rawFixes := f.AllFixes(); len(rawFixes) > 0 {
				fixes = make([]publishedFixEdit, 0, len(rawFixes))
				allMapped := true
				for _, ed := range rawFixes {
					edPath := cmp.Or(ed.Path, f.Path)
					if edPath == "" {
						allMapped = false
						break
					}
					srcIdx, ok := providers[edPath]
					if !ok || !world.Sources[srcIdx].IsOwned() {
						allMapped = false
						break
					}
					hp := world.Sources[srcIdx].ProtoHostPath[edPath]
					if hp == "" {
						allMapped = false
						break
					}
					fixes = append(fixes, publishedFixEdit{uri: dc.normalizeURI(filePathToURI(hp)), edit: ed})
				}
				if !allMapped {
					fixes = nil
				}
			}
			dc.add(targetURI, publishedDiagnostic{
				diag: protocol.Diagnostic{
					Range:    rng,
					Severity: sev,
					Code:     protocol.String(f.Rule),
					Source:   protocol.NewOptional("pb lint"),
					Message:  protocol.String(f.Message),
				},
				rule:             f.Rule,
				fixes:            fixes,
				projectRoot:      cmp.Or(world.RootDir, cfgDir),
				canCommentIgnore: canIgnore,
			})
		}
	}

	if world.Mode == schema.ModeWorkspace && cfgOverride == nil {
		for _, src := range world.Sources {
			if !src.IsOwned() {
				continue
			}
			if len(src.ProtoFiles) == 0 && (src.Manifest == nil || (len(src.Manifest.Rulesets) == 0 && (src.Manifest.Lint == nil || len(src.Manifest.Lint.Inputs) == 0))) {
				continue
			}
			disallow := src.Manifest != nil && src.Manifest.Lint != nil && src.Manifest.Lint.DisallowCommentIgnores
			mPath := filepath.Join(src.ModuleDir, config.ManifestFileName)
			runUnit([]string{src.IncludeDir}, mPath, disallow, nil)
		}
		return
	}

	mPath := ""
	disallow := false
	if cfgOverride != nil && strings.TrimSpace(dc.snap.configPath) != "" {
		mPath, _ = canonicalFilePath(dc.snap.configPath)
		disallow = cfgOverride.Lint != nil && cfgOverride.Lint.DisallowCommentIgnores
	} else if world.Mode == schema.ModeStandalone {
		mPath = filepath.Join(world.RootDir, config.ManifestFileName)
		for _, src := range world.Sources {
			if src.IsOwned() && src.Manifest != nil && src.Manifest.Lint != nil {
				disallow = src.Manifest.Lint.DisallowCommentIgnores
			}
		}
	}
	runUnit(nil, mPath, disallow, precompiledSet)
}
