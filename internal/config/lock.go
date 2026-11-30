package config

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/goccy/go-yaml/ast"
)

// Provenance types recorded in `pb.lock` (`REQ-trust-no-downgrade`).
const (
	ProvNone            = "none"
	ProvGitSignedTag    = "git-signed-tag"
	ProvGitSignedCommit = "git-signed-commit"
	ProvGitPinnedKey    = "git-pinned-key"
	ProvImageSignature  = "image-signature"
	ProvImagePinnedKey  = "image-pinned-key"
)

// OIDCIdentity names a verified Fulcio `{issuer, san}` pair in `pb.lock`.
type OIDCIdentity struct {
	Issuer string
	SAN    string
}

// KeyRecord names a verified `{kind, fingerprint}` pair in `pb.lock`.
type KeyRecord struct {
	Kind        string // "ssh", "openpgp", or "pkix"
	Fingerprint string
}

// ProvenanceRecord captures verified provenance facts in `pb.lock`.
type ProvenanceRecord struct {
	Type         string // ProvNone or one of Prov*
	ObjectFormat string // "sha1" or "sha256" (Git records only)
	Object       string // lowercase hex OID (Git records only)
	Repo         string // canonical HTTPS repo URL (Git records only)
	Subtree      string // clean relative path when module is in a repo subpath
	Root         string // clean relative path when root != "."
	Identity     *OIDCIdentity
	Key          *KeyRecord
}

// ModulePin records one `modules` or `rulesets` pin in `pb.lock`.
type ModulePin struct {
	Path       string
	Version    string
	Digest     string // `h1:<base64-sha256>`
	Modfile    string // `sha256:<hex>`, omitted when synthesized
	Provenance ProvenanceRecord
}

// PluginPin records one `plugins` pin in `pb.lock`.
type PluginPin struct {
	Ref        string // `<registry>/<repo>:<tag>` without `@digest`
	Scheme     string // always `"oci"`
	Digest     string // `sha256:<hex>`
	Provenance ProvenanceRecord
}

// LockFile represents `pb.lock` (`REQ-cfg-lock-schema`).
type LockFile struct {
	Version  int
	Modules  []ModulePin
	Rulesets []ModulePin
	Plugins  []PluginPin
}

