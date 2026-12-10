package gen

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/greatliontech/protoc-go/descriptor"
	protoplugin "github.com/greatliontech/protoc-go/plugin"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/format"
	"github.com/greatliontech/pb/internal/mod"
)

const allowedPluginFeatures = protoplugin.FeatureProto3Optional | protoplugin.FeatureSupportsEditions

// DriftKind classifies how an on-disk output differs from staged generation output
// under read-only `--check` or `-d` / `--diff` (`REQ-codegen-atomic-output`).
type DriftKind string

const (
	DriftMissing  DriftKind = "missing"
	DriftModified DriftKind = "modified"
	DriftExtra    DriftKind = "extra"
)

// OutputDrift describes one file difference detected by read-only generation
// drift checking (`REQ-codegen-atomic-output`).
type OutputDrift struct {
	Path     string    // slash-normalized display path
	AbsPath  string    // slash-normalized absolute host path under the canonicalized unit base directory
	Kind     DriftKind // missing, modified, or extra
	OldBytes []byte    // on-disk bytes (nil when missing or non-regular)
	NewBytes []byte    // staged bytes (nil when extra)
	Binary   bool      // true when old/new contains NUL bytes or on-disk entry is non-regular
}

// DriftJSONRecord is the newline-delimited JSON encoding of one `OutputDrift`
// written by `FormatDriftJSON` (`REQ-codegen-atomic-output`).
type DriftJSONRecord struct {
	Path    string    `json:"path"`           // slash-normalized display path
	AbsPath string    `json:"abs_path"`       // slash-normalized absolute host path under the canonicalized unit base directory
	Kind    DriftKind `json:"kind"`           // missing, modified, or extra
	Binary  bool      `json:"binary"`         // true when either side is binary or on-disk entry is non-regular
	Line    int       `json:"line,omitempty"` // 1-based starting old line of the first 3-line-context unified diff hunk (omitted when 0)
	Diff    string    `json:"diff,omitempty"` // 3-line-context unified diff when -d/--diff is set and !Binary
}

func (d OutputDrift) isBinary() bool {
	return d.Binary || isBinaryBytes(d.OldBytes) || isBinaryBytes(d.NewBytes)
}

func (d OutputDrift) diffNames() (oldName, newName string) {
	oldName, newName = d.Path, d.Path
	switch d.Kind {
	case DriftMissing:
		oldName = "/dev/null"
	case DriftExtra:
		newName = "/dev/null"
	}
	return oldName, newName
}

// FormatDriftSummary writes deterministic `<kind>\t<path>` lines for `drifts`.
func FormatDriftSummary(w io.Writer, drifts []OutputDrift) error {
	for _, d := range drifts {
		if _, err := fmt.Fprintf(w, "%s\t%s\n", d.Kind, d.Path); err != nil {
			return err
		}
	}
	return nil
}

// FormatDriftDiff writes deterministic 3-line-context unified diffs (or binary
// diff notices when either side contains NUL bytes or is non-regular) for `drifts`.
func FormatDriftDiff(w io.Writer, drifts []OutputDrift) error {
	for _, d := range drifts {
		oldName, newName := d.diffNames()
		if d.isBinary() {
			if _, err := fmt.Fprintf(w, "Binary files %s and %s differ\n", oldName, newName); err != nil {
				return err
			}
			continue
		}
		if diff := format.UnifiedNames(oldName, newName, d.OldBytes, d.NewBytes); len(diff) > 0 {
			if _, err := w.Write(diff); err != nil {
				return err
			}
		}
	}
	return nil
}

// FormatDriftJSON writes deterministic newline-delimited JSON (`DriftJSONRecord`)
// entries for `drifts`. When `includeDiff` is true, non-binary entries include
// their 3-line-context unified diff in `diff`.
func FormatDriftJSON(w io.Writer, drifts []OutputDrift, includeDiff bool) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, d := range drifts {
		bin := d.isBinary()
		rec := DriftJSONRecord{
			Path:    d.Path,
			AbsPath: d.AbsPath,
			Kind:    d.Kind,
			Binary:  bin,
		}
		if !bin {
			if includeDiff {
				oldName, newName := d.diffNames()
				diff, firstLine := format.UnifiedNamesWithFirstLine(oldName, newName, d.OldBytes, d.NewBytes)
				rec.Line = firstLine
				rec.Diff = string(diff)
			} else {
				rec.Line = format.FirstDiffOldLine(d.OldBytes, d.NewBytes)
			}
		}
		if err := enc.Encode(rec); err != nil {
			return err
		}
	}
	return nil
}

func isBinaryBytes(b []byte) bool {
	return bytes.IndexByte(b, 0) >= 0
}

// --- `clean` Safety Validation & `os.Root` Atomic Staging (`REQ-codegen-atomic-output`) ---

// outputSafetyGuards describes all roots, directories, and source/rule/config
// files that `clean` is forbidden to overlap (`REQ-codegen-atomic-output`).
type outputSafetyGuards struct {
	// BaseDir is the directory against which plugin `out` paths resolve (typically the manifest's directory).
	BaseDir string
	// ResolutionRoots holds `world.RootDir`, `BaseDir`, and every owned/local-replace `ModuleDir`.
	// Any `clean` directory containing or equal to one of these roots is rejected.
	ResolutionRoots []string
	// SubtreeRoots holds dedicated schema/input directories (such as explicit `root != "."`
	// `IncludeDir`s and `inputs.path` directories) that `clean` cannot overlap in either direction.
	SubtreeRoots []string
	// ProtectedFiles holds host paths of `.proto`, `*.rules.yaml`, `pb.yaml`, `pb.work`,
	// `pb.lock`, and `.binpb` input files that `clean` must never delete.
	ProtectedFiles []string
}

type resolvedPluginOut struct {
	outRel string // "." or clean forward-slash relative path under BaseDir
	absOut string
	clean  bool
}

// outputStaging buffers generated files and insertion-point merges in memory
// across all plugins in a job via `protoc-go/plugin.OutputSet`, then commits
// everything atomically inside `os.Root` after all plugins succeed
// (`REQ-codegen-atomic-output`).
type outputStaging struct {
	baseDir    string
	label      string
	pluginOuts []resolvedPluginOut
	cleanRoots []string               // maximal disjoint clean `outRel` directories
	outputSet  *protoplugin.OutputSet // baseDir-relative slash paths -> OutputFile
}

func (s *outputStaging) displayLabel() string {
	if s.label != "" {
		return s.label
	}
	return s.baseDir
}

func (s *outputStaging) stagedPaths() []string {
	files := s.outputSet.Files()
	if len(files) == 0 {
		return nil
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name()
	}
	slices.Sort(names)
	return names
}

func (s *outputStaging) stagedBytes(relSlash string) []byte {
	f, ok := s.outputSet.File(relSlash)
	if !ok {
		return nil
	}
	return f.Bytes()
}

