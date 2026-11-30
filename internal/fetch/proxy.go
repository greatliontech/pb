package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/provenance"
)

const (
	maxProxyListBytes = 4 << 20
	maxProxyInfoBytes = 1 << 20
	maxProxyModBytes  = 4 << 20
	maxProxyProvBytes = 16 << 20
	maxProxyZipBytes  = mod.MaxArchiveSize + (16 << 20)
)

var errProxyNotFound = errors.New("module version not found on proxy (HTTP 404/410)")

// ProxyKind classifies one entry in a comma-separated `proxy` configuration (`REQ-mod-proxy-protocol`).
type ProxyKind uint8

const (
	ProxyDirect ProxyKind = iota + 1
	ProxyOff
	ProxyHTTPS
)

// ProxySource represents one parsed entry in `proxy` (`direct`, `off`, or `https://<host>[/<base>]`).
type ProxySource struct {
	Kind    ProxyKind
	BaseURL string
}

// ParseProxyList parses a comma-separated `proxy` setting (`REQ-mod-proxy-protocol`).
// Empty string defaults to `direct`.
func ParseProxyList(raw string) ([]ProxySource, error) {
	if strings.TrimSpace(raw) == "" {
		return []ProxySource{{Kind: ProxyDirect}}, nil
	}
	var out []ProxySource
	for item := range strings.SplitSeq(raw, ",") {
		tok := strings.TrimSpace(item)
		if tok == "" {
			continue
		}
		switch tok {
		case "direct":
			out = append(out, ProxySource{Kind: ProxyDirect})
		case "off":
			out = append(out, ProxySource{Kind: ProxyOff})
		default:
			u, err := url.Parse(tok)
			if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return nil, fmt.Errorf("invalid proxy entry %q: must be 'direct', 'off', or an https:// URL without credentials, query, or fragment", tok)
			}
			base := "https://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
			out = append(out, ProxySource{Kind: ProxyHTTPS, BaseURL: base})
		}
	}
	if len(out) == 0 {
		return nil, errors.New("proxy setting contains no valid entries")
	}
	return out, nil
}

// httpProxyOptions configures `HTTPProxyClient`.
type httpProxyOptions struct {
	HTTPClient *http.Client
	TLSConfig  *tls.Config
	Netrc      *HTTPSNetrc
}

// httpProxyClient speaks the stateless HTTP module proxy protocol (`REQ-mod-proxy-protocol`).
type httpProxyClient struct {
	baseURL string
	opts    httpProxyOptions
}

// newHTTPProxyClient creates a client for `baseURL` (`https://...`).
func newHTTPProxyClient(baseURL string, opts httpProxyOptions) *httpProxyClient {
	return &httpProxyClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		opts:    opts,
	}
}

func (p *httpProxyClient) get(ctx context.Context, suffix string, maxBytes int64) ([]byte, error) {
	fullURL := p.baseURL + "/" + suffix
	body, status, err := doBoundedHTTPSGet(ctx, fullURL, maxBytes, p.opts.HTTPClient, p.opts.TLSConfig, p.opts.Netrc)
	if err != nil {
		return nil, fmt.Errorf("proxy %s: %w", p.baseURL, err)
	}
	switch status {
	case http.StatusOK:
		return body, nil
	case http.StatusNotFound, http.StatusGone:
		return nil, errProxyNotFound
	default:
		return nil, fmt.Errorf("proxy %s returned HTTP %d for /%s", p.baseURL, status, suffix)
	}
}

// ListVersions fetches `<base>/<esc-path>/@v/list`.
func (p *httpProxyClient) ListVersions(ctx context.Context, modulePath string) ([]mod.Version, error) {
	escPath, err := mod.EscapePath(modulePath)
	if err != nil {
		return nil, err
	}
	body, err := p.get(ctx, escPath+"/@v/list", maxProxyListBytes)
	if err != nil {
		return nil, err
	}
	var out []mod.Version
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		v, err := mod.ParseVersion(line)
		if err != nil {
			return nil, fmt.Errorf("proxy %s/@v/list returned invalid version %q: %w", escPath, line, err)
		}
		if !seen[v.String()] {
			seen[v.String()] = true
			out = append(out, v)
		}
	}
	slices.SortFunc(out, mod.Compare)
	return out, nil
}