// ParseLock parses and validates `pb.lock`.
func ParseLock(data []byte) (*LockFile, error) {
	doc, err := Doc(data)
	if err != nil {
		return nil, fmt.Errorf("pb.lock: %w", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("%w: pb.lock: missing required key(s): version", ErrInvalidSchema)
	}
	lf := &LockFile{}
	err = WalkMapping(doc, "pb.lock", nil,
		Field{Name: "version", Required: true, Read: func(n ast.Node) error {
			v, err := StrictUint(n, "pb.lock.version")
			if err != nil {
				return err
			}
			if v != 1 {
				return fmt.Errorf("%w: pb.lock.version: unsupported version %d (want 1)", ErrInvalidSchema, v)
			}
			lf.Version = 1
			return nil
		}},
		Field{Name: "modules", Read: func(n ast.Node) error {
			pins, err := parseModulePins(n, "pb.lock.modules")
			if err != nil {
				return err
			}
			lf.Modules = pins
			return nil
		}},
		Field{Name: "rulesets", Read: func(n ast.Node) error {
			pins, err := parseModulePins(n, "pb.lock.rulesets")
			if err != nil {
				return err
			}
			lf.Rulesets = pins
			return nil
		}},
		Field{Name: "plugins", Read: func(n ast.Node) error {
			pins, err := parsePluginPins(n, "pb.lock.plugins")
			if err != nil {
				return err
			}
			lf.Plugins = pins
			return nil
		}},
	)
	if err != nil {
		return nil, err
	}

	// REQ-cfg-lock-schema: if the same (path, version) appears in both modules
	// and rulesets, they must agree on digest and modfile.
	type pair struct{ path, ver string }
	byPair := make(map[pair]ModulePin, len(lf.Modules))
	for _, m := range lf.Modules {
		byPair[pair{m.Path, m.Version}] = m
	}
	for _, r := range lf.Rulesets {
		if m, ok := byPair[pair{r.Path, r.Version}]; ok {
			if m.Digest != r.Digest || m.Modfile != r.Modfile {
				return nil, fmt.Errorf("%w: pb.lock: %s@%s has conflicting digests between modules (%s) and rulesets (%s)", ErrInvalidSchema, r.Path, r.Version, m.Digest, r.Digest)
			}
		}
	}
	return lf, nil
}

func parseModulePins(n ast.Node, where string) ([]ModulePin, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a list", ErrInvalidSchema, where)
	}
	out := make([]ModulePin, 0, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("%s[%d]", where, i)
		var p ModulePin
		err := WalkMapping(item, iw, nil,
			Field{Name: "path", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".path")
				if err != nil {
					return err
				}
				if err := ValidateModulePath(s); err != nil {
					return fmt.Errorf("%w: %s.path: %v", ErrInvalidSchema, iw, err)
				}
				p.Path = s
				return nil
			}},
			Field{Name: "version", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".version")
				if err != nil {
					return err
				}
				if err := ValidateVersionString(s); err != nil {
					return fmt.Errorf("%w: %s.version: %v", ErrInvalidSchema, iw, err)
				}
				p.Version = s
				return nil
			}},
			Field{Name: "digest", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".digest")
				if err != nil {
					return err
				}
				if err := ValidateH1Digest(s); err != nil {
					return fmt.Errorf("%w: %s.digest: %v", ErrInvalidSchema, iw, err)
				}
				p.Digest = s
				return nil
			}},
			Field{Name: "modfile", Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".modfile")
				if err != nil {
					return err
				}
				if err := ValidateSHA256Digest(s); err != nil {
					return fmt.Errorf("%w: %s.modfile: %v", ErrInvalidSchema, iw, err)
				}
				p.Modfile = s
				return nil
			}},
			Field{Name: "provenance", Required: true, Read: func(v ast.Node) error {
				pr, err := parseProvenanceRecord(v, iw+".provenance", false)
				if err != nil {
					return err
				}
				p.Provenance = pr
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		if len(out) > 0 {
			prev := out[len(out)-1]
			cmp := strings.Compare(prev.Path, p.Path)
			if cmp == 0 {
				cmp = strings.Compare(prev.Version, p.Version)
			}
			if cmp == 0 {
				return nil, fmt.Errorf("%w: %s: duplicate pin for %s@%s", ErrInvalidSchema, iw, p.Path, p.Version)
			}
			if cmp > 0 {
				return nil, fmt.Errorf("%w: %s: entries must be sorted by (path, version); %s@%s appears after %s@%s", ErrInvalidSchema, iw, p.Path, p.Version, prev.Path, prev.Version)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func parsePluginPins(n ast.Node, where string) ([]PluginPin, error) {
	seq, ok := n.(*ast.SequenceNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a list", ErrInvalidSchema, where)
	}
	out := make([]PluginPin, 0, len(seq.Values))
	for i, item := range seq.Values {
		iw := fmt.Sprintf("%s[%d]", where, i)
		var p PluginPin
		err := WalkMapping(item, iw, nil,
			Field{Name: "ref", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".ref")
				if err != nil {
					return err
				}
				if err := ValidateOCIPluginRef(s); err != nil {
					return fmt.Errorf("%w: %s.ref: %v", ErrInvalidSchema, iw, err)
				}
				p.Ref = s
				return nil
			}},
			Field{Name: "scheme", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".scheme")
				if err != nil {
					return err
				}
				if s != "oci" {
					return fmt.Errorf("%w: %s.scheme: unsupported plugin scheme %q (want oci)", ErrInvalidSchema, iw, s)
				}
				p.Scheme = s
				return nil
			}},
			Field{Name: "digest", Required: true, Read: func(v ast.Node) error {
				s, err := SingleLine(v, iw+".digest")
				if err != nil {
					return err
				}
				if err := ValidateSHA256Digest(s); err != nil {
					return fmt.Errorf("%w: %s.digest: %v", ErrInvalidSchema, iw, err)
				}
				p.Digest = s
				return nil
			}},
			Field{Name: "provenance", Required: true, Read: func(v ast.Node) error {
				pr, err := parseProvenanceRecord(v, iw+".provenance", true)
				if err != nil {
					return err
				}
				p.Provenance = pr
				return nil
			}},
		)
		if err != nil {
			return nil, err
		}
		if len(out) > 0 {
			prev := out[len(out)-1]
			if prev.Ref == p.Ref {
				return nil, fmt.Errorf("%w: %s: duplicate plugin pin for %s", ErrInvalidSchema, iw, p.Ref)
			}
			cmp := strings.Compare(prev.Ref, p.Ref)
			if cmp == 0 {
				cmp = strings.Compare(prev.Scheme, p.Scheme)
			}
			if cmp > 0 {
				return nil, fmt.Errorf("%w: %s: entries must be sorted by (ref, scheme); %s appears after %s", ErrInvalidSchema, iw, p.Ref, prev.Ref)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func parseProvenanceRecord(n ast.Node, where string, isPlugin bool) (ProvenanceRecord, error) {
	if s, ok := TextScalar(n, false); ok {
		if s == ProvNone {
			return ProvenanceRecord{Type: ProvNone}, nil
		}
		return ProvenanceRecord{}, fmt.Errorf("%w: %s scalar must be %q, got %q", ErrInvalidSchema, where, ProvNone, s)
	}
	var pr ProvenanceRecord
	err := WalkMapping(n, where, nil,
		Field{Name: "type", Required: true, Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".type")
			if err != nil {
				return err
			}
			pr.Type = s
			return nil
		}},
		Field{Name: "objectFormat", Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".objectFormat")
			if err != nil {
				return err
			}
			if s != "sha1" && s != "sha256" {
				return fmt.Errorf("%w: %s.objectFormat must be sha1 or sha256", ErrInvalidSchema, where)
			}
			pr.ObjectFormat = s
			return nil
		}},
		Field{Name: "object", Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".object")
			if err != nil {
				return err
			}
			pr.Object = s
			return nil
		}},
		Field{Name: "repo", Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".repo")
			if err != nil {
				return err
			}
			u, err := url.Parse(s)
			if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.Path == "" || u.Path == "/" || u.RawQuery != "" || u.Fragment != "" {
				return fmt.Errorf("%w: %s.repo must be a canonical https repository URL without credentials, query, or fragment, got %q", ErrInvalidSchema, where, s)
			}
			pr.Repo = s
			return nil
		}},
		Field{Name: "subtree", Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".subtree")
			if err != nil {
				return err
			}
			if err := ValidateCleanSubpath(s); err != nil {
				return fmt.Errorf("%w: %s.subtree: %v", ErrInvalidSchema, where, err)
			}
			pr.Subtree = s
			return nil
		}},
		Field{Name: "root", Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".root")
			if err != nil {
				return err
			}
			if err := ValidateCleanSubpath(s); err != nil {
				return fmt.Errorf("%w: %s.root: %v", ErrInvalidSchema, where, err)
			}
			pr.Root = s
			return nil
		}},
		Field{Name: "identity", Read: func(v ast.Node) error {
			var id OIDCIdentity
			err := WalkMapping(v, where+".identity", nil,
				Field{Name: "issuer", Required: true, Read: func(x ast.Node) error {
					s, err := SingleLine(x, where+".identity.issuer")
					if err != nil {
						return err
					}
					id.Issuer = s
					return nil
				}},
				Field{Name: "san", Required: true, Read: func(x ast.Node) error {
					s, err := SingleLine(x, where+".identity.san")
					if err != nil {
						return err
					}
					id.SAN = s
					return nil
				}},
			)
			if err != nil {
				return err
			}
			pr.Identity = &id
			return nil
		}},
		Field{Name: "key", Read: func(v ast.Node) error {
			var kr KeyRecord
			err := WalkMapping(v, where+".key", nil,
				Field{Name: "kind", Required: true, Read: func(x ast.Node) error {
					s, err := SingleLine(x, where+".key.kind")
					if err != nil {
						return err
					}
					kr.Kind = s
					return nil
				}},
				Field{Name: "fingerprint", Required: true, Read: func(x ast.Node) error {
					s, err := SingleLine(x, where+".key.fingerprint")
					if err != nil {
						return err
					}
					kr.Fingerprint = s
					return nil
				}},
			)
			if err != nil {
				return err
			}
			pr.Key = &kr
			return nil
		}},
	)
	if err != nil {
		return ProvenanceRecord{}, err
	}
	if err := validateProvenanceRecord(pr, where, isPlugin); err != nil {
		return ProvenanceRecord{}, err
	}
	return pr, nil
}