// newOutputStaging validates all plugin `out` and `clean` directories against
// `guards` and symlink/sibling-overlap rules BEFORE any plugin executes
// (`REQ-codegen-atomic-output`).
func newOutputStaging(guards outputSafetyGuards, jobClean bool, plugins []config.PluginSpec) (*outputStaging, error) {
	if strings.TrimSpace(guards.BaseDir) == "" {
		return nil, fmt.Errorf("%w: empty output base directory", ErrOutput)
	}
	absBase, err := filepath.Abs(guards.BaseDir)
	if err != nil {
		return nil, fmt.Errorf("%w: resolving base directory %s: %v", ErrOutput, guards.BaseDir, err)
	}
	baseDir, err := config.EvalExistingPath(absBase)
	if err != nil {
		return nil, fmt.Errorf("%w: resolving base directory %s: %v", ErrOutput, guards.BaseDir, err)
	}
	stBase, err := os.Lstat(baseDir)
	if err != nil {
		return nil, fmt.Errorf("%w: stat base directory %s: %v", ErrOutput, baseDir, err)
	}
	if stBase.Mode()&fs.ModeSymlink != 0 || !stBase.IsDir() {
		return nil, fmt.Errorf("%w: output base %s must be a real directory, not a symlink", ErrOutput, baseDir)
	}

	baseRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, fmt.Errorf("%w: opening os.Root on %s: %v", ErrOutput, baseDir, err)
	}
	defer baseRoot.Close()

	canonRoots := canonicalizeHostList(append([]string{baseDir}, guards.ResolutionRoots...))
	canonSubtrees := canonicalizeHostList(guards.SubtreeRoots)
	canonFiles := canonicalizeHostList(guards.ProtectedFiles)

	outs := make([]resolvedPluginOut, len(plugins))
	for i, p := range plugins {
		outRel, vErr := config.ValidateCleanRelDir(p.Out)
		if vErr != nil {
			return nil, fmt.Errorf("%w: plugins[%d].out %q: %v", ErrOutput, i, p.Out, vErr)
		}
		if outRel != "." {
			if err := mod.ValidatePathEntry(outRel); err != nil {
				return nil, fmt.Errorf("%w: plugins[%d].out %q: %v", ErrOutput, i, p.Out, err)
			}
		}
		if err := verifyNoSymlinkComponentsInRoot(baseRoot, outRel, true); err != nil {
			return nil, fmt.Errorf("%w: plugins[%d].out %q: %v", ErrOutput, i, p.Out, err)
		}
		absOut := baseDir
		if outRel != "." {
			absOut = filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(outRel)))
		}
		outs[i] = resolvedPluginOut{
			outRel: outRel,
			absOut: absOut,
			clean:  jobClean || p.Clean,
		}
	}

	for i, o := range outs {
		if !o.clean {
			continue
		}
		if o.outRel == "." {
			return nil, fmt.Errorf("%w: plugins[%d]: refusing to clean '.' (overlaps project/module root %s)", ErrOutput, i, baseDir)
		}
		if hasDotGitSegment(o.outRel) || hasDotGitSegment(filepath.ToSlash(o.absOut)) {
			return nil, fmt.Errorf("%w: plugins[%d]: refusing to clean protected VCS path %q", ErrOutput, i, o.outRel)
		}
		for _, rr := range canonRoots {
			if isHostInsideOrEq(rr, o.absOut) {
				return nil, fmt.Errorf("%w: plugins[%d]: clean directory %q overlaps resolution/module root %s", ErrOutput, i, o.outRel, rr)
			}
		}
		for _, sr := range canonSubtrees {
			if hostPathsOverlap(o.absOut, sr) {
				return nil, fmt.Errorf("%w: plugins[%d]: clean directory %q overlaps schema/input directory %s", ErrOutput, i, o.outRel, sr)
			}
		}
		for _, pf := range canonFiles {
			if isHostInsideOrEq(pf, o.absOut) {
				return nil, fmt.Errorf("%w: plugins[%d]: clean directory %q contains source/rule/input file %s", ErrOutput, i, o.outRel, pf)
			}
		}
		for j, sib := range outs {
			if i == j || sib.clean {
				continue
			}
			if hostPathsOverlap(o.absOut, sib.absOut) {
				return nil, fmt.Errorf("%w: plugins[%d]: clean directory %q overlaps uncleaned sibling plugins[%d] output %q", ErrOutput, i, o.outRel, j, sib.outRel)
			}
		}
	}

	var allNonDotOutRels []string
	for _, o := range outs {
		if o.outRel != "." {
			allNonDotOutRels = append(allNonDotOutRels, o.outRel)
		}
	}
	if _, err := validateDeclaredDirsCaseFold(".", allNonDotOutRels); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOutput, err)
	}

	cleanRoots := computeMaximalCleanRoots(outs)
	for _, cr := range cleanRoots {
		if err := verifyNoOnDiskPathCaseCollisionsInRoot(baseRoot, cr); err != nil {
			return nil, fmt.Errorf("%w: clean directory %q: %v", ErrOutput, cr, err)
		}
		if _, err := inspectExistingCleanTreeInRoot(baseRoot, cr, inspectCleanValidateOnly); err != nil {
			return nil, fmt.Errorf("%w: clean directory %q: %v", ErrOutput, cr, err)
		}
	}
	return &outputStaging{
		baseDir:    baseDir,
		pluginOuts: outs,
		cleanRoots: cleanRoots,
		outputSet:  protoplugin.NewOutputSet(),
	}, nil
}

// RecordPluginResponse decodes, validates capabilities and archive path rules,
// and merges one plugin's `CodeGeneratorResponse` into `s` in declaration order
// via `protoc-go/plugin` (`REQ-codegen-atomic-output`).
func (s *outputStaging) RecordPluginResponse(
	pluginIdx int,
	pluginLabel string,
	req *pluginpb.CodeGeneratorRequest,
	rawStdout []byte,
) error {
	return s.recordPluginResponseWithFiles(pluginIdx, pluginLabel, req, nil, rawStdout)
}

