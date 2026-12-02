package mod

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/pb/internal/config"
)

// Archive constants (`REQ-mod-archive-format`).
const (
	ManifestHeader = "pb-module-manifest/v1"
	DigestPrefix   = "h1:"
	MaxArchiveSize = int64(500 << 20) // 500 MiB
)

// Archive & tree-binding sentinel errors.
var (
	ErrArchivePath      = errors.New("invalid archive path")
	ErrArchiveCollision = errors.New("archive path collision")
	ErrArchiveTooLarge  = errors.New("archive exceeds 500 MiB limit")
	ErrNestedManifest   = errors.New("nested pb.yaml inside include root")
	ErrArchiveEntry     = errors.New("invalid archive entry")
	ErrZipInvalid       = errors.New("invalid module zip")
	ErrDigestMismatch   = errors.New("module digest mismatch")
	ErrTreeMismatch     = errors.New("git tree binding mismatch")
)

// EntryKind classifies an archive entry (`100644`/`100755` file, `120000` symlink, `160000` gitlink).
type EntryKind uint8

// Supported EntryKind values.
const (
	KindFile EntryKind = iota
	KindSymlink
	KindSubmodule
)

// FileInfo describes one archive entry in a module's file set.
type FileInfo struct {
	Path         string
	Kind         EntryKind
	Exec         bool
	Size         int64
	SHA256       [32]byte
	SubmoduleOID string // lowercase 40-char (SHA-1) or 64-char (SHA-256) hex commit OID for KindSubmodule
}

// Mode returns the canonical Git octal mode (`100644`, `100755`, `120000`, `160000`).
func (f FileInfo) Mode() string {
	switch f.Kind {
	case KindSymlink:
		return "120000"
	case KindSubmodule:
		return "160000"
	default:
		if f.Exec {
			return "100755"
		}
		return "100644"
	}
}

func (f FileInfo) manifestHash() string {
	if f.Kind == KindSubmodule {
		return f.SubmoduleOID
	}
	return hex.EncodeToString(f.SHA256[:])
}

// ArchiveFile pairs an archive entry's metadata with its content bytes for WriteZip.
type ArchiveFile struct {
	Path string
	Kind EntryKind
	Exec bool
	Data []byte // regular file bytes, symlink target bytes, or lowercase 40/64-hex submodule OID
}