func validateProvenanceRecord(pr ProvenanceRecord, where string, isPlugin bool) error {
	if isPlugin {
		if pr.ObjectFormat != "" || pr.Object != "" || pr.Repo != "" || pr.Subtree != "" || pr.Root != "" {
			return fmt.Errorf("%w: %s: OCI plugin provenance must not carry Git object fields", ErrInvalidSchema, where)
		}
		switch pr.Type {
		case ProvImageSignature:
			if pr.Identity == nil || pr.Key != nil {
				return fmt.Errorf("%w: %s: %s requires identity and forbids key", ErrInvalidSchema, where, pr.Type)
			}
		case ProvImagePinnedKey:
			if pr.Key == nil || pr.Identity != nil {
				return fmt.Errorf("%w: %s: %s requires key and forbids identity", ErrInvalidSchema, where, pr.Type)
			}
			if pr.Key.Kind != "pkix" || ValidateSHA256Digest(pr.Key.Fingerprint) != nil {
				return fmt.Errorf("%w: %s: %s requires key.kind=pkix and sha256:<hex> fingerprint", ErrInvalidSchema, where, pr.Type)
			}
		default:
			return fmt.Errorf("%w: %s: invalid plugin provenance type %q", ErrInvalidSchema, where, pr.Type)
		}
		return nil
	}

	// Git module or ruleset provenance.
	switch pr.Type {
	case ProvGitSignedTag, ProvGitSignedCommit, ProvGitPinnedKey:
	default:
		return fmt.Errorf("%w: %s: invalid module provenance type %q", ErrInvalidSchema, where, pr.Type)
	}
	wantHexLen := 40
	if pr.ObjectFormat == "sha256" {
		wantHexLen = 64
	} else if pr.ObjectFormat != "sha1" {
		return fmt.Errorf("%w: %s: missing or invalid objectFormat", ErrInvalidSchema, where)
	}
	if len(pr.Object) != wantHexLen || !isLowerHex(pr.Object) {
		return fmt.Errorf("%w: %s: object %q must be %d lowercase hex chars for %s", ErrInvalidSchema, where, pr.Object, wantHexLen, pr.ObjectFormat)
	}
	if pr.Repo == "" {
		return fmt.Errorf("%w: %s: repo is required for %s", ErrInvalidSchema, where, pr.Type)
	}
	if pr.Type == ProvGitPinnedKey {
		if pr.Key == nil || pr.Identity != nil {
			return fmt.Errorf("%w: %s: %s requires key and forbids identity", ErrInvalidSchema, where, pr.Type)
		}
		if err := validateGitKeyFingerprint(pr.Key, where); err != nil {
			return err
		}
	} else {
		if pr.Identity == nil || pr.Key != nil {
			return fmt.Errorf("%w: %s: %s requires identity and forbids key", ErrInvalidSchema, where, pr.Type)
		}
	}
	return nil
}

