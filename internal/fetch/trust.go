// Package fetch implements Git module origin discovery, private HTTPS/SSH
// transport over git-go, three-layout Git version and selective quarantine
// fetching, stateless HTTP module proxy clients, content-addressed module
// caching, and 100% offline Git/lockfile provenance verification
// (docs/specs/modules.md, docs/specs/provenance.md).
package fetch

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/glob"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/provenance"
)

//go:embed trusted_root.json
var embeddedTrustedRootBytes []byte

// Provenance & acquisition sentinel errors.
var (
	ErrProvenanceEnvelope = errors.New("malformed provenance envelope")
	ErrFormatVersion      = errors.New("unsupported provenance envelope formatVersion")
	ErrProvenanceRejected = errors.New("provenance verification failed")
	ErrTrustPolicy        = errors.New("trust policy violation")
	ErrNoDowngrade        = errors.New("provenance downgrade refused")
	ErrOriginNotFound     = errors.New("module origin not found")
	ErrVersionNotFound    = errors.New("module version not found")
	ErrAmbiguousLayout    = errors.New("ambiguous module repository layout")
	ErrAmbiguousRevision  = errors.New("ambiguous git revision")
	ErrProxyOff           = errors.New("module fetch disabled by proxy=off")
	ErrLockedDrift        = errors.New("pb.lock is missing or out of date under --locked")
)

// Envelope media type and evidence type constants (`REQ-trust-git-evidence`).
const (
	ProvenanceMediaType     = "application/vnd.pb.provenance.v1+json"
	EvidenceGitSignedTag    = "git-signed-tag"
	EvidenceGitSignedCommit = "git-signed-commit"
	gitHubActionsOIDCIssuer = "https://token.actions.githubusercontent.com"
	gitLabCIOIDCIssuer      = "https://gitlab.com"
	pbPluginsDefaultOIDCSAN = "https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main"
)

var loadEmbeddedRootOnce = sync.OnceValues(func() (*provenance.TrustedRoot, error) {
	return provenance.ParseTrustedRoot(embeddedTrustedRootBytes)
})

// EmbeddedTrustedRoot returns pb's embedded canonical public Sigstore TUF
// trusted root (`REQ-trust-offline-root`).
func EmbeddedTrustedRoot() (*provenance.TrustedRoot, error) {
	return loadEmbeddedRootOnce()
}

// loadTrustedRoot returns EmbeddedTrustedRoot when overridePath is empty, or
// parses the override file at overridePath failing closed if unreadable or malformed (`REQ-trust-offline-root`).
func loadTrustedRoot(overridePath string) (*provenance.TrustedRoot, error) {
	if overridePath == "" {
		return EmbeddedTrustedRoot()
	}
	tr, err := provenance.LoadTrustedRoot(overridePath)
	if err != nil {
		return nil, fmt.Errorf("%w: loading trusted_root %q: %v", ErrTrustPolicy, overridePath, err)
	}
	return tr, nil
}

// gitEvidence represents one decoded `git-signed-tag` or `git-signed-commit`
// entry from a provenance envelope or direct `git-go` fetch (`REQ-trust-git-evidence`).
type gitEvidence struct {
	Type         string           // EvidenceGitSignedTag or EvidenceGitSignedCommit
	ObjectFormat mod.ObjectFormat // mod.ObjectSHA1 or mod.ObjectSHA256
	Tag          []byte           // populated for EvidenceGitSignedTag only
	Commit       []byte
	TreePath     [][]byte
}

type envelopeWire struct {
	FormatVersion *int              `json:"formatVersion"`
	Evidence      []json.RawMessage `json:"evidence"`
}

type gitSignedTagWire struct {
	Type         string    `json:"type"`
	ObjectFormat string    `json:"objectFormat"`
	Tag          *string   `json:"tag"`
	Commit       *string   `json:"commit"`
	TreePath     *[]string `json:"treePath"`
}

type gitSignedCommitWire struct {
	Type         string    `json:"type"`
	ObjectFormat string    `json:"objectFormat"`
	Commit       *string   `json:"commit"`
	TreePath     *[]string `json:"treePath"`
}

// parseProvenanceEnvelope strictly decodes a `formatVersion: 1` provenance envelope,
// ignoring unrecognized `evidence[].type` strings while rejecting unknown fields,
// missing required fields, or non-canonical standard Base64 (`REQ-trust-git-evidence`).
func parseProvenanceEnvelope(data []byte) ([]gitEvidence, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var env envelopeWire
	if err := dec.Decode(&env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrProvenanceEnvelope, err)
	}
	if err := ensureEOF(dec); err != nil {
		return nil, fmt.Errorf("%w: trailing JSON content: %v", ErrProvenanceEnvelope, err)
	}
	if env.FormatVersion == nil {
		return nil, fmt.Errorf("%w: missing formatVersion", ErrProvenanceEnvelope)
	}
	if *env.FormatVersion != 1 {
		return nil, fmt.Errorf("%w: unsupported formatVersion %d (want 1)", ErrFormatVersion, *env.FormatVersion)
	}
	if env.Evidence == nil {
		return nil, fmt.Errorf("%w: missing evidence array", ErrProvenanceEnvelope)
	}

	out := make([]gitEvidence, 0, len(env.Evidence))
	for i, raw := range env.Evidence {
		var hdr struct {
			Type *string `json:"type"`
		}
		if err := json.Unmarshal(raw, &hdr); err != nil || hdr.Type == nil || *hdr.Type == "" {
			return nil, fmt.Errorf("%w: evidence[%d] must be an object with non-empty string type", ErrProvenanceEnvelope, i)
		}
		switch *hdr.Type {
		case EvidenceGitSignedTag:
			ev, err := decodeSignedTagWire(raw)
			if err != nil {
				return nil, fmt.Errorf("%w: evidence[%d]: %v", ErrProvenanceEnvelope, i, err)
			}
			out = append(out, ev)
		case EvidenceGitSignedCommit:
			ev, err := decodeSignedCommitWire(raw)
			if err != nil {
				return nil, fmt.Errorf("%w: evidence[%d]: %v", ErrProvenanceEnvelope, i, err)
			}
			out = append(out, ev)
		default:
			// Unrecognized evidence types are ignored for forward compatibility (`REQ-trust-git-evidence`).
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(raw, &obj); err != nil {
				return nil, fmt.Errorf("%w: evidence[%d] is not a JSON object", ErrProvenanceEnvelope, i)
			}
		}
	}
	return out, nil
}