// Latest fetches `<base>/<esc-path>/@latest`.
func (p *httpProxyClient) Latest(ctx context.Context, modulePath string) (VersionInfo, error) {
	escPath, err := mod.EscapePath(modulePath)
	if err != nil {
		return VersionInfo{}, err
	}
	body, err := p.get(ctx, escPath+"/@latest", maxProxyInfoBytes)
	if err != nil {
		return VersionInfo{}, err
	}
	return parseVersionInfoJSON(body, "")
}

// proxyFetchRequest specifies one module version to fetch from a stateless HTTP proxy.
type proxyFetchRequest struct {
	ModulePath         string
	OriginalModulePath string
	Version            mod.Version
	KnownOrigin        *Origin // optional pre-resolved Origin (e.g. from `.git` segment or `?pb-get=1`)
	TrustConfig        *config.TrustConfig
	TrustedRoot        *provenance.TrustedRoot
}

// FetchModule fetches `.info`, `.mod`, `.zip`, and `.prov` from `p`, enforcing `.mod` byte-identity
// (or synthesized `module: <path>\n`), canonical archive `h1:` hashing, and offline provenance +
// Merkle tree-skeleton verification (`REQ-mod-proxy-protocol`).
func (p *httpProxyClient) FetchModule(ctx context.Context, req proxyFetchRequest) (*FetchedArtifact, error) {
	escPath, err := mod.EscapePath(req.ModulePath)
	if err != nil {
		return nil, err
	}
	escVer, err := mod.EscapePath(req.Version.String())
	if err != nil {
		return nil, err
	}
	prefix := escPath + "/@v/" + escVer

	infoRaw, err := p.get(ctx, prefix+".info", maxProxyInfoBytes)
	if err != nil {
		return nil, err
	}
	vInfo, err := parseVersionInfoJSON(infoRaw, req.Version.String())
	if err != nil {
		return nil, fmt.Errorf("proxy %s/%s.info: %w", p.baseURL, prefix, err)
	}

	modRaw, err := p.get(ctx, prefix+".mod", maxProxyModBytes)
	if err != nil {
		return nil, err
	}

	zipRaw, err := p.get(ctx, prefix+".zip", maxProxyZipBytes)
	if err != nil {
		return nil, err
	}

	h1Digest, _, zipModBytes, hasMod, err := mod.DigestZip(bytes.NewReader(zipRaw), int64(len(zipRaw)))
	if err != nil {
		return nil, fmt.Errorf("proxy %s/%s.zip: %w", p.baseURL, prefix, err)
	}

	normRoot := "."
	var deps map[string]string
	var modfileHash string

	if hasMod {
		if !bytes.Equal(modRaw, zipModBytes) {
			return nil, fmt.Errorf("proxy %s/%s.mod does not match archive pb.yaml byte-for-byte", p.baseURL, prefix)
		}
		ext, pErr := config.ParseExternalManifest(zipModBytes)
		if pErr != nil {
			return nil, fmt.Errorf("proxy %s/%s.mod: %w", p.baseURL, prefix, pErr)
		}
		if ext.Module != req.ModulePath && (req.OriginalModulePath == "" || ext.Module != req.OriginalModulePath) {
			return nil, fmt.Errorf("%w: proxy %s/%s.mod declares module %q, expected %q", config.ErrInvalidSchema, p.baseURL, prefix, ext.Module, req.ModulePath)
		}
		normRoot = ext.Root
		deps = ext.Deps
		sum := sha256.Sum256(zipModBytes)
		modfileHash = "sha256:" + hex.EncodeToString(sum[:])
	} else {
		wantSynth := []byte("module: " + req.ModulePath + "\n")
		altSynth := wantSynth
		if req.OriginalModulePath != "" {
			altSynth = []byte("module: " + req.OriginalModulePath + "\n")
		}
		if !bytes.Equal(modRaw, wantSynth) && !bytes.Equal(modRaw, altSynth) {
			return nil, fmt.Errorf("proxy %s/%s.mod for synthesized module must be canonical %q, got %q", p.baseURL, prefix, string(wantSynth), string(modRaw))
		}
		// Normalize cached .mod bytes to the fetched coordinate.
		modRaw = wantSynth
	}

	// Fetch optional `.prov`: 404/410 from the serving proxy means no detached provenance (`REQ-mod-proxy-protocol`).
	var provRaw []byte
	var evidence []gitEvidence
	provBody, provErr := p.get(ctx, prefix+".prov", maxProxyProvBytes)
	if provErr != nil {
		if !errors.Is(provErr, errProxyNotFound) {
			return nil, provErr
		}
	} else {
		provRaw = provBody
		evidence, err = parseProvenanceEnvelope(provRaw)
		if err != nil {
			return nil, fmt.Errorf("proxy %s/%s.prov: %w", p.baseURL, prefix, err)
		}
	}

	provRec, err := verifyProxyProvenance(ctx, req, normRoot, hasMod, evidence, zipRaw)
	if err != nil {
		return nil, err
	}

	return &FetchedArtifact{
		ModulePath:  req.ModulePath,
		Version:     req.Version,
		CommitTime:  vInfo.Time,
		ZipBytes:    zipRaw,
		Digest:      h1Digest,
		ModBytes:    modRaw,
		ModfileHash: modfileHash,
		HasModfile:  hasMod,
		Root:        normRoot,
		Deps:        deps,
		ProvBytes:   provRaw,
		Provenance:  provRec,
	}, nil
}