func validateGitKeyFingerprint(kr *KeyRecord, where string) error {
	switch kr.Kind {
	case "ssh":
		b64, ok := strings.CutPrefix(kr.Fingerprint, "SHA256:")
		if !ok || len(b64) != 43 {
			return fmt.Errorf("%w: %s: SSH fingerprint must be SHA256:<43-char-raw-base64>", ErrInvalidSchema, where)
		}
		raw, err := base64.RawStdEncoding.DecodeString(b64)
		if err != nil || len(raw) != 32 || base64.RawStdEncoding.EncodeToString(raw) != b64 {
			return fmt.Errorf("%w: %s: invalid SSH fingerprint %q", ErrInvalidSchema, where, kr.Fingerprint)
		}
	case "openpgp":
		if (len(kr.Fingerprint) != 40 && len(kr.Fingerprint) != 64) || !isUpperHex(kr.Fingerprint) {
			return fmt.Errorf("%w: %s: OpenPGP fingerprint must be 40 or 64 uppercase hex chars", ErrInvalidSchema, where)
		}
	default:
		return fmt.Errorf("%w: %s: invalid Git key kind %q (want ssh or openpgp)", ErrInvalidSchema, where, kr.Kind)
	}
	return nil
}

func isUpperHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// VerifyNoDowngrade enforces `REQ-trust-no-downgrade`: once a pin records verified
// provenance, re-verification cannot silently downgrade to `none` or change the
// provenance type, identity/key, or signed object/repo.
func VerifyNoDowngrade(prev, next ProvenanceRecord, target string) error {
	if prev.Type == "" || prev.Type == ProvNone {
		return nil
	}
	nextNorm := next
	if nextNorm.Type == "" {
		nextNorm.Type = ProvNone
	}
	if !reflect.DeepEqual(prev, nextNorm) {
		return fmt.Errorf("%w: provenance downgrade or drift on %s: pinned %s cannot silently change to %s (run `pb dep update %s` to re-pin explicitly)", ErrInvalidSchema, target, prev.Type, nextNorm.Type, target)
	}
	return nil
}