func decodeSignedTagWire(raw []byte) (gitEvidence, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var w gitSignedTagWire
	if err := dec.Decode(&w); err != nil {
		return gitEvidence{}, err
	}
	if err := ensureEOF(dec); err != nil {
		return gitEvidence{}, err
	}
	f := mod.ObjectFormat(w.ObjectFormat)
	if f != mod.ObjectSHA1 && f != mod.ObjectSHA256 {
		return gitEvidence{}, fmt.Errorf("invalid objectFormat %q", w.ObjectFormat)
	}
	if w.Tag == nil {
		return gitEvidence{}, errors.New("missing tag")
	}
	if w.Commit == nil {
		return gitEvidence{}, errors.New("missing commit")
	}
	if w.TreePath == nil {
		return gitEvidence{}, errors.New("missing treePath")
	}
	tagBytes, err := decodeCanonicalBase64("tag", *w.Tag, false)
	if err != nil {
		return gitEvidence{}, err
	}
	commitBytes, err := decodeCanonicalBase64("commit", *w.Commit, false)
	if err != nil {
		return gitEvidence{}, err
	}
	trees := make([][]byte, len(*w.TreePath))
	for i, s := range *w.TreePath {
		tb, err := decodeCanonicalBase64(fmt.Sprintf("treePath[%d]", i), s, true)
		if err != nil {
			return gitEvidence{}, err
		}
		trees[i] = tb
	}
	return gitEvidence{
		Type:         EvidenceGitSignedTag,
		ObjectFormat: f,
		Tag:          tagBytes,
		Commit:       commitBytes,
		TreePath:     trees,
	}, nil
}

func decodeSignedCommitWire(raw []byte) (gitEvidence, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var w gitSignedCommitWire
	if err := dec.Decode(&w); err != nil {
		return gitEvidence{}, err
	}
	if err := ensureEOF(dec); err != nil {
		return gitEvidence{}, err
	}
	f := mod.ObjectFormat(w.ObjectFormat)
	if f != mod.ObjectSHA1 && f != mod.ObjectSHA256 {
		return gitEvidence{}, fmt.Errorf("invalid objectFormat %q", w.ObjectFormat)
	}
	if w.Commit == nil {
		return gitEvidence{}, errors.New("missing commit")
	}
	if w.TreePath == nil {
		return gitEvidence{}, errors.New("missing treePath")
	}
	commitBytes, err := decodeCanonicalBase64("commit", *w.Commit, false)
	if err != nil {
		return gitEvidence{}, err
	}
	trees := make([][]byte, len(*w.TreePath))
	for i, s := range *w.TreePath {
		tb, err := decodeCanonicalBase64(fmt.Sprintf("treePath[%d]", i), s, true)
		if err != nil {
			return gitEvidence{}, err
		}
		trees[i] = tb
	}
	return gitEvidence{
		Type:         EvidenceGitSignedCommit,
		ObjectFormat: f,
		Commit:       commitBytes,
		TreePath:     trees,
	}, nil
}

func decodeCanonicalBase64(field, s string, allowEmpty bool) ([]byte, error) {
	if s == "" {
		if allowEmpty {
			return []byte{}, nil
		}
		return nil, fmt.Errorf("%s must not be empty", field)
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(raw) != s {
		return nil, fmt.Errorf("%s is not canonical standard base64", field)
	}
	return raw, nil
}

func ensureEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected extra JSON value")
		}
		return err
	}
	return nil
}

// formatProvenanceEnvelope encodes `items` into canonical `application/vnd.pb.provenance.v1+json` bytes.
func formatProvenanceEnvelope(items []gitEvidence) ([]byte, error) {
	rawItems := make([]json.RawMessage, 0, len(items))
	for i, ev := range items {
		if ev.ObjectFormat != mod.ObjectSHA1 && ev.ObjectFormat != mod.ObjectSHA256 {
			return nil, fmt.Errorf("%w: evidence[%d] has invalid objectFormat %q", ErrProvenanceEnvelope, i, ev.ObjectFormat)
		}
		if len(ev.Commit) == 0 {
			return nil, fmt.Errorf("%w: evidence[%d] has empty commit", ErrProvenanceEnvelope, i)
		}
		trees := make([]string, len(ev.TreePath))
		for j, t := range ev.TreePath {
			trees[j] = base64.StdEncoding.EncodeToString(t)
		}
		commitB64 := base64.StdEncoding.EncodeToString(ev.Commit)
		switch ev.Type {
		case EvidenceGitSignedTag:
			if len(ev.Tag) == 0 {
				return nil, fmt.Errorf("%w: evidence[%d] git-signed-tag has empty tag", ErrProvenanceEnvelope, i)
			}
			tagB64 := base64.StdEncoding.EncodeToString(ev.Tag)
			b, err := json.Marshal(struct {
				Type         string   `json:"type"`
				ObjectFormat string   `json:"objectFormat"`
				Tag          string   `json:"tag"`
				Commit       string   `json:"commit"`
				TreePath     []string `json:"treePath"`
			}{
				Type:         EvidenceGitSignedTag,
				ObjectFormat: string(ev.ObjectFormat),
				Tag:          tagB64,
				Commit:       commitB64,
				TreePath:     trees,
			})
			if err != nil {
				return nil, err
			}
			rawItems = append(rawItems, b)
		case EvidenceGitSignedCommit:
			b, err := json.Marshal(struct {
				Type         string   `json:"type"`
				ObjectFormat string   `json:"objectFormat"`
				Commit       string   `json:"commit"`
				TreePath     []string `json:"treePath"`
			}{
				Type:         EvidenceGitSignedCommit,
				ObjectFormat: string(ev.ObjectFormat),
				Commit:       commitB64,
				TreePath:     trees,
			})
			if err != nil {
				return nil, err
			}
			rawItems = append(rawItems, b)
		default:
			return nil, fmt.Errorf("%w: unsupported evidence type %q", ErrProvenanceEnvelope, ev.Type)
		}
	}
	v := 1
	out, err := json.Marshal(envelopeWire{
		FormatVersion: &v,
		Evidence:      rawItems,
	})
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// EffectiveTrustRule represents the resolved longest-prefix trust decision for one module, ruleset, or OCI plugin (`REQ-trust-policy-eval`).
type EffectiveTrustRule struct {
	Posture               config.TrustPosture
	ExplicitAllowUnsigned bool // true when a matching trust.modules/trust.plugins prefix rule explicitly set posture: allow-unsigned
	IssuerGlob            string
	SANGlob               string
	Keys                  []provenance.PinnedKey
}

// matchSegmentPrefix reports whether `subject` matches `prefix` on a `/` segment boundary
// (`""` matches everything with score 0; `"github.com/acme/"` or `"github.com/acme"` matches
// `"github.com/acme"` and `"github.com/acme/api"` with score `len(trimmedPrefix)+1`, never `"github.com/acmecorp"`).
func matchSegmentPrefix(prefix, subject string) (int, bool) {
	if prefix == "" {
		return 0, true
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if trimmed == "" {
		return 0, true
	}
	if subject == trimmed || strings.HasPrefix(subject, trimmed+"/") {
		return len(trimmed) + 1, true
	}
	return 0, false
}

// deriveDefaultOIDCIdentity derives the default expected `{issuer, san}` globs from a canonical
// GitHub or GitLab origin URL (`REQ-trust-policy-eval`). Returns `ok == false` on other hosts.
func deriveDefaultOIDCIdentity(canonicalRepoURL string) (issuerGlob, sanGlob string, ok bool) {
	u, err := url.Parse(canonicalRepoURL)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return "", "", false
	}
	cleanPath := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	if cleanPath == "" {
		return "", "", false
	}
	segs := strings.Split(cleanPath, "/")
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return "", "", false
		}
	}
	switch strings.ToLower(u.Host) {
	case "github.com":
		if len(segs) != 2 {
			return "", "", false
		}
		return gitHubActionsOIDCIssuer, fmt.Sprintf("https://github.com/%s/%s/.github/workflows/*@refs/**", segs[0], segs[1]), true
	case "gitlab.com":
		if len(segs) < 2 {
			return "", "", false
		}
		return gitLabCIOIDCIssuer, fmt.Sprintf("https://gitlab.com/%s//.gitlab-ci.yml@refs/**", strings.Join(segs, "/")), true
	default:
		return "", "", false
	}
}