func verifyProxyProvenance(
	ctx context.Context,
	req proxyFetchRequest,
	normRoot string,
	hasMod bool,
	evidence []gitEvidence,
	zipRaw []byte,
) (config.ProvenanceRecord, error) {
	// Determine canonical origin & subpath when already known or derivable from `modulePath` + `treePath`.
	defaultOrigin := fallbackOriginFromModulePath(req.ModulePath)
	if req.KnownOrigin != nil {
		defaultOrigin = *req.KnownOrigin
	}

	if len(evidence) == 0 {
		rule, err := EvaluateModuleTrustRule(req.TrustConfig, req.ModulePath, defaultOrigin.CanonicalRepoURL)
		if err != nil {
			return config.ProvenanceRecord{}, err
		}
		return verifyGitProvenance(ctx, gitVerifySubject{
			ModulePath:       req.ModulePath,
			Version:          req.Version,
			CanonicalRepoURL: defaultOrigin.CanonicalRepoURL,
			ModuleSubpath:    defaultOrigin.Subpath,
			Root:             normRoot,
		}, nil, rule, req.TrustedRoot, bytes.NewReader(zipRaw), int64(len(zipRaw)))
	}

	// Evaluate each candidate evidence item existentially, deriving exact `(CanonicalRepoURL, Subpath)`
	// from `KnownOrigin` when set or algebraically from `(req.ModulePath, normRoot, len(ev.TreePath))`.
	var candidateErrs []error
	var sawRequireProvenance bool
	for i, ev := range evidence {
		orig, oErr := inferProxyEvidenceOrigin(req.ModulePath, normRoot, len(ev.TreePath), req.KnownOrigin)
		if oErr != nil {
			candidateErrs = append(candidateErrs, fmt.Errorf("evidence[%d]: %w", i, oErr))
			continue
		}
		rule, rErr := EvaluateModuleTrustRule(req.TrustConfig, req.ModulePath, orig.CanonicalRepoURL)
		if rErr != nil {
			return config.ProvenanceRecord{}, rErr
		}
		if rule.Posture == config.PostureRequireProvenance {
			sawRequireProvenance = true
		}
		expectedTag := ""
		if !req.Version.IsPseudo() {
			if orig.Subpath != "" && hasMod {
				expectedTag = orig.Subpath + "/" + req.Version.String()
			} else {
				expectedTag = req.Version.String()
			}
		}
		rec, vErr := verifyGitProvenance(ctx, gitVerifySubject{
			ModulePath:       req.ModulePath,
			Version:          req.Version,
			CanonicalRepoURL: orig.CanonicalRepoURL,
			ModuleSubpath:    orig.Subpath,
			Root:             normRoot,
			ExpectedTag:      expectedTag,
		}, []gitEvidence{ev}, EffectiveTrustRule{
			Posture:    config.PostureRequireProvenance,
			IssuerGlob: rule.IssuerGlob,
			SANGlob:    rule.SANGlob,
			Keys:       rule.Keys,
		}, req.TrustedRoot, bytes.NewReader(zipRaw), int64(len(zipRaw)))
		if vErr == nil {
			return rec, nil
		}
		candidateErrs = append(candidateErrs, fmt.Errorf("evidence[%d]: %w", i, vErr))
	}

	// Check whether the fallback policy requires provenance.
	fallbackRule, err := EvaluateModuleTrustRule(req.TrustConfig, req.ModulePath, defaultOrigin.CanonicalRepoURL)
	if err != nil {
		return config.ProvenanceRecord{}, err
	}
	if sawRequireProvenance || fallbackRule.Posture == config.PostureRequireProvenance {
		return config.ProvenanceRecord{}, fmt.Errorf("%w: %s@%s: no proxy provenance satisfied trust policy: %w", ErrProvenanceRejected, req.ModulePath, req.Version, errors.Join(candidateErrs...))
	}
	for _, ce := range candidateErrs {
		if errors.Is(ce, mod.ErrTreeMismatch) {
			return config.ProvenanceRecord{}, ce
		}
	}
	return config.ProvenanceRecord{Type: config.ProvNone}, nil
}

