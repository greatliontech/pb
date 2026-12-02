// Package ocitest provides in-memory OCI Distribution v2 + OCI 1.1 referrers
// registries, provenance carrier attachment helpers, and host-bound / rewriting
// transports without importing internal/fetch.
package ocitest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/greatliontech/provenance"
)

// T is the minimal test lifecycle interface satisfied by *testing.T, *testing.B,
// testing.TB, *rapid.T, and pbtest.T.
type T interface {
	Cleanup(func())
	Context() context.Context
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
}

func markHelper(tb T) {
	if h, ok := tb.(interface{ Helper() }); ok {
		h.Helper()
	}
}

var (
	manifestPathRe  = regexp.MustCompile(`^/v2/(.+)/manifests/([^/]+)$`)
	referrersPathRe = regexp.MustCompile(`^/v2/(.+)/referrers/([^/]+)$`)
)

// ReferrersHandler wraps go-containerregistry/pkg/registry with OCI 1.1
// `/v2/<repo>/referrers/<digest>` indexing so Sigstore bundle referrers and
// `.sig` tag fallbacks run 100% in-process.
type ReferrersHandler struct {
	inner http.Handler
	mu    sync.Mutex
	bySub map[string][]v1.Descriptor
}

// NewReferrersHandler constructs a new in-memory OCI v2 + OCI 1.1 referrers HTTP handler.
func NewReferrersHandler() *ReferrersHandler {
	return &ReferrersHandler{
		inner: registry.New(registry.Logger(log.New(io.Discard, "", 0))),
		bySub: make(map[string][]v1.Descriptor),
	}
}

// ServeHTTP serves OCI Distribution requests and OCI 1.1 subject referrers queries.
func (r *ReferrersHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if m := referrersPathRe.FindStringSubmatch(req.URL.Path); m != nil && req.Method == http.MethodGet {
		key := m[1] + "@" + m[2]
		r.mu.Lock()
		list := slices.Clone(r.bySub[key])
		r.mu.Unlock()
		if list == nil {
			list = []v1.Descriptor{}
		}
		body, _ := json.Marshal(v1.IndexManifest{
			SchemaVersion: 2,
			MediaType:     types.OCIImageIndex,
			Manifests:     list,
		})
		w.Header().Set("Content-Type", string(types.OCIImageIndex))
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}

	m := manifestPathRe.FindStringSubmatch(req.URL.Path)
	if m == nil || req.Method != http.MethodPut {
		r.inner.ServeHTTP(w, req)
		return
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))

	var probe struct {
		ArtifactType string                     `json:"artifactType"`
		Config       struct{ MediaType string } `json:"config"`
		Subject      *struct{ Digest string }   `json:"subject"`
		Annotations  map[string]string          `json:"annotations"`
	}
	_ = json.Unmarshal(raw, &probe)
	if probe.Subject == nil || probe.Subject.Digest == "" {
		r.inner.ServeHTTP(w, req)
		return
	}

	sum := sha256.Sum256(raw)
	artType := probe.ArtifactType
	if artType == "" {
		artType = probe.Config.MediaType
	}
	desc := v1.Descriptor{
		MediaType:    types.MediaType(req.Header.Get("Content-Type")),
		Size:         int64(len(raw)),
		Digest:       v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(sum[:])},
		ArtifactType: artType,
		Annotations:  probe.Annotations,
	}
	w.Header().Set("OCI-Subject", probe.Subject.Digest)
	r.inner.ServeHTTP(w, req)

	key := m[1] + "@" + probe.Subject.Digest
	r.mu.Lock()
	r.bySub[key] = append(r.bySub[key], desc)
	r.mu.Unlock()
}

// HostBoundTransport dispatches requests matching host directly in-memory to an
// http.Handler without opening TCP sockets, with an optional offline toggle.
type HostBoundTransport struct {
	host    string
	handler http.Handler
	mu      sync.Mutex
	offline bool
}

// NewHostBoundTransport creates an in-process RoundTripper bound to host over handler.
func NewHostBoundTransport(host string, handler http.Handler) *HostBoundTransport {
	return &HostBoundTransport{host: host, handler: handler}
}