func validateTrustPosture(p config.TrustPosture) error {
	switch p {
	case config.PostureAllowUnsigned, config.PostureRequireProvenance:
		return nil
	default:
		return fmt.Errorf("%w: invalid trust posture %q (want %q or %q)", ErrTrustPolicy, p, config.PostureAllowUnsigned, config.PostureRequireProvenance)
	}
}

func evaluateTrustRule(
	tc *config.TrustConfig,
	rules []config.TrustRule,
	section string,
	matchPrefix func(prefix string) (int, bool),
	parseKeys func([]string) ([]provenance.PinnedKey, error),
) (EffectiveTrustRule, bool, error) {
	posture := config.PostureAllowUnsigned
	var matched *config.TrustRule
	bestScore := -1
	if tc != nil {
		if tc.Posture != "" {
			if err := validateTrustPosture(tc.Posture); err != nil {
				return EffectiveTrustRule{}, false, err
			}
			posture = tc.Posture
		}
		for i := range rules {
			r := &rules[i]
			if score, ok := matchPrefix(r.Prefix); ok && score > bestScore {
				bestScore = score
				matched = r
			}
		}
	}
	if matched != nil {
		if matched.Posture != "" {
			if err := validateTrustPosture(matched.Posture); err != nil {
				return EffectiveTrustRule{}, false, err
			}
			posture = matched.Posture
		} else {
			posture = config.PostureRequireProvenance
		}
		if (matched.Issuer == "") != (matched.SAN == "") {
			return EffectiveTrustRule{}, false, fmt.Errorf("%w: %s rule %q must specify both issuer and san together", ErrTrustPolicy, section, matched.Prefix)
		}
		if len(matched.Keys) > 0 && (matched.Issuer != "" || matched.SAN != "") {
			return EffectiveTrustRule{}, false, fmt.Errorf("%w: %s rule %q cannot combine keys with {issuer, san}", ErrTrustPolicy, section, matched.Prefix)
		}
		if posture == config.PostureAllowUnsigned && (len(matched.Keys) > 0 || matched.Issuer != "" || matched.SAN != "") {
			return EffectiveTrustRule{}, false, fmt.Errorf("%w: %s rule %q with posture %q must not specify keys or {issuer, san}", ErrTrustPolicy, section, matched.Prefix, posture)
		}
	}
	out := EffectiveTrustRule{
		Posture:               posture,
		ExplicitAllowUnsigned: matched != nil && posture == config.PostureAllowUnsigned,
	}
	if matched != nil && len(matched.Keys) > 0 {
		keys, err := parseKeys(matched.Keys)
		if err != nil {
			return EffectiveTrustRule{}, false, err
		}
		out.Keys = keys
		return out, true, nil
	}
	if matched != nil && matched.Issuer != "" && matched.SAN != "" {
		if _, err := glob.Compile(matched.Issuer); err != nil {
			return EffectiveTrustRule{}, false, fmt.Errorf("%w: invalid issuer glob %q: %v", ErrTrustPolicy, matched.Issuer, err)
		}
		if _, err := glob.Compile(matched.SAN); err != nil {
			return EffectiveTrustRule{}, false, fmt.Errorf("%w: invalid san glob %q: %v", ErrTrustPolicy, matched.SAN, err)
		}
		out.IssuerGlob = matched.Issuer
		out.SANGlob = matched.SAN
		return out, true, nil
	}
	return out, false, nil
}

// EvaluateModuleTrustRule resolves the longest-prefix `trust.modules` rule for `modulePath`
// and `canonicalRepoURL` (`REQ-trust-policy-eval`).
func EvaluateModuleTrustRule(tc *config.TrustConfig, modulePath, canonicalRepoURL string) (EffectiveTrustRule, error) {
	var rules []config.TrustRule
	if tc != nil {
		rules = tc.Modules
	}
	out, explicitVerifier, err := evaluateTrustRule(
		tc,
		rules,
		"trust.modules",
		func(prefix string) (int, bool) { return matchSegmentPrefix(prefix, modulePath) },
		parseModulePinnedKeys,
	)
	if err != nil || explicitVerifier {
		return out, err
	}
	if iss, san, ok := deriveDefaultOIDCIdentity(canonicalRepoURL); ok {
		out.IssuerGlob = iss
		out.SANGlob = san
		return out, nil
	}
	if out.Posture == config.PostureRequireProvenance {
		return EffectiveTrustRule{}, fmt.Errorf("%w: module %q requires provenance under trust policy, and origin %q has no implicit default OIDC identity; configure explicit {issuer, san} or pinned keys", ErrTrustPolicy, modulePath, canonicalRepoURL)
	}
	return out, nil
}

// OCIRepositoryOf strips any `@<digest>` and `:tag` (preserving `:port` on the
// registry authority) to return `<registry>/<repo>` (`REQ-trust-policy-eval`).
func OCIRepositoryOf(ref string) string {
	withoutDigest, _, _ := strings.Cut(ref, "@")
	if slash := strings.IndexByte(withoutDigest, '/'); slash >= 0 {
		if colon := strings.LastIndexByte(withoutDigest, ':'); colon > slash {
			return withoutDigest[:colon]
		}
	}
	return withoutDigest
}

