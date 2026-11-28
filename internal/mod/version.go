// Package mod implements module identity, bang-escaping, SemVer and
// ancestor-anchored pseudo-versions, workspace/replacement composition,
// pure Minimal Version Selection (upgrades, downgrades, @none, minimal deps,
// tidy, graph, why), canonical h1: module archives, and Git Merkle tree-hash
// binding (docs/specs/modules.md).
package mod

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/pb/internal/config"
)

// Sentinel errors classifying module domain failures.
var (
	ErrInvalidPath      = config.ErrInvalidPath
	ErrInvalidVersion   = errors.New("invalid module version")
	ErrReplaceConflict  = errors.New("conflicting module replacement")
	ErrDowngradeBlocked = errors.New("downgrade blocked by external requirement")
)

// ValidatePath checks `<host>/<segments...>` per `REQ-mod-path-syntax`.
func ValidatePath(path string) error {
	return config.ValidateModulePath(path)
}

// EscapePath encodes uppercase ASCII letters as `!<lower>` for case-insensitive
// proxy URLs and local module cache paths (`REQ-mod-proxy-protocol`), rejecting `'!'`.
func EscapePath(s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("%w: empty path to escape", ErrInvalidPath)
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || c <= 0x20 || c == 0x7f || c == '!' {
			return "", fmt.Errorf("%w: cannot escape invalid byte %q in %q", ErrInvalidPath, c, s)
		}
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String(), nil
}

// UnescapePath reverses EscapePath, rejecting malformed `!` sequences or unescaped uppercase ASCII.
func UnescapePath(escaped string) (string, error) {
	if escaped == "" {
		return "", fmt.Errorf("%w: empty escaped path", ErrInvalidPath)
	}
	var b strings.Builder
	b.Grow(len(escaped))
	for i := 0; i < len(escaped); i++ {
		c := escaped[i]
		if c >= 'A' && c <= 'Z' {
			return "", fmt.Errorf("%w: unescaped uppercase byte %q in %q", ErrInvalidPath, c, escaped)
		}
		if c != '!' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(escaped) {
			return "", fmt.Errorf("%w: trailing '!' in %q", ErrInvalidPath, escaped)
		}
		next := escaped[i]
		if next >= 'a' && next <= 'z' {
			b.WriteByte(next - ('a' - 'A'))
		} else {
			return "", fmt.Errorf("%w: invalid escape '!%c' in %q", ErrInvalidPath, next, escaped)
		}
	}
	return b.String(), nil
}

// SafeCacheDigest encodes a canonical `h1:<base64-sha256>` module digest as
// `"h1-" + <64-lowercase-hex-sha256>`, providing a case-insensitive-safe 1:1
// filename token for `<cache>/<esc-path>/@v/<esc-ver>.<safe-digest>.<kind>`.
func SafeCacheDigest(h1 string) (string, error) {
	if err := config.ValidateH1Digest(h1); err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(h1, "h1:"))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	return "h1-" + hex.EncodeToString(raw), nil
}

// Version represents a canonical SemVer `vMAJOR.MINOR.PATCH[-PRERELEASE]` or pseudo-version.
type Version struct {
	raw        string
	major      string
	minor      string
	patch      string
	prerelease string
}

// String returns the canonical version string (empty for zero Version).
func (v Version) String() string { return v.raw }

// IsValid reports whether Version was constructed by ParseVersion / PseudoVersion.
func (v Version) IsValid() bool { return v.raw != "" }

// Major returns the canonical major version digits (`"0"`, `"1"`, ...).
func (v Version) Major() string { return v.major }

// Prerelease returns the prerelease suffix without leading `-` (empty for release tags).
func (v Version) Prerelease() string { return v.prerelease }

// ParseVersion validates and parses a canonical version string.
func ParseVersion(s string) (Version, error) {
	if err := config.ValidateVersionString(s); err != nil {
		return Version{}, fmt.Errorf("%w: %v", ErrInvalidVersion, err)
	}
	rest := s[1:]
	core, pre, _ := strings.Cut(rest, "-")
	nums := strings.Split(core, ".")
	return Version{
		raw:        s,
		major:      nums[0],
		minor:      nums[1],
		patch:      nums[2],
		prerelease: pre,
	}, nil
}

// Compare defines a total SemVer precedence order over canonical versions (`Compare(a, b) == 0` iff `a == b`).
func Compare(a, b Version) int {
	if c := cmpDigits(a.major, b.major); c != 0 {
		return c
	}
	if c := cmpDigits(a.minor, b.minor); c != 0 {
		return c
	}
	if c := cmpDigits(a.patch, b.patch); c != 0 {
		return c
	}
	return cmpPrerelease(a.prerelease, b.prerelease)
}

// Max returns the higher of a and b under Compare.
func Max(a, b Version) Version {
	if Compare(a, b) >= 0 {
		return a
	}
	return b
}

