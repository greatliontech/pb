package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/greatliontech/protoc-go/cst"
	"github.com/greatliontech/protoc-go/span"
	"github.com/greatliontech/protoc-go/syntax"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
)

// Sentinel errors for `build`, `export`, and `convert`.
var (
	ErrOutputTarget = errors.New("invalid output target")
	ErrExportPolicy = errors.New("export policy violation")
	ErrUnknownField = errors.New("unknown message field")
)

// ListFilesOptions configures `pb ls-files` (`REQ-schema-ls-files`).
type ListFilesOptions struct {
	World   WorldOptions
	Targets []string
}

// ListFiles lists owned `.proto` files selected by the active module, workspace `use` modules,
// or `-I` roots in deterministic lexical forward-slash order without compiling them (`REQ-schema-ls-files`).
func ListFiles(ctx context.Context, opts ListFilesOptions, out io.Writer) ([]string, error) {
	wo := opts.World
	wo.SkipExternalDeps = true
	if len(wo.Targets) == 0 && len(opts.Targets) > 0 && len(wo.IncludeDirs) == 0 {
		wo.Targets = opts.Targets
	}
	world, err := LoadWorld(ctx, wo)
	if err != nil {
		return nil, err
	}

	hostPaths, err := world.SelectOwnedHostPaths(opts.Targets)
	if err != nil {
		return nil, err
	}

	var paths []string
	seen := make(map[string]bool, len(hostPaths))
	for _, hp := range hostPaths {
		disp := formatForwardSlashRel(world.WorkingDir, hp)
		if !seen[disp] {
			seen[disp] = true
			paths = append(paths, disp)
		}
	}
	slices.Sort(paths)
	if out != nil {
		for _, p := range paths {
			if _, err := fmt.Fprintln(out, p); err != nil {
				return nil, err
			}
		}
	}
	return paths, nil
}

func formatForwardSlashRel(baseAbsDir, targetAbsPath string) string {
	if rel, err := filepath.Rel(baseAbsDir, targetAbsPath); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(targetAbsPath)
}

// BuildOptions configures `pb build` (`REQ-schema-build`).
type BuildOptions struct {
	World             WorldOptions
	Targets           []string
	Output            string    // file path or "-" for Stdout
	Stdout            io.Writer // required when Output == "-"
	ExcludeImports    bool
	ExcludeSourceInfo bool
	RetainOptions     bool
}

// Build compiles the target closure and writes a deterministic `google.protobuf.FileDescriptorSet`
// in topological dependency-before-importer order (`REQ-schema-build`).
func Build(ctx context.Context, opts BuildOptions) (*descriptorpb.FileDescriptorSet, error) {
	if strings.TrimSpace(opts.Output) == "" {
		return nil, fmt.Errorf("%w: build requires a non-empty -o output path or '-'", ErrOutputTarget)
	}

	wo := opts.World
	if len(wo.Targets) == 0 && len(opts.Targets) > 0 && len(wo.IncludeDirs) == 0 {
		wo.Targets = opts.Targets
	}

	workDir := wo.WorkingDir
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		workDir = wd
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}

	var resolvedOutFile string
	if opts.Output == "-" {
		if opts.Stdout == nil {
			return nil, fmt.Errorf("%w: build to '-' requires a non-nil Stdout writer", ErrOutputTarget)
		}
	} else {
		resolvedOutFile, err = validateBuildOutputFile(absWorkDir, opts.Output)
		if err != nil {
			return nil, err
		}
	}

	world, err := LoadWorld(ctx, wo)
	if err != nil {
		return nil, err
	}
	res, err := world.Compile(ctx, opts.Targets...)
	if err != nil {
		return nil, err
	}
	fds := res.DescriptorSet(DescriptorSetOptions{
		ExcludeImports:    opts.ExcludeImports,
		ExcludeSourceInfo: opts.ExcludeSourceInfo,
		RetainOptions:     opts.RetainOptions,
	})
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(fds)
	if err != nil {
		return nil, fmt.Errorf("marshaling FileDescriptorSet: %w", err)
	}

	if opts.Output == "-" {
		if _, err := opts.Stdout.Write(raw); err != nil {
			return nil, err
		}
		return fds, nil
	}
	if err := writeAtomicRegularFile(resolvedOutFile, 0o644, raw); err != nil {
		return nil, err
	}
	return fds, nil
}