// deriveDefaultPluginOIDCIdentity derives the canonical default `{issuer, san}`
// OIDC identity for official `pb-plugins` OCI images strictly under
// `ghcr.io/greatliontech/pb-plugins/*` (`REQ-trust-policy-eval`).
func deriveDefaultPluginOIDCIdentity(pluginRef string) (issuerGlob, sanGlob string, ok bool) {
	repoPart := OCIRepositoryOf(pluginRef)
	prefix := config.PBPluginsOCIRoot + "/"
	if !strings.HasPrefix(repoPart, prefix) || len(repoPart) <= len(prefix) {
		return "", "", false
	}
	for seg := range strings.SplitSeq(repoPart[len(prefix):], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", false
		}
	}
	return gitHubActionsOIDCIssuer, pbPluginsDefaultOIDCSAN, true
}

// EvaluatePluginTrustRule resolves the longest-prefix `trust.plugins` rule for `pluginRef` (`REQ-trust-policy-eval`).
func EvaluatePluginTrustRule(tc *config.TrustConfig, pluginRef string) (EffectiveTrustRule, error) {
	withoutDigest, _, _ := strings.Cut(pluginRef, "@")
	repoPart := OCIRepositoryOf(pluginRef)
	var rules []config.TrustRule
	if tc != nil {
		rules = tc.Plugins
	}
	out, explicitVerifier, err := evaluateTrustRule(
		tc,
		rules,
		"trust.plugins",
		func(prefix string) (int, bool) {
			score, ok := matchSegmentPrefix(prefix, repoPart)
			if !ok && (pluginRef == prefix || withoutDigest == prefix) {
				return len(prefix) + 1, true
			}
			return score, ok
		},
		parsePluginPinnedKeys,
	)
	if err != nil || explicitVerifier {
		return out, err
	}
	if iss, san, ok := deriveDefaultPluginOIDCIdentity(pluginRef); ok {
		out.IssuerGlob = iss
		out.SANGlob = san
		return out, nil
	}
	if out.Posture == config.PostureRequireProvenance {
		return EffectiveTrustRule{}, fmt.Errorf("%w: OCI plugin %q requires provenance under trust policy, and this OCI plugin has no implicit default OIDC identity; configure explicit {issuer, san} or pinned PKIX keys", ErrTrustPolicy, pluginRef)
	}
	return out, nil
}

func parsePluginPinnedKeys(rawKeys []string) ([]provenance.PinnedKey, error) {
	keys := make([]provenance.PinnedKey, 0, len(rawKeys))
	for _, raw := range rawKeys {
		pk, err := provenance.ParsePinnedKey(provenance.PKIX, strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%w: invalid plugin PKIX key: %v", ErrTrustPolicy, err)
		}
		keys = append(keys, pk)
	}
	return keys, nil
}

func parseModulePinnedKeys(rawKeys []string) ([]provenance.PinnedKey, error) {
	out := make([]provenance.PinnedKey, 0, len(rawKeys))
	for _, raw := range rawKeys {
		trimmed := strings.TrimSpace(raw)
		kind := provenance.SSH
		if strings.HasPrefix(trimmed, "-----BEGIN") {
			kind = provenance.OpenPGP
		}
		pk, err := provenance.ParsePinnedKey(kind, trimmed)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid module pinned key: %v", ErrTrustPolicy, err)
		}
		out = append(out, pk)
	}
	return out, nil
}

func (r EffectiveTrustRule) toProvenancePolicy(tr *provenance.TrustedRoot) (provenance.Policy, bool, error) {
	var pol provenance.Policy
	pol.RequireTransparency = true
	if len(r.Keys) > 0 {
		pol.Keys = slices.Clone(r.Keys)
		return pol, true, nil
	}
	if r.IssuerGlob != "" && r.SANGlob != "" {
		if tr == nil {
			return provenance.Policy{}, false, fmt.Errorf("%w: keyless verification requires an initialized TrustedRoot", ErrTrustPolicy)
		}
		pol.TrustedRoot = tr
		pol.Identities = []provenance.Identity{{
			IssuerGlob:  r.IssuerGlob,
			SubjectGlob: r.SANGlob,
		}}
		return pol, true, nil
	}
	return provenance.Policy{}, false, nil
}

// gitVerifySubject describes the exact module coordinate and archive that Git provenance must bind to (`REQ-trust-merkle-skeleton`).
type gitVerifySubject struct {
	ModulePath       string
	Version          mod.Version
	CanonicalRepoURL string
	ModuleSubpath    string // "" at repository root
	Root             string // "." or clean relative subdirectory
	ExpectedTag      string // e.g. "v1.2.3" or "services/billing/v1.2.3" (empty when version is a pseudo-version)
	ExpectedCommit   string // optional lowercase hex commit OID when known from origin ref/pseudo-version
}

// verifyGitProvenance evaluates `evidence` existentially offline against `rule` and `tr`,
// verifying cryptographic signatures (`RequireTransparency: true`) AND end-to-end Merkle
// tree-skeleton binding to `zipReader` (`REQ-trust-offline-root`, `REQ-trust-merkle-skeleton`, `REQ-trust-existential`).
func verifyGitProvenance(
	ctx context.Context,
	sub gitVerifySubject,
	evidence []gitEvidence,
	rule EffectiveTrustRule,
	tr *provenance.TrustedRoot,
	zipReader io.ReaderAt,
	zipSize int64,
) (config.ProvenanceRecord, error) {
	if err := validateTrustPosture(rule.Posture); err != nil {
		return config.ProvenanceRecord{}, err
	}
	normRoot, err := config.ValidateRootSubdir(sub.Root)
	if err != nil {
		return config.ProvenanceRecord{}, err
	}
	if len(evidence) == 0 {
		if rule.Posture == config.PostureRequireProvenance {
			return config.ProvenanceRecord{}, fmt.Errorf("%w: %s@%s has no provenance evidence (required by trust policy)", ErrProvenanceRejected, sub.ModulePath, sub.Version)
		}
		return config.ProvenanceRecord{Type: config.ProvNone}, nil
	}

	pol, hasVerifier, err := rule.toProvenancePolicy(tr)
	if err != nil {
		return config.ProvenanceRecord{}, err
	}
	if !hasVerifier {
		if rule.Posture == config.PostureRequireProvenance {
			return config.ProvenanceRecord{}, fmt.Errorf("%w: %s@%s requires provenance, but no trusted identity or key is configured", ErrTrustPolicy, sub.ModulePath, sub.Version)
		}
		// PostureAllowUnsigned on a non-GitHub/GitLab host with no configured identity/keys.
		return config.ProvenanceRecord{Type: config.ProvNone}, nil
	}

	var candidateErrs []error
	for i, ev := range evidence {
		rec, vErr := verifySingleGitEvidence(ctx, sub, normRoot, ev, pol, zipReader, zipSize)
		if vErr == nil {
			return rec, nil
		}
		candidateErrs = append(candidateErrs, fmt.Errorf("evidence[%d] (%s): %w", i, ev.Type, vErr))
	}

	if rule.Posture == config.PostureRequireProvenance {
		return config.ProvenanceRecord{}, fmt.Errorf("%w: %s@%s: no attached Git provenance satisfied trust policy: %w", ErrProvenanceRejected, sub.ModulePath, sub.Version, errors.Join(candidateErrs...))
	}
	// Under allow-unsigned, non-matching co-signatures or unembedded Rekor signatures degrade cleanly
	// to `none` ONLY when no Merkle-tree tampering was detected on a cryptographically valid signer!
	for _, ce := range candidateErrs {
		if errors.Is(ce, mod.ErrTreeMismatch) {
			return config.ProvenanceRecord{}, ce
		}
	}
	return config.ProvenanceRecord{Type: config.ProvNone}, nil
}

