package pbtest

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// OCIRegistry hosts an in-memory OCI Distribution v2 registry paired with a
// host-rewriting RoundTripper so arbitrary OCI plugin references (such as
// `ghcr.io/acme/protoc-gen-go:v1.0.0`) resolve hermetically without network I/O.
type OCIRegistry struct {
	srv       *httptest.Server
	host      string
	rewriteRT http.RoundTripper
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

// NewOCIRegistry starts an in-memory OCI registry pre-populated with multi-arch
// plugin index manifests for each ref in initialRefs.
func NewOCIRegistry(tb T, initialRefs ...string) *OCIRegistry {
	markHelper(tb)
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	tb.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	reg := &OCIRegistry{
		srv:  srv,
		host: host,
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

// Host returns `<ip>:<port>` of the local registry server.
func (r *OCIRegistry) Host() string {
	return r.host
}

// DirectTransport returns the underlying registry HTTP transport without host rewriting.
func (r *OCIRegistry) DirectTransport() http.RoundTripper {
	return r.srv.Client().Transport
}

// RewriteTransport returns an http.RoundTripper that redirects any registry host
// (such as `ghcr.io`) to this local in-memory OCIRegistry.
func (r *OCIRegistry) RewriteTransport() http.RoundTripper {
	return r.rewriteRT
}

// PublishPluginIndex pushes a valid OCI image index at refStr (`<registry>/<repo>:<tag>`)
// and returns the pushed index digest (`sha256:...`).
func (r *OCIRegistry) PublishPluginIndex(tb T, refStr string) string {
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
			tb.Fatalf("pbtest.OCIRegistry.PublishPluginIndex(%s): ConfigFile: %v", refStr, err)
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
		tb.Fatalf("pbtest.OCIRegistry.PublishPluginIndex: ParseReference(%q): %v", refStr, err)
	}
	if err := remote.WriteIndex(parsedRef, idx, remote.WithTransport(r.rewriteRT)); err != nil {
		tb.Fatalf("pbtest.OCIRegistry.PublishPluginIndex: WriteIndex(%q): %v", refStr, err)
	}
	dg, err := idx.Digest()
	if err != nil {
		tb.Fatalf("pbtest.OCIRegistry.PublishPluginIndex: Digest(%q): %v", refStr, err)
	}
	return dg.String()
}