func validateBuildOutputFile(absWorkDir, rawOut string) (string, error) {
	if strings.HasSuffix(rawOut, "/") || strings.HasSuffix(rawOut, "\\") {
		return "", fmt.Errorf("%w: output file %q ends with a directory separator", ErrOutputTarget, rawOut)
	}
	cleanRaw := filepath.Clean(rawOut)
	if cleanRaw == "." || cleanRaw == ".." {
		return "", fmt.Errorf("%w: output file %q names a directory", ErrOutputTarget, rawOut)
	}
	if strings.HasSuffix(strings.ToLower(cleanRaw), ".proto") {
		return "", fmt.Errorf("%w: output %q must not overwrite a .proto source file", ErrOutputTarget, rawOut)
	}
	outAbs := cleanRaw
	if !filepath.IsAbs(outAbs) {
		outAbs = filepath.Join(absWorkDir, outAbs)
	}
	outAbs = filepath.Clean(outAbs)
	parent := filepath.Dir(outAbs)
	if parent == outAbs {
		return "", fmt.Errorf("%w: output %q names a root directory", ErrOutputTarget, rawOut)
	}
	resolvedParent, err := resolveExistingDirectory(parent, rawOut)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(resolvedParent, filepath.Base(outAbs))
	if st, err := os.Lstat(dest); err == nil {
		if st.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: output %q is an existing symbolic link", ErrOutputTarget, rawOut)
		}
		if st.IsDir() {
			return "", fmt.Errorf("%w: output %q is an existing directory", ErrOutputTarget, rawOut)
		}
		if !st.Mode().IsRegular() {
			return "", fmt.Errorf("%w: output %q exists and is not a regular file", ErrOutputTarget, rawOut)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return dest, nil
}

func resolveExistingDirectory(parentDir, displayTarget string) (string, error) {
	st, err := os.Stat(parentDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: parent directory of %q does not exist", ErrOutputTarget, displayTarget)
	}
	if err != nil {
		return "", fmt.Errorf("%w: parent directory of %q: %v", ErrOutputTarget, displayTarget, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%w: parent of %q is not a directory", ErrOutputTarget, displayTarget)
	}
	resolved, err := filepath.EvalSymlinks(parentDir)
	if err != nil {
		return "", fmt.Errorf("%w: resolving parent symlinks of %q: %v", ErrOutputTarget, displayTarget, err)
	}
	return filepath.Clean(resolved), nil
}

func writeAtomicRegularFile(destPath string, perm fs.FileMode, data []byte) error {
	if err := config.WriteAtomicRegularFile(destPath, data, perm); err != nil {
		if errors.Is(err, config.ErrSymlinkTarget) || errors.Is(err, config.ErrNotRegularFile) {
			return fmt.Errorf("%w: destination %s is not a regular file", ErrOutputTarget, destPath)
		}
		return err
	}
	return nil
}

// ExportOptions configures `pb export <dir>` (`REQ-schema-export`).
type ExportOptions struct {
	World     WorldOptions
	Targets   []string
	OutputDir string   // destination directory `<dir>`
	All       bool     // `--all`: materialize all non-WKT .proto files across owned & build-list modules
	Exclude   []string // repeatable `--exclude <module-path>` for non-workspace, non-replaced external deps
}

// ExportResult summarizes materialized `.proto` paths from `Export`.
type ExportResult struct {
	Files []string // sorted materialized `<import-path>` entries
}

// Export compiles the target closure first, validates destination containment and `--exclude` rules,
// checks archive path/case-folding rules (`REQ-mod-archive-format`), and materializes regular `0644`
// `.proto` files at `<dir>/<import-path>` via an atomic sibling directory rename (`REQ-schema-export`).
func Export(ctx context.Context, opts ExportOptions) (*ExportResult, error) {
	if strings.TrimSpace(opts.OutputDir) == "" {
		return nil, fmt.Errorf("%w: export requires a destination directory", ErrOutputTarget)
	}

	seenExclude := make(map[string]bool, len(opts.Exclude))
	for _, ex := range opts.Exclude {
		if seenExclude[ex] {
			return nil, fmt.Errorf("%w: duplicate --exclude %q", ErrExportPolicy, ex)
		}
		seenExclude[ex] = true
	}

	wo := opts.World
	if len(wo.Targets) == 0 && len(opts.Targets) > 0 && len(wo.IncludeDirs) == 0 {
		wo.Targets = opts.Targets
	}
	world, err := LoadWorld(ctx, wo)
	if err != nil {
		return nil, err
	}

	resolvedDest, existingEmptyInfo, err := validateExportDestination(world.WorkingDir, opts.OutputDir, world.ProtectedDirs)
	if err != nil {
		return nil, err
	}

	if err := validateExportExcludes(world, opts.Exclude); err != nil {
		return nil, err
	}

	// `REQ-schema-export`: MUST compile the target closure first before writing anything!
	compiled, err := world.Compile(ctx, opts.Targets...)
	if err != nil {
		return nil, err
	}
	providers, err := world.Providers()
	if err != nil {
		return nil, err
	}

	var mdIndex *manifestDescIndex
	closure := compiled.Closure()
	for _, imp := range closure {
		if _, ok := providers[imp]; !ok {
			if mdIndex == nil {
				mdIndex = indexManifestDescriptors(world)
			}
			if md := mdIndex.byPath[imp]; md != nil {
				return nil, fmt.Errorf("%w: compiled path %q comes from binary descriptor_set input (%s) and has no .proto source file to export", ErrExportPolicy, imp, md.sourceLabel)
			}
			return nil, fmt.Errorf("%w: compiled path %q has no .proto source provider", ErrExportPolicy, imp)
		}
	}

	selectedFiles := make(map[string][]byte)
	if opts.All {
		for _, s := range world.Sources {
			if s.Kind == SourceExternal && seenExclude[s.Module] {
				continue
			}
			for imp, raw := range s.ProtoFiles {
				if IsWellKnownImport(imp) {
					continue
				}
				selectedFiles[imp] = raw
			}
		}
	} else {
		for _, imp := range closure {
			s := world.Sources[providers[imp]]
			if s.Kind == SourceExternal && seenExclude[s.Module] {
				continue
			}
			selectedFiles[imp] = s.ProtoFiles[imp]
		}
	}

	sortedPaths := make([]string, 0, len(selectedFiles))
	for p := range selectedFiles {
		sortedPaths = append(sortedPaths, p)
	}
	slices.Sort(sortedPaths)

	if len(sortedPaths) > 0 {
		if err := mod.ValidatePaths(sortedPaths); err != nil {
			return nil, fmt.Errorf("export: %w", err)
		}
	}

	if err := materializeExportDirAtomically(resolvedDest, existingEmptyInfo, sortedPaths, selectedFiles); err != nil {
		return nil, err
	}
	return &ExportResult{Files: sortedPaths}, nil
}

func validateExportExcludes(w *World, excludes []string) error {
	if len(excludes) == 0 {
		return nil
	}
	if w.Mode == ModeManifestFree {
		return fmt.Errorf("%w: --exclude cannot be used in manifest-free mode", ErrExportPolicy)
	}
	for _, ex := range excludes {
		for _, s := range w.Sources {
			if s.IsOwned() && s.Module == ex {
				return fmt.Errorf("%w: --exclude %q names an owned workspace/root module", ErrExportPolicy, ex)
			}
		}
		if rr, replaced := w.Replacements[ex]; replaced {
			if rr.IsDir() {
				return fmt.Errorf("%w: --exclude %q names a directory-replaced dependency (%s)", ErrExportPolicy, ex, rr.RawDir)
			}
			return fmt.Errorf("%w: --exclude %q names a replaced dependency (%s@%s)", ErrExportPolicy, ex, rr.Module, rr.Version)
		}
		inBuild := slices.ContainsFunc(w.BuildList, func(r mod.Requirement) bool { return r.Path == ex })
		if !inBuild {
			return fmt.Errorf("%w: --exclude %q does not match any external dependency in the build list", ErrExportPolicy, ex)
		}
	}
	return nil
}

func validateExportDestination(absWorkDir, rawDir string, protectedDirs []string) (string, fs.FileInfo, error) {
	destAbs := rawDir
	if !filepath.IsAbs(destAbs) {
		destAbs = filepath.Join(absWorkDir, destAbs)
	}
	destAbs = filepath.Clean(destAbs)
	parent := filepath.Dir(destAbs)
	if parent == destAbs {
		return "", nil, fmt.Errorf("%w: export destination %q cannot be the filesystem root", ErrOutputTarget, rawDir)
	}
	resolvedParent, err := resolveExistingDirectory(parent, rawDir)
	if err != nil {
		return "", nil, err
	}
	resolvedDest := filepath.Join(resolvedParent, filepath.Base(destAbs))

	cleanProtected := make([]string, 0, len(protectedDirs))
	protectedInfos := make([]fs.FileInfo, 0, len(protectedDirs))
	for _, pd := range protectedDirs {
		cp := filepath.Clean(pd)
		if eval, eErr := config.EvalExistingPath(cp); eErr == nil {
			cp = eval
		}
		cleanProtected = append(cleanProtected, cp)
		st, _ := os.Stat(cp)
		protectedInfos = append(protectedInfos, st)
	}

	for _, cp := range cleanProtected {
		if config.IsPathInsideOrEqual(resolvedDest, cp) {
			return "", nil, fmt.Errorf("%w: export destination %q lies inside owned workspace/module directory %s", ErrExportPolicy, rawDir, cp)
		}
	}
	for cur := resolvedDest; ; {
		if st, sErr := os.Stat(cur); sErr == nil {
			for i, pInfo := range protectedInfos {
				if pInfo != nil && os.SameFile(st, pInfo) {
					return "", nil, fmt.Errorf("%w: export destination %q lies inside owned workspace/module directory %s", ErrExportPolicy, rawDir, cleanProtected[i])
				}
			}
		}
		p := filepath.Dir(cur)
		if p == cur {
			break
		}
		cur = p
	}

	info, err := os.Lstat(resolvedDest)
	if errors.Is(err, fs.ErrNotExist) {
		return resolvedDest, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("%w: export destination %q is a symbolic link", ErrOutputTarget, rawDir)
	}
	if !info.IsDir() {
		return "", nil, fmt.Errorf("%w: export destination %q exists and is not a directory", ErrOutputTarget, rawDir)
	}
	entries, err := os.ReadDir(resolvedDest)
	if err != nil {
		return "", nil, err
	}
	if len(entries) > 0 {
		return "", nil, fmt.Errorf("%w: export destination %q exists and is not empty", ErrOutputTarget, rawDir)
	}
	return resolvedDest, info, nil
}

func materializeExportDirAtomically(destDir string, existingEmpty fs.FileInfo, sortedPaths []string, files map[string][]byte) error {
	parentDir := filepath.Dir(destDir)
	tmpDir, err := os.MkdirTemp(parentDir, ".pb-export-*")
	if err != nil {
		return err
	}
	cleanupTmp := func() {
		_ = os.RemoveAll(tmpDir)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmpDir, 0o755); err != nil {
			cleanupTmp()
			return err
		}
	}

	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		cleanupTmp()
		return err
	}
	writeErr := func() error {
		defer root.Close()
		for _, relSlash := range sortedPaths {
			if idx := strings.LastIndexByte(relSlash, '/'); idx >= 0 {
				if err := mod.MkdirAllInRoot(root, relSlash[:idx]); err != nil {
					return err
				}
			}
			f, err := root.OpenFile(relSlash, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return err
			}
			_, wErr := f.Write(files[relSlash])
			if runtime.GOOS != "windows" && wErr == nil {
				wErr = f.Chmod(0o644)
			}
			cErr := f.Close()
			if wErr != nil || cErr != nil {
				return errors.Join(wErr, cErr)
			}
		}
		return nil
	}()
	if writeErr != nil {
		cleanupTmp()
		return writeErr
	}

	if existingEmpty != nil {
		if err := os.Remove(destDir); err != nil {
			cleanupTmp()
			return err
		}
	}
	if err := os.Rename(tmpDir, destDir); err != nil {
		cleanupTmp()
		if existingEmpty != nil {
			_ = os.Mkdir(destDir, existingEmpty.Mode().Perm())
		}
		return err
	}
	return nil
}

