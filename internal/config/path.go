package config

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrInvalidPath wraps module, directory, OCI reference, and digest syntax errors.
var ErrInvalidPath = errors.New("invalid path or identifier")

func pathLeaf(p string) string {
	idx := max(strings.LastIndexByte(p, '/'), strings.LastIndexByte(p, '\\'))
	if idx < 0 {
		return p
	}
	return p[idx+1:]
}

// IsProtoFileName reports whether name's base filename is a non-empty `.proto` file (`<stem>.proto`).
func IsProtoFileName(name string) bool {
	leaf := pathLeaf(name)
	return len(leaf) > len(".proto") && strings.HasSuffix(leaf, ".proto")
}

// IsRuleFileName reports whether name's base filename is a non-empty `*.rules.yaml` file (`<stem>.rules.yaml`).
func IsRuleFileName(name string) bool {
	leaf := pathLeaf(name)
	return len(leaf) > len(".rules.yaml") && strings.HasSuffix(leaf, ".rules.yaml")
}

// IsTestFileName reports whether name's base filename is a non-empty `*.test.yaml` file (`<stem>.test.yaml`).
func IsTestFileName(name string) bool {
	leaf := pathLeaf(name)
	return len(leaf) > len(".test.yaml") && strings.HasSuffix(leaf, ".test.yaml")
}

// IsMachineConfigPath reports whether p is a slash- or backslash-separated `pb/config.yaml` path.
func IsMachineConfigPath(p string) bool {
	slash := strings.ReplaceAll(p, "\\", "/")
	return slash == "pb/config.yaml" || strings.HasSuffix(slash, "/pb/config.yaml")
}

// IsConfigFileName reports whether name's base filename is one of `pb.yaml`, `pb.work`, or `pb.lock`.
func IsConfigFileName(name string) bool {
	leaf := pathLeaf(name)
	return leaf == ManifestFileName || leaf == WorkFileName || leaf == LockFileName
}

// IsConfigFileNameFold reports whether name's base filename ASCII-case-insensitively matches `pb.yaml`, `pb.work`, or `pb.lock`.
func IsConfigFileNameFold(name string) bool {
	leaf := pathLeaf(name)
	return strings.EqualFold(leaf, ManifestFileName) || strings.EqualFold(leaf, WorkFileName) || strings.EqualFold(leaf, LockFileName)
}

// ValidateModulePath validates `<host>/<segments...>` per REQ-mod-path-syntax:
// a lowercase DNS hostname of >= 2 dot-separated labels followed by one or more
// `/`-separated segments of `[A-Za-z0-9._~-]` without leading or trailing dots.
func ValidateModulePath(p string) error {
	host, rest, ok := strings.Cut(p, "/")
	if !ok || rest == "" {
		return fmt.Errorf("%w: module path %q must be <host>/<path>", ErrInvalidPath, p)
	}
	if err := validateDNSHost(host); err != nil {
		return fmt.Errorf("%w: module path %q: %v", ErrInvalidPath, p, err)
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if err := validateModuleSegment(seg); err != nil {
			return fmt.Errorf("%w: module path %q: %v", ErrInvalidPath, p, err)
		}
	}
	return nil
}

func validateDNSHost(host string) error {
	return validateDNSLabels(host, 2)
}

func validateDNSLabels(host string, minLabels int) error {
	labels := strings.Split(host, ".")
	if len(labels) < minLabels {
		return errors.New("hostname requires at least two dot-separated labels")
	}
	for _, l := range labels {
		if l == "" {
			return errors.New("hostname has an empty label")
		}
		if l[0] == '-' || l[len(l)-1] == '-' {
			return errors.New("hostname label must not begin or end with '-'")
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return fmt.Errorf("hostname contains invalid byte %q", c)
			}
		}
	}
	return nil
}

func validateModuleSegment(seg string) error {
	if seg == "" {
		return errors.New("empty path segment")
	}
	if seg[0] == '.' || seg[len(seg)-1] == '.' {
		return errors.New("path segment must not begin or end with '.'")
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '-', c == '_', c == '~':
		default:
			return fmt.Errorf("path segment contains invalid byte %q", c)
		}
	}
	return nil
}