func (s *outputStaging) recordPluginResponseWithFiles(
	pluginIdx int,
	pluginLabel string,
	req *pluginpb.CodeGeneratorRequest,
	prelinkedFiles []*descriptor.File,
	rawStdout []byte,
) error {
	if pluginIdx < 0 || pluginIdx >= len(s.pluginOuts) {
		return fmt.Errorf("%w: plugin index %d out of range", ErrOutput, pluginIdx)
	}
	resp, err := protoplugin.UnmarshalResponse(rawStdout)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrOutput, pluginLabel, err)
	}
	if unknown := resp.GetSupportedFeatures() &^ allowedPluginFeatures; unknown != 0 {
		return fmt.Errorf("%w: %s advertised unsupported feature mask 0x%x", ErrOutput, pluginLabel, unknown)
	}

	filesToGenerate := prelinkedFiles
	if filesToGenerate == nil && req != nil && len(req.GetFileToGenerate()) > 0 {
		hydratedReq, hErr := protoplugin.NewRequest(req, protoplugin.DefaultHydrateOptions())
		if hErr != nil {
			return fmt.Errorf("%w: %s: %w", ErrOutput, pluginLabel, hErr)
		}
		filesToGenerate = hydratedReq.FilesToGenerate()
	}

	rebasedResp := proto.Clone(resp).(*pluginpb.CodeGeneratorResponse)
	if rebasedResp.Error == nil {
		outRel := s.pluginOuts[pluginIdx].outRel
		for i, rf := range rebasedResp.GetFile() {
			if rf == nil {
				continue
			}
			if rf.InsertionPoint != nil {
				ins := rf.GetInsertionPoint()
				if strings.ContainsAny(ins, "\r\n\x00)") {
					return fmt.Errorf("%w: %s: file[%d] invalid insertion_point name %q", ErrOutput, pluginLabel, i, ins)
				}
			}
			if rf.Name != nil {
				rawName := rf.GetName()
				if rawName == "" {
					continue
				}
				if err := mod.ValidatePaths([]string{rawName}); err != nil {
					return fmt.Errorf("%w: %s: invalid output filename %q: %v", ErrOutput, pluginLabel, rawName, err)
				}
				relSlash := rawName
				if outRel != "." {
					relSlash = path.Join(outRel, rawName)
				}
				if err := mod.ValidatePaths([]string{relSlash}); err != nil {
					return fmt.Errorf("%w: %s: output path %q: %v", ErrOutput, pluginLabel, relSlash, err)
				}
				rf.Name = proto.String(relSlash)
			}
		}
	}

	nextSet, err := protoplugin.ApplyResponse(pluginLabel, filesToGenerate, s.outputSet, rebasedResp)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrOutput, err)
	}

	nextFiles := nextSet.Files()
	if len(nextFiles) > 0 {
		allPaths := make([]string, 0, len(nextFiles))
		var newUncleanPaths []string
		for _, of := range nextFiles {
			relSlash := of.Name()
			allPaths = append(allPaths, relSlash)
			if _, existed := s.outputSet.File(relSlash); !existed {
				if err := mod.ValidatePaths([]string{relSlash}); err != nil {
					return fmt.Errorf("%w: %s: output path %q: %v", ErrOutput, pluginLabel, relSlash, err)
				}
				if !s.isUnderCleanRoot(relSlash) {
					newUncleanPaths = append(newUncleanPaths, relSlash)
				}
			}
		}
		if len(newUncleanPaths) > 0 {
			baseRoot, rErr := os.OpenRoot(s.baseDir)
			if rErr != nil {
				return fmt.Errorf("%w: opening os.Root on %s: %v", ErrOutput, s.baseDir, rErr)
			}
			defer baseRoot.Close()
			for _, relSlash := range newUncleanPaths {
				if err := verifyNoSymlinkComponentsInRoot(baseRoot, relSlash, false); err != nil {
					return fmt.Errorf("%w: %s: destination %q: %v", ErrOutput, pluginLabel, relSlash, err)
				}
			}
		}
		if err := mod.ValidatePaths(allPaths); err != nil {
			return fmt.Errorf("%w: %s caused output path collision: %v", ErrOutput, pluginLabel, err)
		}
	}

	s.outputSet = nextSet
	return nil
}

// validateCrossUnitStaging verifies before plugin execution that no workspace
// unit's `clean` directory overlaps (`foldedHostPathsOverlap`) any other unit's
// output directory (`REQ-codegen-atomic-output`).
func validateCrossUnitStaging(stagings []*outputStaging) error {
	for i := range stagings {
		for _, oi := range stagings[i].pluginOuts {
			if !oi.clean {
				continue
			}
			for j := range stagings {
				if i == j {
					continue
				}
				for _, oj := range stagings[j].pluginOuts {
					if foldedHostPathsOverlap(oi.absOut, oj.absOut) {
						return fmt.Errorf("%w: generation unit %s clean directory %q overlaps generation unit %s output directory %q",
							ErrOutput, stagings[i].displayLabel(), oi.outRel, stagings[j].displayLabel(), oj.outRel)
					}
				}
			}
		}
	}
	return nil
}

// validateCrossUnitOutputs verifies after plugin execution and before commit
// that no two generation units write the same or Unicode case-colliding output
// paths (`REQ-codegen-atomic-output`, `REQ-mod-archive-format`).
func validateCrossUnitOutputs(stagings []*outputStaging) error {
	if len(stagings) <= 1 {
		return nil
	}

	type fileOwner struct {
		path string
		unit string
	}
	type dirOwner struct {
		dir  string
		file string
		unit string
	}
	byFold := make(map[string]fileOwner)
	dirFolds := make(map[string]dirOwner)
	var allFiles []fileOwner

	for _, st := range stagings {
		unitLabel := st.displayLabel()
		for _, relSlash := range st.stagedPaths() {
			absFile := filepath.Clean(filepath.Join(st.baseDir, filepath.FromSlash(relSlash)))
			slashAbs := filepath.ToSlash(absFile)
			folded := mod.SimpleCaseFold(slashAbs)

			if prev, clash := byFold[folded]; clash {
				if prev.path == slashAbs {
					return fmt.Errorf("%w: duplicate output file %q generated by both %s and %s", ErrOutput, slashAbs, prev.unit, unitLabel)
				}
				return fmt.Errorf("%w: cross-unit output paths %q (%s) and %q (%s) collide under Unicode case folding", ErrOutput, prev.path, prev.unit, slashAbs, unitLabel)
			}
			owner := fileOwner{path: slashAbs, unit: unitLabel}
			byFold[folded] = owner
			allFiles = append(allFiles, owner)

			for dir := path.Dir(slashAbs); dir != "." && dir != "/" && !strings.HasSuffix(dir, ":/"); {
				foldedDir := mod.SimpleCaseFold(dir)
				if prevDir, clash := dirFolds[foldedDir]; clash {
					if prevDir.dir != dir {
						return fmt.Errorf("%w: cross-unit output directories %q (%s) and %q (%s) collide under Unicode case folding", ErrOutput, prevDir.dir, prevDir.unit, dir, unitLabel)
					}
				} else {
					dirFolds[foldedDir] = dirOwner{dir: dir, file: slashAbs, unit: unitLabel}
				}
				next := path.Dir(dir)
				if next == dir {
					break
				}
				dir = next
			}
		}
	}

	for _, f := range allFiles {
		if d, clash := dirFolds[mod.SimpleCaseFold(f.path)]; clash {
			if d.dir == f.path {
				return fmt.Errorf("%w: cross-unit output %q (%s) is both a file and a directory (for %q in %s)", ErrOutput, f.path, f.unit, d.file, d.unit)
			}
			return fmt.Errorf("%w: cross-unit output file %q (%s) collides with directory %q (for %q in %s) under Unicode case folding", ErrOutput, f.path, f.unit, d.dir, d.file, d.unit)
		}
	}
	return nil
}

// commitAllStagings commits multiple `OutputStaging` instances across a
// workspace atomically, rolling back earlier units if a later unit fails
// (`REQ-codegen-atomic-output`).
func commitAllStagings(stagings []*outputStaging) ([][]string, error) {
	writtenPerUnit := make([][]string, len(stagings))
	finalizers := make([]func(), 0, len(stagings))
	rollbacks := make([]func(), 0, len(stagings))

	for i, st := range stagings {
		w, fin, rb, err := st.prepareAndSwap()
		if err != nil {
			for j := len(rollbacks) - 1; j >= 0; j-- {
				rollbacks[j]()
			}
			return nil, err
		}
		writtenPerUnit[i] = w
		finalizers = append(finalizers, fin)
		rollbacks = append(rollbacks, rb)
	}
	for _, fin := range finalizers {
		fin()
	}
	return writtenPerUnit, nil
}