// PayloadEncoding names a supported `pb convert` encoding (`bin`, `json`, `textproto`).
type PayloadEncoding string

// Supported PayloadEncoding values.
const (
	EncodingBin       PayloadEncoding = "bin"
	EncodingJSON      PayloadEncoding = "json"
	EncodingTextproto PayloadEncoding = "textproto"
)

func parsePayloadEncoding(s, flagName string) (PayloadEncoding, error) {
	switch PayloadEncoding(s) {
	case EncodingBin, EncodingJSON, EncodingTextproto:
		return PayloadEncoding(s), nil
	default:
		return "", fmt.Errorf("convert: invalid %s encoding %q (expected bin, json, or textproto)", flagName, s)
	}
}

// ConvertOptions configures `pb convert` (`REQ-schema-convert`).
type ConvertOptions struct {
	World         WorldOptions
	Targets       []string
	DescriptorSet string          // optional `--descriptor-set <file.binpb>`
	Type          string          // required `--type <fqn>`
	From          PayloadEncoding // required `--from <bin|json|textproto>`
	To            PayloadEncoding // required `--to <bin|json|textproto>`
	Input         string          // optional `--input <file>` (or "-" / "" for Stdin)
	Output        string          // optional `--output <file>` (or "-" / "" for Stdout)
	Stdin         io.Reader
	Stdout        io.Writer
	AllowUnknown  bool // `--allow-unknown`
}

