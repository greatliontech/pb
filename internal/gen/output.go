package gen

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
)

const allowedPluginFeatures = uint64(
	pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL |
		pluginpb.CodeGeneratorResponse_FEATURE_SUPPORTS_EDITIONS,
)

type parsedResponseFile struct {
	name           string
	insertionPoint string
	content        string
}

// DecodeAndValidateResponse parses a serialized `CodeGeneratorResponse` and
// enforces feature support (`FEATURE_PROTO3_OPTIONAL`, `FEATURE_SUPPORTS_EDITIONS`),
// plugin error reporting, chunked continuation rules, and archive path hygiene
// (`REQ-codegen-atomic-output`).
func DecodeAndValidateResponse(
	pluginLabel string,
	req *pluginpb.CodeGeneratorRequest,
	rawStdout []byte,
) ([]parsedResponseFile, error) {
	var resp pluginpb.CodeGeneratorResponse
	if err := (proto.UnmarshalOptions{Resolver: new(protoregistry.Types)}).Unmarshal(rawStdout, &resp); err != nil {
		return nil, fmt.Errorf("%w: %s: invalid CodeGeneratorResponse protobuf: %v", ErrOutput, pluginLabel, err)
	}
	if resp.Error != nil {
		msg := resp.GetError()
		if msg == "" {
			msg = "<empty error string>"
		}
		return nil, fmt.Errorf("%w: %s reported error: %s", ErrOutput, pluginLabel, msg)
	}

	supported := resp.GetSupportedFeatures()
	if unknown := supported &^ allowedPluginFeatures; unknown != 0 {
		return nil, fmt.Errorf("%w: %s advertised unsupported feature mask 0x%x", ErrOutput, pluginLabel, unknown)
	}
	if err := checkRequestFeaturesSupported(pluginLabel, req, &resp); err != nil {
		return nil, err
	}

	var files []parsedResponseFile
	seenFullCreate := make(map[string]bool)

	for i, rf := range resp.GetFile() {
		if rf.Name == nil {
			// Streamed chunk continuation appending `content` to the immediately preceding full file (`plugin.proto`).
			if rf.InsertionPoint != nil {
				return nil, fmt.Errorf("%w: %s: file[%d] sets insertion_point without name", ErrOutput, pluginLabel, i)
			}
			if len(files) == 0 || files[len(files)-1].insertionPoint != "" {
				return nil, fmt.Errorf("%w: %s: file[%d] chunk continuation has no preceding generated file", ErrOutput, pluginLabel, i)
			}
			files[len(files)-1].content += rf.GetContent()
			continue
		}

		name := rf.GetName()
		if name == "" {
			return nil, fmt.Errorf("%w: %s: file[%d] has empty filename", ErrOutput, pluginLabel, i)
		}
		if err := mod.ValidatePaths([]string{name}); err != nil {
			return nil, fmt.Errorf("%w: %s: invalid output filename %q: %v", ErrOutput, pluginLabel, name, err)
		}

		ins := rf.GetInsertionPoint()
		if rf.InsertionPoint != nil && ins == "" {
			return nil, fmt.Errorf("%w: %s: file[%d] (%s) sets empty insertion_point", ErrOutput, pluginLabel, i, name)
		}
		if ins != "" {
			if strings.ContainsAny(ins, "\r\n\x00)") {
				return nil, fmt.Errorf("%w: %s: invalid insertion_point name %q on %s", ErrOutput, pluginLabel, ins, name)
			}
		} else {
			if seenFullCreate[name] {
				return nil, fmt.Errorf("%w: %s: duplicate output file %q in single plugin response", ErrOutput, pluginLabel, name)
			}
			seenFullCreate[name] = true
		}

		files = append(files, parsedResponseFile{
			name:           name,
			insertionPoint: ins,
			content:        rf.GetContent(),
		})
	}
	return files, nil
}

