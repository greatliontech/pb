package pbtest

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
)

// ProxyServer is a concurrency-safe TLS module proxy supporting live version
// publication, request recording, sidecar provenance artifacts, and fault injection.
type ProxyServer struct {
	srv *httptest.Server

	mu       sync.RWMutex
	byEsc    map[string][]*BuiltModule
	faults   map[string]int // "<escPath>:<endpoint>" or "*:<endpoint>" -> HTTP status code
	requests []string
}

// NewProxyServer starts a TLS module proxy pre-populated with specs and registers
// Cleanup on tb.
func NewProxyServer(tb T, specs ...ModuleSpec) *ProxyServer {
	markHelper(tb)
	p := &ProxyServer{
		byEsc:  make(map[string][]*BuiltModule),
		faults: make(map[string]int),
	}
	p.Publish(tb, specs...)
	p.srv = httptest.NewTLSServer(http.HandlerFunc(p.serveHTTP))
	tb.Cleanup(p.srv.Close)
	return p
}

// URL returns the base HTTPS URL of the proxy server.
func (p *ProxyServer) URL() string {
	return p.srv.URL
}

// Server returns the underlying *httptest.Server.
func (p *ProxyServer) Server() *httptest.Server {
	return p.srv
}

// ClientOptions returns hermetic *fetch.ClientOptions (`<url>,off`) trusting p's TLS certificate.
func (p *ProxyServer) ClientOptions(tb T) *fetch.ClientOptions {
	markHelper(tb)
	srcs, err := fetch.ParseProxyList(p.srv.URL + ",off")
	if err != nil {
		tb.Fatalf("pbtest.ProxyServer.ClientOptions: %v", err)
	}
	return &fetch.ClientOptions{
		ProxySources: srcs,
		HTTPClient:   p.srv.Client(),
	}
}

// Publish builds and adds (or replaces) one or more module versions in the live proxy catalog.
func (p *ProxyServer) Publish(tb T, specs ...ModuleSpec) {
	markHelper(tb)
	builtList := make([]*BuiltModule, 0, len(specs))
	escList := make([]string, 0, len(specs))
	for _, sp := range specs {
		b := BuildModule(tb, sp)
		esc, err := mod.EscapePath(sp.Path)
		if err != nil {
			tb.Fatalf("pbtest.ProxyServer.Publish: EscapePath(%q): %v", sp.Path, err)
		}
		builtList = append(builtList, b)
		escList = append(escList, esc)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	for i, b := range builtList {
		esc := escList[i]
		existing := p.byEsc[esc]
		replaced := false
		for j, cur := range existing {
			if mod.Compare(cur.ParsedVer, b.ParsedVer) == 0 {
				existing[j] = b
				replaced = true
				break
			}
		}
		if !replaced {
			existing = append(existing, b)
		}
		slices.SortFunc(existing, func(a, c *BuiltModule) int {
			return mod.Compare(a.ParsedVer, c.ParsedVer)
		})
		p.byEsc[esc] = existing
	}
}

// SetFault injects an HTTP error status code for `(modPath, endpoint)` where
// modPath may be `"*"` and endpoint is `"@latest"`, `"list"`, `"*"` or an exact
// `/@v/<rest>` suffix such as `"v1.0.0.zip"`.
func (p *ProxyServer) SetFault(modPath, endpoint string, statusCode int) {
	keyMod := "*"
	if modPath != "*" && modPath != "" {
		if esc, err := mod.EscapePath(modPath); err == nil {
			keyMod = esc
		} else {
			keyMod = modPath
		}
	}
	p.mu.Lock()
	p.faults[keyMod+":"+endpoint] = statusCode
	p.mu.Unlock()
}

// ClearFaults removes all injected HTTP faults.
func (p *ProxyServer) ClearFaults() {
	p.mu.Lock()
	clear(p.faults)
	p.mu.Unlock()
}

// Requests returns a snapshot of recorded request paths.
func (p *ProxyServer) Requests() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Clone(p.requests)
}

