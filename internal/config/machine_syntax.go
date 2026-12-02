package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/greatliontech/glob"
)

// ProxyKind classifies one entry in a comma-separated `proxy` configuration (`REQ-mod-proxy-protocol`).
type ProxyKind uint8

// Supported ProxyKind values.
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

// PathMatcherList matches module paths against comma-separated `noproxy`
// path-prefix globs (`REQ-mod-private-transport`, `REQ-mod-proxy-protocol`).
type PathMatcherList struct {
	matchAll bool
	matchers []*glob.Pattern
}

// CompilePathMatchers compiles a comma-separated list of path-prefix globs.
func CompilePathMatchers(raw string) (PathMatcherList, error) {
	if strings.TrimSpace(raw) == "" {
		return PathMatcherList{}, nil
	}
	var out PathMatcherList
	for item := range strings.SplitSeq(raw, ",") {
		pat := strings.TrimSpace(item)
		if pat == "" {
			continue
		}
		if pat == "*" {
			out.matchAll = true
			continue
		}
		pat = strings.TrimSuffix(pat, "/")
		m, err := glob.Compile(pat)
		if err != nil {
			return PathMatcherList{}, fmt.Errorf("invalid path-prefix glob %q: %w", pat, err)
		}
		out.matchers = append(out.matchers, m)
	}
	if out.IsZero() {
		return PathMatcherList{}, errors.New("path-matcher setting contains no valid globs")
	}
	return out, nil
}

// IsZero reports whether `l` has zero configured patterns.
func (l PathMatcherList) IsZero() bool {
	return !l.matchAll && len(l.matchers) == 0
}

// Match reports whether `modulePath` (or any `/` segment prefix of `modulePath`,
// starting at the hostname) matches at least one configured pattern.
func (l PathMatcherList) Match(modulePath string) bool {
	if l.matchAll {
		return true
	}
	if len(l.matchers) == 0 || modulePath == "" {
		return false
	}
	for i := 0; i <= len(modulePath); i++ {
		if i < len(modulePath) && modulePath[i] != '/' {
			continue
		}
		prefix := modulePath[:i]
		for _, m := range l.matchers {
			if m.Match(prefix) {
				return true
			}
		}
	}
	return false
}

// SSHEndpoint holds an optional SSH user, host, and TCP port override parsed
// from a `<glob>[=[<user>@]<host>[:<port>]]` entry in `PBSSH` or `ssh:` (`REQ-mod-private-transport`).
type SSHEndpoint struct {
	User string // "" uses default "git"
	Host string // "" uses Origin.Host; IPv6 literals are stored unbracketed
	Port int    // 0 uses standard SSH port 22
}

// IsZero reports whether `e` carries no explicit user, host, or port override.
func (e SSHEndpoint) IsZero() bool {
	return e.User == "" && e.Host == "" && e.Port == 0
}

type sshMatcherEntry struct {
	matchAll   bool
	literalLen int
	matcher    *glob.Pattern
	endpoint   SSHEndpoint
}

// SSHMatcherList matches module paths against comma-separated `ssh` / `PBSSH`
// rules (`<glob>[=[<user>@]<host>[:<port>]]`), resolving the most specific
// matching rule (`REQ-mod-private-transport`).
type SSHMatcherList struct {
	entries []sshMatcherEntry
}

// IsZero reports whether `l` has zero configured rules.
func (l SSHMatcherList) IsZero() bool {
	return len(l.entries) == 0
}

// Match reports whether `modulePath` matches at least one configured `ssh` rule.
func (l SSHMatcherList) Match(modulePath string) bool {
	_, ok := l.Resolve(modulePath)
	return ok
}

// Resolve returns the winning `SSHEndpoint` override and `true` when `modulePath`
// matches at least one rule in `l`, ranking matches by longest first-matched
// module-path segment prefix, then longest literal glob prefix, then later rule index.
func (l SSHMatcherList) Resolve(modulePath string) (SSHEndpoint, bool) {
	if len(l.entries) == 0 || modulePath == "" {
		return SSHEndpoint{}, false
	}
	bestIdx := -1
	bestPrefixLen := -1
	bestLitLen := -1

	for idx, ent := range l.entries {
		var matchedLen int
		matched := false
		if ent.matchAll {
			matched = true
			matchedLen = 0
		} else {
			for i := 0; i <= len(modulePath); i++ {
				if i < len(modulePath) && modulePath[i] != '/' {
					continue
				}
				if ent.matcher.Match(modulePath[:i]) {
					matched = true
					matchedLen = i
					break
				}
			}
		}
		if !matched {
			continue
		}
		if matchedLen > bestPrefixLen ||
			(matchedLen == bestPrefixLen && ent.literalLen > bestLitLen) ||
			(matchedLen == bestPrefixLen && ent.literalLen == bestLitLen && idx > bestIdx) {
			bestIdx = idx
			bestPrefixLen = matchedLen
			bestLitLen = ent.literalLen
		}
	}
	if bestIdx < 0 {
		return SSHEndpoint{}, false
	}
	return l.entries[bestIdx].endpoint, true
}