// SetOffline toggles simulated transport failure on subsequent RoundTrip calls.
func (t *HostBoundTransport) SetOffline(off bool) {
	t.mu.Lock()
	t.offline = off
	t.mu.Unlock()
}

// RoundTrip executes req in-memory against the bound registry handler unless offline mode is enabled.
func (t *HostBoundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	off := t.offline
	t.mu.Unlock()
	if off {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("simulated offline registry transport")
	}
	if req.URL.Host != t.host {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("unexpected outbound host %q (want %s)", req.URL.Host, t.host)
	}
	cloned := req.Clone(req.Context())
	if cloned.Body == nil {
		cloned.Body = http.NoBody
	} else {
		raw, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		cloned.Body = io.NopCloser(bytes.NewReader(raw))
		cloned.ContentLength = int64(len(raw))
	}
	rec := &bufferedResponseRecorder{hdr: make(http.Header), code: http.StatusOK}
	t.handler.ServeHTTP(rec, cloned)
	resp := rec.result()
	resp.Request = req
	return resp, nil
}

type bufferedResponseRecorder struct {
	hdr  http.Header
	body bytes.Buffer
	code int
}

func (r *bufferedResponseRecorder) Header() http.Header         { return r.hdr }
func (r *bufferedResponseRecorder) WriteHeader(statusCode int)  { r.code = statusCode }
func (r *bufferedResponseRecorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *bufferedResponseRecorder) result() *http.Response {
	raw := r.body.Bytes()
	return &http.Response{
		StatusCode:    r.code,
		Status:        fmt.Sprintf("%d %s", r.code, http.StatusText(r.code)),
		Header:        r.hdr.Clone(),
		Body:          io.NopCloser(bytes.NewReader(raw)),
		ContentLength: int64(len(raw)),
	}
}

type rewriteHostTransport struct {
	targetScheme string
	targetHost   string
	base         http.RoundTripper
}

func (rt *rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.targetScheme
	clone.URL.Host = rt.targetHost
	clone.Host = rt.targetHost
	return rt.base.RoundTrip(clone)
}

// Registry hosts an in-memory OCI Distribution v2 + OCI 1.1 referrers registry
// paired with direct and host-rewriting transports.
type Registry struct {
	handler   *ReferrersHandler
	srv       *httptest.Server
	host      string
	rewriteRT http.RoundTripper
}

// NewRegistry starts an in-memory OCI v2 + referrers registry pre-populated with
// multi-arch plugin index manifests for each ref in initialRefs.
func NewRegistry(tb T, initialRefs ...string) *Registry {
	markHelper(tb)
	handler := NewReferrersHandler()
	srv := httptest.NewServer(handler)
	tb.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	reg := &Registry{
		handler: handler,
		srv:     srv,
		host:    host,
		rewriteRT: &rewriteHostTransport{
			targetScheme: "http",
			targetHost:   host,
			base:         srv.Client().Transport,
		},
	}
	for _, ref := range initialRefs {
		reg.PublishPluginIndex(tb, ref)
	}
	return reg
}

// Handler returns the underlying OCI v2 + referrers HTTP handler.
func (r *Registry) Handler() http.Handler { return r.handler }

// Host returns `<ip>:<port>` of the local registry server.
func (r *Registry) Host() string { return r.host }

// DirectTransport returns the underlying registry HTTP transport without host rewriting.
func (r *Registry) DirectTransport() http.RoundTripper { return r.srv.Client().Transport }

// RewriteTransport returns an http.RoundTripper that redirects any registry host to r.
func (r *Registry) RewriteTransport() http.RoundTripper { return r.rewriteRT }

// HostTransport returns an in-process HostBoundTransport bound to host over r's handler.
func (r *Registry) HostTransport(host string) *HostBoundTransport {
	return NewHostBoundTransport(host, r.handler)
}

