// Package lsp implements pb's Language Server Protocol server (`pb lsp`,
// docs/specs/lsp.md) over `github.com/greatliontech/lsp`.
//
// A single server process dynamically serves multi-folder workspaces, monorepos
// containing multiple independent `pb.yaml` or `pb.work` roots, and manifest-free
// `.proto` directories. Passive evaluation operates strictly offline over immutable
// in-memory snapshots (`schema.Overlay`) without mutating project files or `pb.lock`
// on disk; dependency reconciliation runs only on explicit user-invoked
// `pb.dep.tidy` / `pb.dep.download` commands.
package lsp

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/lsp/protocol"
	"github.com/greatliontech/lsp/uri"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

// openDoc records an editor-open document buffer and its negotiated LSP version.
type openDoc struct {
	uri     uri.URI
	absPath string
	version int32
	seq     uint64
	text    []byte
}

type clientFolder struct {
	rawDir   string
	canonDir string
}

// Snapshot captures an immutable point-in-time view of all workspace folders,
// watched/workspace filesystem lifecycle deltas (`fsDelta`), open editor buffers
// (`openDocs`), and the negotiated position encoding (`REQ-editor-snapshot-overlays`).
type Snapshot struct {
	gen                 uint64
	enc                 protocol.PositionEncodingKind
	snippetSupport      bool
	snippetAdjustIndent bool
	snippetSupportsAsIs bool
	snippetAsIsOnly     bool
	workspaceFolders    []string
	folderAliases       map[string]string // canonical folder dir -> client-spelled absolute folder dir
	includeDirs         []string
	configPath          string
	fsDelta             *schema.Overlay
	openDocs            map[string]openDoc // canonical absPath -> openDoc
	openByURI           map[uri.URI]openDoc
}

// BuildOverlay composes `fsDelta` (watched/workspace create, delete, rename deltas)
// underneath `openDocs` (open editor buffers) into a single immutable `*schema.Overlay`
// (`REQ-editor-snapshot-overlays`).
func (s *Snapshot) BuildOverlay() (*schema.Overlay, error) {
	ov := s.fsDelta.Clone()
	if ov == nil {
		ov = schema.NewOverlay()
	}
	for _, absPath := range slices.Sorted(maps.Keys(s.openDocs)) {
		doc := s.openDocs[absPath]
		next, err := ov.WithFile(absPath, doc.text)
		if err != nil {
			return nil, err
		}
		ov = next
	}
	return ov, nil
}

// ReadBytes reads the effective bytes for `absPath` from the snapshot (`openDocs`
// first, then `fsDelta`, then disk) without mutating disk (`REQ-editor-snapshot-overlays`).
func (s *Snapshot) ReadBytes(absPath string) ([]byte, bool, error) {
	clean, err := canonicalFilePath(absPath)
	if err != nil {
		return nil, false, err
	}
	if doc, ok := s.openDocs[clean]; ok {
		return slices.Clone(doc.text), true, nil
	}
	ov, err := s.BuildOverlay()
	if err != nil {
		return nil, false, err
	}
	raw, exists, isSym, err := ov.ReadRegularFile(clean)
	if err != nil {
		return nil, false, err
	}
	if !exists || isSym {
		return nil, false, nil
	}
	return raw, true, nil
}

// OpenDocForURI returns a copy of the open document state for `u`, if open.
func (s *Snapshot) OpenDocForURI(u uri.URI) (openDoc, bool) {
	cu := uri.Canonicalize(string(u))
	if doc, ok := s.openByURI[cu]; ok {
		doc.text = slices.Clone(doc.text)
		return doc, true
	}
	if abs, ok := uriToFilePath(cu); ok {
		if doc, ok := s.openDocs[abs]; ok {
			doc.text = slices.Clone(doc.text)
			return doc, true
		}
	}
	return openDoc{}, false
}