// checkAllStagings compares multiple `outputStaging` instances against disk
// read-only inside `os.Root` without writing any files (`REQ-codegen-atomic-output`).
func checkAllStagings(stagings []*outputStaging) ([][]OutputDrift, error) {
	driftsPerUnit := make([][]OutputDrift, len(stagings))
	for i, st := range stagings {
		d, err := st.CheckDisk()
		if err != nil {
			return nil, err
		}
		driftsPerUnit[i] = d
	}
	return driftsPerUnit, nil
}

// CheckDisk compares staged outputs and `clean` directories against disk
// inside `os.Root` without creating, modifying, or removing any file or
// directory (`REQ-codegen-atomic-output`). Returns lexically sorted drifts
// with `baseDir`-relative slash paths.
func (s *outputStaging) CheckDisk() ([]OutputDrift, error) {
	allRelSlash := s.stagedPaths()
	if len(allRelSlash) > 1 {
		if err := mod.ValidatePaths(allRelSlash); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrOutput, err)
		}
	}

	baseRoot, err := os.OpenRoot(s.baseDir)
	if err != nil {
		return nil, fmt.Errorf("%w: opening os.Root on %s: %v", ErrOutput, s.baseDir, err)
	}
	defer func() { _ = baseRoot.Close() }()

	cleanFiles, looseFiles := s.partitionStagedPaths(allRelSlash)
	var drifts []OutputDrift

	for _, cr := range s.cleanRoots {
		_, keptPreserved, insp, err := s.inspectAndSelectCleanRoot(baseRoot, cr, cleanFiles[cr], inspectCleanFullFiles)
		if err != nil {
			return nil, err
		}
		stagedSet := make(map[string]bool, len(cleanFiles[cr]))
		for _, rel := range cleanFiles[cr] {
			stagedSet[rel] = true
			newBytes := slices.Clone(s.stagedBytes(rel))
			if insp.nonRegular[rel] {
				drifts = append(drifts, OutputDrift{
					Path:     rel,
					Kind:     DriftModified,
					NewBytes: newBytes,
					Binary:   true,
				})
				continue
			}
			oldBytes, exists := insp.regularFiles[rel]
			if !exists {
				drifts = append(drifts, OutputDrift{
					Path:     rel,
					Kind:     DriftMissing,
					NewBytes: newBytes,
					Binary:   isBinaryBytes(newBytes),
				})
				continue
			}
			if !bytes.Equal(oldBytes, newBytes) {
				drifts = append(drifts, OutputDrift{
					Path:     rel,
					Kind:     DriftModified,
					OldBytes: oldBytes,
					NewBytes: newBytes,
					Binary:   isBinaryBytes(oldBytes) || isBinaryBytes(newBytes),
				})
			}
		}

		keptSet := make(map[string]bool, len(keptPreserved))
		for _, pf := range keptPreserved {
			keptSet[pf.relSlash] = true
		}
		for _, rel := range slices.Sorted(maps.Keys(insp.regularFiles)) {
			if stagedSet[rel] || keptSet[rel] {
				continue
			}
			oldBytes := insp.regularFiles[rel]
			drifts = append(drifts, OutputDrift{
				Path:     rel,
				Kind:     DriftExtra,
				OldBytes: oldBytes,
				Binary:   isBinaryBytes(oldBytes),
			})
		}
		for _, rel := range slices.Sorted(maps.Keys(insp.nonRegular)) {
			if stagedSet[rel] {
				continue
			}
			drifts = append(drifts, OutputDrift{
				Path:   rel,
				Kind:   DriftExtra,
				Binary: true,
			})
		}
	}

	for _, rel := range looseFiles {
		if err := verifyNoSymlinkComponentsInRoot(baseRoot, rel, false); err != nil {
			return nil, fmt.Errorf("%w: destination %q: %v", ErrOutput, rel, err)
		}
		if err := verifyNoOnDiskPathCaseCollisionsInRoot(baseRoot, rel); err != nil {
			return nil, fmt.Errorf("%w: destination %q: %v", ErrOutput, rel, err)
		}
		osDest := filepath.FromSlash(rel)
		newBytes := slices.Clone(s.stagedBytes(rel))
		st, lErr := baseRoot.Lstat(osDest)
		if errors.Is(lErr, fs.ErrNotExist) {
			drifts = append(drifts, OutputDrift{
				Path:     rel,
				Kind:     DriftMissing,
				NewBytes: newBytes,
				Binary:   isBinaryBytes(newBytes),
			})
			continue
		}
		if lErr != nil {
			return nil, fmt.Errorf("%w: stat %q: %v", ErrOutput, rel, lErr)
		}
		if st.Mode()&fs.ModeSymlink != 0 || st.IsDir() || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: refusing to overwrite non-regular entry %q", ErrOutput, rel)
		}
		oldBytes, _, rErr := readRegularFileInRoot(baseRoot, osDest, rel, st)
		if rErr != nil {
			return nil, fmt.Errorf("%w: reading %q: %v", ErrOutput, rel, rErr)
		}
		if !bytes.Equal(oldBytes, newBytes) {
			drifts = append(drifts, OutputDrift{
				Path:     rel,
				Kind:     DriftModified,
				OldBytes: oldBytes,
				NewBytes: newBytes,
				Binary:   isBinaryBytes(oldBytes) || isBinaryBytes(newBytes),
			})
		}
	}

	for i := range drifts {
		drifts[i].AbsPath = filepath.ToSlash(filepath.Join(s.baseDir, filepath.FromSlash(drifts[i].Path)))
	}
	slices.SortFunc(drifts, func(a, b OutputDrift) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.AbsPath, b.AbsPath)
	})
	return drifts, nil
}

func (s *outputStaging) partitionStagedPaths(allRelSlash []string) (map[string][]string, []string) {
	cleanFiles := make(map[string][]string, len(s.cleanRoots))
	var looseFiles []string
	for _, rel := range allRelSlash {
		if cr, ok := s.enclosingCleanRoot(rel); ok {
			cleanFiles[cr] = append(cleanFiles[cr], rel)
		} else {
			looseFiles = append(looseFiles, rel)
		}
	}
	return cleanFiles, looseFiles
}