// Convert dynamically decodes a Protobuf payload from `bin`, `json`, or `textproto` and writes
// its canonical target encoding using an isolated type/extension resolver (`REQ-schema-convert`, `REQ-schema-registry-isolation`).
func Convert(ctx context.Context, opts ConvertOptions) error {
	fromEnc, err := parsePayloadEncoding(string(opts.From), "--from")
	if err != nil {
		return err
	}
	toEnc, err := parsePayloadEncoding(string(opts.To), "--to")
	if err != nil {
		return err
	}
	fqn := strings.TrimPrefix(strings.TrimSpace(opts.Type), ".")
	if fqn == "" || !protoreflect.FullName(fqn).IsValid() {
		return fmt.Errorf("convert: invalid --type %q", opts.Type)
	}

	workDir := opts.World.WorkingDir
	if workDir == "" {
		wd, gErr := os.Getwd()
		if gErr != nil {
			return gErr
		}
		workDir = wd
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return err
	}

	var resolvedOutFile string
	if opts.Output != "" && opts.Output != "-" {
		resolvedOutFile, err = validateBuildOutputFile(absWorkDir, opts.Output)
		if err != nil {
			return err
		}
	} else if opts.Stdout == nil {
		return fmt.Errorf("%w: convert to stdout requires a non-nil Stdout writer", ErrOutputTarget)
	}

	var isolatedTypes TypeResolver
	if opts.DescriptorSet != "" {
		if len(opts.Targets) > 0 || len(opts.World.Targets) > 0 || len(opts.World.IncludeDirs) > 0 || opts.World.ConfigOverride != nil || opts.World.ConfigDir != "" || opts.World.Locked {
			return errors.New("convert: --descriptor-set cannot be combined with -I, --config, --locked, or .proto target arguments")
		}
		dsPath := opts.DescriptorSet
		if !filepath.IsAbs(dsPath) {
			dsPath = filepath.Join(absWorkDir, dsPath)
		}
		dsRaw, rErr := os.ReadFile(dsPath)
		if rErr != nil {
			return fmt.Errorf("convert: reading --descriptor-set %s: %w", opts.DescriptorSet, rErr)
		}
		fds, uErr := UnmarshalIsolatedDescriptorSet(dsRaw)
		if uErr != nil {
			return fmt.Errorf("convert: decoding --descriptor-set %s: %w", opts.DescriptorSet, uErr)
		}
		_, isolatedTypes, err = IsolatedRegistryFromDescriptorSet(fds)
		if err != nil {
			return fmt.Errorf("convert: %w", err)
		}
	} else {
		wo := opts.World
		if len(wo.Targets) == 0 && len(opts.Targets) > 0 && len(wo.IncludeDirs) == 0 {
			wo.Targets = opts.Targets
		}
		world, lErr := LoadWorld(ctx, wo)
		if lErr != nil {
			return lErr
		}
		compiled, cErr := compileConvertClosure(ctx, world, opts.Targets, fqn)
		if cErr != nil {
			return cErr
		}
		_, isolatedTypes, err = compiled.IsolatedRegistry()
		if err != nil {
			return err
		}
	}

	mt, err := isolatedTypes.FindMessageByName(protoreflect.FullName(fqn))
	if err != nil {
		return fmt.Errorf("convert: message type %q not found in schema: %w", fqn, err)
	}

	var inBytes []byte
	if opts.Input != "" && opts.Input != "-" {
		inPath := opts.Input
		if !filepath.IsAbs(inPath) {
			inPath = filepath.Join(absWorkDir, inPath)
		}
		inBytes, err = os.ReadFile(inPath)
		if err != nil {
			return fmt.Errorf("convert: reading --input %s: %w", opts.Input, err)
		}
	} else {
		if opts.Stdin == nil {
			return errors.New("convert: stdin reader is nil")
		}
		inBytes, err = io.ReadAll(opts.Stdin)
		if err != nil {
			return fmt.Errorf("convert: reading stdin: %w", err)
		}
	}

	msg := mt.New().Interface()
	switch fromEnc {
	case EncodingBin:
		if err := (proto.UnmarshalOptions{
			DiscardUnknown: false,
			Resolver:       isolatedTypes,
		}).Unmarshal(inBytes, msg); err != nil {
			return fmt.Errorf("convert: decoding binary payload: %w", err)
		}
	case EncodingJSON:
		if err := (protojson.UnmarshalOptions{
			DiscardUnknown: opts.AllowUnknown,
			Resolver:       isolatedTypes,
		}).Unmarshal(inBytes, msg); err != nil {
			if !opts.AllowUnknown && (strings.Contains(err.Error(), "unknown field") || strings.Contains(err.Error(), "unable to resolve")) {
				return fmt.Errorf("%w: %v", ErrUnknownField, err)
			}
			return fmt.Errorf("convert: decoding json payload: %w", err)
		}
	case EncodingTextproto:
		if err := (prototext.UnmarshalOptions{
			DiscardUnknown: opts.AllowUnknown,
			Resolver:       isolatedTypes,
		}).Unmarshal(inBytes, msg); err != nil {
			if !opts.AllowUnknown && (strings.Contains(err.Error(), "unknown field") || strings.Contains(err.Error(), "unable to resolve")) {
				return fmt.Errorf("%w: %v", ErrUnknownField, err)
			}
			return fmt.Errorf("convert: decoding textproto payload: %w", err)
		}
	}

	if err := inspectAndNormalizeUnknownFields(msg.ProtoReflect(), isolatedTypes, opts.AllowUnknown); err != nil {
		return err
	}

	outBytes, err := encodeCanonicalPayload(msg, toEnc, isolatedTypes)
	if err != nil {
		return err
	}

	if resolvedOutFile != "" {
		return writeAtomicRegularFile(resolvedOutFile, 0o644, outBytes)
	}
	_, err = opts.Stdout.Write(outBytes)
	return err
}