func checkRequestFeaturesSupported(
	pluginLabel string,
	req *pluginpb.CodeGeneratorRequest,
	resp *pluginpb.CodeGeneratorResponse,
) error {
	if req == nil {
		return nil
	}
	byName := make(map[string]*descriptorpb.FileDescriptorProto, len(req.GetProtoFile()))
	for _, fdp := range req.GetProtoFile() {
		byName[fdp.GetName()] = fdp
	}
	supported := resp.GetSupportedFeatures()
	hasOptFeature := supported&uint64(pluginpb.CodeGeneratorResponse_FEATURE_PROTO3_OPTIONAL) != 0
	hasEdFeature := supported&uint64(pluginpb.CodeGeneratorResponse_FEATURE_SUPPORTS_EDITIONS) != 0

	for _, genName := range req.GetFileToGenerate() {
		fdp := byName[genName]
		if fdp == nil {
			continue
		}
		if !hasOptFeature && fileUsesProto3Optional(fdp) {
			return fmt.Errorf("%w: %s does not advertise FEATURE_PROTO3_OPTIONAL, required by %s", ErrOutput, pluginLabel, genName)
		}
		if fdp.GetSyntax() == "editions" {
			if !hasEdFeature {
				return fmt.Errorf("%w: %s does not advertise FEATURE_SUPPORTS_EDITIONS, required by %s", ErrOutput, pluginLabel, genName)
			}
			ed := int32(fdp.GetEdition())
			if resp.MinimumEdition != nil && ed < resp.GetMinimumEdition() {
				return fmt.Errorf("%w: %s edition %v on %s is below plugin minimum_edition %d", ErrOutput, pluginLabel, fdp.GetEdition(), genName, resp.GetMinimumEdition())
			}
			if resp.MaximumEdition != nil && ed > resp.GetMaximumEdition() {
				return fmt.Errorf("%w: %s edition %v on %s exceeds plugin maximum_edition %d", ErrOutput, pluginLabel, fdp.GetEdition(), genName, resp.GetMaximumEdition())
			}
		}
	}
	return nil
}

func fileUsesProto3Optional(fdp *descriptorpb.FileDescriptorProto) bool {
	var checkMsg func(md *descriptorpb.DescriptorProto) bool
	checkMsg = func(md *descriptorpb.DescriptorProto) bool {
		for _, f := range md.GetField() {
			if f.GetProto3Optional() {
				return true
			}
		}
		for _, sub := range md.GetNestedType() {
			if checkMsg(sub) {
				return true
			}
		}
		return false
	}
	for _, md := range fdp.GetMessageType() {
		if checkMsg(md) {
			return true
		}
	}
	return false
}

// ApplyInsertionPoint merges `insertContent` immediately above the single line
// containing `@@protoc_insertion_point(<markerName>)` in `base`, prepending that
// marker line's leading whitespace (`' '` / `'\t'`) to each inserted line and
// failing closed if the marker is absent or ambiguous (`REQ-codegen-atomic-output`).
func ApplyInsertionPoint(base []byte, markerName, insertContent string) ([]byte, error) {
	if markerName == "" || strings.ContainsAny(markerName, "\r\n\x00)") {
		return nil, fmt.Errorf("%w: invalid insertion_point %q", ErrOutput, markerName)
	}
	token := []byte("@@protoc_insertion_point(" + markerName + ")")
	firstIdx := bytes.Index(base, token)
	if firstIdx < 0 {
		return nil, fmt.Errorf("%w: insertion_point marker %q not found in target file", ErrOutput, markerName)
	}
	if secondIdx := bytes.Index(base[firstIdx+len(token):], token); secondIdx >= 0 {
		return nil, fmt.Errorf("%w: ambiguous duplicate insertion_point marker %q in target file", ErrOutput, markerName)
	}

	// Locate start of the line holding the marker and extract its leading spaces/tabs.
	lineStart := 0
	if nl := bytes.LastIndexByte(base[:firstIdx], '\n'); nl >= 0 {
		lineStart = nl + 1
	}
	indentEnd := lineStart
	for indentEnd < firstIdx && (base[indentEnd] == ' ' || base[indentEnd] == '\t') {
		indentEnd++
	}
	indent := string(base[lineStart:indentEnd])

	if insertContent == "" {
		return bytes.Clone(base), nil
	}

	normalized := insertContent
	if !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}

	var formatted strings.Builder
	lines := strings.SplitAfter(normalized, "\n")
	for _, ln := range lines {
		if ln == "" {
			continue
		}
		if ln == "\n" || ln == "\r\n" {
			formatted.WriteString(ln)
			continue
		}
		formatted.WriteString(indent)
		formatted.WriteString(ln)
	}

	var out bytes.Buffer
	out.Grow(len(base) + formatted.Len())
	out.Write(base[:lineStart])
	out.WriteString(formatted.String())
	out.Write(base[lineStart:])
	return out.Bytes(), nil
}

// --- `clean` Safety Validation & `os.Root` Atomic Staging (`REQ-codegen-atomic-output`) ---