func verifySingleGitEvidence(
	ctx context.Context,
	sub gitVerifySubject,
	normRoot string,
	ev gitEvidence,
	pol provenance.Policy,
	zipReader io.ReaderAt,
	zipSize int64,
) (config.ProvenanceRecord, error) {
	pFormat := provenance.SHA1
	if ev.ObjectFormat == mod.ObjectSHA256 {
		pFormat = provenance.SHA256
	} else if ev.ObjectFormat != mod.ObjectSHA1 {
		return config.ProvenanceRecord{}, fmt.Errorf("unsupported objectFormat %q", ev.ObjectFormat)
	}

	gitFmt, err := ev.ObjectFormat.GitFormat()
	if err != nil {
		return config.ProvenanceRecord{}, err
	}
	commitID, err := object.ComputeID(ctx, gitFmt, object.KindCommit, object.NewBytesContent(ev.Commit))
	if err != nil {
		return config.ProvenanceRecord{}, err
	}
	commitOIDHex := commitID.String()
	if sub.ExpectedCommit != "" && commitOIDHex != sub.ExpectedCommit {
		return config.ProvenanceRecord{}, fmt.Errorf("commit OID %s does not match expected %s", commitOIDHex, sub.ExpectedCommit)
	}
	if wantTS, wantPrefix12, isPseudo := sub.Version.Pseudo(); isPseudo {
		if !strings.HasPrefix(commitOIDHex, wantPrefix12) {
			return config.ProvenanceRecord{}, fmt.Errorf("commit OID %s does not match pseudo-version prefix %s", commitOIDHex, wantPrefix12)
		}
		commitSec, cErr := parseVerifiedRawCommitTimestamp(ctx, commitID, ev.Commit)
		if cErr != nil {
			return config.ProvenanceRecord{}, cErr
		}
		gotTS := time.Unix(commitSec, 0).UTC().Format(mod.PseudoTimeLayout)
		if gotTS != wantTS {
			return config.ProvenanceRecord{}, fmt.Errorf("commit UTC timestamp %s does not match pseudo-version %s", gotTS, wantTS)
		}
	}

	var signedObj provenance.Object
	var signedOIDHex string
	var keylessRecordType string

	switch ev.Type {
	case EvidenceGitSignedTag:
		if sub.ExpectedTag == "" {
			return config.ProvenanceRecord{}, errors.New("git-signed-tag evidence is invalid for untagged pseudo-version")
		}
		tagID, targetID, targetKind, tagName, tErr := parseVerifiedRawTagHeaders(ctx, gitFmt, ev.Tag)
		if tErr != nil {
			return config.ProvenanceRecord{}, tErr
		}
		if targetKind != object.KindCommit {
			return config.ProvenanceRecord{}, fmt.Errorf("signed tag target type is %q, want commit", targetKind)
		}
		if tagName != sub.ExpectedTag {
			return config.ProvenanceRecord{}, fmt.Errorf("signed tag name %q does not match expected %q", tagName, sub.ExpectedTag)
		}
		if targetID != commitID {
			return config.ProvenanceRecord{}, fmt.Errorf("signed tag object header %s does not match commit hash %s", targetID, commitOIDHex)
		}
		signedOIDHex = tagID.String()
		signedObj = provenance.Object{Kind: provenance.Tag, Format: pFormat, Raw: ev.Tag}
		keylessRecordType = config.ProvGitSignedTag

	case EvidenceGitSignedCommit:
		signedOIDHex = commitOIDHex
		signedObj = provenance.Object{Kind: provenance.Commit, Format: pFormat, Raw: ev.Commit}
		keylessRecordType = config.ProvGitSignedCommit

	default:
		return config.ProvenanceRecord{}, fmt.Errorf("unsupported Git evidence type %q", ev.Type)
	}

	// 1. Cryptographic signature verification (offline Fulcio + embedded Rekor or pinned SSH/OpenPGP key).
	res, err := provenance.VerifyObject(ctx, signedObj, pol)
	if err != nil {
		return config.ProvenanceRecord{}, err
	}

	// 2. End-to-end Merkle tree-skeleton verification against the archive ZIP (`REQ-trust-merkle-skeleton`).
	if err := mod.VerifyTreeBinding(ev.ObjectFormat, ev.Commit, sub.ModuleSubpath, normRoot, ev.TreePath, zipReader, zipSize); err != nil {
		return config.ProvenanceRecord{}, err
	}

	rec := config.ProvenanceRecord{
		ObjectFormat: string(ev.ObjectFormat),
		Object:       signedOIDHex,
		Repo:         sub.CanonicalRepoURL,
		Subtree:      sub.ModuleSubpath,
	}
	if normRoot != "." {
		rec.Root = normRoot
	}
	if res.Identity != nil {
		rec.Type = keylessRecordType
		rec.Identity = &config.OIDCIdentity{
			Issuer: res.Identity.Issuer,
			SAN:    res.Identity.Subject,
		}
	} else if res.Key != nil {
		rec.Type = config.ProvGitPinnedKey
		rec.Key = &config.KeyRecord{
			Kind:        string(res.Key.Kind),
			Fingerprint: res.Key.Fingerprint,
		}
	} else {
		return config.ProvenanceRecord{}, errors.New("provenance returned empty result")
	}
	return rec, nil
}

func parseVerifiedRawTagHeaders(ctx context.Context, gitFmt object.Format, raw []byte) (tagID object.ID, targetID object.ID, targetKind object.Kind, tagName string, err error) {
	if _, _, hasSep, hErr := object.InspectHeaders(raw); hErr != nil || !hasSep {
		return object.ID{}, object.ID{}, object.KindInvalid, "", errors.New("raw Git tag missing valid header/body separator")
	}
	content := object.NewBytesContent(raw)
	tagID, err = object.ComputeID(ctx, gitFmt, object.KindTag, content)
	if err != nil {
		return object.ID{}, object.ID{}, object.KindInvalid, "", err
	}
	lazyObj, err := object.NewLazyObject(tagID, object.KindTag, content, nil)
	if err != nil {
		return object.ID{}, object.ID{}, object.KindInvalid, "", err
	}
	tg := lazyObj.(object.Tag)
	target, err := tg.Target(ctx)
	if err != nil {
		return object.ID{}, object.ID{}, object.KindInvalid, "", err
	}
	name, err := tg.Name(ctx)
	if err != nil {
		return object.ID{}, object.ID{}, object.KindInvalid, "", err
	}
	return tagID, target.ID(), target.Kind(), name, nil
}