// compileConvertClosure compiles the closure needed to resolve `<fqn>` (`REQ-schema-convert`),
// including valid owned sibling message/`extend` files for `google.protobuf.Any` and custom
// extension resolution while never failing on syntactically or semantically broken unimported
// sibling files (`REQ-schema-closure-compile`).
func compileConvertClosure(ctx context.Context, w *World, targets []string, fqn string) (*Result, error) {
	if len(targets) > 0 || (w.Mode == ModeManifestFree && len(w.defaultManifestEntries) > 0) {
		entries, err := w.SelectEntries(targets)
		if err != nil {
			return nil, err
		}
		return w.CompileEntries(ctx, entries)
	}

	providers, err := w.Providers()
	if err != nil {
		return nil, err
	}

	var baseEntries []string
	var auxCandidates []string
	seenBase := make(map[string]bool)
	seenAux := make(map[string]bool)

	addBase := func(p string) {
		if !seenBase[p] {
			seenBase[p] = true
			baseEntries = append(baseEntries, p)
		}
	}
	addAux := func(p string) {
		if !seenBase[p] && !seenAux[p] {
			seenAux[p] = true
			auxCandidates = append(auxCandidates, p)
		}
	}

	if strings.HasPrefix(fqn, "google.protobuf.") {
		for _, wp := range WellKnownPaths() {
			if raw, ok := wellKnownBytes(wp); ok {
				if okDecl, _ := fileDeclaresMessage(wp, raw, fqn); okDecl {
					addBase(wp)
				}
			}
		}
	}

	var firstOwnedParseErr error
	scanOwned := func(s ModuleSource, allowBase bool) {
		for _, imp := range s.SortedProtos() {
			raw := s.ProtoFiles[imp]
			declaresTarget, hasDeclsOrExt, pErr := inspectProtoForConvert(imp, raw, fqn)
			if pErr != nil {
				if firstOwnedParseErr == nil {
					firstOwnedParseErr = fmt.Errorf("%s: %w", s.Label, pErr)
				}
				continue
			}
			if declaresTarget && allowBase {
				addBase(imp)
				continue
			}
			if hasDeclsOrExt && closureParseClean(w, imp, providers) {
				addAux(imp)
			}
		}
	}
	isActive := func(s ModuleSource) bool {
		return w.Mode != ModeWorkspace || w.ActiveMember == "." || s.RelDir == w.ActiveMember
	}
	for _, s := range w.Sources {
		if s.IsOwned() && isActive(s) {
			scanOwned(s, true)
		}
	}
	// Also search non-active owned workspace sibling modules (for `fqn` when not
	// found in the active member, plus valid `Any`/extension auxiliary files).
	needSiblingBase := len(baseEntries) == 0
	for _, s := range w.Sources {
		if s.IsOwned() && !isActive(s) {
			scanOwned(s, needSiblingBase)
		}
	}

	if len(baseEntries) == 0 {
		for _, s := range w.Sources {
			if s.IsOwned() {
				continue
			}
			for _, imp := range s.SortedProtos() {
				if okDecl, _ := fileDeclaresMessage(imp, s.ProtoFiles[imp], fqn); okDecl {
					addBase(imp)
				}
			}
		}
	}

	if len(baseEntries) == 0 {
		if firstOwnedParseErr != nil {
			return nil, firstOwnedParseErr
		}
		return nil, fmt.Errorf("convert: message type %q not found in schema", fqn)
	}

	if len(auxCandidates) == 0 {
		return w.CompileEntries(ctx, baseEntries)
	}

	// Fast path: compile baseEntries + all valid owned auxiliary candidates together.
	allEntries := make([]string, 0, len(baseEntries)+len(auxCandidates))
	allEntries = append(allEntries, baseEntries...)
	for _, aux := range auxCandidates {
		if !seenBase[aux] {
			allEntries = append(allEntries, aux)
		}
	}
	if res, err := w.CompileEntries(ctx, allEntries); err == nil {
		return res, nil
	}

	// Fallback when an unimported auxiliary sibling has a semantic/link error:
	// verify `baseEntries` compiles first, then keep only auxiliary files that link cleanly!
	goodRes, err := w.CompileEntries(ctx, baseEntries)
	if err != nil {
		return nil, err
	}
	goodEntries := slices.Clone(baseEntries)
	for _, aux := range auxCandidates {
		if seenBase[aux] {
			continue
		}
		tryEntries := append(slices.Clone(goodEntries), aux)
		if res, cErr := w.CompileEntries(ctx, tryEntries); cErr == nil {
			goodEntries = tryEntries
			goodRes = res
		}
	}
	return goodRes, nil
}