// OutputSafetyGuards describes all roots, directories, and source/rule/config
// files that `clean` is forbidden to overlap (`REQ-codegen-atomic-output`).
type OutputSafetyGuards struct {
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

// OutputStaging buffers generated files and insertion-point merges in memory
// across all plugins in a job, then commits everything atomically inside
// `os.Root` after all plugins succeed (`REQ-codegen-atomic-output`).
type OutputStaging struct {
	baseDir     string
	pluginOuts  []resolvedPluginOut
	cleanRoots  []string          // maximal disjoint clean `outRel` directories
	staged      map[string][]byte // baseDir-relative slash path -> content
	createdFull map[string]bool   // tracks full-file creations to catch duplicate clobbers
}

// NewOutputStaging validates all plugin `out` and `clean` directories against
// `guards` and symlink/sibling-overlap rules BEFORE any plugin executes
// (`REQ-codegen-atomic-output`).
func NewOutputStaging(guards OutputSafetyGuards, jobClean bool, plugins []config.PluginSpec) (*OutputStaging, error) {
	if strings.TrimSpace(guards.BaseDir) == "" {
		return nil, fmt.Errorf("%w: empty output base directory", ErrOutput)
	}
	baseDir, err := config.EvalExistingPath(guards.BaseDir)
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
		if err := inspectExistingCleanTreeInRoot(baseRoot, o.outRel); err != nil {
			return nil, fmt.Errorf("%w: plugins[%d]: clean directory %q: %v", ErrOutput, i, o.outRel, err)
		}
	}

	cleanRoots := computeMaximalCleanRoots(outs)
	return &OutputStaging{
		baseDir:     baseDir,
		pluginOuts:  outs,
		cleanRoots:  cleanRoots,
		staged:      make(map[string][]byte),
		createdFull: make(map[string]bool),
	}, nil
}

// RecordPluginResponse validates and merges one plugin's `CodeGeneratorResponse`
// into `s` in declaration order (`REQ-codegen-atomic-output`).
func (s *OutputStaging) RecordPluginResponse(
	pluginIdx int,
	pluginLabel string,
	req *pluginpb.CodeGeneratorRequest,
	rawStdout []byte,
) error {
	if pluginIdx < 0 || pluginIdx >= len(s.pluginOuts) {
		return fmt.Errorf("%w: plugin index %d out of range", ErrOutput, pluginIdx)
	}
	files, err := DecodeAndValidateResponse(pluginLabel, req, rawStdout)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}

	baseRoot, err := os.OpenRoot(s.baseDir)
	if err != nil {
		return fmt.Errorf("%w: opening os.Root on %s: %v", ErrOutput, s.baseDir, err)
	}
	defer baseRoot.Close()

	outRel := s.pluginOuts[pluginIdx].outRel
	for _, f := range files {
		relSlash := f.name
		if outRel != "." {
			relSlash = path.Join(outRel, f.name)
		}
		if err := mod.ValidatePaths([]string{relSlash}); err != nil {
			return fmt.Errorf("%w: %s: output path %q: %v", ErrOutput, pluginLabel, relSlash, err)
		}

		if f.insertionPoint == "" {
			if s.createdFull[relSlash] {
				return fmt.Errorf("%w: %s: output file %q was already generated by an earlier plugin (use insertion_point to merge)", ErrOutput, pluginLabel, relSlash)
			}
			// Verify no existing path component on disk (when outside a clean root) is a symlink or file-vs-dir conflict.
			if !s.isUnderCleanRoot(relSlash) {
				if err := verifyNoSymlinkComponentsInRoot(baseRoot, relSlash, false); err != nil {
					return fmt.Errorf("%w: %s: destination %q: %v", ErrOutput, pluginLabel, relSlash, err)
				}
			}
			s.createdFull[relSlash] = true
			s.staged[relSlash] = []byte(f.content)
			continue
		}

		// Insertion-point patch (`@@protoc_insertion_point(<name>)`).
		baseBytes, hasStaged := s.staged[relSlash]
		if !hasStaged {
			if s.isUnderCleanRoot(relSlash) {
				return fmt.Errorf("%w: %s: insertion_point %q targets %q, which does not exist after clean", ErrOutput, pluginLabel, f.insertionPoint, relSlash)
			}
			diskBytes, rErr := readExistingRegularFileInRoot(baseRoot, relSlash)
			if rErr != nil {
				return fmt.Errorf("%w: %s: insertion_point %q on %q: %v", ErrOutput, pluginLabel, f.insertionPoint, relSlash, rErr)
			}
			baseBytes = diskBytes
		}
		merged, mErr := ApplyInsertionPoint(baseBytes, f.insertionPoint, f.content)
		if mErr != nil {
			return fmt.Errorf("%s (%s): %w", pluginLabel, relSlash, mErr)
		}
		s.staged[relSlash] = merged
	}

	// Re-verify global case-folding uniqueness across all staged paths so far (`REQ-mod-archive-format`).
	allPaths := sortedKeys(s.staged)
	if len(allPaths) > 1 {
		if err := mod.ValidatePaths(allPaths); err != nil {
			return fmt.Errorf("%w: %s caused output path collision: %v", ErrOutput, pluginLabel, err)
		}
	}
	return nil
}