func parseVerifiedRawCommitTimestamp(ctx context.Context, commitID object.ID, raw []byte) (int64, error) {
	headers, _, hasSep, hErr := object.InspectHeaders(raw)
	if hErr != nil || !hasSep {
		return 0, errors.New("raw Git commit missing valid header/body separator")
	}
	var committerVal string
	var sawCommitter bool
	for _, h := range headers {
		if h.Name != "committer" {
			continue
		}
		if sawCommitter {
			return 0, errors.New("duplicate committer header in raw Git commit")
		}
		sawCommitter = true
		committerVal = h.Value
	}
	if !sawCommitter || !hasCanonicalIdentitySecondsToken(committerVal) {
		return 0, errors.New("non-canonical or missing committer timestamp in raw Git commit")
	}
	content := object.NewBytesContent(raw)
	lazyObj, err := object.NewLazyObject(commitID, object.KindCommit, content, nil)
	if err != nil {
		return 0, err
	}
	committer, err := lazyObj.(object.Commit).Committer(ctx)
	if err != nil {
		return 0, err
	}
	if _, err := committer.When.CheckedTime(); err != nil {
		return 0, err
	}
	return committer.When.Seconds, nil
}

func hasCanonicalIdentitySecondsToken(val string) bool {
	gt := strings.LastIndexByte(val, '>')
	if gt < 0 || gt+1 >= len(val) {
		return false
	}
	tail := val[gt+1:]
	trimmed := strings.TrimLeft(tail, " \t")
	if len(trimmed) == len(tail) {
		return false
	}
	secToken, _, hasSpace := strings.Cut(strings.ReplaceAll(trimmed, "\t", " "), " ")
	if !hasSpace || secToken == "" || (len(secToken) > 1 && secToken[0] == '0') {
		return false
	}
	for i := 0; i < len(secToken); i++ {
		if secToken[i] < '0' || secToken[i] > '9' {
			return false
		}
	}
	return true
}

func validateProvenanceOrigin(modPath, ver, repoURL, subtree string) (Origin, error) {
	canURL, dialURL, host, rPath, dPath, err := ParseCanonicalRepoURL(repoURL)
	if err != nil || canURL != repoURL {
		return Origin{}, fmt.Errorf("%w: %s@%s has non-canonical provenance repo URL %q", ErrTrustPolicy, modPath, ver, repoURL)
	}
	if hasDotGitSegment(modPath) || isGitHubTwoSegmentRepoPath(modPath) {
		detOrigin := fallbackOriginFromModulePath(modPath)
		if repoURL != detOrigin.CanonicalRepoURL || subtree != detOrigin.Subpath {
			return Origin{}, fmt.Errorf("%w: %s@%s provenance origin (%s, subtree %q) does not match deterministic module origin (%s, subtree %q)",
				ErrTrustPolicy, modPath, ver, repoURL, subtree, detOrigin.CanonicalRepoURL, detOrigin.Subpath)
		}
	} else if strings.HasPrefix(modPath, "gitlab.com/") {
		joined := canURL
		if subtree != "" {
			joined = canURL + "/" + subtree
		}
		if !strings.HasPrefix(canURL, "https://gitlab.com/") || joined != "https://"+modPath {
			return Origin{}, fmt.Errorf("%w: %s@%s provenance origin (%s, subtree %q) does not match GitLab module path",
				ErrTrustPolicy, modPath, ver, canURL, subtree)
		}
	}
	return Origin{
		CanonicalRepoURL: canURL,
		HTTPSDialURL:     dialURL,
		Host:             host,
		RepoPath:         rPath,
		DialRepoPath:     dPath,
		Subpath:          subtree,
	}, nil
}

func isVerifiedProvenance(pr config.ProvenanceRecord) bool {
	return pr.Type != "" && pr.Type != config.ProvNone
}

// VerifyLockedModulePin re-evaluates a pinned `pb.lock` module or ruleset provenance record
// against the active `TrustConfig` (`REQ-trust-no-downgrade`).
func VerifyLockedModulePin(tc *config.TrustConfig, pin config.ModulePin) error {
	pr := pin.Provenance
	if pr.Type == "" {
		pr.Type = config.ProvNone
	}
	if pr.Type != config.ProvNone {
		if _, err := validateProvenanceOrigin(pin.Path, pin.Version, pr.Repo, pr.Subtree); err != nil {
			return err
		}
	}
	repoURL := pr.Repo
	if repoURL == "" {
		repoURL = fallbackOriginFromModulePath(pin.Path).CanonicalRepoURL
	}
	rule, err := EvaluateModuleTrustRule(tc, pin.Path, repoURL)
	if err != nil {
		return err
	}
	if pr.Type == config.ProvNone {
		if rule.Posture == config.PostureRequireProvenance {
			return fmt.Errorf("%w: %s@%s is pinned with provenance: none, but active trust policy requires provenance", ErrTrustPolicy, pin.Path, pin.Version)
		}
		return nil
	}
	if len(rule.Keys) == 0 && rule.IssuerGlob == "" {
		return fmt.Errorf("%w: %s@%s is pinned with %s provenance, cannot silently downgrade to unverified under active trust policy (run `pb dep update %s@%s` to authorize)", ErrNoDowngrade, pin.Path, pin.Version, pr.Type, pin.Path, pin.Version)
	}
	if len(rule.Keys) > 0 {
		if pr.Type != config.ProvGitPinnedKey || pr.Key == nil {
			return fmt.Errorf("%w: %s@%s has %s provenance, but active trust policy requires pinned keys", ErrTrustPolicy, pin.Path, pin.Version, pr.Type)
		}
		for _, k := range rule.Keys {
			if string(k.Kind()) == pr.Key.Kind && k.Fingerprint() == pr.Key.Fingerprint {
				return nil
			}
		}
		return fmt.Errorf("%w: %s@%s pinned key %s:%s is not in active trust policy keys", ErrTrustPolicy, pin.Path, pin.Version, pr.Key.Kind, pr.Key.Fingerprint)
	}
	if rule.IssuerGlob != "" && rule.SANGlob != "" {
		if (pr.Type != config.ProvGitSignedTag && pr.Type != config.ProvGitSignedCommit) || pr.Identity == nil {
			return fmt.Errorf("%w: %s@%s has %s provenance, but active trust policy requires keyless OIDC identity", ErrTrustPolicy, pin.Path, pin.Version, pr.Type)
		}
		issM, err := glob.Compile(rule.IssuerGlob)
		if err != nil {
			return err
		}
		sanM, err := glob.Compile(rule.SANGlob)
		if err != nil {
			return err
		}
		if !issM.Match(pr.Identity.Issuer) || !sanM.Match(pr.Identity.SAN) {
			return fmt.Errorf("%w: %s@%s pinned identity (%s, %s) does not match active trust policy (%s, %s)", ErrTrustPolicy, pin.Path, pin.Version, pr.Identity.Issuer, pr.Identity.SAN, rule.IssuerGlob, rule.SANGlob)
		}
	}
	return nil
}