// PublishPluginIndex pushes a valid OCI image index at refStr (`<registry>/<repo>:<tag>`)
// and returns the pushed index digest (`sha256:...`).
func (r *Registry) PublishPluginIndex(tb T, refStr string) string {
	markHelper(tb)
	idx := mutate.IndexMediaType(empty.Index, "application/vnd.oci.image.index.v1+json")
	for _, plat := range []v1.Platform{
		{OS: "linux", Architecture: "amd64"},
		{OS: "linux", Architecture: "arm64"},
	} {
		p := plat
		imgCfg, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{
			OS:           p.OS,
			Architecture: p.Architecture,
			Config:       v1.Config{Entrypoint: []string{"/plugin"}},
		})
		if err != nil {
			tb.Fatalf("ocitest.Registry.PublishPluginIndex(%s): ConfigFile: %v", refStr, err)
		}
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add: imgCfg,
			Descriptor: v1.Descriptor{
				Platform: &p,
			},
		})
	}
	parsedRef, err := name.ParseReference(refStr, name.StrictValidation)
	if err != nil {
		tb.Fatalf("ocitest.Registry.PublishPluginIndex: ParseReference(%q): %v", refStr, err)
	}
	if err := remote.WriteIndex(parsedRef, idx, remote.WithTransport(r.rewriteRT)); err != nil {
		tb.Fatalf("ocitest.Registry.PublishPluginIndex: WriteIndex(%q): %v", refStr, err)
	}
	dg, err := idx.Digest()
	if err != nil {
		tb.Fatalf("ocitest.Registry.PublishPluginIndex: Digest(%q): %v", refStr, err)
	}
	return dg.String()
}

type rawOCIManifest struct {
	raw  []byte
	desc v1.Descriptor
}

func (m *rawOCIManifest) RawManifest() ([]byte, error)        { return m.raw, nil }
func (m *rawOCIManifest) MediaType() (types.MediaType, error) { return m.desc.MediaType, nil }
func (m *rawOCIManifest) Digest() (v1.Hash, error)            { return m.desc.Digest, nil }
func (m *rawOCIManifest) Size() (int64, error)                { return m.desc.Size, nil }

// AttachBundleReferrer attaches a Sigstore Bundle v0.3 OCI 1.1 referrer manifest
// to subjectDigest in repoStr via rt.
func AttachBundleReferrer(tb T, rt http.RoundTripper, repoStr string, subjectDigest v1.Hash, subjectSize int64, bundleJSON []byte) {
	markHelper(tb)
	repo, err := name.NewRepository(repoStr, name.StrictValidation)
	if err != nil {
		tb.Fatalf("ocitest.AttachBundleReferrer: NewRepository(%q): %v", repoStr, err)
	}
	const bundleMT = "application/vnd.dev.sigstore.bundle.v0.3+json"
	cfgLayer := static.NewLayer([]byte("{}"), types.OCIConfigJSON)
	cfgDig, _ := cfgLayer.Digest()
	cfgSz, _ := cfgLayer.Size()
	bLayer := static.NewLayer(bundleJSON, types.MediaType(bundleMT))
	bDig, _ := bLayer.Digest()
	bSz, _ := bLayer.Size()

	for _, lyr := range []v1.Layer{cfgLayer, bLayer} {
		if err := remote.WriteLayer(repo, lyr, remote.WithTransport(rt), remote.WithContext(context.Background())); err != nil {
			tb.Fatalf("ocitest.AttachBundleReferrer: WriteLayer: %v", err)
		}
	}
	anns := map[string]string{
		"dev.sigstore.bundle.predicateType": "https://sigstore.dev/cosign/sign/v1",
	}
	mf := &v1.Manifest{
		SchemaVersion: 2,
		MediaType:     types.OCIManifestSchema1,
		ArtifactType:  bundleMT,
		Config:        v1.Descriptor{MediaType: types.OCIConfigJSON, Size: cfgSz, Digest: cfgDig},
		Layers: []v1.Descriptor{{
			MediaType: types.MediaType(bundleMT),
			Size:      bSz,
			Digest:    bDig,
		}},
		Subject: &v1.Descriptor{
			MediaType: types.OCIImageIndex,
			Size:      subjectSize,
			Digest:    subjectDigest,
		},
		Annotations: anns,
	}
	raw, err := json.Marshal(mf)
	if err != nil {
		tb.Fatalf("ocitest.AttachBundleReferrer: Marshal: %v", err)
	}
	sum := sha256.Sum256(raw)
	h := v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(sum[:])}
	rm := &rawOCIManifest{
		raw:  raw,
		desc: v1.Descriptor{MediaType: types.OCIManifestSchema1, Size: int64(len(raw)), Digest: h},
	}
	if err := remote.Put(repo.Digest(h.String()), rm, remote.WithTransport(rt), remote.WithContext(context.Background())); err != nil {
		tb.Fatalf("ocitest.AttachBundleReferrer: Put: %v", err)
	}
}