// ValidateCrossUnitStaging verifies before plugin execution that no workspace
// unit's `clean` directory overlaps (`hostPathsOverlap`) any other unit's
// output directory (`REQ-codegen-atomic-output`).
func ValidateCrossUnitStaging(stagings []*OutputStaging) error {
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
					if hostPathsOverlap(oi.absOut, oj.absOut) {
						return fmt.Errorf("%w: workspace unit %s clean directory %q overlaps workspace unit %s output directory %q",
							ErrOutput, stagings[i].baseDir, oi.outRel, stagings[j].baseDir, oj.outRel)
					}
				}
			}
		}
	}
	return nil
}

// ValidateCrossUnitOutputs verifies after plugin execution and before commit
// that no two workspace units write the same or Unicode case-colliding output
// paths (`REQ-codegen-atomic-output`, `REQ-mod-archive-format`).
func ValidateCrossUnitOutputs(_ string, stagings []*OutputStaging) error {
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
	}
	byFold := make(map[string]fileOwner)
	dirFolds := make(map[string]dirOwner)
	var allAbsSlash []string

	for _, st := range stagings {
		for _, relSlash := range sortedKeys(st.staged) {
			absFile := filepath.Clean(filepath.Join(st.baseDir, filepath.FromSlash(relSlash)))
			slashAbs := filepath.ToSlash(absFile)
			folded := mod.SimpleCaseFold(slashAbs)

			if prev, clash := byFold[folded]; clash {
				if prev.path == slashAbs {
					return fmt.Errorf("%w: duplicate output file %q generated by both %s and %s", ErrOutput, slashAbs, prev.unit, st.baseDir)
				}
				return fmt.Errorf("%w: cross-workspace output paths %q and %q collide under Unicode case folding", ErrOutput, prev.path, slashAbs)
			}
			byFold[folded] = fileOwner{path: slashAbs, unit: st.baseDir}
			allAbsSlash = append(allAbsSlash, slashAbs)

			for dir := path.Dir(slashAbs); dir != "." && dir != "/" && !strings.HasSuffix(dir, ":/"); {
				foldedDir := mod.SimpleCaseFold(dir)
				if prevDir, clash := dirFolds[foldedDir]; clash && prevDir.dir != dir {
					return fmt.Errorf("%w: cross-workspace output directories %q and %q collide under Unicode case folding", ErrOutput, prevDir.dir, dir)
				}
				dirFolds[foldedDir] = dirOwner{dir: dir, file: slashAbs}
				next := path.Dir(dir)
				if next == dir {
					break
				}
				dir = next
			}
		}
	}

	for _, slashAbs := range allAbsSlash {
		if d, clash := dirFolds[mod.SimpleCaseFold(slashAbs)]; clash {
			if d.dir == slashAbs {
				return fmt.Errorf("%w: cross-workspace output %q is both a file and a directory (for %q)", ErrOutput, slashAbs, d.file)
			}
			return fmt.Errorf("%w: cross-workspace output file %q collides with directory %q (for %q) under Unicode case folding", ErrOutput, slashAbs, d.dir, d.file)
		}
	}
	return nil
}