// ValidateVersionString checks canonical SemVer `vMAJOR.MINOR.PATCH[-PRERELEASE]`
// (including pseudo-versions) without build metadata or leading zeros.
func ValidateVersionString(s string) error {
	rest, ok := strings.CutPrefix(s, "v")
	if !ok {
		return fmt.Errorf("%w: version %q must start with 'v'", ErrInvalidPath, s)
	}
	core, pre, hasPre := strings.Cut(rest, "-")
	nums := strings.Split(core, ".")
	if len(nums) != 3 {
		return fmt.Errorf("%w: version %q must have MAJOR.MINOR.PATCH", ErrInvalidPath, s)
	}
	for _, n := range nums {
		if !isCanonicalDigits(n) {
			return fmt.Errorf("%w: version %q has non-canonical numeric component %q", ErrInvalidPath, s, n)
		}
	}
	if hasPre {
		for id := range strings.SplitSeq(pre, ".") {
			if id == "" {
				return fmt.Errorf("%w: version %q has empty prerelease identifier", ErrInvalidPath, s)
			}
			allDigits := true
			for i := 0; i < len(id); i++ {
				c := id[i]
				switch {
				case c >= '0' && c <= '9':
				case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-':
					allDigits = false
				default:
					return fmt.Errorf("%w: version %q has invalid prerelease byte %q", ErrInvalidPath, s, c)
				}
			}
			if allDigits && len(id) > 1 && id[0] == '0' {
				return fmt.Errorf("%w: version %q has leading zero in numeric prerelease %q", ErrInvalidPath, s, id)
			}
		}
	}
	return nil
}

func isCanonicalDigits(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ValidateRootSubdir validates `pb.yaml`'s optional `root` field (REQ-cfg-manifest-schema):
// returns `"."` when empty or `"."`, else validates a clean forward-slash relative
// subdirectory path without `.`, `..`, leading/trailing `/`, `\`, or control chars.
func ValidateRootSubdir(root string) (string, error) {
	if root == "" || root == "." {
		return ".", nil
	}
	if err := ValidateCleanSubpath(root); err != nil {
		return "", fmt.Errorf("root %q: %w", root, err)
	}
	return root, nil
}

// ValidateCleanRelDir validates a relative directory path within a root
// (accepting `"."` or a clean forward-slash subpath; used for `pb.work` `use` and `out`).
func ValidateCleanRelDir(p string) (string, error) {
	if p == "." {
		return ".", nil
	}
	if err := ValidateCleanSubpath(p); err != nil {
		return "", err
	}
	return p, nil
}

// ValidateCleanSubpath checks a non-root clean forward-slash relative path
// (`foo` or `foo/bar`), rejecting `.`, `..`, leading/trailing `/`, `\`, and control bytes.
func ValidateCleanSubpath(p string) error {
	if p == "" {
		return fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%w: path %q must use '/' separators, not '\\'", ErrInvalidPath, p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: path %q contains control character", ErrInvalidPath, p)
		}
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("%w: path %q must not start or end with '/'", ErrInvalidPath, p)
	}
	if len(p) >= 2 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' {
		return fmt.Errorf("%w: path %q must be relative, not a Windows drive path", ErrInvalidPath, p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: path %q contains unclean segment %q", ErrInvalidPath, p, seg)
		}
	}
	return nil
}

// IsLocalOrAbsPath reports whether `p` has a relative (`.`, `..`, `./`, `../`,
// `.\`, `..\`) or absolute (`/`, `\`, `<drive>:/`, `<drive>:\`) filesystem path prefix.
func IsLocalOrAbsPath(p string) bool {
	if p == "." || p == ".." ||
		strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") ||
		strings.HasPrefix(p, `.\`) || strings.HasPrefix(p, `..\`) ||
		strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	return len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (p[2] == '/' || p[2] == '\\')
}

// validateLocalOrAbsDir validates a local directory path in `replace` or local ruleset imports
// (forward-slash relative `.`, `..`, `./...`, `../...` or forward-slash absolute `/...`, `C:/...`, `//host/share/...`).
func validateLocalOrAbsDir(p string) error {
	if p == "" {
		return fmt.Errorf("%w: empty directory path", ErrInvalidPath)
	}
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%w: directory %q must use '/' separators", ErrInvalidPath, p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: directory %q contains control character", ErrInvalidPath, p)
		}
	}
	if IsLocalOrAbsPath(p) {
		return nil
	}
	return fmt.Errorf("%w: local directory %q must be absolute or start with ./ or ../", ErrInvalidPath, p)
}