// VerifyLockedPluginPin re-evaluates a pinned `pb.lock` OCI plugin provenance record
// against the active `TrustConfig` (`REQ-trust-no-downgrade`).
func VerifyLockedPluginPin(tc *config.TrustConfig, pin config.PluginPin) error {
	pr := pin.Provenance
	if pr.Type == "" {
		pr.Type = config.ProvNone
	}
	rule, err := EvaluatePluginTrustRule(tc, pin.Ref)
	if err != nil {
		return err
	}
	if pr.Type == config.ProvNone {
		if rule.Posture == config.PostureRequireProvenance {
			return fmt.Errorf("%w: plugin %s is pinned with provenance: none, but active trust policy requires provenance", ErrTrustPolicy, pin.Ref)
		}
		return nil
	}
	if len(rule.Keys) == 0 && rule.IssuerGlob == "" {
		return fmt.Errorf("%w: plugin %s is pinned with %s provenance, cannot silently downgrade to unverified under active trust policy (run `pb dep update %s` to authorize)", ErrNoDowngrade, pin.Ref, pr.Type, pin.Ref)
	}
	if len(rule.Keys) > 0 {
		if pr.Type != config.ProvImagePinnedKey || pr.Key == nil {
			return fmt.Errorf("%w: plugin %s has %s provenance, but active trust policy requires pinned PKIX keys", ErrTrustPolicy, pin.Ref, pr.Type)
		}
		for _, k := range rule.Keys {
			if string(k.Kind()) == pr.Key.Kind && k.Fingerprint() == pr.Key.Fingerprint {
				return nil
			}
		}
		return fmt.Errorf("%w: plugin %s pinned key %s is not in active trust policy keys", ErrTrustPolicy, pin.Ref, pr.Key.Fingerprint)
	}
	if rule.IssuerGlob != "" && rule.SANGlob != "" {
		if pr.Type != config.ProvImageSignature || pr.Identity == nil {
			return fmt.Errorf("%w: plugin %s has %s provenance, but active trust policy requires keyless OIDC identity", ErrTrustPolicy, pin.Ref, pr.Type)
		}
		issM, err := glob.Compile(rule.IssuerGlob)
		if err != nil {
			return err
		}
		sanM, err := glob.Compile(rule.SANGlob)
		if err != nil {
			return err
		}
		if !issM.Match(pr.Identity.Issuer) || !sanM.Match(pr.Identity.SAN) {
			return fmt.Errorf("%w: plugin %s pinned identity (%s, %s) does not match active trust policy (%s, %s)", ErrTrustPolicy, pin.Ref, pr.Identity.Issuer, pr.Identity.SAN, rule.IssuerGlob, rule.SANGlob)
		}
	}
	return nil
}

// VerifyOCIPluginProvenance evaluates discovered OCI signature carriers existentially offline
// over `digest` (`sha256:<hex>`) against `rule` and `tr` (`REQ-trust-offline-root`,
// `REQ-trust-oci-evidence`, `REQ-trust-existential`).
func VerifyOCIPluginProvenance(
	ctx context.Context,
	pluginRef string,
	digest string,
	carriers []provenance.ImageCarrier,
	rule EffectiveTrustRule,
	tr *provenance.TrustedRoot,
) (config.ProvenanceRecord, error) {
	if err := validateTrustPosture(rule.Posture); err != nil {
		return config.ProvenanceRecord{}, err
	}
	if err := config.ValidateSHA256Digest(digest); err != nil {
		return config.ProvenanceRecord{}, fmt.Errorf("%w: plugin %s has invalid digest %q: %v", ErrProvenanceRejected, pluginRef, digest, err)
	}
	pol, hasVerifier, err := rule.toProvenancePolicy(tr)
	if err != nil {
		return config.ProvenanceRecord{}, err
	}
	if !hasVerifier {
		if rule.Posture == config.PostureRequireProvenance {
			return config.ProvenanceRecord{}, fmt.Errorf("%w: OCI plugin %s requires provenance, but no trusted identity or PKIX key is configured", ErrTrustPolicy, pluginRef)
		}
		return config.ProvenanceRecord{Type: config.ProvNone}, nil
	}
	if len(carriers) == 0 {
		if rule.Posture == config.PostureRequireProvenance {
			return config.ProvenanceRecord{}, fmt.Errorf("%w: OCI plugin %s (%s) has no provenance carriers (required by trust policy)", ErrProvenanceRejected, pluginRef, digest)
		}
		return config.ProvenanceRecord{Type: config.ProvNone}, nil
	}
	res, err := provenance.VerifyImageCarriers(ctx, digest, carriers, pol)
	if err != nil {
		if rule.Posture == config.PostureRequireProvenance {
			return config.ProvenanceRecord{}, fmt.Errorf("%w: OCI plugin %s (%s): %w", ErrProvenanceRejected, pluginRef, digest, err)
		}
		return config.ProvenanceRecord{Type: config.ProvNone}, nil
	}
	if res.Identity != nil {
		return config.ProvenanceRecord{
			Type: config.ProvImageSignature,
			Identity: &config.OIDCIdentity{
				Issuer: res.Identity.Issuer,
				SAN:    res.Identity.Subject,
			},
		}, nil
	}
	if res.Key != nil {
		return config.ProvenanceRecord{
			Type: config.ProvImagePinnedKey,
			Key: &config.KeyRecord{
				Kind:        string(res.Key.Kind),
				Fingerprint: res.Key.Fingerprint,
			},
		}, nil
	}
	return config.ProvenanceRecord{}, fmt.Errorf("%w: provenance returned empty result for %s", ErrProvenanceRejected, pluginRef)
}

// VerifyPluginPinTransition enforces `REQ-trust-no-downgrade` across an existing `pb.lock`
// OCI plugin pin and a newly resolved candidate pin when `allowUpdate` is false.
func VerifyPluginPinTransition(prev, next config.PluginPin, allowUpdate bool) error {
	if allowUpdate {
		return nil
	}
	if prev.Digest != "" && prev.Digest != next.Digest {
		return fmt.Errorf("%w: plugin %s resolved to %s, does not match pinned digest %s in pb.lock (run `pb dep update %s` to re-pin explicitly)",
			ErrNoDowngrade, prev.Ref, next.Digest, prev.Digest, prev.Ref)
	}
	if err := config.VerifyNoDowngrade(prev.Provenance, next.Provenance, prev.Ref); err != nil {
		return fmt.Errorf("%w: %v", ErrNoDowngrade, err)
	}
	return nil
}