// ResetRequests clears recorded request paths.
func (p *ProxyServer) ResetRequests() {
	p.mu.Lock()
	p.requests = nil
	p.mu.Unlock()
}

func (p *ProxyServer) checkFaultLocked(escMod, endpoint string) (int, bool) {
	for _, k := range []string{
		escMod + ":" + endpoint,
		escMod + ":*",
		"*:" + endpoint,
		"*:*",
	} {
		if code, ok := p.faults[k]; ok {
			return code, true
		}
	}
	return 0, false
}

func (p *ProxyServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	reqPath := strings.TrimPrefix(r.URL.Path, "/")

	p.mu.Lock()
	p.requests = append(p.requests, r.URL.Path)

	if escMod, ok := strings.CutSuffix(reqPath, "/@latest"); ok {
		if code, fault := p.checkFaultLocked(escMod, "@latest"); fault {
			p.mu.Unlock()
			http.Error(w, http.StatusText(code), code)
			return
		}
		items := slices.Clone(p.byEsc[escMod])
		p.mu.Unlock()
		if len(items) == 0 {
			http.NotFound(w, r)
			return
		}
		// Prefer highest non-prerelease SemVer if present; otherwise highest version.
		chosen := items[len(items)-1]
		for i := len(items) - 1; i >= 0; i-- {
			if items[i].ParsedVer.Prerelease() == "" {
				chosen = items[i]
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(chosen.InfoBytes)
		return
	}

	if escMod, rest, ok := strings.Cut(reqPath, "/@v/"); ok {
		if code, fault := p.checkFaultLocked(escMod, rest); fault {
			p.mu.Unlock()
			http.Error(w, http.StatusText(code), code)
			return
		}
		items := slices.Clone(p.byEsc[escMod])
		p.mu.Unlock()
		if len(items) == 0 {
			http.NotFound(w, r)
			return
		}
		if rest == "list" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			for _, it := range items {
				_, _ = fmt.Fprintln(w, it.ParsedVer.String())
			}
			return
		}
		for _, it := range items {
			escVer, err := mod.EscapePath(it.ParsedVer.String())
			if err != nil {
				continue
			}
			switch rest {
			case escVer + ".info":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(it.InfoBytes)
				return
			case escVer + ".mod":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write(it.ModBytes)
				return
			case escVer + ".zip":
				w.Header().Set("Content-Type", "application/zip")
				_, _ = w.Write(it.ZipBytes)
				return
			case escVer + ".prov":
				if len(it.ProvBytes) == 0 {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(it.ProvBytes)
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	p.mu.Unlock()
	http.NotFound(w, r)
}

// NewProxyChain builds a *fetch.ClientOptions trusting every TLS certificate in
// servers in comma-separated fallback order (`404`/`410` falls through; `5xx`
// fails closed), terminating with `,off` (or `,direct` when allowDirect is true).
func NewProxyChain(tb T, allowDirect bool, servers ...*ProxyServer) *fetch.ClientOptions {
	markHelper(tb)
	pool := x509.NewCertPool()
	var expr strings.Builder
	for i, srv := range servers {
		if i > 0 {
			expr.WriteByte(',')
		}
		expr.WriteString(srv.URL())
		pool.AddCert(srv.Server().Certificate())
	}
	if expr.Len() > 0 {
		expr.WriteByte(',')
	}
	if allowDirect {
		expr.WriteString("direct")
	} else {
		expr.WriteString("off")
	}

	srcs, err := fetch.ParseProxyList(expr.String())
	if err != nil {
		tb.Fatalf("pbtest.NewProxyChain(%q): %v", expr.String(), err)
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}
	tb.Cleanup(tr.CloseIdleConnections)
	return &fetch.ClientOptions{
		ProxySources: srcs,
		HTTPClient:   &http.Client{Transport: tr},
	}
}