func (s *outputStaging) inspectAndSelectCleanRoot(
	baseRoot *os.Root,
	cr string,
	stagedUnderCR []string,
	mode cleanTreeInspectMode,
) ([]string, []preservedCleanFile, cleanTreeInspection, error) {
	if hasDotGitSegment(cr) || hasDotGitSegment(filepath.ToSlash(filepath.Join(s.baseDir, filepath.FromSlash(cr)))) {
		return nil, nil, cleanTreeInspection{}, fmt.Errorf("%w: clean target %q: refusing to clean protected VCS path", ErrOutput, cr)
	}
	if err := verifyNoSymlinkComponentsInRoot(baseRoot, cr, true); err != nil {
		return nil, nil, cleanTreeInspection{}, fmt.Errorf("%w: clean target %q: %v", ErrOutput, cr, err)
	}
	if err := verifyNoOnDiskPathCaseCollisionsInRoot(baseRoot, cr); err != nil {
		return nil, nil, cleanTreeInspection{}, fmt.Errorf("%w: clean target %q: %v", ErrOutput, cr, err)
	}
	insp, err := inspectExistingCleanTreeInRoot(baseRoot, cr, mode)
	if err != nil {
		return nil, nil, cleanTreeInspection{}, fmt.Errorf("%w: clean target %q: %v", ErrOutput, cr, err)
	}
	nestedCleanOuts := s.declaredCleanOutDirsUnder(cr)
	keptPreserved, err := selectPreservedCleanFiles(cr, nestedCleanOuts, stagedUnderCR, insp.preserved)
	if err != nil {
		return nil, nil, cleanTreeInspection{}, fmt.Errorf("%w: clean target %q: %v", ErrOutput, cr, err)
	}
	return nestedCleanOuts, keptPreserved, insp, nil
}

// Commit atomically writes all cleaned output trees and staged files inside
// `os.Root` via destination-parent temporary staging (`REQ-codegen-atomic-output`).
// Returns the sorted `baseDir`-relative slash paths written.
func (s *outputStaging) Commit() ([]string, error) {
	written, finalize, _, err := s.prepareAndSwap()
	if err != nil {
		return nil, err
	}
	finalize()
	return written, nil
}

func (s *outputStaging) prepareAndSwap() ([]string, func(), func(), error) {
	allRelSlash := s.stagedPaths()
	if len(allRelSlash) > 1 {
		if err := mod.ValidatePaths(allRelSlash); err != nil {
			return nil, nil, nil, fmt.Errorf("%w: %v", ErrOutput, err)
		}
	}

	baseRoot, err := os.OpenRoot(s.baseDir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: opening os.Root on %s: %v", ErrOutput, s.baseDir, err)
	}

	type stagedCleanSwap struct {
		cleanRel string // forward-slash relative path
		osClean  string // OS-separator relative path for os.Root
		osStage  string // sibling temp directory in destination parent
		existed  bool
	}
	type stagedFileWrite struct {
		relSlash  string
		parentRel string
		osDest    string
		osTmp     string
		existed   bool
		prevBytes []byte
		prevPerm  fs.FileMode
	}

	var cleanSwaps []stagedCleanSwap
	var fileWrites []stagedFileWrite
	var createdDirs []string

	removeCreatedDirs := func() {
		for i := len(createdDirs) - 1; i >= 0; i-- {
			_ = baseRoot.Remove(createdDirs[i])
		}
	}

	cleanupTemps := func() {
		for _, cs := range cleanSwaps {
			_ = baseRoot.RemoveAll(cs.osStage)
		}
		for _, fw := range fileWrites {
			_ = baseRoot.Remove(fw.osTmp)
		}
	}

	abortPhase1 := func() {
		cleanupTemps()
		removeCreatedDirs()
		_ = baseRoot.Close()
	}

	// Group staged files by enclosing cleanRoot (if any).
	cleanFiles, looseFiles := s.partitionStagedPaths(allRelSlash)

	// Phase 1A: Stage every `clean` root completely inside a sibling temp directory in its destination parent.
	for _, cr := range s.cleanRoots {
		nestedCleanOuts, keptPreserved, _, err := s.inspectAndSelectCleanRoot(baseRoot, cr, cleanFiles[cr], inspectCleanPreserved)
		if err != nil {
			abortPhase1()
			return nil, nil, nil, err
		}
		osClean := filepath.FromSlash(cr)
		parentSlash := path.Dir(cr)
		if parentSlash != "." {
			if err := mkdirAllNoSymlinksInRoot(baseRoot, parentSlash, &createdDirs); err != nil {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: creating parent for %q: %v", ErrOutput, cr, err)
			}
		}
		if err := verifyNoOnDiskCaseCollisionInRoot(baseRoot, parentSlash, path.Base(cr)); err != nil {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: clean target %q: %v", ErrOutput, cr, err)
		}
		stageName, rErr := randomSiblingName(parentSlash, ".pb-stage-")
		if rErr != nil {
			abortPhase1()
			return nil, nil, nil, rErr
		}
		if err := baseRoot.Mkdir(stageName, 0o755); err != nil {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: creating staging dir %q: %v", ErrOutput, stageName, err)
		}
		cleanSwaps = append(cleanSwaps, stagedCleanSwap{
			cleanRel: cr,
			osClean:  osClean,
			osStage:  stageName,
		})

		for _, nc := range nestedCleanOuts {
			if nc == cr {
				continue
			}
			subSlash := strings.TrimPrefix(nc, cr+"/")
			stageSub := filepath.FromSlash(path.Join(filepath.ToSlash(stageName), subSlash))
			if err := baseRoot.MkdirAll(stageSub, 0o755); err != nil {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: creating nested clean dir %q: %v", ErrOutput, nc, err)
			}
		}
		for _, fullRel := range cleanFiles[cr] {
			subSlash := strings.TrimPrefix(fullRel, cr+"/")
			stageFileSlash := path.Join(filepath.ToSlash(stageName), subSlash)
			if subDir := path.Dir(stageFileSlash); subDir != "." && subDir != filepath.ToSlash(stageName) {
				if err := baseRoot.MkdirAll(filepath.FromSlash(subDir), 0o755); err != nil {
					abortPhase1()
					return nil, nil, nil, fmt.Errorf("%w: creating subdir in staging for %q: %v", ErrOutput, fullRel, err)
				}
			}
			if err := writeExclFileInRoot(baseRoot, filepath.FromSlash(stageFileSlash), s.stagedBytes(fullRel)); err != nil {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: staging %q: %v", ErrOutput, fullRel, err)
			}
		}
		for _, pf := range keptPreserved {
			subSlash := strings.TrimPrefix(pf.relSlash, cr+"/")
			stageFileSlash := path.Join(filepath.ToSlash(stageName), subSlash)
			if err := writeExclFileWithPermInRoot(baseRoot, filepath.FromSlash(stageFileSlash), pf.data, pf.perm); err != nil {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: preserving %q: %v", ErrOutput, pf.relSlash, err)
			}
		}
	}

	// Phase 1B: Stage every non-clean file into a sibling temp file in its destination parent directory.
	for _, rel := range looseFiles {
		if err := verifyNoSymlinkComponentsInRoot(baseRoot, rel, false); err != nil {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: destination %q: %v", ErrOutput, rel, err)
		}
		parentSlash := path.Dir(rel)
		if parentSlash != "." {
			if err := mkdirAllNoSymlinksInRoot(baseRoot, parentSlash, &createdDirs); err != nil {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: creating parent directory for %q: %v", ErrOutput, rel, err)
			}
		}
		// Check case-collision with pre-existing sibling filenames inside uncleaned parent directories!
		if err := verifyNoOnDiskCaseCollisionInRoot(baseRoot, parentSlash, path.Base(rel)); err != nil {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: destination %q: %v", ErrOutput, rel, err)
		}
		tmpOS, rErr := randomSiblingName(parentSlash, ".pb-tmp-")
		if rErr != nil {
			abortPhase1()
			return nil, nil, nil, rErr
		}
		if err := writeExclFileInRoot(baseRoot, tmpOS, s.stagedBytes(rel)); err != nil {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: staging temp file for %q: %v", ErrOutput, rel, err)
		}
		fileWrites = append(fileWrites, stagedFileWrite{
			relSlash:  rel,
			parentRel: parentSlash,
			osDest:    filepath.FromSlash(rel),
			osTmp:     tmpOS,
		})
	}

	// Pre-flight inspect all Phase 2 targets and snapshot any overwritten loose files BEFORE mutating targets!
	for i := range cleanSwaps {
		cs := &cleanSwaps[i]
		st, lErr := baseRoot.Lstat(cs.osClean)
		if lErr == nil {
			if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: refusing to clean non-directory %q", ErrOutput, cs.cleanRel)
			}
			cs.existed = true
		} else if !errors.Is(lErr, fs.ErrNotExist) {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: stat clean directory %q: %v", ErrOutput, cs.cleanRel, lErr)
		}
	}
	for i := range fileWrites {
		fw := &fileWrites[i]
		st, lErr := baseRoot.Lstat(fw.osDest)
		if lErr == nil {
			if st.Mode()&fs.ModeSymlink != 0 || st.IsDir() || !st.Mode().IsRegular() {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: refusing to overwrite non-regular entry %q", ErrOutput, fw.relSlash)
			}
			prev, prevPerm, rErr := readRegularFileInRoot(baseRoot, fw.osDest, fw.relSlash, st)
			if rErr != nil {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: reading %q before commit: %v", ErrOutput, fw.relSlash, rErr)
			}
			fw.existed = true
			fw.prevBytes = prev
			fw.prevPerm = prevPerm
		} else if !errors.Is(lErr, fs.ErrNotExist) {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: stat %q: %v", ErrOutput, fw.relSlash, lErr)
		}
	}

	// Phase 2: All temp files and clean directories are completely written on disk inside `os.Root`.
	// Perform atomic renames and record exact inverse operations for rollback on mid-commit failure.
	var cleanBackups []string
	var undoFns []func()

	rollback := func() {
		for i := len(undoFns) - 1; i >= 0; i-- {
			undoFns[i]()
		}
		cleanupTemps()
		removeCreatedDirs()
		_ = baseRoot.Close()
	}

	for _, cs := range cleanSwaps {
		if cs.existed {
			backupOS, rErr := randomSiblingName(path.Dir(cs.cleanRel), ".pb-old-")
			if rErr != nil {
				rollback()
				return nil, nil, nil, rErr
			}
			if err := baseRoot.Rename(cs.osClean, backupOS); err != nil {
				rollback()
				return nil, nil, nil, fmt.Errorf("%w: moving old clean directory %q aside: %v", ErrOutput, cs.cleanRel, err)
			}
			if err := baseRoot.Rename(cs.osStage, cs.osClean); err != nil {
				_ = baseRoot.Rename(backupOS, cs.osClean)
				rollback()
				return nil, nil, nil, fmt.Errorf("%w: committing staged clean directory %q: %v", ErrOutput, cs.cleanRel, err)
			}
			cleanBackups = append(cleanBackups, backupOS)
			targetCopy, backupCopy := cs.osClean, backupOS
			undoFns = append(undoFns, func() {
				_ = baseRoot.RemoveAll(targetCopy)
				_ = baseRoot.Rename(backupCopy, targetCopy)
			})
		} else {
			if err := baseRoot.Rename(cs.osStage, cs.osClean); err != nil {
				rollback()
				return nil, nil, nil, fmt.Errorf("%w: committing staged clean directory %q: %v", ErrOutput, cs.cleanRel, err)
			}
			targetCopy := cs.osClean
			undoFns = append(undoFns, func() {
				_ = baseRoot.RemoveAll(targetCopy)
			})
		}
	}

	for _, fw := range fileWrites {
		if err := baseRoot.Rename(fw.osTmp, fw.osDest); err != nil {
			rollback()
			return nil, nil, nil, fmt.Errorf("%w: committing %q: %v", ErrOutput, fw.relSlash, err)
		}
		fwCopy := fw
		if fwCopy.existed {
			undoFns = append(undoFns, func() {
				if rbTmp, tErr := randomSiblingName(fwCopy.parentRel, ".pb-rb-"); tErr == nil {
					if f, oErr := baseRoot.OpenFile(rbTmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fwCopy.prevPerm); oErr == nil {
						_, wErr := f.Write(fwCopy.prevBytes)
						cErr := f.Close()
						if wErr == nil && cErr == nil {
							_ = baseRoot.Rename(rbTmp, fwCopy.osDest)
							return
						}
						_ = baseRoot.Remove(rbTmp)
					}
				}
			})
		} else {
			undoFns = append(undoFns, func() {
				_ = baseRoot.Remove(fwCopy.osDest)
			})
		}
	}

	finalize := func() {
		for _, b := range cleanBackups {
			_ = baseRoot.RemoveAll(b)
		}
		_ = baseRoot.Close()
	}
	return allRelSlash, finalize, rollback, nil
}