// fileURI projects a host file path back onto the client's open-document URI,
// `--config` override path, or longest matching workspace-folder client root so
// symlinks (such as macOS `/var/folders -> /private/var/folders`) and Windows
// 8.3 short paths (`RUNNER~1 -> runneradmin`) never split client buffer URIs.
func (s *Snapshot) fileURI(absPath string) uri.URI {
	clean, err := canonicalFilePath(absPath)
	if err != nil {
		clean = filepath.Clean(absPath)
	}
	if s != nil {
		if doc, ok := s.openDocs[clean]; ok && doc.uri != "" {
			return doc.uri
		}
		if trimmed := strings.TrimSpace(s.configPath); trimmed != "" {
			if rawCfg, aErr := filepath.Abs(trimmed); aErr == nil {
				rawCfg = filepath.Clean(rawCfg)
				if canonCfg, cErr := canonicalFilePath(rawCfg); cErr == nil && canonCfg == clean {
					return uri.Canonicalize(string(uri.File(rawCfg)))
				}
			}
		}
		bestLen := -1
		var bestRaw string
		var bestCanon string
		for canonDir, rawDir := range s.folderAliases {
			if canonDir == "" || rawDir == "" || !config.IsPathInsideOrEqual(clean, canonDir) {
				continue
			}
			if len(canonDir) > bestLen {
				bestLen = len(canonDir)
				bestCanon = canonDir
				bestRaw = rawDir
			}
		}
		if bestLen >= 0 {
			if rel, rErr := filepath.Rel(bestCanon, clean); rErr == nil {
				projected := bestRaw
				if rel != "." {
					projected = filepath.Join(bestRaw, rel)
				}
				return uri.Canonicalize(string(uri.File(projected)))
			}
		}
	}
	return filePathToURI(clean)
}

func (s *Snapshot) protoURI(f *protoFile) uri.URI {
	if f == nil {
		return ""
	}
	if f.isWKT || f.absPath == "" {
		return f.uri
	}
	return s.fileURI(f.absPath)
}

// evalContextKind classifies one independent schema context served by `pb lsp` (`REQ-editor-multi-context`).
type evalContextKind uint8

const (
	ctxProject      evalContextKind = iota // standalone `pb.yaml` or `pb.work` workspace root
	ctxManifestFree                        // manifest-free `.proto` directory (with optional `-I` roots)
)

// evalContextSpec identifies one discovered evaluation root within a `Snapshot`.
type evalContextSpec struct {
	kind        evalContextKind
	rootDir     string   // canonical directory path
	includeDirs []string // non-empty when explicit `-I` roots govern manifest-free mode
}

func (c evalContextSpec) key() string {
	if c.kind == ctxManifestFree {
		return "mf:" + c.rootDir + ":" + strings.Join(c.includeDirs, "\x00")
	}
	return "proj:" + c.rootDir
}

// canonicalDirPath resolves an existing directory path (or cleans a virtual directory path).
func canonicalDirPath(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	if eval, eErr := config.EvalExistingPath(abs); eErr == nil {
		return eval
	}
	return filepath.Clean(abs)
}