// CommitAllStagings commits multiple `OutputStaging` instances across a
// workspace atomically, rolling back earlier units if a later unit fails
// (`REQ-codegen-atomic-output`).
func CommitAllStagings(stagings []*OutputStaging) ([][]string, error) {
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

// Commit atomically writes all cleaned output trees and staged files inside
// `os.Root` via destination-parent temporary staging (`REQ-codegen-atomic-output`).
// Returns the sorted `baseDir`-relative slash paths written.
func (s *OutputStaging) Commit() ([]string, error) {
	written, finalize, _, err := s.prepareAndSwap()
	if err != nil {
		return nil, err
	}
	finalize()
	return written, nil
}

func (s *OutputStaging) prepareAndSwap() ([]string, func(), func(), error) {
	allRelSlash := sortedKeys(s.staged)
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
	cleanFiles := make(map[string][]string, len(s.cleanRoots))
	var looseFiles []string
	for _, rel := range allRelSlash {
		if cr, ok := s.enclosingCleanRoot(rel); ok {
			cleanFiles[cr] = append(cleanFiles[cr], rel)
		} else {
			looseFiles = append(looseFiles, rel)
		}
	}

	// Phase 1A: Stage every `clean` root completely inside a sibling temp directory in its destination parent.
	for _, cr := range s.cleanRoots {
		if err := verifyNoSymlinkComponentsInRoot(baseRoot, cr, true); err != nil {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: clean target %q: %v", ErrOutput, cr, err)
		}
		if err := inspectExistingCleanTreeInRoot(baseRoot, cr); err != nil {
			abortPhase1()
			return nil, nil, nil, fmt.Errorf("%w: clean target %q: %v", ErrOutput, cr, err)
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

		for _, fullRel := range cleanFiles[cr] {
			subSlash := strings.TrimPrefix(fullRel, cr+"/")
			stageFileSlash := path.Join(filepath.ToSlash(stageName), subSlash)
			if subDir := path.Dir(stageFileSlash); subDir != "." && subDir != filepath.ToSlash(stageName) {
				if err := baseRoot.MkdirAll(filepath.FromSlash(subDir), 0o755); err != nil {
					abortPhase1()
					return nil, nil, nil, fmt.Errorf("%w: creating subdir in staging for %q: %v", ErrOutput, fullRel, err)
				}
			}
			if err := writeExclFileInRoot(baseRoot, filepath.FromSlash(stageFileSlash), s.staged[fullRel]); err != nil {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: staging %q: %v", ErrOutput, fullRel, err)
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
		if err := writeExclFileInRoot(baseRoot, tmpOS, s.staged[rel]); err != nil {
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
			prev, rErr := baseRoot.ReadFile(fw.osDest)
			if rErr != nil {
				abortPhase1()
				return nil, nil, nil, fmt.Errorf("%w: reading %q before commit: %v", ErrOutput, fw.relSlash, rErr)
			}
			fw.existed = true
			fw.prevBytes = prev
			fw.prevPerm = st.Mode().Perm()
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

func (s *OutputStaging) isUnderCleanRoot(relSlash string) bool {
	_, ok := s.enclosingCleanRoot(relSlash)
	return ok
}

func (s *OutputStaging) enclosingCleanRoot(relSlash string) (string, bool) {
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

func inspectExistingCleanTreeInRoot(root *os.Root, dirSlash string) error {
	osDir := filepath.FromSlash(dirSlash)
	st, err := root.Lstat(osDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink != 0 {
		return errors.New("is a symbolic link")
	}
	if !st.IsDir() {
		return errors.New("exists and is not a directory")
	}

	var walk func(curSlash string) error
	walk = func(curSlash string) error {
		f, err := root.Open(filepath.FromSlash(curSlash))
		if err != nil {
			return err
		}
		entries, rErr := f.ReadDir(-1)
		_ = f.Close()
		if rErr != nil {
			return rErr
		}
		for _, e := range entries {
			name := e.Name()
			childSlash := curSlash + "/" + name
			childInfo, lErr := root.Lstat(filepath.FromSlash(childSlash))
			if lErr != nil {
				return lErr
			}
			if childInfo.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("contains symbolic link %q", childSlash)
			}
			if childInfo.IsDir() {
				if err := walk(childSlash); err != nil {
					return err
				}
				continue
			}
			if isProtectedFilename(name) {
				return fmt.Errorf("contains protected source/rule/config file %q", childSlash)
			}
		}
		return nil
	}
	return walk(dirSlash)
}

func isProtectedFilename(leaf string) bool {
	if strings.EqualFold(leaf, config.ManifestFileName) ||
		strings.EqualFold(leaf, config.WorkFileName) ||
		strings.EqualFold(leaf, config.LockFileName) {
		return true
	}
	lower := strings.ToLower(leaf)
	if strings.HasSuffix(lower, ".proto") && len(lower) > len(".proto") {
		return true
	}
	if strings.HasSuffix(lower, ".rules.yaml") && len(lower) > len(".rules.yaml") {
		return true
	}
	return false
}

func readExistingRegularFileInRoot(root *os.Root, relSlash string) ([]byte, error) {
	if err := verifyNoSymlinkComponentsInRoot(root, relSlash, false); err != nil {
		return nil, err
	}
	osRel := filepath.FromSlash(relSlash)
	st, err := root.Lstat(osRel)
	if err != nil {
		return nil, err
	}
	if st.Mode()&fs.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", relSlash)
	}
	return root.ReadFile(osRel)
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
	if child == parent {
		return true
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(parent, sep) {
		return strings.HasPrefix(child, parent)
	}
	return strings.HasPrefix(child, parent+sep)
}

func hostPathsOverlap(a, b string) bool {
	return isHostInsideOrEq(a, b) || isHostInsideOrEq(b, a)
}