const windowsIllegalChars = `:<>"|?*\`

// ValidatePathEntry validates one archive/output relative path (`REQ-mod-archive-format`):
// valid UTF-8, forward-slash relative, no empty/`.`/`..` segments, no control chars,
// no Windows-illegal chars, no trailing `.` or `' '`, and no Windows reserved device names.
func ValidatePathEntry(p string) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrArchivePath)
	}
	if !utf8.ValidString(p) {
		return fmt.Errorf("%w: %q is not valid UTF-8", ErrArchivePath, p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: %q contains control character", ErrArchivePath, p)
		}
	}
	if strings.ContainsAny(p, windowsIllegalChars) {
		return fmt.Errorf("%w: %q contains Windows-illegal character", ErrArchivePath, p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		switch seg {
		case "":
			return fmt.Errorf("%w: %q has an empty path segment", ErrArchivePath, p)
		case ".", "..":
			return fmt.Errorf("%w: %q contains %q segment", ErrArchivePath, p, seg)
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return fmt.Errorf("%w: %q has segment %q ending in dot or space", ErrArchivePath, p, seg)
		}
		if isWindowsReservedDevice(seg) {
			return fmt.Errorf("%w: %q contains Windows reserved device segment %q", ErrArchivePath, p, seg)
		}
	}
	return nil
}

func isWindowsReservedDevice(seg string) bool {
	base := seg
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	runes := []rune(strings.ToUpper(base))
	switch len(runes) {
	case 3:
		switch string(runes) {
		case "CON", "PRN", "AUX", "NUL":
			return true
		}
	case 4:
		if prefix := string(runes[:3]); prefix == "COM" || prefix == "LPT" {
			switch runes[3] {
			case '1', '2', '3', '4', '5', '6', '7', '8', '9', '¹', '²', '³':
				return true
			}
		}
	}
	return false
}

// ValidatePaths validates path syntax and Unicode simple-case-folding collisions
// across a list of relative file paths (used for archives, `export`, and `generate` outputs).
func ValidatePaths(paths []string) error {
	byFold := make(map[string]string, len(paths))
	type dirRef struct{ dir, file string }
	dirFolds := make(map[string]dirRef)

	for _, p := range paths {
		if err := ValidatePathEntry(p); err != nil {
			return err
		}
		folded := SimpleCaseFold(p)
		if prev, clash := byFold[folded]; clash {
			if prev == p {
				return fmt.Errorf("%w: duplicate path %q", ErrArchiveCollision, p)
			}
			return fmt.Errorf("%w: %q and %q collide under Unicode case folding", ErrArchiveCollision, prev, p)
		}
		byFold[folded] = p
		for dir := pathParent(p); dir != ""; dir = pathParent(dir) {
			foldedDir := SimpleCaseFold(dir)
			if prevDir, clash := dirFolds[foldedDir]; clash && prevDir.dir != dir {
				return fmt.Errorf("%w: directories %q and %q collide under Unicode case folding", ErrArchiveCollision, prevDir.dir, dir)
			}
			dirFolds[foldedDir] = dirRef{dir: dir, file: p}
		}
	}
	for _, p := range paths {
		if d, clash := dirFolds[SimpleCaseFold(p)]; clash {
			if d.dir == p {
				return fmt.Errorf("%w: %q is both a file and a directory (for %q)", ErrArchiveCollision, p, d.file)
			}
			return fmt.Errorf("%w: file %q collides with directory %q (for %q) under Unicode case folding", ErrArchiveCollision, p, d.dir, d.file)
		}
	}
	return nil
}

func pathParent(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return ""
	}
	return p[:i]
}

// SimpleCaseFold applies Unicode simple case folding (`unicode.SimpleFold`) to
// every rune in `s`, mapping each equivalence class to its minimum rune (`REQ-mod-archive-format`).
func SimpleCaseFold(s string) string {
	return strings.Map(func(r rune) rune {
		best := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < best {
				best = f
			}
		}
		return best
	}, s)
}

// ValidateFileSet checks archive path rules, case-folding collisions, <= 500 MiB total size,
// regular-file `pb.yaml` enforcement, `root` scoping, and nested `pb.yaml` rejection (`REQ-mod-include-root`, `REQ-mod-archive-format`).
func ValidateFileSet(files []FileInfo, root string) error {
	normRoot, err := config.ValidateRootSubdir(root)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrArchivePath, err)
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	if err := ValidatePaths(paths); err != nil {
		return err
	}

	var total int64
	for _, f := range files {
		if normRoot != "." && f.Path != config.ManifestFileName && !strings.HasPrefix(f.Path, normRoot+"/") {
			return fmt.Errorf("%w: %q is outside declared root %q", ErrArchiveEntry, f.Path, normRoot)
		}
		segs := strings.Split(f.Path, "/")
		for i, seg := range segs[:len(segs)-1] {
			if strings.EqualFold(seg, config.ManifestFileName) {
				if (normRoot == "." && i > 0) || (normRoot != "." && strings.HasPrefix(f.Path, normRoot+"/")) {
					return fmt.Errorf("%w: directory %q in %q collides with %s inside root %q", ErrNestedManifest, seg, f.Path, config.ManifestFileName, normRoot)
				}
				return fmt.Errorf("%w: %s cannot be a directory (%q)", ErrArchiveEntry, config.ManifestFileName, f.Path)
			}
		}
		leaf := segs[len(segs)-1]
		if strings.EqualFold(leaf, config.ManifestFileName) {
			if len(segs) == 1 {
				if f.Path != config.ManifestFileName {
					return fmt.Errorf("%w: manifest must be named lowercase %q, got %q", ErrArchiveEntry, config.ManifestFileName, f.Path)
				}
				if f.Kind != KindFile {
					return fmt.Errorf("%w: %s must be a regular file, not %s", ErrArchiveEntry, config.ManifestFileName, f.Mode())
				}
			} else {
				return fmt.Errorf("%w: %q lies inside declared root %q", ErrNestedManifest, f.Path, normRoot)
			}
		}

		entryBytes := f.Size
		switch f.Kind {
		case KindFile, KindSymlink:
			if f.SubmoduleOID != "" {
				return fmt.Errorf("%w: %q is not a submodule but sets SubmoduleOID", ErrArchiveEntry, f.Path)
			}
		case KindSubmodule:
			if !isValidSubmoduleOID(f.SubmoduleOID) || (f.Size != 0 && f.Size != int64(len(f.SubmoduleOID))) {
				return fmt.Errorf("%w: submodule %q must carry a 40- or 64-char lowercase hex commit OID", ErrArchiveEntry, f.Path)
			}
			entryBytes = int64(len(f.SubmoduleOID))
		default:
			return fmt.Errorf("%w: unknown entry kind %d on %q", ErrArchiveEntry, f.Kind, f.Path)
		}
		if f.Size < 0 {
			return fmt.Errorf("%w: negative size on %q", ErrArchiveEntry, f.Path)
		}
		if entryBytes > MaxArchiveSize-total {
			return fmt.Errorf("%w: file set exceeds %d bytes", ErrArchiveTooLarge, MaxArchiveSize)
		}
		total += entryBytes
	}
	return nil
}

func isValidSubmoduleOID(oid string) bool {
	return (len(oid) == 40 || len(oid) == 64) && isLowerHexStr(oid)
}

// Manifest renders the `pb-module-manifest/v1` canonical manifest bytes (`REQ-mod-archive-format`).
func Manifest(files []FileInfo, root string) ([]byte, error) {
	if err := ValidateFileSet(files, root); err != nil {
		return nil, err
	}
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b FileInfo) int { return strings.Compare(a.Path, b.Path) })
	var b strings.Builder
	b.WriteString(ManifestHeader)
	b.WriteByte('\n')
	for _, f := range sorted {
		b.WriteString(f.Mode())
		b.WriteByte(' ')
		b.WriteString(f.manifestHash())
		b.WriteByte(' ')
		b.WriteString(f.Path)
		b.WriteByte('\n')
	}
	return []byte(b.String()), nil
}

// Digest computes `h1:<standard-base64-sha256>` over canonical manifest bytes (`REQ-mod-archive-format`).
func Digest(manifest []byte) string {
	sum := sha256.Sum256(manifest)
	return DigestPrefix + base64.StdEncoding.EncodeToString(sum[:])
}

const (
	unixTypeMask      = 0o170000
	unixTypeRegular   = 0o100000
	unixTypeLink      = 0o120000
	unixTypeSubmodule = 0o160000
	creatorUnix       = 3
)

var fixedZipTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// WriteZip writes a deterministic canonical module ZIP archive and returns its `h1:` digest (`REQ-mod-archive-format`).
func WriteZip(w io.Writer, files []ArchiveFile, root string) (string, error) {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b ArchiveFile) int { return strings.Compare(a.Path, b.Path) })

	zw := zip.NewWriter(w)
	infos := make([]FileInfo, 0, len(sorted))
	for _, f := range sorted {
		hdr := &zip.FileHeader{
			Name:     f.Path,
			Method:   zip.Deflate,
			Modified: fixedZipTime,
		}
		info := FileInfo{Path: f.Path, Kind: f.Kind, Exec: f.Exec}
		switch f.Kind {
		case KindFile:
			mode := fs.FileMode(0o644)
			if f.Exec {
				mode = 0o755
			}
			hdr.SetMode(mode)
			info.Size = int64(len(f.Data))
			info.SHA256 = sha256.Sum256(f.Data)
		case KindSymlink:
			hdr.SetMode(fs.ModeSymlink | 0o777)
			info.Size = int64(len(f.Data))
			info.SHA256 = sha256.Sum256(f.Data)
		case KindSubmodule:
			oid := string(f.Data)
			if !isValidSubmoduleOID(oid) {
				return "", fmt.Errorf("%w: submodule %q must hold 40- or 64-char lowercase hex OID", ErrArchiveEntry, f.Path)
			}
			hdr.ExternalAttrs = unixTypeSubmodule << 16
			hdr.CreatorVersion = creatorUnix << 8
			info.Size = int64(len(oid))
			info.SubmoduleOID = oid
		default:
			return "", fmt.Errorf("%w: unknown entry kind %d on %q", ErrArchiveEntry, f.Kind, f.Path)
		}
		mw, err := zw.CreateHeader(hdr)
		if err != nil {
			return "", fmt.Errorf("creating zip member %q: %w", f.Path, err)
		}
		if _, err := mw.Write(f.Data); err != nil {
			return "", fmt.Errorf("writing zip member %q: %w", f.Path, err)
		}
		infos = append(infos, info)
	}
	manifest, err := Manifest(infos, root)
	if err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	return Digest(manifest), nil
}

// DigestZip validates a module ZIP archive, extracts `pb.yaml` (if present) to determine `root`,
// recomputes the canonical manifest from actual decompressed bytes, and returns `(h1Digest, sortedInfos, modfileBytes, hasModfile, err)`.
func DigestZip(r io.ReaderAt, size int64) (string, []FileInfo, []byte, bool, error) {
	digest, infos, modBytes, hasMod, _, err := digestAndExtractZip(r, size, false)
	return digest, infos, modBytes, hasMod, err
}

func digestAndExtractZip(r io.ReaderAt, size int64, collectRegular bool) (string, []FileInfo, []byte, bool, map[string][]byte, error) {
	var infos []FileInfo
	var modBytes []byte
	var hasMod bool
	var totalBytes int64
	var regular map[string][]byte
	if collectRegular {
		regular = make(map[string][]byte)
	}

	err := walkZipMembers(r, size, func(m *zip.File, kind EntryKind, exec bool) error {
		data, err := readBoundedMember(m, MaxArchiveSize-totalBytes)
		if err != nil {
			return err
		}
		totalBytes += int64(len(data))
		if m.Name == config.ManifestFileName {
			if kind != KindFile {
				return fmt.Errorf("%w: %s must be a regular file", ErrArchiveEntry, config.ManifestFileName)
			}
			modBytes, hasMod = data, true
		}
		if kind == KindSubmodule {
			oid := string(data)
			if !isValidSubmoduleOID(oid) {
				return fmt.Errorf("%w: submodule member %q must hold 40- or 64-char lowercase hex OID", ErrZipInvalid, m.Name)
			}
			infos = append(infos, FileInfo{Path: m.Name, Kind: KindSubmodule, Size: int64(len(data)), SubmoduleOID: oid})
			return nil
		}
		if collectRegular && kind == KindFile {
			regular[m.Name] = data
		}
		infos = append(infos, FileInfo{
			Path:   m.Name,
			Kind:   kind,
			Exec:   exec,
			Size:   int64(len(data)),
			SHA256: sha256.Sum256(data),
		})
		return nil
	})
	if err != nil {
		return "", nil, nil, false, nil, err
	}

	root := "."
	if hasMod {
		ext, err := config.ParseExternalManifest(modBytes)
		if err != nil {
			return "", nil, nil, false, nil, err
		}
		root = ext.Root
	}
	manifest, err := Manifest(infos, root)
	if err != nil {
		return "", nil, nil, false, nil, err
	}
	slices.SortFunc(infos, func(a, b FileInfo) int { return strings.Compare(a.Path, b.Path) })
	return Digest(manifest), infos, modBytes, hasMod, regular, nil
}

// VerifyZip verifies a ZIP archive against an expected `h1:` module digest (`REQ-mod-archive-format`).
func VerifyZip(r io.ReaderAt, size int64, expectedDigest string) ([]FileInfo, []byte, bool, error) {
	if err := config.ValidateH1Digest(expectedDigest); err != nil {
		return nil, nil, false, err
	}
	got, infos, modBytes, hasMod, err := DigestZip(r, size)
	if err != nil {
		return nil, nil, false, err
	}
	if got != expectedDigest {
		return nil, nil, false, fmt.Errorf("%w: computed %s, expected %s", ErrDigestMismatch, got, expectedDigest)
	}
	return infos, modBytes, hasMod, nil
}

// ZipRegularFiles returns all regular (`100644`/`100755`) files from a verified ZIP archive,
// strictly skipping `120000` symlinks and `160000` gitlinks (`REQ-mod-archive-format`).
func ZipRegularFiles(r io.ReaderAt, size int64) (map[string][]byte, error) {
	out := make(map[string][]byte)
	var allNames []string
	var total int64
	err := walkZipMembers(r, size, func(m *zip.File, kind EntryKind, _ bool) error {
		allNames = append(allNames, m.Name)
		if kind != KindFile {
			return nil
		}
		data, err := readBoundedMember(m, MaxArchiveSize-total)
		if err != nil {
			return err
		}
		total += int64(len(data))
		out[m.Name] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := ValidatePaths(allNames); err != nil {
		return nil, err
	}
	return out, nil
}

// MaterializeReadOnly extracts regular files from a verified ZIP archive into `destDir`
// confined by `os.Root`, writing read-only non-executable files (`0444`) and never
// materializing symlinks (`120000`), gitlinks (`160000`), or executable bits (`REQ-mod-archive-format`).
func MaterializeReadOnly(r io.ReaderAt, size int64, expectedDigest, destDir string) error {
	if err := config.ValidateH1Digest(expectedDigest); err != nil {
		return err
	}
	got, _, _, _, files, err := digestAndExtractZip(r, size, true)
	if err != nil {
		return err
	}
	if got != expectedDigest {
		return fmt.Errorf("%w: computed %s, expected %s", ErrDigestMismatch, got, expectedDigest)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer root.Close()

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, rel := range keys {
		if dir := pathParent(rel); dir != "" {
			if err := MkdirAllInRoot(root, dir); err != nil {
				return err
			}
		}
		f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
		if err != nil {
			return err
		}
		_, werr := f.Write(files[rel])
		cerr := f.Close()
		if werr != nil {
			return werr
		}
		if cerr != nil {
			return cerr
		}
	}
	return nil
}

// MkdirAllInRoot creates `slashDir` (a forward-slash relative directory path) and all
// missing parent directories confined within `root` with mode 0755.
func MkdirAllInRoot(root *os.Root, slashDir string) error {
	var cur string
	for seg := range strings.SplitSeq(slashDir, "/") {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

func walkZipMembers(r io.ReaderAt, size int64, fn func(*zip.File, EntryKind, bool) error) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrZipInvalid, err)
	}
	seen := make(map[string]struct{}, len(zr.File))
	for _, m := range zr.File {
		if strings.HasSuffix(m.Name, "/") || m.Mode().IsDir() {
			return fmt.Errorf("%w: directory member %q is forbidden in canonical module zip", ErrZipInvalid, m.Name)
		}
		if err := ValidatePathEntry(m.Name); err != nil {
			return err
		}
		if _, dup := seen[m.Name]; dup {
			return fmt.Errorf("%w: duplicate member %q", ErrZipInvalid, m.Name)
		}
		seen[m.Name] = struct{}{}
		if m.Flags&0x1 != 0 {
			return fmt.Errorf("%w: encrypted member %q is forbidden", ErrZipInvalid, m.Name)
		}
		if m.Method != zip.Store && m.Method != zip.Deflate {
			return fmt.Errorf("%w: member %q uses unsupported compression method %d", ErrZipInvalid, m.Name, m.Method)
		}
		kind, exec, err := parseZipMemberMode(m)
		if err != nil {
			return err
		}
		if err := fn(m, kind, exec); err != nil {
			return err
		}
	}
	return nil
}

func parseZipMemberMode(m *zip.File) (EntryKind, bool, error) {
	if m.CreatorVersion>>8 != creatorUnix {
		return 0, false, fmt.Errorf("%w: member %q must carry Unix attributes (creator %d)", ErrZipInvalid, m.Name, m.CreatorVersion>>8)
	}
	mode := m.ExternalAttrs >> 16
	switch mode & unixTypeMask {
	case unixTypeRegular:
		return KindFile, mode&0o111 != 0, nil
	case unixTypeLink:
		return KindSymlink, false, nil
	case unixTypeSubmodule:
		return KindSubmodule, false, nil
	default:
		return 0, false, fmt.Errorf("%w: member %q has unsupported Unix file type %#o", ErrZipInvalid, m.Name, mode&unixTypeMask)
	}
}

func readBoundedMember(m *zip.File, remaining int64) ([]byte, error) {
	if remaining < 0 {
		remaining = 0
	}
	rc, err := m.Open()
	if err != nil {
		return nil, fmt.Errorf("%w: opening %q: %v", ErrZipInvalid, m.Name, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, remaining+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading %q: %v", ErrZipInvalid, m.Name, err)
	}
	if int64(len(data)) > remaining {
		return nil, fmt.Errorf("%w: archive exceeds %d-byte limit at member %q", ErrArchiveTooLarge, MaxArchiveSize, m.Name)
	}
	return data, nil
}

// ObjectFormat identifies a Git object hash algorithm (`sha1` or `sha256`).
type ObjectFormat string

// Supported ObjectFormat values.
const (
	ObjectSHA1   ObjectFormat = "sha1"
	ObjectSHA256 ObjectFormat = "sha256"
)

// GitFormat maps ObjectFormat onto git-go's object.Format.
func (f ObjectFormat) GitFormat() (object.Format, error) {
	switch f {
	case ObjectSHA1:
		return object.SHA1, nil
	case ObjectSHA256:
		return object.SHA256, nil
	default:
		return object.FormatUnset, fmt.Errorf("%w: unsupported Git object format %q", ErrTreeMismatch, f)
	}
}

// Size returns the raw digest byte length (20 for SHA-1, 32 for SHA-256).
func (f ObjectFormat) Size() (int, error) {
	gf, err := f.GitFormat()
	if err != nil {
		return 0, err
	}
	return gf.RawSize(), nil
}

// AncestorSegments returns the repository-relative path segments from `<repo_root>`
// to `<moduleSubpath>/<root>` (`nil` when both `moduleSubpath == ""` and `root == "."`).
// Its length is the exact required length of `treePath` (`REQ-trust-git-evidence`).
func AncestorSegments(moduleSubpath, root string) ([]string, error) {
	if moduleSubpath != "" {
		if err := config.ValidateCleanSubpath(moduleSubpath); err != nil {
			return nil, err
		}
	}
	normRoot, err := config.ValidateRootSubdir(root)
	if err != nil {
		return nil, err
	}
	combined := moduleSubpath
	if normRoot != "." {
		if combined == "" {
			combined = normRoot
		} else {
			combined = path.Join(combined, normRoot)
		}
	}
	if combined == "" {
		return nil, nil
	}
	return strings.Split(combined, "/"), nil
}

// VerifyTreeBinding verifies end-to-end Merkle tree-skeleton binding (`REQ-mod-tree-binding` & `REQ-trust-merkle-skeleton`)
// across `root == "."`, `root != "."`, `<subpath>/pb.yaml`, and synthesized modules in both `sha1` and `sha256`.
func VerifyTreeBinding(format ObjectFormat, commitRaw []byte, moduleSubpath, root string, treePath [][]byte, zipReader io.ReaderAt, zipSize int64) error {
	ctx := context.Background()
	gitFmt, err := format.GitFormat()
	if err != nil {
		return err
	}
	normRoot, err := config.ValidateRootSubdir(root)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTreeMismatch, err)
	}
	segs, err := AncestorSegments(moduleSubpath, normRoot)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTreeMismatch, err)
	}
	if len(treePath) != len(segs) {
		return fmt.Errorf("%w: treePath has %d tree object(s), want %d for subpath=%q root=%q", ErrTreeMismatch, len(treePath), len(segs), moduleSubpath, normRoot)
	}

	// Recompute Git blob/submodule OIDs from the archive itself and enforce full file-set invariants.
	var infos []FileInfo
	var pathEntries []object.PathEntry
	var modBytes []byte
	var modFileID object.ID
	var modFileMode object.Mode
	var total int64

	addPathEntry := func(relPath string, kind EntryKind, exec bool, blobObj object.Blob, subID object.ID) error {
		var pe object.PathEntry
		var pErr error
		switch kind {
		case KindSubmodule:
			pe, pErr = object.NewGitlinkPathEntry(gitFmt, relPath, subID)
		case KindSymlink:
			pe, pErr = object.NewPathEntry(relPath, object.ModeSymlink, blobObj)
		default:
			m := object.ModeRegular
			if exec {
				m = object.ModeExecutable
			}
			pe, pErr = object.NewPathEntry(relPath, m, blobObj)
		}
		if pErr != nil {
			return fmt.Errorf("%w: %v", ErrTreeMismatch, pErr)
		}
		pathEntries = append(pathEntries, pe)
		return nil
	}

	err = walkZipMembers(zipReader, zipSize, func(m *zip.File, kind EntryKind, exec bool) error {
		data, err := readBoundedMember(m, MaxArchiveSize-total)
		if err != nil {
			return err
		}
		total += int64(len(data))
		var blobObj object.Blob
		var subID object.ID
		if kind == KindSubmodule {
			oidStr := string(data)
			if !isValidSubmoduleOID(oidStr) {
				return fmt.Errorf("%w: submodule %q must carry lowercase 40- or 64-hex OID", ErrTreeMismatch, m.Name)
			}
			parsedID, pErr := object.ParseID(gitFmt, oidStr)
			if pErr != nil || parsedID.String() != oidStr {
				return fmt.Errorf("%w: submodule %q OID %q does not match %s", ErrTreeMismatch, m.Name, oidStr, format)
			}
			subID = parsedID
			infos = append(infos, FileInfo{Path: m.Name, Kind: KindSubmodule, Size: int64(len(data)), SubmoduleOID: oidStr})
		} else {
			blobObj, err = object.NewBlob(ctx, gitFmt, object.NewBytesContent(data))
			if err != nil {
				return fmt.Errorf("%w: %v", ErrTreeMismatch, err)
			}
			infos = append(infos, FileInfo{Path: m.Name, Kind: kind, Exec: exec, Size: int64(len(data)), SHA256: sha256.Sum256(data)})
		}

		if m.Name == config.ManifestFileName {
			if kind != KindFile {
				return fmt.Errorf("%w: %s in archive is not a regular file", ErrTreeMismatch, config.ManifestFileName)
			}
			modBytes = data
			modFileID = blobObj.ID()
			modFileMode = object.ModeRegular
			if exec {
				modFileMode = object.ModeExecutable
			}
			if normRoot == "." {
				return addPathEntry(m.Name, kind, exec, blobObj, subID)
			}
			return nil
		}

		if normRoot == "." {
			return addPathEntry(m.Name, kind, exec, blobObj, subID)
		}
		rel, ok := strings.CutPrefix(m.Name, normRoot+"/")
		if !ok || rel == "" {
			return fmt.Errorf("%w: archive member %q lies outside root %q", ErrTreeMismatch, m.Name, normRoot)
		}
		return addPathEntry(rel, kind, exec, blobObj, subID)
	})
	if err != nil {
		return err
	}
	if err := ValidateFileSet(infos, normRoot); err != nil {
		return fmt.Errorf("%w: %w", ErrTreeMismatch, err)
	}
	if modBytes != nil {
		ext, err := config.ParseExternalManifest(modBytes)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrTreeMismatch, err)
		}
		if ext.Root != normRoot {
			return fmt.Errorf("%w: archive %s declares root %q, expected %q", ErrTreeMismatch, config.ManifestFileName, ext.Root, normRoot)
		}
	} else if normRoot != "." {
		return fmt.Errorf("%w: archive with root %q is missing %s", ErrTreeMismatch, normRoot, config.ManifestFileName)
	}

	var recomputedTree object.Tree
	if len(pathEntries) == 0 {
		recomputedTree, err = object.NewTree(ctx, gitFmt, nil)
	} else {
		recomputedTree, err = object.PutPaths(ctx, gitFmt, nil, pathEntries...)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTreeMismatch, err)
	}

	wantTreeID, err := parseCanonicalCommitTreeID(ctx, gitFmt, commitRaw)
	if err != nil {
		return err
	}

	var modDirSegCount int
	if moduleSubpath != "" {
		modDirSegCount = len(strings.Split(moduleSubpath, "/"))
	}

	for i, seg := range segs {
		gotTreeID, err := object.ComputeID(ctx, gitFmt, object.KindTree, object.NewBytesContent(treePath[i]))
		if err != nil {
			return fmt.Errorf("%w: %v", ErrTreeMismatch, err)
		}
		if gotTreeID != wantTreeID {
			return fmt.Errorf("%w: treePath[%d] hashes to %s, expected %s", ErrTreeMismatch, i, gotTreeID, wantTreeID)
		}
		parsedEntries, err := parseCanonicalGitTree(gitFmt, treePath[i])
		if err != nil {
			return err
		}
		// When `normRoot != "."`, `treePath[modDirSegCount]` IS `<module_dir>`'s Git tree!
		// Verify `pb.yaml` in `<module_dir>`'s tree is a regular file matching `modFileMode` and `modFileID`!
		if normRoot != "." && i == modDirSegCount {
			pbEntry, found := parsedEntries[config.ManifestFileName]
			if !found {
				return fmt.Errorf("%w: %s not found in module directory Git tree", ErrTreeMismatch, config.ManifestFileName)
			}
			if pbEntry.mode != modFileMode {
				return fmt.Errorf("%w: %s Git tree mode is %s (archive has %s)", ErrTreeMismatch, config.ManifestFileName, pbEntry.mode, modFileMode)
			}
			if pbEntry.id != modFileID {
				return fmt.Errorf("%w: %s Git blob hash %s does not match module tree entry %s", ErrTreeMismatch, config.ManifestFileName, modFileID, pbEntry.id)
			}
		}

		child, found := parsedEntries[seg]
		if !found || child.mode != object.ModeDir {
			return fmt.Errorf("%w: directory segment %q (mode 040000) not found in treePath[%d]", ErrTreeMismatch, seg, i)
		}
		wantTreeID = child.id
	}

	if recomputedTree.ID() != wantTreeID {
		return fmt.Errorf("%w: recomputed archive tree %s does not match commit subtree %s", ErrTreeMismatch, recomputedTree.ID(), wantTreeID)
	}
	return nil
}

type parsedTreeEntry struct {
	mode object.Mode
	id   object.ID
}

var strictTreePolicy = func() objpolicy.Config {
	pol := objpolicy.FsckDefaultConfig()
	pol.Strict = true
	return pol
}()

func parseCanonicalGitTree(gitFmt object.Format, raw []byte) (map[string]parsedTreeEntry, error) {
	rep, err := objpolicy.CheckRawObject(context.Background(), gitFmt, []byte("tree"), object.NewBytesContent(raw), strictTreePolicy)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTreeMismatch, err)
	}
	if fErr := objpolicy.FirstRefusingFindingError(rep); fErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrTreeMismatch, fErr)
	}
	out := make(map[string]parsedTreeEntry)
	cur := object.NewTreeCursor(gitFmt, raw)
	for cur.Next() {
		mode, nonCanonical, err := cur.Mode()
		if err != nil || nonCanonical {
			return nil, fmt.Errorf("%w: non-canonical or invalid Git tree mode %q", ErrTreeMismatch, string(cur.RawMode()))
		}
		out[cur.Name()] = parsedTreeEntry{mode: mode, id: cur.ID()}
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTreeMismatch, err)
	}
	return out, nil
}

func parseCanonicalCommitTreeID(ctx context.Context, gitFmt object.Format, commitRaw []byte) (object.ID, error) {
	if !bytes.HasPrefix(commitRaw, []byte("tree ")) || bytes.IndexByte(commitRaw, '\n') != 5+gitFmt.HexSize() {
		return object.ID{}, fmt.Errorf("%w: raw commit does not open with canonical %d-hex-char tree header", ErrTreeMismatch, gitFmt.HexSize())
	}
	commitContent := object.NewBytesContent(commitRaw)
	commitID, err := object.ComputeID(ctx, gitFmt, object.KindCommit, commitContent)
	if err != nil {
		return object.ID{}, fmt.Errorf("%w: %v", ErrTreeMismatch, err)
	}
	lazyObj, err := object.NewLazyObject(commitID, object.KindCommit, commitContent, nil)
	if err != nil {
		return object.ID{}, fmt.Errorf("%w: %v", ErrTreeMismatch, err)
	}
	tr, err := lazyObj.(object.Commit).Tree(ctx)
	if err != nil {
		return object.ID{}, fmt.Errorf("%w: %v", ErrTreeMismatch, err)
	}
	return tr.ID(), nil
}