func closureParseClean(w *World, entry string, providers map[string]int) bool {
	_, _, err := w.checkReachableClosureImports(context.Background(), []string{entry}, providers, true)
	return err == nil
}

func fileDeclaresMessage(filename string, raw []byte, fqn string) (bool, error) {
	decl, _, err := inspectProtoForConvert(filename, raw, fqn)
	return decl, err
}

func inspectProtoForConvert(filename string, raw []byte, wantFQN string) (declaresTarget bool, hasMsgOrExtend bool, err error) {
	hasMsgOrExtend, err = walkProtoMessages(filename, raw, true, func(full string) {
		if full == wantFQN {
			declaresTarget = true
		}
	})
	if err != nil {
		return false, false, err
	}
	return declaresTarget, hasMsgOrExtend, nil
}

// walkProtoMessages parses `raw` with `protoc-go/syntax` and invokes `onMessage`
// for every declared message/group fully-qualified name in `filename`. When
// `strictDiag` is true, any syntax diagnostic aborts with an error; when false
// (e.g. best-effort offline shell completion), recovered declarations are still walked.
func walkProtoMessages(filename string, raw []byte, strictDiag bool, onMessage func(fqn string)) (hasMsgOrExtend bool, err error) {
	tree := syntax.Parse(raw, syntax.Options{File: filename})
	if strictDiag {
		if diags := tree.ProtoDiagnostics(); len(diags) > 0 {
			errMsgs := make([]string, len(diags))
			li := tree.LineIndex()
			for i, d := range diags {
				pos, _ := li.OffsetToPos(d.Span.Start)
				errMsgs[i] = fmt.Sprintf("%s: %s", span.FormatLocation(filename, pos), d.Message)
			}
			return false, errors.New(strings.Join(errMsgs, "; "))
		}
	}

	fv := tree.View()
	var pkg string
	for pd := range fv.Packages() {
		if q, ok := pd.Name(); ok {
			pkg = q.Text()
			break
		}
	}
	joinName := func(prefix, name string) string {
		if prefix == "" {
			return name
		}
		return prefix + "." + name
	}

	var walkContainer func(prefix string, container cst.Node)
	walkContainer = func(prefix string, container cst.Node) {
		for ch := range container.ChildNodes() {
			switch ch.Kind() {
			case cst.KindMessageDecl:
				hasMsgOrExtend = true
				md, _ := syntax.CastMessageDecl(ch)
				if nm, ok := md.NameToken(); ok && nm.Text() != "" {
					full := joinName(prefix, nm.Text())
					if onMessage != nil {
						onMessage(full)
					}
					walkContainer(full, ch)
				}
			case cst.KindGroupDecl:
				hasMsgOrExtend = true
				gd, _ := syntax.CastGroupDecl(ch)
				if nm, ok := gd.NameToken(); ok && nm.Text() != "" {
					full := joinName(prefix, nm.Text())
					if onMessage != nil {
						onMessage(full)
					}
					walkContainer(full, ch)
				}
			case cst.KindOneofDecl:
				walkContainer(prefix, ch)
			case cst.KindExtendDecl:
				for ech := range ch.ChildNodes() {
					switch ech.Kind() {
					case cst.KindFieldDecl:
						hasMsgOrExtend = true
					case cst.KindGroupDecl:
						hasMsgOrExtend = true
						gd, _ := syntax.CastGroupDecl(ech)
						if nm, ok := gd.NameToken(); ok && nm.Text() != "" {
							full := joinName(prefix, nm.Text())
							if onMessage != nil {
								onMessage(full)
							}
							walkContainer(full, ech)
						}
					}
				}
			}
		}
	}
	walkContainer(pkg, fv.Node())
	return hasMsgOrExtend, nil
}