func (s *outputStaging) isUnderCleanRoot(relSlash string) bool {
	_, ok := s.enclosingCleanRoot(relSlash)
	return ok
}

func (s *outputStaging) enclosingCleanRoot(relSlash string) (string, bool) {
	for _, cr := range s.cleanRoots {
		if relSlash == cr || strings.HasPrefix(relSlash, cr+"/") {
			return cr, true
		}
	}
	return "", false
}

func computeMaximalCleanRoots(outs []resolvedPluginOut) []string {
	var raw []string
	for _, o := range outs {
		if o.clean && o.outRel != "." && !slices.Contains(raw, o.outRel) {
			raw = append(raw, o.outRel)
		}
	}
	sort.Strings(raw)
	var maximal []string
	for _, r := range raw {
		subsumed := false
		for _, m := range maximal {
			if r == m || strings.HasPrefix(r, m+"/") {
				subsumed = true
				break
			}
		}
		if !subsumed {
			maximal = append(maximal, r)
		}
	}
	return maximal
}

func verifyNoSymlinkComponentsInRoot(root *os.Root, relSlash string, leafIsDir bool) error {
	if relSlash == "" || relSlash == "." {
		return nil
	}
	segs := strings.Split(relSlash, "/")
	var cur string
	for i, seg := range segs {
		if i == 0 {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		st, err := root.Lstat(filepath.FromSlash(cur))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("symbolic link component %q is forbidden", cur)
		}
		isLeaf := i == len(segs)-1
		if !isLeaf && !st.IsDir() {
			return fmt.Errorf("path component %q is not a directory", cur)
		}
		if isLeaf {
			if leafIsDir && !st.IsDir() {
				return fmt.Errorf("%q exists and is not a directory", cur)
			}
			if !leafIsDir && st.IsDir() {
				return fmt.Errorf("%q exists and is a directory, not a regular file", cur)
			}
		}
	}
	return nil
}