// CompileSSHMatchers parses a comma-separated list of `<glob>[=[<user>@]<host>[:<port>]]`
// SSH routing rules (`REQ-mod-private-transport`).
func CompileSSHMatchers(raw string) (SSHMatcherList, error) {
	if strings.TrimSpace(raw) == "" {
		return SSHMatcherList{}, nil
	}
	var out SSHMatcherList
	for item := range strings.SplitSeq(raw, ",") {
		tok := strings.TrimSpace(item)
		if tok == "" {
			continue
		}
		patPart, epPart, hasEq := strings.Cut(tok, "=")
		pat := strings.TrimSpace(patPart)
		if pat == "" {
			return SSHMatcherList{}, fmt.Errorf("invalid ssh rule %q: empty module-path glob", tok)
		}
		var ep SSHEndpoint
		if hasEq {
			parsedEP, err := parseSSHEndpoint(strings.TrimSpace(epPart))
			if err != nil {
				return SSHMatcherList{}, fmt.Errorf("invalid ssh endpoint in %q: %w", tok, err)
			}
			ep = parsedEP
		}
		if pat == "*" {
			out.entries = append(out.entries, sshMatcherEntry{
				matchAll: true,
				endpoint: ep,
			})
			continue
		}
		pat = strings.TrimSuffix(pat, "/")
		m, err := glob.Compile(pat)
		if err != nil {
			return SSHMatcherList{}, fmt.Errorf("invalid ssh path-prefix glob %q: %w", pat, err)
		}
		out.entries = append(out.entries, sshMatcherEntry{
			literalLen: globLiteralPrefixLen(pat),
			matcher:    m,
			endpoint:   ep,
		})
	}
	if out.IsZero() {
		return SSHMatcherList{}, errors.New("ssh setting contains no valid rules")
	}
	return out, nil
}

func globLiteralPrefixLen(pat string) int {
	for i := 0; i < len(pat); i++ {
		switch pat[i] {
		case '*', '?', '[', '{', '\\':
			return i
		}
	}
	return len(pat)
}

func parseSSHEndpoint(raw string) (SSHEndpoint, error) {
	if raw == "" {
		return SSHEndpoint{}, errors.New("expected [<user>@]<host>[:<port>] after '='")
	}
	if strings.ContainsAny(raw, " \t\r\n\x00/?#\\") {
		return SSHEndpoint{}, fmt.Errorf("endpoint %q contains forbidden characters", raw)
	}
	var ep SSHEndpoint
	hostPort := raw
	if userPart, rest, hasAt := strings.Cut(raw, "@"); hasAt {
		if userPart == "" || strings.ContainsAny(userPart, "@:") || strings.HasPrefix(userPart, "-") {
			return SSHEndpoint{}, fmt.Errorf("invalid SSH user %q", userPart)
		}
		ep.User = userPart
		hostPort = rest
	}
	if hostPort == "" {
		return SSHEndpoint{}, errors.New("missing SSH host")
	}
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx <= 1 {
			return SSHEndpoint{}, fmt.Errorf("invalid bracketed IPv6 host in %q", raw)
		}
		ipv6Host := hostPort[1:closeIdx]
		if strings.HasPrefix(ipv6Host, "-") || net.ParseIP(ipv6Host) == nil {
			return SSHEndpoint{}, fmt.Errorf("invalid IPv6 literal %q", ipv6Host)
		}
		ep.Host = strings.ToLower(ipv6Host)
		tail := hostPort[closeIdx+1:]
		if tail != "" {
			if !strings.HasPrefix(tail, ":") {
				return SSHEndpoint{}, fmt.Errorf("unexpected trailing characters %q after IPv6 literal", tail)
			}
			port, err := parseStrictTCPPort(tail[1:])
			if err != nil {
				return SSHEndpoint{}, err
			}
			ep.Port = port
		}
		return ep, nil
	}

	if hostOnly, portStr, hasColon := strings.Cut(hostPort, ":"); hasColon {
		if strings.Contains(portStr, ":") {
			return SSHEndpoint{}, fmt.Errorf("IPv6 host in %q must be enclosed in brackets", raw)
		}
		if err := validateSSHHostname(hostOnly); err != nil {
			return SSHEndpoint{}, err
		}
		port, err := parseStrictTCPPort(portStr)
		if err != nil {
			return SSHEndpoint{}, err
		}
		ep.Host = strings.ToLower(hostOnly)
		ep.Port = port
		return ep, nil
	}

	if err := validateSSHHostname(hostPort); err != nil {
		return SSHEndpoint{}, err
	}
	ep.Host = strings.ToLower(hostPort)
	return ep, nil
}

func validateSSHHostname(h string) error {
	if h == "" || strings.HasPrefix(h, "-") || strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") {
		return fmt.Errorf("invalid SSH host %q", h)
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
			return fmt.Errorf("invalid character %q in SSH host %q", c, h)
		}
	}
	return nil
}

func parseStrictTCPPort(s string) (int, error) {
	if s == "" || len(s) > 5 || s[0] < '1' || s[0] > '9' {
		return 0, fmt.Errorf("invalid SSH port %q (want 1..65535)", s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("invalid SSH port %q (want 1..65535)", s)
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("invalid SSH port %q (want 1..65535)", s)
	}
	return n, nil
}