// ListMessageNamesOptions configures offline Protobuf message FQN discovery
// (used by CLI completion for `pb convert --type`).
type ListMessageNamesOptions struct {
	World         WorldOptions
	Targets       []string
	DescriptorSet string
	IncludeWKT    bool
}

const (
	maxCompletionDescriptorSetBytes = 64 << 20 // 64 MiB
	maxCompletionSourceFileBytes    = 4 << 20  // 4 MiB
)

// ListMessageNames returns sorted, unique fully-qualified message names
// discovered strictly offline from `--descriptor-set` (if non-empty) or from
// local owned `.proto` files via `protoc-go/syntax` without fetching external
// dependencies or invoking the network.
func ListMessageNames(ctx context.Context, opts ListMessageNamesOptions) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	seen := make(map[string]bool)
	add := func(fqn string) {
		if fqn != "" {
			seen[fqn] = true
		}
	}

	if ds := strings.TrimSpace(opts.DescriptorSet); ds != "" {
		dsPath := ds
		if !filepath.IsAbs(dsPath) {
			wd := opts.World.WorkingDir
			if wd == "" {
				var err error
				wd, err = os.Getwd()
				if err != nil {
					return nil, err
				}
			}
			dsPath = filepath.Join(wd, dsPath)
		}
		st, err := os.Stat(dsPath)
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() || st.Size() > maxCompletionDescriptorSetBytes {
			return nil, fmt.Errorf("descriptor set %s must be a regular file within size limit", ds)
		}
		f, err := os.Open(dsPath)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() > maxCompletionDescriptorSetBytes {
			return nil, fmt.Errorf("descriptor set %s must be a regular file within size limit", ds)
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxCompletionDescriptorSetBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(raw)) > maxCompletionDescriptorSetBytes {
			return nil, fmt.Errorf("descriptor set %s exceeds size limit", ds)
		}
		fds, err := UnmarshalIsolatedDescriptorSet(raw)
		if err != nil {
			return nil, err
		}
		var walkDesc func(prefix string, msgs []*descriptorpb.DescriptorProto)
		walkDesc = func(prefix string, msgs []*descriptorpb.DescriptorProto) {
			for _, m := range msgs {
				if m == nil || m.GetName() == "" || m.GetOptions().GetMapEntry() {
					continue
				}
				full := m.GetName()
				if prefix != "" {
					full = prefix + "." + full
				}
				add(full)
				walkDesc(full, m.GetNestedType())
			}
		}
		for _, fd := range fds.GetFile() {
			if fd == nil {
				continue
			}
			walkDesc(fd.GetPackage(), fd.GetMessageType())
		}
	} else {
		wo := opts.World
		wo.SkipExternalDeps = true
		wo.OfflineOnly = true
		if wo.MaxFileBytes <= 0 {
			wo.MaxFileBytes = maxCompletionSourceFileBytes
		}
		if len(wo.Targets) == 0 && len(opts.Targets) > 0 && len(wo.IncludeDirs) == 0 {
			wo.Targets = opts.Targets
		}
		if w, err := LoadWorld(ctx, wo); err == nil {
			var selectedHost map[string]bool
			var selectedImp map[string]bool
			if len(opts.Targets) > 0 {
				if sel, sErr := w.selectTargets(opts.Targets, true); sErr == nil && len(sel) > 0 {
					selectedHost = make(map[string]bool, len(sel))
					selectedImp = make(map[string]bool, len(sel))
					for _, st := range sel {
						if st.hostPath != "" {
							selectedHost[filepath.Clean(st.hostPath)] = true
						}
						if st.importPath != "" {
							selectedImp[st.importPath] = true
						}
					}
				}
			}
			sources := w.activeOwnedSources()
			if len(selectedHost) > 0 || len(selectedImp) > 0 {
				sources = nil
				for _, s := range w.Sources {
					if s.IsOwned() {
						sources = append(sources, s)
					}
				}
			}
			for _, s := range sources {
				for _, imp := range s.SortedProtos() {
					if ctx.Err() != nil {
						break
					}
					if len(selectedHost) > 0 || len(selectedImp) > 0 {
						hp := filepath.Clean(s.ProtoHostPath[imp])
						if !selectedHost[hp] && !selectedImp[imp] {
							continue
						}
					}
					_, _ = walkProtoMessages(imp, s.ProtoFiles[imp], false, add)
				}
			}
		}
		if opts.IncludeWKT {
			for _, wp := range WellKnownPaths() {
				if raw, ok := wellKnownBytes(wp); ok {
					_, _ = walkProtoMessages(wp, raw, false, add)
				}
			}
		}
	}

	out := make([]string, 0, len(seen))
	for fqn := range seen {
		out = append(out, fqn)
	}
	slices.Sort(out)
	return out, nil
}