func mkdirAllNoSymlinksInRoot(root *os.Root, dirSlash string, created *[]string) error {
	if dirSlash == "" || dirSlash == "." {
		return nil
	}
	segs := strings.Split(dirSlash, "/")
	var cur string
	for i, seg := range segs {
		parentSlash := "."
		if i > 0 {
			parentSlash = cur
		}
		if i == 0 {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		osCur := filepath.FromSlash(cur)
		// Always check on-disk directory entry casing BEFORE `Lstat` so case-insensitive
		// filesystems (macOS APFS, Windows NTFS) reject `"Gen"` vs `"gen"` identically!
		if err := verifyNoOnDiskCaseCollisionInRoot(root, parentSlash, seg); err != nil {
			return err
		}
		st, err := root.Lstat(osCur)
		if errors.Is(err, fs.ErrNotExist) {
			if mkErr := root.Mkdir(osCur, 0o755); mkErr != nil {
				// Re-check in case of benign race, still enforcing non-symlink directory.
				st2, lErr := root.Lstat(osCur)
				if lErr != nil || st2.Mode()&fs.ModeSymlink != 0 || !st2.IsDir() {
					return mkErr
				}
			} else if created != nil {
				*created = append(*created, osCur)
			}
			continue
		}
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("symbolic link component %q is forbidden", cur)
		}
		if !st.IsDir() {
			return fmt.Errorf("path component %q is not a directory", cur)
		}
	}
	return nil
}

// preservedCleanFile captures a pre-existing regular Git metadata file
// (`.gitattributes`, `.gitignore`, `.gitkeep`) discovered inside a `clean: true`
// output tree (`REQ-codegen-atomic-output`).
type preservedCleanFile struct {
	relSlash string
	data     []byte
	perm     fs.FileMode
}

var foldedDotGit = mod.SimpleCaseFold(".git")

func isProtectedGitVCSName(leaf string) bool {
	return mod.SimpleCaseFold(leaf) == foldedDotGit
}

func hasDotGitSegment(relSlash string) bool {
	for seg := range strings.SplitSeq(relSlash, "/") {
		if isProtectedGitVCSName(seg) {
			return true
		}
	}
	return false
}

func isPreservedCleanGitMetadataName(leaf string) bool {
	switch leaf {
	case ".gitattributes", ".gitignore", ".gitkeep":
		return true
	default:
		return false
	}
}

func (s *outputStaging) declaredCleanOutDirsUnder(cr string) []string {
	var out []string
	for _, o := range s.pluginOuts {
		if o.clean && (o.outRel == cr || strings.HasPrefix(o.outRel, cr+"/")) && !slices.Contains(out, o.outRel) {
			out = append(out, o.outRel)
		}
	}
	slices.Sort(out)
	return out
}

func survivingCleanDirs(cleanRoot string, declaredCleanOuts []string, stagedUnderCR []string) map[string]bool {
	dirs := map[string]bool{cleanRoot: true}
	addAncestors := func(startDir string) {
		for d := startDir; d != cleanRoot && d != "." && d != "/"; d = path.Dir(d) {
			if dirs[d] {
				break
			}
			dirs[d] = true
		}
	}
	for _, nc := range declaredCleanOuts {
		if nc == cleanRoot {
			continue
		}
		addAncestors(nc)
	}
	for _, rel := range stagedUnderCR {
		addAncestors(path.Dir(rel))
	}
	return dirs
}

// selectPreservedCleanFiles filters pre-existing Git metadata files under `cleanRoot`
// to those inside declared clean `out` roots or directories surviving in `stagedUnderCR`,
// lets explicit plugin outputs at the exact same path take precedence, and rejects
// archive path or Unicode simple-case-folding collisions against staged outputs or
// nested declared clean directories (`REQ-codegen-atomic-output`).
func selectPreservedCleanFiles(cleanRoot string, declaredCleanOuts []string, stagedUnderCR []string, existing []preservedCleanFile) ([]preservedCleanFile, error) {
	surviving := survivingCleanDirs(cleanRoot, declaredCleanOuts, stagedUnderCR)
	stagedSet := make(map[string]bool, len(stagedUnderCR))
	for _, rel := range stagedUnderCR {
		stagedSet[rel] = true
	}
	var kept []preservedCleanFile
	for _, pf := range existing {
		if !surviving[path.Dir(pf.relSlash)] {
			continue
		}
		if stagedSet[pf.relSlash] {
			continue
		}
		kept = append(kept, pf)
	}

	combined := make([]string, 0, len(stagedUnderCR)+len(kept))
	combined = append(combined, stagedUnderCR...)
	for _, pf := range kept {
		combined = append(combined, pf.relSlash)
	}

	// Reject exact or Unicode simple-case-folding collisions involving any nested
	// declared clean `out` directory (file-vs-dir or dir-vs-dir) before checking
	// general path collisions so diagnostics name the declared clean directory directly.
	declaredDirsByFold, err := validateDeclaredDirsCaseFold(cleanRoot, declaredCleanOuts)
	if err != nil {
		return nil, err
	}
	if len(declaredDirsByFold) > 0 {
		for _, rel := range combined {
			if d, clash := declaredDirsByFold[mod.SimpleCaseFold(rel)]; clash {
				return nil, fmt.Errorf("output file %q collides with declared clean directory %q", rel, d)
			}
			for ad := path.Dir(rel); ad != cleanRoot && ad != "." && ad != "/"; ad = path.Dir(ad) {
				if d, clash := declaredDirsByFold[mod.SimpleCaseFold(ad)]; clash && d != ad {
					return nil, fmt.Errorf("output directory %q collides with declared clean directory %q under Unicode case folding", ad, d)
				}
			}
		}
	}
	if len(combined) > 0 {
		if err := mod.ValidatePaths(combined); err != nil {
			if errors.Is(err, mod.ErrArchiveCollision) {
				return nil, fmt.Errorf("preserved Git metadata collides with generated output: %v", err)
			}
			return nil, fmt.Errorf("invalid preserved Git metadata path: %v", err)
		}
	}
	return kept, nil
}

func validateDeclaredDirsCaseFold(stopRoot string, dirs []string) (map[string]string, error) {
	byFold := make(map[string]string)
	for _, dir := range dirs {
		for d := dir; d != stopRoot && d != "." && d != "/"; d = path.Dir(d) {
			folded := mod.SimpleCaseFold(d)
			if prev, exists := byFold[folded]; exists && prev != d {
				return nil, fmt.Errorf("declared output directories %q and %q collide under Unicode case folding", prev, d)
			}
			byFold[folded] = d
		}
	}
	return byFold, nil
}

type cleanTreeInspectMode uint8

const (
	inspectCleanValidateOnly cleanTreeInspectMode = iota
	inspectCleanPreserved
	inspectCleanFullFiles
)

type cleanTreeInspection struct {
	preserved    []preservedCleanFile
	regularFiles map[string][]byte
	nonRegular   map[string]bool
}

func readRegularFileInRoot(root *os.Root, osRel, relSlash string, expectedInfo fs.FileInfo) ([]byte, fs.FileMode, error) {
	f, err := root.Open(osRel)
	if err != nil {
		return nil, 0, err
	}
	openInfo, sErr := f.Stat()
	if sErr != nil {
		_ = f.Close()
		return nil, 0, sErr
	}
	if !openInfo.Mode().IsRegular() || !os.SameFile(expectedInfo, openInfo) {
		_ = f.Close()
		return nil, 0, fmt.Errorf("entry %q changed concurrently during inspection", relSlash)
	}
	data, rdErr := io.ReadAll(f)
	cErr := f.Close()
	if err := errors.Join(rdErr, cErr); err != nil {
		return nil, 0, err
	}
	return data, openInfo.Mode().Perm(), nil
}