// FormatLock emits `pb.lock` canonically and verifies round-trip idempotence.
func FormatLock(lf *LockFile) ([]byte, error) {
	if lf == nil {
		return nil, fmt.Errorf("%w: nil lock file", ErrInvalidSchema)
	}
	if lf.Version != 0 && lf.Version != 1 {
		return nil, fmt.Errorf("%w: pb.lock.version: unsupported version %d (want 1)", ErrInvalidSchema, lf.Version)
	}
	out := formatLockRaw(lf)
	reparsed, err := ParseLock(out)
	if err != nil {
		return nil, err
	}
	out2 := formatLockRaw(reparsed)
	if !reflect.DeepEqual(out, out2) {
		return nil, fmt.Errorf("%w: pb.lock emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

func formatLockRaw(lf *LockFile) []byte {
	e := newYAMLEmitter()
	e.literal("version", "1", nodeComments{})
	writeModulePins(e, "modules", lf.Modules, true)
	if len(lf.Rulesets) > 0 {
		writeModulePins(e, "rulesets", lf.Rulesets, false)
	}
	if len(lf.Plugins) > 0 {
		plugins := slices.Clone(lf.Plugins)
		for i := range plugins {
			if plugins[i].Scheme == "" {
				plugins[i].Scheme = "oci"
			}
		}
		slices.SortFunc(plugins, func(a, b PluginPin) int {
			if c := strings.Compare(a.Ref, b.Ref); c != 0 {
				return c
			}
			return strings.Compare(a.Scheme, b.Scheme)
		})
		e.sequenceHeader("plugins", nodeComments{}, func() {
			for _, p := range plugins {
				e.mapItem(nodeComments{}, func() {
					e.scalar("ref", p.Ref, nodeComments{})
					e.scalar("scheme", p.Scheme, nodeComments{})
					e.scalar("digest", p.Digest, nodeComments{})
					writeProvenanceRecord(e, p.Provenance)
				})
			}
		})
	}
	return e.finish(nil)
}

// SortModulePins sorts `pins` in place by `(Path, Version)` lexical order.
func SortModulePins(pins []ModulePin) {
	slices.SortFunc(pins, func(a, b ModulePin) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Version, b.Version)
	})
}

func writeModulePins(e *yamlEmitter, key string, pins []ModulePin, alwaysEmit bool) {
	if len(pins) == 0 {
		if alwaysEmit {
			e.literal(key, "[]", nodeComments{})
		}
		return
	}
	sorted := slices.Clone(pins)
	SortModulePins(sorted)
	e.sequenceHeader(key, nodeComments{}, func() {
		for _, p := range sorted {
			e.mapItem(nodeComments{}, func() {
				e.scalar("path", p.Path, nodeComments{})
				e.scalar("version", p.Version, nodeComments{})
				e.scalar("digest", p.Digest, nodeComments{})
				if p.Modfile != "" {
					e.scalar("modfile", p.Modfile, nodeComments{})
				}
				writeProvenanceRecord(e, p.Provenance)
			})
		}
	})
}

func writeProvenanceRecord(e *yamlEmitter, pr ProvenanceRecord) {
	if pr.Type == "" || pr.Type == ProvNone {
		e.scalar("provenance", ProvNone, nodeComments{})
		return
	}
	e.mapping("provenance", nodeComments{}, func() {
		e.scalar("type", pr.Type, nodeComments{})
		if pr.ObjectFormat != "" {
			e.scalar("objectFormat", pr.ObjectFormat, nodeComments{})
		}
		if pr.Object != "" {
			e.scalar("object", pr.Object, nodeComments{})
		}
		if pr.Repo != "" {
			e.scalar("repo", pr.Repo, nodeComments{})
		}
		if pr.Subtree != "" {
			e.scalar("subtree", pr.Subtree, nodeComments{})
		}
		if pr.Root != "" {
			e.scalar("root", pr.Root, nodeComments{})
		}
		if pr.Identity != nil {
			e.mapping("identity", nodeComments{}, func() {
				e.scalar("issuer", pr.Identity.Issuer, nodeComments{})
				e.scalar("san", pr.Identity.SAN, nodeComments{})
			})
		}
		if pr.Key != nil {
			e.mapping("key", nodeComments{}, func() {
				e.scalar("kind", pr.Key.Kind, nodeComments{})
				e.scalar("fingerprint", pr.Key.Fingerprint, nodeComments{})
			})
		}
	})
}