// VerifyModulePinRatchet enforces cross-version no-downgrade (`REQ-trust-no-downgrade`):
// when `existingLock` holds any verified provenance pin for `next.Path` (across
// `modules` or `rulesets`), resolving another version of `next.Path` MUST NOT
// silently drop to `provenance: none` unless authorized by `allowDowngrade`
// (explicit named `pb dep update <target>`), an explicit `posture: allow-unsigned`
// `trust.modules` prefix rule in `tc`, or an already-pinned active unsigned entry
// at the exact same coordinate in the target section (`forRuleset`: `rulesets`;
// `!forRuleset`: SemVer maximum in `modules`, excluding superseded MVS edges).
// Same-coordinate verified -> none drops always fail unless `allowDowngrade` is true.
func VerifyModulePinRatchet(
	tc *config.TrustConfig,
	existingLock *config.LockFile,
	next config.ModulePin,
	forRuleset bool,
	allowDowngrade bool,
) error {
	if allowDowngrade || existingLock == nil || isVerifiedProvenance(next.Provenance) {
		return nil
	}
	var prevVerified *config.ModulePin
	scanVerified := func(pins []config.ModulePin) *config.ModulePin {
		for i := range pins {
			p := &pins[i]
			if p.Path != next.Path || !isVerifiedProvenance(p.Provenance) {
				continue
			}
			if p.Version == next.Version {
				return p
			}
			if prevVerified == nil {
				prevVerified = p
			}
		}
		return nil
	}
	if same := scanVerified(existingLock.Modules); same != nil {
		return fmt.Errorf("%w: %s@%s is unsigned, but pb.lock pins verified %s provenance (run `pb dep update %s@%s` to re-pin explicitly)",
			ErrNoDowngrade, next.Path, next.Version, same.Provenance.Type, next.Path, next.Version)
	}
	if same := scanVerified(existingLock.Rulesets); same != nil {
		return fmt.Errorf("%w: %s@%s is unsigned, but pb.lock pins verified %s provenance (run `pb dep update %s@%s` to re-pin explicitly)",
			ErrNoDowngrade, next.Path, next.Version, same.Provenance.Type, next.Path, next.Version)
	}
	if prevVerified == nil {
		return nil
	}
	if isActiveUnsignedPinInSection(existingLock, next.Path, next.Version, forRuleset) {
		return nil
	}
	repoURL := prevVerified.Provenance.Repo
	if repoURL == "" {
		repoURL = fallbackOriginFromModulePath(next.Path).CanonicalRepoURL
	}
	if rule, err := EvaluateModuleTrustRule(tc, next.Path, repoURL); err == nil && rule.ExplicitAllowUnsigned {
		return nil
	}
	return fmt.Errorf("%w: %s@%s is unsigned, but pb.lock pins verified %s provenance for %s@%s (run `pb dep update %s@%s` or add an explicit allow-unsigned trust.modules rule if intentional)",
		ErrNoDowngrade, next.Path, next.Version, prevVerified.Provenance.Type, prevVerified.Path, prevVerified.Version, next.Path, next.Version)
}

func isActiveUnsignedPinInSection(existingLock *config.LockFile, modPath, verStr string, forRuleset bool) bool {
	if forRuleset {
		for i := range existingLock.Rulesets {
			p := &existingLock.Rulesets[i]
			if p.Path == modPath && p.Version == verStr && !isVerifiedProvenance(p.Provenance) {
				return true
			}
		}
		return false
	}
	nextVer, err := mod.ParseVersion(verStr)
	if err != nil {
		return false
	}
	foundExactUnsigned := false
	for i := range existingLock.Modules {
		p := &existingLock.Modules[i]
		if p.Path != modPath {
			continue
		}
		pv, pErr := mod.ParseVersion(p.Version)
		if pErr != nil {
			return false
		}
		// Under pure MVS, any strictly lower version in `pb.lock.modules` was a
		// superseded edge and cannot excuse a downgrade from a higher selected version.
		if mod.Compare(pv, nextVer) > 0 {
			return false
		}
		if p.Version == verStr && !isVerifiedProvenance(p.Provenance) {
			foundExactUnsigned = true
		}
	}
	return foundExactUnsigned
}

// VerifyPluginPinRatchet enforces cross-tag no-downgrade (`REQ-trust-no-downgrade`):
// when `existingLock` holds any verified provenance pin for the same OCI
// repository (`OCIRepositoryOf(next.Ref)`), resolving another tag of that
// repository MUST NOT silently drop to `provenance: none` unless authorized by
// `allowDowngrade` (explicit named `pb dep update <ref>`) or an explicit
// `posture: allow-unsigned` `trust.plugins` prefix rule in `tc`. Same-tag drops
// always fail unless `allowDowngrade` is true.
func VerifyPluginPinRatchet(
	tc *config.TrustConfig,
	existingLock *config.LockFile,
	next config.PluginPin,
	allowDowngrade bool,
) error {
	if allowDowngrade || existingLock == nil || isVerifiedProvenance(next.Provenance) {
		return nil
	}
	nextRepo := OCIRepositoryOf(next.Ref)
	var prevVerified *config.PluginPin
	sameUnsigned := false
	for i := range existingLock.Plugins {
		p := &existingLock.Plugins[i]
		if !isVerifiedProvenance(p.Provenance) {
			if p.Ref == next.Ref {
				sameUnsigned = true
			}
			continue
		}
		if p.Ref == next.Ref {
			return fmt.Errorf("%w: plugin %s is unsigned, but pb.lock pins verified %s provenance (run `pb dep update %s` to re-pin explicitly)",
				ErrNoDowngrade, next.Ref, p.Provenance.Type, next.Ref)
		}
		if OCIRepositoryOf(p.Ref) == nextRepo && prevVerified == nil {
			prevVerified = p
		}
	}
	if prevVerified == nil || sameUnsigned {
		return nil
	}
	if rule, err := EvaluatePluginTrustRule(tc, next.Ref); err == nil && rule.ExplicitAllowUnsigned {
		return nil
	}
	return fmt.Errorf("%w: plugin %s is unsigned, but pb.lock pins verified %s provenance for %s (run `pb dep update %s` or add an explicit allow-unsigned trust.plugins rule if intentional)",
		ErrNoDowngrade, next.Ref, prevVerified.Provenance.Type, prevVerified.Ref, next.Ref)
}