func inspectAndNormalizeUnknownFields(m protoreflect.Message, resolver TypeResolver, allowUnknown bool) error {
	if rawUnknown := m.GetUnknown(); len(rawUnknown) > 0 {
		if !allowUnknown {
			num, _, _ := protowire.ConsumeTag(rawUnknown)
			return fmt.Errorf("%w: message %s contains unknown wire field number %d", ErrUnknownField, m.Descriptor().FullName(), num)
		}
		m.SetUnknown(nil)
	}

	if m.Descriptor().FullName() == "google.protobuf.Any" {
		fds := m.Descriptor().Fields()
		fdType := fds.ByNumber(1)
		fdVal := fds.ByNumber(2)
		if fdType != nil && fdVal != nil {
			typeURL := m.Get(fdType).String()
			valBytes := m.Get(fdVal).Bytes()
			if typeURL != "" || len(valBytes) > 0 {
				emt, err := resolver.FindMessageByURL(typeURL)
				if err != nil {
					if !allowUnknown {
						return fmt.Errorf("%w: unknown google.protobuf.Any type URL %q: %v", ErrUnknownField, typeURL, err)
					}
					return nil
				}
				em := emt.New().Interface()
				if err := (proto.UnmarshalOptions{
					AllowPartial:   true,
					DiscardUnknown: false,
					Resolver:       resolver,
				}).Unmarshal(valBytes, em); err != nil {
					return fmt.Errorf("convert: decoding google.protobuf.Any (%s): %w", typeURL, err)
				}
				if err := inspectAndNormalizeUnknownFields(em.ProtoReflect(), resolver, allowUnknown); err != nil {
					return err
				}
				cleanVal, err := (proto.MarshalOptions{AllowPartial: true, Deterministic: true}).Marshal(em)
				if err != nil {
					return err
				}
				if len(cleanVal) == 0 {
					m.Clear(fdVal)
				} else {
					m.Set(fdVal, protoreflect.ValueOfBytes(cleanVal))
				}
			}
		}
		return nil
	}

	var walkErr error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind {
			return true
		}
		switch {
		case fd.IsList():
			list := v.List()
			for i := 0; i < list.Len(); i++ {
				if err := inspectAndNormalizeUnknownFields(list.Get(i).Message(), resolver, allowUnknown); err != nil {
					walkErr = err
					return false
				}
			}
		case fd.IsMap():
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
					if err := inspectAndNormalizeUnknownFields(mv.Message(), resolver, allowUnknown); err != nil {
						walkErr = err
						return false
					}
					return true
				})
			}
		default:
			if err := inspectAndNormalizeUnknownFields(v.Message(), resolver, allowUnknown); err != nil {
				walkErr = err
				return false
			}
		}
		return walkErr == nil
	})
	return walkErr
}

func encodeCanonicalPayload(msg proto.Message, to PayloadEncoding, resolver TypeResolver) ([]byte, error) {
	switch to {
	case EncodingBin:
		return proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	case EncodingJSON:
		raw, err := (protojson.MarshalOptions{
			Multiline: true,
			Indent:    "  ",
			Resolver:  resolver,
		}).Marshal(msg)
		if err != nil {
			return nil, fmt.Errorf("convert: encoding json payload: %w", err)
		}
		var canonical bytes.Buffer
		if err := json.Indent(&canonical, raw, "", "  "); err != nil {
			return nil, fmt.Errorf("convert: canonicalizing json payload: %w", err)
		}
		canonical.WriteByte('\n')
		return canonical.Bytes(), nil
	case EncodingTextproto:
		raw, err := (prototext.MarshalOptions{
			Multiline: true,
			Indent:    "  ",
			Resolver:  resolver,
		}).Marshal(msg)
		if err != nil {
			return nil, fmt.Errorf("convert: encoding textproto payload: %w", err)
		}
		return stripPrototextDetrandSpaces(raw), nil
	default:
		return nil, fmt.Errorf("convert: unsupported target encoding %q", to)
	}
}

// stripPrototextDetrandSpaces removes protobuf-go's deliberate `detrand` extra space after field
// colons outside string literals while preserving exact 2-space leading indentation and string contents.
func stripPrototextDetrandSpaces(raw []byte) []byte {
	s := strings.TrimRight(string(raw), "\r\n")
	if s == "" {
		return nil
	}
	var out bytes.Buffer
	out.Grow(len(s) + 1)
	for line := range strings.SplitSeq(s, "\n") {
		i := 0
		for i < len(line) && line[i] == ' ' {
			out.WriteByte(' ')
			i++
		}
		inStr := byte(0)
		prevSpace := false
		for ; i < len(line); i++ {
			c := line[i]
			if inStr != 0 {
				out.WriteByte(c)
				if c == '\\' && i+1 < len(line) {
					i++
					out.WriteByte(line[i])
					continue
				}
				if c == inStr {
					inStr = 0
				}
				continue
			}
			if c == '"' || c == '\'' {
				inStr = c
				prevSpace = false
				out.WriteByte(c)
				continue
			}
			if c == ' ' {
				if !prevSpace {
					out.WriteByte(' ')
					prevSpace = true
				}
				continue
			}
			prevSpace = false
			out.WriteByte(c)
		}
		out.WriteByte('\n')
	}
	return out.Bytes()
}