// AttachSimpleSigningTag attaches a legacy cosign `<alg>-<hex>.sig` simple-signing
// manifest tag to subjectDigest in repoStr via rt.
func AttachSimpleSigningTag(tb T, rt http.RoundTripper, repoStr string, subjectDigest v1.Hash, envs ...provenance.SimpleSigningEnvelope) {
	markHelper(tb)
	repo, err := name.NewRepository(repoStr, name.StrictValidation)
	if err != nil {
		tb.Fatalf("ocitest.AttachSimpleSigningTag: NewRepository(%q): %v", repoStr, err)
	}
	const (
		cfgMT   = "application/vnd.dev.cosign.artifact.sig.v1+json"
		layerMT = "application/vnd.dev.cosign.simplesigning.v1+json"
	)
	cfgLayer := static.NewLayer([]byte("{}"), types.MediaType(cfgMT))
	cfgDig, _ := cfgLayer.Digest()
	cfgSz, _ := cfgLayer.Size()
	if err := remote.WriteLayer(repo, cfgLayer, remote.WithTransport(rt), remote.WithContext(context.Background())); err != nil {
		tb.Fatalf("ocitest.AttachSimpleSigningTag: WriteLayer(cfg): %v", err)
	}

	var descs []v1.Descriptor
	for _, e := range envs {
		lyr := static.NewLayer(e.Payload, types.MediaType(layerMT))
		ld, _ := lyr.Digest()
		lsz, _ := lyr.Size()
		if err := remote.WriteLayer(repo, lyr, remote.WithTransport(rt), remote.WithContext(context.Background())); err != nil {
			tb.Fatalf("ocitest.AttachSimpleSigningTag: WriteLayer(sig): %v", err)
		}
		anns := map[string]string{
			"dev.cosignproject.cosign/signature": e.Signature,
		}
		if e.Certificate != "" {
			anns["dev.sigstore.cosign/certificate"] = e.Certificate
		}
		if e.Chain != "" {
			anns["dev.sigstore.cosign/chain"] = e.Chain
		}
		if e.RekorBundle != "" {
			anns["dev.sigstore.cosign/bundle"] = e.RekorBundle
		}
		if e.RFC3161Timestamp != "" {
			anns["dev.sigstore.cosign/rfc3161timestamp"] = e.RFC3161Timestamp
		}
		descs = append(descs, v1.Descriptor{
			MediaType:   types.MediaType(layerMT),
			Size:        lsz,
			Digest:      ld,
			Annotations: anns,
		})
	}

	mf := &v1.Manifest{
		SchemaVersion: 2,
		MediaType:     types.OCIManifestSchema1,
		Config:        v1.Descriptor{MediaType: types.MediaType(cfgMT), Size: cfgSz, Digest: cfgDig},
		Layers:        descs,
	}
	raw, err := json.Marshal(mf)
	if err != nil {
		tb.Fatalf("ocitest.AttachSimpleSigningTag: Marshal: %v", err)
	}
	sum := sha256.Sum256(raw)
	h := v1.Hash{Algorithm: "sha256", Hex: hex.EncodeToString(sum[:])}
	rm := &rawOCIManifest{
		raw:  raw,
		desc: v1.Descriptor{MediaType: types.OCIManifestSchema1, Size: int64(len(raw)), Digest: h},
	}
	sigTag := repo.Tag(subjectDigest.Algorithm + "-" + subjectDigest.Hex + ".sig")
	if err := remote.Put(sigTag, rm, remote.WithTransport(rt), remote.WithContext(context.Background())); err != nil {
		tb.Fatalf("ocitest.AttachSimpleSigningTag: Put: %v", err)
	}
}