func fallbackOriginFromModulePath(modulePath string) Origin {
	host, rest, _ := strings.Cut(modulePath, "/")
	segs := strings.Split(rest, "/")
	for i, seg := range segs {
		if len(seg) > len(".git") && strings.HasSuffix(seg, ".git") {
			dialRepo := strings.Join(segs[:i+1], "/")
			cleanRepo := strings.TrimSuffix(dialRepo, ".git")
			return Origin{
				CanonicalRepoURL: "https://" + host + "/" + cleanRepo,
				HTTPSDialURL:     "https://" + host + "/" + dialRepo,
				Host:             host,
				RepoPath:         cleanRepo,
				DialRepoPath:     dialRepo,
				Subpath:          strings.Join(segs[i+1:], "/"),
			}
		}
	}
	if (host == "github.com" || host == "gitlab.com") && len(segs) >= 2 {
		repoPath := segs[0] + "/" + segs[1]
		return Origin{
			CanonicalRepoURL: "https://" + host + "/" + repoPath,
			HTTPSDialURL:     "https://" + host + "/" + repoPath,
			Host:             host,
			RepoPath:         repoPath,
			DialRepoPath:     repoPath,
			Subpath:          strings.Join(segs[2:], "/"),
		}
	}
	return Origin{
		CanonicalRepoURL: "https://" + modulePath,
		HTTPSDialURL:     "https://" + modulePath,
		Host:             host,
		RepoPath:         rest,
		DialRepoPath:     rest,
	}
}

func inferProxyEvidenceOrigin(modulePath, normRoot string, treePathLen int, known *Origin) (Origin, error) {
	if known != nil {
		return *known, nil
	}
	// Check explicit `.git` segment first.
	host, rest, _ := strings.Cut(modulePath, "/")
	segs := strings.Split(rest, "/")
	for _, seg := range segs {
		if len(seg) > len(".git") && strings.HasSuffix(seg, ".git") {
			o := fallbackOriginFromModulePath(modulePath)
			return o, nil
		}
	}
	rootSegs := 0
	if normRoot != "." {
		rootSegs = len(strings.Split(normRoot, "/"))
	}
	subSegs := treePathLen - rootSegs
	if subSegs < 0 || subSegs >= len(segs) {
		return Origin{}, fmt.Errorf("cannot map treePath of length %d (root %q) onto module path %q without origin discovery", treePathLen, normRoot, modulePath)
	}
	repoSegCount := len(segs) - subSegs
	repoPath := strings.Join(segs[:repoSegCount], "/")
	subpath := strings.Join(segs[repoSegCount:], "/")
	return Origin{
		CanonicalRepoURL: "https://" + host + "/" + repoPath,
		HTTPSDialURL:     "https://" + host + "/" + repoPath,
		Host:             host,
		RepoPath:         repoPath,
		DialRepoPath:     repoPath,
		Subpath:          subpath,
	}, nil
}

func parseVersionInfoJSON(raw []byte, expectedVer string) (VersionInfo, error) {
	var wire struct {
		Version string `json:"Version"`
		Time    string `json:"Time"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return VersionInfo{}, fmt.Errorf("invalid .info JSON: %w", err)
	}
	v, err := mod.ParseVersion(wire.Version)
	if err != nil {
		return VersionInfo{}, err
	}
	if expectedVer != "" && v.String() != expectedVer {
		return VersionInfo{}, fmt.Errorf(".info Version %q does not match requested %q", v, expectedVer)
	}
	var ts time.Time
	if wire.Time != "" {
		ts, err = time.Parse(time.RFC3339Nano, wire.Time)
		if err != nil {
			return VersionInfo{}, fmt.Errorf("invalid .info Time %q: %w", wire.Time, err)
		}
		ts = ts.UTC()
	}
	return VersionInfo{Version: v, RawVer: v.String(), Time: ts}, nil
}

// FormatVersionInfoJSON renders canonical `@v/<ver>.info` JSON bytes.
func FormatVersionInfoJSON(v mod.Version, commitTime time.Time) ([]byte, error) {
	b, err := json.Marshal(struct {
		Version string `json:"Version"`
		Time    string `json:"Time"`
	}{
		Version: v.String(),
		Time:    commitTime.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