// ValidateOCIPluginRef validates `<registry>/<repo>:<tag>` (REQ-codegen-oci-verify):
// unambiguous lowercase registry host (dot, `:port`, or `localhost`), explicit tag,
// no `@digest`, and no Docker Hub single-segment short-name (`docker.io/ubuntu`).
func ValidateOCIPluginRef(ref string) error {
	if strings.Contains(ref, "@") {
		return fmt.Errorf("%w: plugin ref %q must not include @digest (pb.lock pins digests)", ErrInvalidPath, ref)
	}
	host, rest, ok := strings.Cut(ref, "/")
	if !ok || rest == "" {
		return fmt.Errorf("%w: plugin ref %q must be <registry>/<repository>:<tag>", ErrInvalidPath, ref)
	}
	if err := ValidateRegistryHost(host); err != nil {
		return fmt.Errorf("%w: plugin ref %q: %v", ErrInvalidPath, ref, err)
	}
	lastColon := strings.LastIndexByte(rest, ':')
	if lastColon <= 0 || lastColon == len(rest)-1 {
		return fmt.Errorf("%w: plugin ref %q requires an explicit :<tag>", ErrInvalidPath, ref)
	}
	repo, tag := rest[:lastColon], rest[lastColon+1:]
	if strings.Contains(tag, "/") {
		return fmt.Errorf("%w: plugin ref %q requires an explicit :<tag>", ErrInvalidPath, ref)
	}
	if host == "docker.io" && !strings.Contains(repo, "/") {
		return fmt.Errorf("%w: plugin ref %q uses implicit library short-name; write docker.io/library/%s:%s", ErrInvalidPath, ref, repo, tag)
	}
	for seg := range strings.SplitSeq(repo, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: plugin ref %q has invalid repository segment %q", ErrInvalidPath, ref, seg)
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
				return fmt.Errorf("%w: plugin ref %q repository contains invalid byte %q", ErrInvalidPath, ref, c)
			}
		}
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return fmt.Errorf("%w: plugin ref %q tag contains invalid byte %q", ErrInvalidPath, ref, c)
		}
	}
	return nil
}

// ValidateRegistryHost validates a lowercase registry or BSR authority (`host` or `host:port`),
// requiring either `localhost`, a dot-qualified DNS hostname, or an explicit canonical port in `1..65535`.
func ValidateRegistryHost(host string) error {
	name := host
	minLabels := 2
	if h, port, hasPort := strings.Cut(host, ":"); hasPort {
		p, err := strconv.Atoi(port)
		if h == "" || !isCanonicalDigits(port) || err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("invalid registry host:port %q", host)
		}
		name = h
		minLabels = 1
	} else if name != "localhost" && !strings.Contains(name, ".") {
		return fmt.Errorf("registry host %q must contain a '.', a ':port', or be 'localhost'", host)
	}
	if name == "localhost" {
		return nil
	}
	return validateDNSLabels(name, minLabels)
}

// ValidateTrustPrefix validates a `trust.modules[].prefix` or
// `trust.plugins[].prefix` segment prefix, rejecting whitespace, leading `/`,
// empty segments (`//`), `.` / `..` segments, and backslashes while permitting
// an optional single trailing `/`.
func ValidateTrustPrefix(prefix string) error {
	if prefix == "" {
		return fmt.Errorf("%w: trust prefix must not be empty", ErrInvalidPath)
	}
	if strings.HasPrefix(prefix, "/") {
		return fmt.Errorf("%w: trust prefix %q must not start with '/'", ErrInvalidPath, prefix)
	}
	for _, r := range prefix {
		if r <= 0x20 || r == 0x7f || r == '\\' {
			return fmt.Errorf("%w: trust prefix %q contains invalid character %q", ErrInvalidPath, prefix, r)
		}
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if trimmed == "" {
		return fmt.Errorf("%w: trust prefix %q must not be empty", ErrInvalidPath, prefix)
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: trust prefix %q contains invalid path segment %q", ErrInvalidPath, prefix, seg)
		}
	}
	return nil
}

// CanonicalTrustPrefix returns the canonical deduplication key for a validated
// trust rule prefix by stripping an optional single trailing `/`.
func CanonicalTrustPrefix(prefix string) string {
	return strings.TrimSuffix(prefix, "/")
}

// ValidateH1Digest validates `h1:<44-char canonical standard base64 SHA-256>`.
func ValidateH1Digest(d string) error {
	b64, ok := strings.CutPrefix(d, "h1:")
	if !ok || len(b64) != 44 {
		return fmt.Errorf("%w: module digest %q must be h1:<base64-sha256>", ErrInvalidPath, d)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) != 32 || base64.StdEncoding.EncodeToString(raw) != b64 {
		return fmt.Errorf("%w: module digest %q is not canonical base64 SHA-256", ErrInvalidPath, d)
	}
	return nil
}

// ValidateSHA256Digest validates `sha256:<64 lowercase hex chars>`.
func ValidateSHA256Digest(d string) error {
	h, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(h) != 64 || !isLowerHex(h) {
		return fmt.Errorf("%w: digest %q must be sha256:<64-lowercase-hex>", ErrInvalidPath, d)
	}
	return nil
}

func isLowerHex(s string) bool {
	if _, err := hex.DecodeString(s); err != nil {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'F' {
			return false
		}
	}
	return true
}