func inspectExistingCleanTreeInRoot(root *os.Root, dirSlash string, mode cleanTreeInspectMode) (cleanTreeInspection, error) {
	var res cleanTreeInspection
	osDir := filepath.FromSlash(dirSlash)
	st, err := root.Lstat(osDir)
	if errors.Is(err, fs.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	if st.Mode()&fs.ModeSymlink != 0 {
		return res, errors.New("is a symbolic link")
	}
	if !st.IsDir() {
		return res, errors.New("exists and is not a directory")
	}

	if mode == inspectCleanFullFiles {
		res.regularFiles = make(map[string][]byte)
		res.nonRegular = make(map[string]bool)
	}

	var walk func(curSlash string, expectedInfo fs.FileInfo) error
	walk = func(curSlash string, expectedInfo fs.FileInfo) error {
		f, err := root.Open(filepath.FromSlash(curSlash))
		if err != nil {
			return err
		}
		openDirInfo, sErr := f.Stat()
		if sErr != nil {
			_ = f.Close()
			return sErr
		}
		if !openDirInfo.IsDir() || !os.SameFile(expectedInfo, openDirInfo) {
			_ = f.Close()
			return fmt.Errorf("directory %q changed concurrently during clean inspection", curSlash)
		}
		entries, rErr := f.ReadDir(-1)
		_ = f.Close()
		if rErr != nil {
			return rErr
		}
		slices.SortFunc(entries, func(a, b fs.DirEntry) int {
			return strings.Compare(a.Name(), b.Name())
		})
		for _, e := range entries {
			name := e.Name()
			childSlash := curSlash + "/" + name
			childOS := filepath.FromSlash(childSlash)
			childInfo, lErr := root.Lstat(childOS)
			if lErr != nil {
				return lErr
			}
			if childInfo.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("contains symbolic link %q", childSlash)
			}
			if isProtectedGitVCSName(name) {
				return fmt.Errorf("contains protected VCS entry %q", childSlash)
			}
			if childInfo.IsDir() {
				if err := walk(childSlash, childInfo); err != nil {
					return err
				}
				continue
			}
			if isProtectedFilename(name) {
				return fmt.Errorf("contains protected source/rule/test/config file %q", childSlash)
			}
			if isPreservedCleanGitMetadataName(name) {
				if !childInfo.Mode().IsRegular() {
					return fmt.Errorf("contains non-regular Git metadata entry %q", childSlash)
				}
				if mode == inspectCleanValidateOnly {
					continue
				}
				data, perm, rdErr := readRegularFileInRoot(root, childOS, childSlash, childInfo)
				if rdErr != nil {
					return rdErr
				}
				res.preserved = append(res.preserved, preservedCleanFile{
					relSlash: childSlash,
					data:     data,
					perm:     perm,
				})
				if mode == inspectCleanFullFiles {
					res.regularFiles[childSlash] = data
				}
				continue
			}
			if mode == inspectCleanFullFiles {
				if !childInfo.Mode().IsRegular() {
					res.nonRegular[childSlash] = true
					continue
				}
				data, _, rdErr := readRegularFileInRoot(root, childOS, childSlash, childInfo)
				if rdErr != nil {
					return rdErr
				}
				res.regularFiles[childSlash] = data
			}
		}
		return nil
	}
	if err := walk(dirSlash, st); err != nil {
		return cleanTreeInspection{}, err
	}
	return res, nil
}

func verifyNoOnDiskPathCaseCollisionsInRoot(root *os.Root, relSlash string) error {
	if relSlash == "" || relSlash == "." {
		return nil
	}
	segs := strings.Split(relSlash, "/")
	var cur string
	for i, seg := range segs {
		parentSlash := "."
		if i > 0 {
			parentSlash = cur
		}
		if i == 0 {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if err := verifyNoOnDiskCaseCollisionInRoot(root, parentSlash, seg); err != nil {
			return err
		}
		st, err := root.Lstat(filepath.FromSlash(cur))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return nil
		}
	}
	return nil
}

func isProtectedFilename(leaf string) bool {
	if config.IsConfigFileNameFold(leaf) {
		return true
	}
	lower := strings.ToLower(leaf)
	return config.IsProtoFileName(lower) || config.IsRuleFileName(lower) || config.IsTestFileName(lower)
}

func verifyNoOnDiskCaseCollisionInRoot(root *os.Root, parentSlash, wantLeaf string) error {
	osParent := "."
	if parentSlash != "" && parentSlash != "." {
		osParent = filepath.FromSlash(parentSlash)
	}
	f, err := root.Open(osParent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, rErr := f.ReadDir(-1)
	_ = f.Close()
	if rErr != nil {
		return rErr
	}
	for _, e := range entries {
		existing := e.Name()
		if existing != wantLeaf && mod.SimpleCaseFold(existing) == mod.SimpleCaseFold(wantLeaf) {
			return fmt.Errorf("case-folding collision with existing file %q", existing)
		}
	}
	return nil
}

func writeExclFileInRoot(root *os.Root, osRel string, data []byte) error {
	f, err := root.OpenFile(osRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, wErr := f.Write(data)
	cErr := f.Close()
	return errors.Join(wErr, cErr)
}

func writeExclFileWithPermInRoot(root *os.Root, osRel string, data []byte, perm fs.FileMode) error {
	f, err := root.OpenFile(osRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, wErr := f.Write(data)
	cErr := f.Close()
	if err := errors.Join(wErr, cErr); err != nil {
		return err
	}
	return root.Chmod(osRel, perm.Perm())
}

func randomSiblingName(parentSlash, prefix string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	leaf := prefix + hex.EncodeToString(b[:])
	if parentSlash == "" || parentSlash == "." {
		return leaf, nil
	}
	return filepath.Join(filepath.FromSlash(parentSlash), leaf), nil
}

func canonicalizeHostList(paths []string) []string {
	var out []string
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		c := filepath.Clean(p)
		if abs, err := filepath.Abs(c); err == nil {
			c = abs
		}
		if eval, err := config.EvalExistingPath(c); err == nil {
			c = eval
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func isHostInsideOrEq(child, parent string) bool {
	return config.IsPathInsideOrEqual(child, parent)
}

func hostPathsOverlap(a, b string) bool {
	return isHostInsideOrEq(a, b) || isHostInsideOrEq(b, a)
}

func foldedHostPathsOverlap(a, b string) bool {
	if hostPathsOverlap(a, b) {
		return true
	}
	fa := strings.TrimRight(mod.SimpleCaseFold(filepath.ToSlash(filepath.Clean(a))), "/")
	fb := strings.TrimRight(mod.SimpleCaseFold(filepath.ToSlash(filepath.Clean(b))), "/")
	return fa != "" && fb != "" && (fa == fb || strings.HasPrefix(fa, fb+"/") || strings.HasPrefix(fb, fa+"/"))
}