func cmpDigits(a, b string) int {
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func cmpPrerelease(a, b string) int {
	if a == b {
		return 0
	}
	if a == "" {
		return 1
	}
	if b == "" {
		return -1
	}
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		an, bn := isDigitsOnly(as[i]), isDigitsOnly(bs[i])
		switch {
		case an && bn:
			if c := cmpDigits(as[i], bs[i]); c != 0 {
				return c
			}
		case an:
			return -1
		case bn:
			return 1
		default:
			if c := strings.Compare(as[i], bs[i]); c != 0 {
				return c
			}
		}
	}
	if len(as) < len(bs) {
		return -1
	}
	if len(as) > len(bs) {
		return 1
	}
	return 0
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// PseudoTimeLayout is the UTC timestamp layout embedded in pseudo-versions (`REQ-mod-pseudo-versions`).
const PseudoTimeLayout = "20060102150405"

// Pseudo extracts `(timestamp, commitPrefix12, true)` if v has one of the three canonical pseudo-version shapes:
// 1. `v0.0.0-<yyyymmddhhmmss>-<12hex>`
// 2. `vX.Y.(Z+1)-0.<yyyymmddhhmmss>-<12hex>`
// 3. `vX.Y.Z-<pre>.0.<yyyymmddhhmmss>-<12hex>`
func (v Version) Pseudo() (timestamp, hashPrefix string, ok bool) {
	if v.prerelease == "" {
		return "", "", false
	}
	const tsLen = len(PseudoTimeLayout)
	ids := strings.Split(v.prerelease, ".")
	last := ids[len(ids)-1]
	if len(last) != tsLen+1+12 || last[tsLen] != '-' {
		return "", "", false
	}
	ts, h := last[:tsLen], last[tsLen+1:]
	if !isDigitsOnly(ts) || !isLowerHex12(h) {
		return "", "", false
	}
	if _, err := time.Parse(PseudoTimeLayout, ts); err != nil {
		return "", "", false
	}
	switch {
	case len(ids) == 1:
		if v.major != "0" || v.minor != "0" || v.patch != "0" {
			return "", "", false
		}
	case ids[len(ids)-2] != "0":
		return "", "", false
	case len(ids) == 2:
		if v.patch == "0" {
			return "", "", false
		}
	default:
		basePre := strings.Join(ids[:len(ids)-2], ".")
		base := Version{
			raw:        "v" + v.major + "." + v.minor + "." + v.patch + "-" + basePre,
			major:      v.major,
			minor:      v.minor,
			patch:      v.patch,
			prerelease: basePre,
		}
		if base.IsPseudo() {
			return "", "", false
		}
	}
	return ts, h, true
}

// IsPseudo reports whether v is a canonical pseudo-version.
func (v Version) IsPseudo() bool {
	_, _, ok := v.Pseudo()
	return ok
}

// PseudoVersion constructs the canonical pseudo-version for an untagged commit (`REQ-mod-pseudo-versions`).
func PseudoVersion(precedent *Version, commitTime time.Time, commitHex string) (Version, error) {
	if len(commitHex) < 12 || !isLowerHexStr(commitHex[:12]) {
		return Version{}, fmt.Errorf("%w: commit hash %q must start with at least 12 lowercase hex digits", ErrInvalidVersion, commitHex)
	}
	if precedent != nil {
		if !precedent.IsValid() || precedent.IsPseudo() {
			return Version{}, fmt.Errorf("%w: pseudo-version precedent %q must be a release or prerelease tag", ErrInvalidVersion, precedent.String())
		}
	}
	suffix := commitTime.UTC().Format(PseudoTimeLayout) + "-" + commitHex[:12]
	var raw string
	switch {
	case precedent == nil:
		raw = "v0.0.0-" + suffix
	case precedent.prerelease != "":
		raw = precedent.raw + ".0." + suffix
	default:
		raw = fmt.Sprintf("v%s.%s.%s-0.%s", precedent.major, precedent.minor, incrementDecimal(precedent.patch), suffix)
	}
	return ParseVersion(raw)
}

// VerifyPseudoBase verifies that pseudo-version v matches `(commitTime, fullCommitHex, highestAncestorRelease)` (`REQ-mod-pseudo-versions`).
func VerifyPseudoBase(v Version, commitTime time.Time, fullCommitHex string, highestAncestorRelease *Version) error {
	if !v.IsPseudo() {
		return fmt.Errorf("%w: %s is not a pseudo-version", ErrInvalidVersion, v)
	}
	want, err := PseudoVersion(highestAncestorRelease, commitTime, fullCommitHex)
	if err != nil {
		return err
	}
	if v.String() != want.String() {
		return fmt.Errorf("%w: pseudo-version %s does not match commit %s at %s with ancestor base (expected %s)", ErrInvalidVersion, v, fullCommitHex, commitTime.UTC().Format(time.RFC3339), want)
	}
	return nil
}

func incrementDecimal(s string) string {
	b := []byte(s)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < '9' {
			b[i]++
			return string(b)
		}
		b[i] = '0'
	}
	return "1" + string(b)
}

func isLowerHex12(s string) bool {
	return len(s) == 12 && isLowerHexStr(s)
}

func isLowerHexStr(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