// canonicalFilePath resolves symlinked parent directories of `p` while preserving its base filename.
func canonicalFilePath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("empty file path")
	}
	if canon, err := config.CanonicalFilePath(p); err == nil {
		return canon, nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func rawFilePathFromURI(u uri.URI) (string, bool) {
	cu := uri.Canonicalize(string(u))
	if cu.Scheme() != "file" {
		return "", false
	}
	fsPath := cu.FsPath()
	if fsPath == "" {
		return "", false
	}
	if runtime.GOOS == "windows" && len(fsPath) >= 2 && fsPath[1] == ':' && fsPath[0] >= 'a' && fsPath[0] <= 'z' {
		// Match `filepath.Abs` uppercase drive-letter convention on Windows while keeping path comparison clean.
		fsPath = strings.ToUpper(fsPath[:1]) + fsPath[1:]
	}
	if abs, err := filepath.Abs(fsPath); err == nil {
		return filepath.Clean(abs), true
	}
	return filepath.Clean(fsPath), true
}

// uriToFilePath converts a canonical `file://` URI into a canonical host file path.
func uriToFilePath(u uri.URI) (string, bool) {
	rawPath, ok := rawFilePathFromURI(u)
	if !ok {
		return "", false
	}
	clean, err := canonicalFilePath(rawPath)
	if err != nil {
		return "", false
	}
	return clean, true
}

// filePathToURI converts an absolute host file path into a canonical `file://` URI.
func filePathToURI(absPath string) uri.URI {
	clean, err := canonicalFilePath(absPath)
	if err != nil {
		clean = filepath.Clean(absPath)
	}
	return uri.Canonicalize(string(uri.File(clean)))
}

// discoverEvalContexts enumerates all independent `pb.work`, standalone `pb.yaml`, and
// manifest-free `.proto` contexts across `snap.workspaceFolders` and open documents
// (`REQ-editor-multi-context`).
func discoverEvalContexts(snap *Snapshot, overlay *schema.Overlay, cacheRoot string) []evalContextSpec {
	var out []evalContextSpec
	seen := make(map[string]bool)
	add := func(spec evalContextSpec) {
		k := spec.key()
		if !seen[k] {
			seen[k] = true
			out = append(out, spec)
		}
	}

	cleanCache := canonicalDirPath(cacheRoot)
	isUnderCache := func(dir string) bool {
		if cleanCache == "" {
			return false
		}
		rel, err := filepath.Rel(cleanCache, dir)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}

	// If explicit `-I` include roots or `--config` were passed to `pb lsp`, serve manifest-free/override contexts per folder.
	if len(snap.includeDirs) > 0 || strings.TrimSpace(snap.configPath) != "" {
		folders := snap.workspaceFolders
		if len(folders) == 0 {
			for _, doc := range snap.openDocs {
				if isUnderCache(filepath.Dir(doc.absPath)) {
					continue
				}
				folders = append(folders, canonicalDirPath(filepath.Dir(doc.absPath)))
			}
		}
		for _, f := range folders {
			add(evalContextSpec{
				kind:        ctxManifestFree,
				rootDir:     canonicalDirPath(f),
				includeDirs: slices.Clone(snap.includeDirs),
			})
		}
		slices.SortFunc(out, func(a, b evalContextSpec) int { return strings.Compare(a.key(), b.key()) })
		return out
	}

	hasRegularInSnapshot := func(absFile string) bool {
		_, exists, isSym, err := overlay.ReadRegularFile(absFile)
		return err == nil && exists && !isSym
	}

	var workRoots []string
	var manifestDirs []string
	folderHasProto := make(map[string]bool)
	explicitFolders := make(map[string]bool, len(snap.workspaceFolders))

	for _, rawFolder := range snap.workspaceFolders {
		folder := canonicalDirPath(rawFolder)
		if folder == "" || isUnderCache(folder) {
			continue
		}
		explicitFolders[folder] = true
		// First check if an ancestor above `folder` governs `folder` via `pb.work` or `pb.yaml`.
		if layout, found, dErr := schema.DiscoverWithOverlay(folder, overlay); dErr == nil && found {
			rDir := canonicalDirPath(layout.RootDir)
			if layout.Mode == config.ModeWorkspace {
				if !slices.Contains(workRoots, rDir) {
					workRoots = append(workRoots, rDir)
				}
			} else if rDir != folder {
				if !slices.Contains(manifestDirs, rDir) {
					manifestDirs = append(manifestDirs, rDir)
				}
			}
		}

		// Walk inside `folder` (combining disk + overlay) to find nested monorepo `pb.work` and `pb.yaml` roots!
		walked, wErr := overlay.WalkRegularFiles(folder, func(absSubdir, _ string) (bool, error) {
			base := filepath.Base(absSubdir)
			if base == ".git" || base == "@v" || base == "node_modules" || isUnderCache(absSubdir) {
				return true, nil
			}
			return false, nil
		})
		if wErr != nil {
			continue
		}
		for relSlash := range walked {
			absFile := filepath.Join(folder, filepath.FromSlash(relSlash))
			dir := canonicalDirPath(filepath.Dir(absFile))
			base := filepath.Base(absFile)
			switch {
			case base == config.WorkFileName:
				if !slices.Contains(workRoots, dir) {
					workRoots = append(workRoots, dir)
				}
			case base == config.ManifestFileName:
				if !slices.Contains(manifestDirs, dir) {
					manifestDirs = append(manifestDirs, dir)
				}
			case strings.HasSuffix(base, ".proto") && len(base) > len(".proto"):
				folderHasProto[folder] = true
			}
		}
	}

	// Collect all local-directory `replace` targets declared by discovered workspace/module roots
	// so `replace` directories (including vendored subtrees or opened definition files) never become
	// owned editable `ctxProject` contexts unless explicitly added to `workspaceFolders` (`REQ-editor-refactoring-and-actions`, `REQ-mod-replacements`).
	replaceTargetDirs := collectLocalReplaceTargetDirs(workRoots, manifestDirs, explicitFolders, overlay)
	isUnderReplaceTarget := func(dir string) bool {
		if explicitFolders[dir] {
			return false
		}
		for _, rd := range replaceTargetDirs {
			if dir == rd {
				return true
			}
			if rel, err := filepath.Rel(rd, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}

	filteredWorkRoots := workRoots[:0]
	for _, wr := range workRoots {
		if !isUnderReplaceTarget(wr) {
			filteredWorkRoots = append(filteredWorkRoots, wr)
		}
	}
	workRoots = filteredWorkRoots

	filteredManifestDirs := manifestDirs[:0]
	for _, md := range manifestDirs {
		if !isUnderReplaceTarget(md) {
			filteredManifestDirs = append(filteredManifestDirs, md)
		}
	}
	manifestDirs = filteredManifestDirs

	// Also discover contexts for any open editor documents outside `workspaceFolders` (excluding read-only cache, WKT, and `replace` target files).
	var strayProtoDirs []string
	for _, absPath := range slices.Sorted(maps.Keys(snap.openDocs)) {
		dir := canonicalDirPath(filepath.Dir(absPath))
		if isUnderCache(dir) || isUnderReplaceTarget(dir) {
			continue
		}
		if layout, found, dErr := schema.DiscoverWithOverlay(dir, overlay); dErr == nil && found {
			rDir := canonicalDirPath(layout.RootDir)
			if isUnderReplaceTarget(rDir) {
				continue
			}
			if layout.Mode == config.ModeWorkspace {
				if !slices.Contains(workRoots, rDir) {
					workRoots = append(workRoots, rDir)
				}
			} else {
				if !slices.Contains(manifestDirs, rDir) {
					manifestDirs = append(manifestDirs, rDir)
				}
			}
			continue
		}
		base := filepath.Base(absPath)
		switch {
		case base == config.WorkFileName && hasRegularInSnapshot(absPath):
			if !slices.Contains(workRoots, dir) {
				workRoots = append(workRoots, dir)
			}
		case base == config.ManifestFileName && hasRegularInSnapshot(absPath):
			if !slices.Contains(manifestDirs, dir) {
				manifestDirs = append(manifestDirs, dir)
			}
		case strings.HasSuffix(base, ".proto"):
			inAnyFolder := false
			for _, rf := range snap.workspaceFolders {
				cf := canonicalDirPath(rf)
				if rel, rErr := filepath.Rel(cf, dir); rErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					inAnyFolder = true
					folderHasProto[cf] = true
					break
				}
			}
			if !inAnyFolder && !slices.Contains(strayProtoDirs, dir) {
				strayProtoDirs = append(strayProtoDirs, dir)
			}
		}
	}

	slices.Sort(workRoots)
	slices.Sort(manifestDirs)
	slices.Sort(strayProtoDirs)

	isUnderAnyWorkRoot := func(dir string) bool {
		for _, wr := range workRoots {
			if dir == wr {
				return true
			}
			if rel, err := filepath.Rel(wr, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}

	for _, wr := range workRoots {
		add(evalContextSpec{kind: ctxProject, rootDir: wr})
	}
	for _, md := range manifestDirs {
		if !isUnderAnyWorkRoot(md) {
			add(evalContextSpec{kind: ctxProject, rootDir: md})
		}
	}

	// Any workspace folder containing `.proto` files that is neither governed by nor contains any `pb.work`/`pb.yaml`
	// runs as a manifest-free context rooted at that workspace folder (`REQ-editor-multi-context`).
	folderHasProject := func(folder string) bool {
		for _, spec := range out {
			if spec.rootDir == folder {
				return true
			}
			if rel, err := filepath.Rel(folder, spec.rootDir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
			if rel, err := filepath.Rel(spec.rootDir, folder); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	for _, rawFolder := range snap.workspaceFolders {
		cf := canonicalDirPath(rawFolder)
		if folderHasProto[cf] && !folderHasProject(cf) {
			add(evalContextSpec{kind: ctxManifestFree, rootDir: cf})
		}
	}
	for _, sd := range strayProtoDirs {
		if !folderHasProject(sd) {
			add(evalContextSpec{kind: ctxManifestFree, rootDir: sd})
		}
	}

	slices.SortFunc(out, func(a, b evalContextSpec) int { return strings.Compare(a.key(), b.key()) })
	return out
}

// wktBundle holds the 20 embedded `google/protobuf/*.proto` files materialized at deterministic
// read-only cache file URIs (`REQ-editor-navigation`).
type wktBundle struct {
	dir        string
	byPath     map[string][]byte
	uriByIm    map[string]uri.URI
	imByURI    map[uri.URI]string
	mu         sync.Mutex
	filesByEnc map[protocol.PositionEncodingKind][]*protoFile
}

// protoFiles returns cached immutable `*protoFile` descriptors (including SHA-256
// and `protocol.Mapper`) for all 20 embedded WKT sources under `enc`.
func (b *wktBundle) protoFiles(enc protocol.PositionEncodingKind) []*protoFile {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cached, ok := b.filesByEnc[enc]; ok {
		return cached
	}
	files := make([]*protoFile, 0, len(b.byPath))
	for _, impPath := range slices.Sorted(maps.Keys(b.byPath)) {
		fileURI := b.uriByIm[impPath]
		if fileURI == "" {
			continue
		}
		absPath, _ := uriToFilePath(fileURI)
		rawText := b.byPath[impPath]
		files = append(files, &protoFile{
			importPath: impPath,
			absPath:    absPath,
			uri:        fileURI,
			text:       rawText,
			sha256:     sha256.Sum256(rawText),
			isWKT:      true,
			mapper:     protocol.NewMapper(rawText, enc),
		})
	}
	if b.filesByEnc == nil {
		b.filesByEnc = make(map[protocol.PositionEncodingKind][]*protoFile, 1)
	}
	b.filesByEnc[enc] = files
	return files
}

func materializeWKTs(cacheRoot string) (*wktBundle, error) {
	wktMap, err := schema.WellKnownSet()
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	for _, p := range slices.Sorted(maps.Keys(wktMap)) {
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00", p, len(wktMap[p]))
		_, _ = h.Write(wktMap[p])
	}
	digestHex := hex.EncodeToString(h.Sum(nil))[:24]
	wktDir := filepath.Join(cacheRoot, "wkt", digestHex)
	if err := os.MkdirAll(wktDir, 0o755); err != nil {
		return nil, err
	}
	wktDir = canonicalDirPath(wktDir)

	uriByIm := make(map[string]uri.URI, len(wktMap))
	imByURI := make(map[uri.URI]string, len(wktMap))
	for _, imp := range slices.Sorted(maps.Keys(wktMap)) {
		dest := filepath.Join(wktDir, filepath.FromSlash(imp))
		if st, sErr := os.Lstat(dest); errors.Is(sErr, fs.ErrNotExist) {
			if wErr := config.WriteAtomicRegularFileMkdir(dest, wktMap[imp], 0o444); wErr != nil {
				if st2, stErr := os.Lstat(dest); stErr != nil || !st2.Mode().IsRegular() {
					return nil, wErr
				}
			}
		} else if sErr != nil {
			return nil, sErr
		} else if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: %s", config.ErrNotRegularFile, dest)
		}
		u := filePathToURI(dest)
		uriByIm[imp] = u
		imByURI[u] = imp
	}
	return &wktBundle{
		dir:     wktDir,
		byPath:  wktMap,
		uriByIm: uriByIm,
		imByURI: imByURI,
	}, nil
}

func collectLocalReplaceTargetDirs(workRoots, manifestDirs []string, explicitFolders map[string]bool, overlay *schema.Overlay) []string {
	explicitOwned := maps.Clone(explicitFolders)
	if explicitOwned == nil {
		explicitOwned = make(map[string]bool)
	}
	for _, wr := range workRoots {
		if !explicitFolders[wr] {
			continue
		}
		if layout, found, err := schema.DiscoverWithOverlay(wr, overlay); err == nil && found && layout.Mode == config.ModeWorkspace {
			for _, mm := range layout.Members {
				memDir := canonicalDirPath(filepath.Join(layout.RootDir, filepath.FromSlash(mm.UseDir)))
				if memDir != "" {
					explicitOwned[memDir] = true
				}
			}
		}
	}

	var out []string
	recordReps := func(reps map[string]mod.ResolvedReplace) {
		for _, rr := range reps {
			if !rr.IsDir() {
				continue
			}
			cd := canonicalDirPath(rr.AbsDir)
			if cd != "" && !explicitOwned[cd] && !slices.Contains(out, cd) {
				out = append(out, cd)
			}
		}
	}

	isUnderWork := func(dir string) bool {
		for _, wr := range workRoots {
			if dir == wr {
				return true
			}
			if rel, err := filepath.Rel(wr, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}

	for _, wr := range workRoots {
		if layout, found, err := schema.DiscoverWithOverlay(wr, overlay); err == nil && found && layout.Mode == config.ModeWorkspace {
			if reps, rErr := mod.ComposeReplacements(layout.RootDir, layout.Work, layout.Members); rErr == nil {
				recordReps(reps)
			}
		}
	}
	for _, md := range manifestDirs {
		if isUnderWork(md) {
			continue
		}
		raw, exists, isSym, err := overlay.ReadRegularFile(filepath.Join(md, config.ManifestFileName))
		if err != nil || !exists || isSym {
			continue
		}
		m, pErr := config.ParseManifest(raw)
		if pErr != nil {
			continue
		}
		if reps, rErr := mod.ComposeReplacements(md, nil, []config.MemberManifest{{UseDir: ".", Manifest: m}}); rErr == nil {
			recordReps(reps)
		}
	}
	slices.Sort(out)
	return out
}
