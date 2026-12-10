package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	githost "github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/provenance"
)

// VersionInfo describes one resolved module version and its commit timestamp (`@v/<ver>.info` / `@latest`).
type VersionInfo struct {
	Version mod.Version `json:"-"`
	RawVer  string      `json:"Version"`
	Time    time.Time   `json:"Time"`
}

// FetchedArtifact holds the verified canonical archive, `.mod` bytes, `.info` metadata,
// optional `.prov` envelope bytes, and resulting `pb.lock` provenance record from either
// `DirectGitSource` or a stateless HTTP module proxy (`REQ-mod-proxy-protocol`).
type FetchedArtifact struct {
	ModulePath  string
	Version     mod.Version
	CommitTime  time.Time
	ZipBytes    []byte
	Digest      string // `h1:<base64-sha256>`
	ModBytes    []byte // `pb.yaml` bytes when HasModfile, else `"module: <ModulePath>\n"`
	ModfileHash string // `sha256:<hex>` when HasModfile, else `""`
	HasModfile  bool
	Root        string // `"."` or clean relative subdirectory
	Deps        map[string]string
	ProvBytes   []byte // canonical `.prov` envelope JSON when Evidence is non-empty
	Provenance  config.ProvenanceRecord
}

// DirectGitOptions configures `DirectGitSource` over `git-go`.
type DirectGitOptions struct {
	Netrc               *HTTPSNetrc
	EnableHostGitCreds  bool
	Getenv              func(string) string
	RootCAs             *x509.CertPool
	SSHCarrier          transport.Carrier
	SSHMatchers         SSHMatcherList
	HTTPSDialURLMapper  func(origin Origin) string // optional test hook mapping `https://<host>/<path>` to local TLS test server
	SSHDialHostOverride string                     // optional `host:port` override for local SSH test server
	CustomDial          func(ctx context.Context, origin Origin, useSSH bool) (transport.Peer, error)
}

// DirectGitSource fetches module metadata, tags, pseudo-versions, Merkle tree skeletons,
// and selective subtree blobs directly from Git origins via `git-go` (`REQ-mod-private-transport`, `REQ-mod-git-layouts`).
type DirectGitSource struct {
	opts DirectGitOptions
}

// NewDirectGitSource constructs a `DirectGitSource`.
func NewDirectGitSource(opts DirectGitOptions) *DirectGitSource {
	return &DirectGitSource{opts: opts}
}

type gitDialConfig struct {
	rootCAs            *x509.CertPool
	sshCarrier         transport.Carrier
	allowFile          bool
	useHTTPSCreds      bool
	enableHostGitCreds bool
	netrc              *HTTPSNetrc
	getenv             func(string) string
}

func dialGitTransport(ctx context.Context, rawAddr string, cfg gitDialConfig) (transport.Peer, error) {
	httpSettings := transport.DefaultHTTPClientSettings()
	httpSettings.UserAgent = "pb"
	httpSettings.RootCAs = cfg.rootCAs
	httpSettings.AllowCleartextCreds = false
	httpOpts := transport.DefaultHTTPCarrierOptions()
	httpOpts.StaticMode = transport.HTTPStaticDisabled
	httpOpts.FollowRedirects = transport.RedirectInitial

	httpCarrier, err := transport.NewHTTPCarrierFromSettings(httpSettings, httpOpts)
	if err != nil {
		return nil, err
	}
	entries := []transport.CarrierEntry{
		{Name: "https", Carrier: httpCarrier},
	}
	schemes := []string{"https", "ssh"}
	if cfg.allowFile {
		entries = append(entries, transport.CarrierEntry{
			Name:    "file",
			Carrier: gitdir.NewLocalCarrier(gitdir.DefaultLocalCarrierOptions()),
		})
		schemes = append(schemes, "file")
	}
	if cfg.sshCarrier != nil {
		entries = append(entries, transport.CarrierEntry{Name: "ssh", Carrier: cfg.sshCarrier})
	}

	dialOpts := transport.DefaultDialOptions()
	dialOpts.UserInitiated = true
	dialOpts.Format = object.FormatUnset
	dialOpts.Carriers = transport.NewCarrierSet(entries...)
	dialOpts.SchemePolicy = transport.AllowSchemes(schemes...)
	if cfg.useHTTPSCreds {
		if cfg.enableHostGitCreds {
			creds, cErr := buildHTTPSGitCredentialSources(ctx, cfg.netrc, cfg.getenv)
			if cErr != nil {
				return nil, cErr
			}
			dialOpts.Credentials = creds
		} else if credSrc := cfg.netrc.GitCredentialSource(); credSrc != nil {
			dialOpts.Credentials = []credential.Source{credSrc}
		}
	}
	return transport.Dial(ctx, rawAddr, dialOpts)
}

func (s *DirectGitSource) dialModule(ctx context.Context, modulePath string, origin Origin, fallbackUseSSH bool) (transport.Peer, error) {
	useSSH := fallbackUseSSH
	ep := origin.SSHEndpoint
	if modulePath != "" {
		if resolvedEP, ok := s.opts.SSHMatchers.Resolve(modulePath); ok {
			useSSH = true
			ep = resolvedEP
		}
	} else if useSSH && ep.IsZero() && origin.Host != "" && origin.RepoPath != "" {
		if resolvedEP, ok := s.opts.SSHMatchers.Resolve(origin.Host + "/" + origin.RepoPath); ok {
			ep = resolvedEP
		}
	}
	origin.SSHEndpoint = ep

	if s.opts.CustomDial != nil {
		return s.opts.CustomDial(ctx, origin, useSSH)
	}

	rawAddr := origin.HTTPSDialURL
	if useSSH {
		if s.opts.SSHCarrier == nil {
			return nil, fmt.Errorf("SSH routing matched %s, but no SSH carrier is configured", origin.CanonicalRepoURL)
		}
		rawAddr = origin.SSHDialURLWithEndpoint(ep, s.opts.SSHDialHostOverride)
	} else if s.opts.HTTPSDialURLMapper != nil {
		rawAddr = s.opts.HTTPSDialURLMapper(origin)
	}
	return dialGitTransport(ctx, rawAddr, gitDialConfig{
		rootCAs:            s.opts.RootCAs,
		sshCarrier:         s.opts.SSHCarrier,
		useHTTPSCreds:      !useSSH,
		enableHostGitCreds: s.opts.EnableHostGitCreds,
		netrc:              s.opts.Netrc,
		getenv:             s.opts.Getenv,
	})
}

// ProbeRepo checks whether `origin` answers `git-upload-pack` reference discovery (`REQ-mod-origin-discovery`).
func (s *DirectGitSource) ProbeRepo(ctx context.Context, origin Origin, useSSH bool) (bool, error) {
	peer, err := s.dialModule(ctx, "", origin, useSSH)
	if err != nil {
		return false, err
	}
	defer peer.Close()

	lopts := transport.DefaultListRefsOptions()
	lopts.RefPrefixes = []string{"HEAD", "refs/tags/", "refs/heads/"}
	res, err := peer.ListRefs(ctx, lopts)
	if err != nil {
		return false, err
	}
	return res.Recognition == transport.RecognitionPresent, nil
}

type resolvedTag struct {
	ver    mod.Version
	commit object.Commit
}

// collectValidOriginTags evaluates candidate SemVer tags at `origin` against the exact
// three-layout commit-tree rules (`REQ-mod-git-layouts`), fetching shallow `blob:none`
// commit+tree skeletons and filtering out non-commit (`blob`/`tree`) tag targets.
func collectValidOriginTags(
	ctx context.Context,
	peer transport.Peer,
	listRes *transport.ListResult,
	quar *transport.FetchQuarantine,
	origin Origin,
	alreadyFetched bool,
) ([]resolvedTag, error) {
	byName := make(map[string]transport.ServedRef, len(listRes.Refs))
	for _, r := range listRes.Refs {
		byName[r.Name.String()] = r
	}

	var candVers []mod.Version
	seenVer := make(map[string]bool)
	var wantIDs []object.ID
	seenWant := make(map[object.ID]bool)
	addWant := func(id object.ID) {
		if id.IsSet() && !seenWant[id] {
			seenWant[id] = true
			wantIDs = append(wantIDs, id)
		}
	}

	subPrefix := ""
	if origin.Subpath != "" {
		subPrefix = "refs/tags/" + origin.Subpath + "/"
	}

	for _, ref := range listRes.Refs {
		name := ref.Name.String()
		if subPrefix != "" {
			if rawVer, ok := strings.CutPrefix(name, subPrefix); ok && !strings.Contains(rawVer, "/") {
				if v, err := mod.ParseVersion(rawVer); err == nil && !v.IsPseudo() && !seenVer[v.String()] {
					seenVer[v.String()] = true
					candVers = append(candVers, v)
				}
			}
		}
		if rawVer, ok := strings.CutPrefix(name, "refs/tags/"); ok && !strings.Contains(rawVer, "/") {
			if v, err := mod.ParseVersion(rawVer); err == nil && !v.IsPseudo() && !seenVer[v.String()] {
				seenVer[v.String()] = true
				candVers = append(candVers, v)
			}
		}
	}
	slices.SortFunc(candVers, mod.Compare)
	if len(candVers) == 0 {
		return nil, nil
	}

	if !alreadyFetched {
		for _, v := range candVers {
			if subPrefix != "" {
				if sr, ok := byName[subPrefix+v.String()]; ok {
					addWant(sr.ID)
				}
			}
			if rr, ok := byName["refs/tags/"+v.String()]; ok {
				addWant(rr.ID)
			}
		}
		if len(wantIDs) > 0 {
			if err := FetchSkeleton(ctx, peer, listRes, quar, wantIDs, true); err != nil {
				return nil, err
			}
		}
	}

	out := make([]resolvedTag, 0, len(candVers))
	for _, v := range candVers {
		c, _, _, err := evaluateReleaseTagLayout(ctx, quar.UnionView(), origin, v, byName)
		if err != nil {
			if errors.Is(err, ErrVersionNotFound) {
				continue
			}
			return nil, err
		}
		out = append(out, resolvedTag{ver: v, commit: c})
	}
	return out, nil
}

// ListVersions returns all valid SemVer release/prerelease versions for `(modulePath, origin)` sorted ascending (`@v/list`).
func (s *DirectGitSource) ListVersions(ctx context.Context, modulePath string, origin Origin) ([]mod.Version, error) {
	peer, err := s.dialModule(ctx, modulePath, origin, false)
	if err != nil {
		return nil, err
	}
	defer peer.Close()

	lopts := transport.DefaultListRefsOptions()
	lopts.RefPrefixes = []string{"refs/tags/", "HEAD"}
	res, err := peer.ListRefs(ctx, lopts)
	if err != nil {
		return nil, err
	}
	if res.Recognition != transport.RecognitionPresent {
		return nil, fmt.Errorf("%w: %s", ErrOriginNotFound, origin.CanonicalRepoURL)
	}

	quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format: res.Format,
	})
	if err != nil {
		return nil, err
	}
	defer quar.Discard()

	tags, err := collectValidOriginTags(ctx, peer, &res, quar, origin, false)
	if err != nil {
		return nil, err
	}
	versions := make([]mod.Version, len(tags))
	for i, rt := range tags {
		versions[i] = rt.ver
	}
	return versions, nil
}

// Latest resolves `@latest` for `(modulePath, origin)`: highest release tag, else highest prerelease tag,
// else canonical pseudo-version of `HEAD` (`REQ-mod-git-layouts`, `REQ-mod-pseudo-versions`).
func (s *DirectGitSource) Latest(ctx context.Context, modulePath string, origin Origin) (VersionInfo, error) {
	peer, err := s.dialModule(ctx, modulePath, origin, false)
	if err != nil {
		return VersionInfo{}, err
	}
	defer peer.Close()

	lopts := transport.DefaultListRefsOptions()
	lopts.RefPrefixes = []string{"refs/tags/", "refs/heads/", "HEAD"}
	res, err := peer.ListRefs(ctx, lopts)
	if err != nil {
		return VersionInfo{}, err
	}
	if res.Recognition != transport.RecognitionPresent {
		return VersionInfo{}, fmt.Errorf("%w: %s", ErrOriginNotFound, origin.CanonicalRepoURL)
	}

	quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format: res.Format,
	})
	if err != nil {
		return VersionInfo{}, err
	}
	defer quar.Discard()

	tags, err := collectValidOriginTags(ctx, peer, &res, quar, origin, false)
	if err != nil {
		return VersionInfo{}, err
	}
	var bestRel, bestPre *resolvedTag
	for i := range tags {
		rt := &tags[i]
		if rt.ver.Prerelease() == "" {
			if bestRel == nil || mod.Compare(rt.ver, bestRel.ver) > 0 {
				bestRel = rt
			}
		} else if bestPre == nil || mod.Compare(rt.ver, bestPre.ver) > 0 {
			bestPre = rt
		}
	}
	chosen := bestRel
	if chosen == nil {
		chosen = bestPre
	}
	if chosen != nil {
		committer, err := chosen.commit.Committer(ctx)
		if err != nil {
			return VersionInfo{}, err
		}
		return VersionInfo{Version: chosen.ver, RawVer: chosen.ver.String(), Time: committer.When.Time().UTC()}, nil
	}

	// No valid release/prerelease tags for `(modulePath, origin)`: synthesize pseudo-version for `HEAD`.
	var headID object.ID
	for _, ref := range res.Refs {
		if ref.Name.String() == "HEAD" && !ref.Unborn && ref.ID.IsSet() {
			headID = ref.ID
			break
		}
	}
	if !headID.IsSet() {
		return VersionInfo{}, fmt.Errorf("%w: repository %s has neither tags nor HEAD", ErrVersionNotFound, origin.CanonicalRepoURL)
	}
	if err := FetchSkeleton(ctx, peer, &res, quar, []object.ID{headID}, true); err != nil {
		return VersionInfo{}, err
	}
	commitObj, _, err := peelToCommit(ctx, quar.UnionView(), headID)
	if err != nil {
		return VersionInfo{}, err
	}
	if origin.Subpath != "" {
		hasSubpath, _, sErr := inspectSubpathAtCommit(ctx, quar.UnionView(), commitObj, origin.Subpath)
		if sErr != nil {
			return VersionInfo{}, sErr
		}
		if !hasSubpath {
			return VersionInfo{}, fmt.Errorf("%w: subpath %q absent at HEAD of %s", ErrVersionNotFound, origin.Subpath, origin.CanonicalRepoURL)
		}
	}
	committer, err := commitObj.Committer(ctx)
	if err != nil {
		return VersionInfo{}, err
	}
	t := committer.When.Time().UTC()
	pv, err := mod.PseudoVersion(nil, t, commitObj.ID().String())
	if err != nil {
		return VersionInfo{}, err
	}
	return VersionInfo{Version: pv, RawVer: pv.String(), Time: t}, nil
}

// ResolveRevision resolves a branch name (`main`), tag, or commit hash prefix (`abcdef123456`)
// on `origin` into its canonical SemVer release or ancestor-anchored pseudo-version (`REQ-mod-pseudo-versions`).
func (s *DirectGitSource) ResolveRevision(ctx context.Context, modulePath string, origin Origin, rev string) (VersionInfo, error) {
	rev = strings.TrimSpace(rev)
	if rev == "" || rev == "latest" {
		return s.Latest(ctx, modulePath, origin)
	}
	if v, err := mod.ParseVersion(rev); err == nil {
		return VersionInfo{Version: v, RawVer: v.String()}, nil
	}

	peer, err := s.dialModule(ctx, modulePath, origin, false)
	if err != nil {
		return VersionInfo{}, err
	}
	defer func() { _ = peer.Close() }()

	lopts := transport.DefaultListRefsOptions()
	lopts.RefPrefixes = []string{"refs/tags/", "refs/heads/", "HEAD"}
	explicitFullRef := strings.HasPrefix(rev, "refs/")
	if explicitFullRef && !strings.HasPrefix(rev, "refs/tags/") && !strings.HasPrefix(rev, "refs/heads/") {
		lopts.RefPrefixes = append(lopts.RefPrefixes, rev)
	}
	res, err := peer.ListRefs(ctx, lopts)
	if err != nil {
		return VersionInfo{}, err
	}
	if res.Recognition != transport.RecognitionPresent {
		return VersionInfo{}, fmt.Errorf("%w: %s", ErrOriginNotFound, origin.CanonicalRepoURL)
	}

	quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format: res.Format,
	})
	if err != nil {
		return VersionInfo{}, err
	}
	defer quar.Discard()

	var wants []object.ID
	seenWants := make(map[object.ID]bool)
	var exactRefID, headRefID, tagRefID object.ID
	for _, r := range res.Refs {
		if r.Unborn || !r.ID.IsSet() {
			continue
		}
		name := r.Name.String()
		allowed := name == "HEAD" || strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/") || (explicitFullRef && name == rev)
		if !allowed {
			continue
		}
		if !seenWants[r.ID] {
			seenWants[r.ID] = true
			wants = append(wants, r.ID)
		}
		if name == rev {
			exactRefID = r.ID
		} else if !explicitFullRef && rev != "HEAD" {
			switch name {
			case "refs/heads/" + rev:
				headRefID = r.ID
			case "refs/tags/" + rev:
				tagRefID = r.ID
			}
		}
	}
	if len(wants) == 0 {
		return VersionInfo{}, fmt.Errorf("%w: empty repository %s", ErrVersionNotFound, origin.CanonicalRepoURL)
	}
	if err := FetchSkeleton(ctx, peer, &res, quar, wants, false); err != nil {
		return VersionInfo{}, err
	}

	var commitObj object.Commit
	switch {
	case exactRefID.IsSet():
		commitObj, _, err = peelToCommit(ctx, quar.UnionView(), exactRefID)
		if err != nil {
			return VersionInfo{}, err
		}
	case headRefID.IsSet() && tagRefID.IsSet():
		headCommit, _, hErr := peelToCommit(ctx, quar.UnionView(), headRefID)
		if hErr != nil {
			return VersionInfo{}, hErr
		}
		tagCommit, _, tErr := peelToCommit(ctx, quar.UnionView(), tagRefID)
		if tErr != nil {
			return VersionInfo{}, tErr
		}
		if headCommit.ID() != tagCommit.ID() {
			return VersionInfo{}, fmt.Errorf("%w: revision %q matches both refs/heads/%s (%s) and refs/tags/%s (%s) in %s (specify the full ref name)",
				ErrAmbiguousRevision, rev, rev, headCommit.ID(), rev, tagCommit.ID(), origin.CanonicalRepoURL)
		}
		commitObj = tagCommit
	case tagRefID.IsSet():
		commitObj, _, err = peelToCommit(ctx, quar.UnionView(), tagRefID)
		if err != nil {
			return VersionInfo{}, err
		}
	case headRefID.IsSet():
		commitObj, _, err = peelToCommit(ctx, quar.UnionView(), headRefID)
		if err != nil {
			return VersionInfo{}, err
		}
	default:
		resolvedID, rErr := object.ResolvePrefixKind(ctx, quar.UnionView(), strings.ToLower(rev), object.KindCommit)
		if rErr != nil {
			return VersionInfo{}, fmt.Errorf("%w: revision %q not found in %s: %v", ErrVersionNotFound, rev, origin.CanonicalRepoURL, rErr)
		}
		commitObj, _, err = peelToCommit(ctx, quar.UnionView(), resolvedID)
		if err != nil {
			return VersionInfo{}, err
		}
	}

	tagNamespace := ""
	if origin.Subpath != "" {
		hasSubpath, hasManifest, sErr := inspectSubpathAtCommit(ctx, quar.UnionView(), commitObj, origin.Subpath)
		if sErr != nil {
			return VersionInfo{}, sErr
		}
		if !hasSubpath {
			return VersionInfo{}, fmt.Errorf("%w: subpath %q absent at %s", ErrVersionNotFound, origin.Subpath, commitObj.ID())
		}
		if hasManifest {
			tagNamespace = origin.Subpath + "/"
		}
	}

	ancestors, err := collectAncestorCommitIDs(ctx, quar.UnionView(), commitObj)
	if err != nil {
		return VersionInfo{}, err
	}

	byName := make(map[string]transport.ServedRef, len(res.Refs))
	for _, r := range res.Refs {
		byName[r.Name.String()] = r
	}

	var exactRelease *mod.Version
	var highestAncestor *mod.Version
	wantPrefix := "refs/tags/" + tagNamespace
	for _, ref := range res.Refs {
		rawVer, hasPrefix := strings.CutPrefix(ref.Name.String(), wantPrefix)
		if !hasPrefix || strings.Contains(rawVer, "/") {
			continue
		}
		tv, vErr := mod.ParseVersion(rawVer)
		if vErr != nil || tv.IsPseudo() {
			continue
		}
		c, _, resolvedTagName, lErr := evaluateReleaseTagLayout(ctx, quar.UnionView(), origin, tv, byName)
		if lErr != nil {
			if errors.Is(lErr, ErrVersionNotFound) {
				continue
			}
			return VersionInfo{}, lErr
		}
		if resolvedTagName != tagNamespace+tv.String() {
			continue
		}
		if c.ID() == commitObj.ID() {
			if exactRelease == nil || mod.Compare(tv, *exactRelease) > 0 {
				cp := tv
				exactRelease = &cp
			}
		}
		if ancestors[c.ID()] {
			if highestAncestor == nil || mod.Compare(tv, *highestAncestor) > 0 {
				cp := tv
				highestAncestor = &cp
			}
		}
	}

	committer, err := commitObj.Committer(ctx)
	if err != nil {
		return VersionInfo{}, err
	}
	t := committer.When.Time().UTC()
	if exactRelease != nil {
		return VersionInfo{Version: *exactRelease, RawVer: exactRelease.String(), Time: t}, nil
	}
	pv, err := mod.PseudoVersion(highestAncestor, t, commitObj.ID().String())
	if err != nil {
		return VersionInfo{}, err
	}
	return VersionInfo{Version: pv, RawVer: pv.String(), Time: t}, nil
}

// DirectFetchRequest specifies one module version to fetch directly from a Git origin.
type DirectFetchRequest struct {
	ModulePath         string // source module path being fetched
	OriginalModulePath string // optional replaced module path allowed in pb.yaml (`REQ-mod-replacements`)
	Version            mod.Version
	Origin             Origin
	TrustRule          EffectiveTrustRule
	TrustedRoot        *provenance.TrustedRoot
}

// FetchModule executes `git-go`'s two-round selective quarantine fetch (`blob:none` skeleton ->
// layout/pseudo-version/signature checks -> subtree blobs only -> canonical archive + tree binding).
func (s *DirectGitSource) FetchModule(ctx context.Context, req DirectFetchRequest) (*FetchedArtifact, error) {
	if err := validateTrustPosture(req.TrustRule.Posture); err != nil {
		return nil, err
	}
	peer, err := s.dialModule(ctx, req.ModulePath, req.Origin, false)
	if err != nil {
		return nil, err
	}
	defer peer.Close()

	lopts := transport.DefaultListRefsOptions()
	lopts.RefPrefixes = []string{"refs/tags/", "refs/heads/", "HEAD"}
	listRes, err := peer.ListRefs(ctx, lopts)
	if err != nil {
		return nil, err
	}
	if listRes.Recognition != transport.RecognitionPresent {
		return nil, fmt.Errorf("%w: %s", ErrOriginNotFound, req.Origin.CanonicalRepoURL)
	}

	modFmt := mod.ObjectSHA1
	if listRes.Format == object.SHA256 {
		modFmt = mod.ObjectSHA256
	}

	quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format: listRes.Format,
	})
	if err != nil {
		return nil, err
	}
	defer quar.Discard()

	var commitObj object.Commit
	var tagObj object.Tag
	var expectedTag string

	if !req.Version.IsPseudo() {
		commitObj, tagObj, expectedTag, err = resolveReleaseCommit(ctx, peer, &listRes, quar, req.Origin, req.Version)
		if err != nil {
			return nil, err
		}
	} else {
		commitObj, err = resolvePseudoCommit(ctx, peer, &listRes, quar, req.Origin, req.Version)
		if err != nil {
			return nil, err
		}
	}

	committer, err := commitObj.Committer(ctx)
	if err != nil {
		return nil, err
	}
	commitTime := committer.When.Time().UTC()

	rootTree, err := commitObj.Tree(ctx)
	if err != nil {
		return nil, err
	}

	// Walk from <repo_root> to <module_dir> (`req.Origin.Subpath`).
	modDirTree := rootTree
	if req.Origin.Subpath != "" {
		modDirTree, err = lookupSubtree(ctx, quar.UnionView(), rootTree, req.Origin.Subpath)
		if err != nil {
			return nil, fmt.Errorf("%w: subpath %q absent at %s@%s: %v", ErrVersionNotFound, req.Origin.Subpath, req.ModulePath, req.Version, err)
		}
	}

	// Inspect `<module_dir>/pb.yaml` (if present) to determine `root` and `deps`.
	var hasModfile bool
	var modBytes []byte
	normRoot := "."
	var deps map[string]string
	var pbBlobEntry object.Entry

	entry, findErr := modDirTree.Entry(ctx, config.ManifestFileName)
	if findErr != nil && !errors.Is(findErr, object.ErrMissingField) {
		return nil, findErr
	}
	if findErr == nil {
		if entry.Mode() != object.ModeRegular && entry.Mode() != object.ModeExecutable {
			return nil, fmt.Errorf("%s at %s@%s must be a regular file, got mode %s", config.ManifestFileName, req.ModulePath, req.Version, entry.Mode().OctalText())
		}
		pbBlobEntry = entry
		if err := FetchBlobs(ctx, peer, &listRes, quar, []object.ID{entry.TargetID()}); err != nil {
			return nil, err
		}
		pbObj, err := quar.UnionView().Object(ctx, entry.TargetID())
		if err != nil {
			return nil, err
		}
		modBytes, err = object.ReadAll(ctx, pbObj)
		if err != nil {
			return nil, err
		}
		ext, err := config.ParseExternalManifest(modBytes)
		if err != nil {
			return nil, fmt.Errorf("%s@%s: %w", req.ModulePath, req.Version, err)
		}
		if ext.Module != req.ModulePath && (req.OriginalModulePath == "" || ext.Module != req.OriginalModulePath) {
			return nil, fmt.Errorf("%w: %s@%s declares module %q, expected %q", config.ErrInvalidSchema, req.ModulePath, req.Version, ext.Module, req.ModulePath)
		}
		hasModfile = true
		normRoot = ext.Root
		deps = ext.Deps
	}

	// Collect `treePath` raw bytes from `<repo_root>` down to parent of `<module_dir>/<normRoot>`,
	// and locate `includeTree` (`<module_dir>/<normRoot>`).
	segs, err := mod.AncestorSegments(req.Origin.Subpath, normRoot)
	if err != nil {
		return nil, err
	}
	treePath := make([][]byte, 0, len(segs))
	includeTree := rootTree
	for _, seg := range segs {
		rawTree, rErr := object.ReadAll(ctx, includeTree)
		if rErr != nil {
			return nil, rErr
		}
		treePath = append(treePath, rawTree)
		childEntry, eErr := includeTree.Entry(ctx, seg)
		if eErr != nil || childEntry.Mode() != object.ModeDir {
			return nil, fmt.Errorf("directory %q (mode 040000) not found in commit %s", seg, commitObj.ID())
		}
		nextObj, oErr := quar.UnionView().Object(ctx, childEntry.TargetID())
		if oErr != nil {
			return nil, oErr
		}
		nextTree, ok := nextObj.(object.Tree)
		if !ok {
			return nil, fmt.Errorf("entry %q is not a tree object", seg)
		}
		includeTree = nextTree
	}

	// Build candidate GitEvidence from raw tag/commit bytes BEFORE downloading subtree blobs!
	rawCommitBytes, err := object.ReadAll(ctx, commitObj)
	if err != nil {
		return nil, err
	}
	var evidence []gitEvidence
	if tagObj != nil {
		rawTagBytes, tErr := object.ReadAll(ctx, tagObj)
		if tErr != nil {
			return nil, tErr
		}
		if hasCandidateTagSignature(rawTagBytes) {
			evidence = append(evidence, gitEvidence{
				Type:         EvidenceGitSignedTag,
				ObjectFormat: modFmt,
				Tag:          rawTagBytes,
				Commit:       rawCommitBytes,
				TreePath:     treePath,
			})
		}
	}
	if hasCandidateCommitSignature(listRes.Format, rawCommitBytes) {
		evidence = append(evidence, gitEvidence{
			Type:         EvidenceGitSignedCommit,
			ObjectFormat: modFmt,
			Commit:       rawCommitBytes,
			TreePath:     treePath,
		})
	}

	// Pre-flight cryptographic provenance check BEFORE Round 2 blob fetch when provenance is required!
	if req.TrustRule.Posture == config.PostureRequireProvenance {
		if len(evidence) == 0 {
			return nil, fmt.Errorf("%w: %s@%s has no signed tag or signed commit at origin %s", ErrProvenanceRejected, req.ModulePath, req.Version, req.Origin.CanonicalRepoURL)
		}
		pol, _, pErr := req.TrustRule.toProvenancePolicy(req.TrustedRoot)
		if pErr != nil {
			return nil, pErr
		}
		pFmt := provenance.SHA1
		if modFmt == mod.ObjectSHA256 {
			pFmt = provenance.SHA256
		}
		preOK := false
		var preErrs []error
		for _, ev := range evidence {
			obj := provenance.Object{Kind: provenance.Commit, Format: pFmt, Raw: ev.Commit}
			if ev.Type == EvidenceGitSignedTag {
				if expectedTag == "" {
					preErrs = append(preErrs, errors.New("git-signed-tag invalid for pseudo-version"))
					continue
				}
				_, targetID, targetKind, tagName, tErr := parseVerifiedRawTagHeaders(ctx, listRes.Format, ev.Tag)
				if tErr != nil {
					preErrs = append(preErrs, tErr)
					continue
				}
				if targetKind != object.KindCommit || tagName != expectedTag || targetID != commitObj.ID() {
					preErrs = append(preErrs, fmt.Errorf("signed tag header mismatch (%s %s -> %s)", targetKind, tagName, targetID))
					continue
				}
				obj = provenance.Object{Kind: provenance.Tag, Format: pFmt, Raw: ev.Tag}
			}
			if _, vErr := provenance.VerifyObject(ctx, obj, pol); vErr == nil {
				preOK = true
				break
			} else {
				preErrs = append(preErrs, vErr)
			}
		}
		if !preOK {
			return nil, fmt.Errorf("%w: %s@%s failed cryptographic provenance preflight before blob fetch: %w", ErrProvenanceRejected, req.ModulePath, req.Version, errors.Join(preErrs...))
		}
	}

	// Round 2: enumerate ONLY the blob IDs inside `includeTree` and fetch missing blobs selectively!
	type pendingItem struct {
		archPath string
		kind     mod.EntryKind
		exec     bool
		id       object.ID
	}
	var items []pendingItem
	var wantBlobs []object.ID
	seenBlobs := make(map[object.ID]bool)
	if hasModfile {
		seenBlobs[pbBlobEntry.TargetID()] = true
	}

	var walkSubtree func(prefix string, tr object.Tree) error
	walkSubtree = func(prefix string, tr object.Tree) error {
		entries, err := tr.Entries(ctx)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			if normRoot == "." && prefix == "" && hasModfile && ent.Name() == config.ManifestFileName {
				continue
			}
			relPath := ent.Name()
			if prefix != "" {
				relPath = prefix + "/" + ent.Name()
			}
			archPath := relPath
			if normRoot != "." {
				archPath = normRoot + "/" + relPath
			}
			switch ent.Mode() {
			case object.ModeDir:
				subObj, err := quar.UnionView().Object(ctx, ent.TargetID())
				if err != nil {
					return err
				}
				subTree, ok := subObj.(object.Tree)
				if !ok {
					return fmt.Errorf("expected tree for %s", archPath)
				}
				if err := walkSubtree(relPath, subTree); err != nil {
					return err
				}
			case object.ModeRegular, object.ModeDeprecatedGroupWritable:
				items = append(items, pendingItem{archPath: archPath, kind: mod.KindFile, exec: false, id: ent.TargetID()})
				if !seenBlobs[ent.TargetID()] {
					seenBlobs[ent.TargetID()] = true
					wantBlobs = append(wantBlobs, ent.TargetID())
				}
			case object.ModeExecutable:
				items = append(items, pendingItem{archPath: archPath, kind: mod.KindFile, exec: true, id: ent.TargetID()})
				if !seenBlobs[ent.TargetID()] {
					seenBlobs[ent.TargetID()] = true
					wantBlobs = append(wantBlobs, ent.TargetID())
				}
			case object.ModeSymlink:
				items = append(items, pendingItem{archPath: archPath, kind: mod.KindSymlink, id: ent.TargetID()})
				if !seenBlobs[ent.TargetID()] {
					seenBlobs[ent.TargetID()] = true
					wantBlobs = append(wantBlobs, ent.TargetID())
				}
			case object.ModeGitlink:
				items = append(items, pendingItem{archPath: archPath, kind: mod.KindSubmodule, id: ent.TargetID()})
			}
		}
		return nil
	}
	if err := walkSubtree("", includeTree); err != nil {
		return nil, err
	}

	if len(wantBlobs) > 0 {
		if err := FetchBlobs(ctx, peer, &listRes, quar, wantBlobs); err != nil {
			return nil, err
		}
	}

	// Assemble ArchiveFiles and write deterministic canonical ZIP.
	archFiles := make([]mod.ArchiveFile, 0, len(items)+1)
	if hasModfile {
		archFiles = append(archFiles, mod.ArchiveFile{
			Path: config.ManifestFileName,
			Kind: mod.KindFile,
			Exec: pbBlobEntry.Mode() == object.ModeExecutable,
			Data: modBytes,
		})
	}
	for _, it := range items {
		if it.kind == mod.KindSubmodule {
			archFiles = append(archFiles, mod.ArchiveFile{
				Path: it.archPath,
				Kind: mod.KindSubmodule,
				Data: []byte(it.id.String()),
			})
			continue
		}
		blobObj, err := quar.UnionView().Object(ctx, it.id)
		if err != nil {
			return nil, err
		}
		data, err := object.ReadAll(ctx, blobObj)
		if err != nil {
			return nil, err
		}
		archFiles = append(archFiles, mod.ArchiveFile{
			Path: it.archPath,
			Kind: it.kind,
			Exec: it.exec,
			Data: data,
		})
	}

	var zipBuf bytes.Buffer
	h1Digest, err := mod.WriteZip(&zipBuf, archFiles, normRoot)
	if err != nil {
		return nil, err
	}
	zipBytes := zipBuf.Bytes()

	// Always verify end-to-end Merkle tree binding even for unsigned modules (`REQ-mod-tree-binding`).
	if err := mod.VerifyTreeBinding(modFmt, rawCommitBytes, req.Origin.Subpath, normRoot, treePath, bytes.NewReader(zipBytes), int64(len(zipBytes))); err != nil {
		return nil, err
	}

	// Verify provenance end-to-end against active trust policy (`REQ-trust-merkle-skeleton`, `REQ-trust-existential`).
	provRec, err := verifyGitProvenance(ctx, gitVerifySubject{
		ModulePath:       req.ModulePath,
		Version:          req.Version,
		CanonicalRepoURL: req.Origin.CanonicalRepoURL,
		ModuleSubpath:    req.Origin.Subpath,
		Root:             normRoot,
		ExpectedTag:      expectedTag,
		ExpectedCommit:   commitObj.ID().String(),
	}, evidence, req.TrustRule, req.TrustedRoot, bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return nil, err
	}

	var provBytes []byte
	if len(evidence) > 0 {
		provBytes, err = formatProvenanceEnvelope(evidence)
		if err != nil {
			return nil, err
		}
	}

	var modfileHash string
	effectiveModBytes := modBytes
	if hasModfile {
		sum := sha256.Sum256(modBytes)
		modfileHash = "sha256:" + hex.EncodeToString(sum[:])
	} else {
		effectiveModBytes = []byte("module: " + req.ModulePath + "\n")
	}

	return &FetchedArtifact{
		ModulePath:  req.ModulePath,
		Version:     req.Version,
		CommitTime:  commitTime,
		ZipBytes:    zipBytes,
		Digest:      h1Digest,
		ModBytes:    effectiveModBytes,
		ModfileHash: modfileHash,
		HasModfile:  hasModfile,
		Root:        normRoot,
		Deps:        deps,
		ProvBytes:   provBytes,
		Provenance:  provRec,
	}, nil
}

func inspectSubpathAtCommit(ctx context.Context, r object.Reader, c object.Commit, subpath string) (hasSubpath, hasManifest bool, err error) {
	rootTree, err := c.Tree(ctx)
	if err != nil {
		return false, false, err
	}
	subTree, err := lookupSubtree(ctx, r, rootTree, subpath)
	if err != nil {
		if errors.Is(err, revision.ErrUnknownRevision) || errors.Is(err, object.ErrMissingField) {
			return false, false, nil
		}
		return false, false, err
	}
	_, mErr := subTree.Entry(ctx, config.ManifestFileName)
	if mErr == nil {
		return true, true, nil
	}
	if errors.Is(mErr, object.ErrMissingField) {
		return true, false, nil
	}
	return false, false, mErr
}

func evaluateReleaseTagLayout(
	ctx context.Context,
	r object.Reader,
	origin Origin,
	ver mod.Version,
	byName map[string]transport.ServedRef,
) (object.Commit, object.Tag, string, error) {
	if origin.Subpath == "" {
		refName := "refs/tags/" + ver.String()
		ref, ok := byName[refName]
		if !ok {
			return nil, nil, "", fmt.Errorf("%w: tag %s not found at %s", ErrVersionNotFound, ver, origin.CanonicalRepoURL)
		}
		c, t, err := peelToCommit(ctx, r, ref.ID)
		return c, t, ver.String(), err
	}

	subTagName := origin.Subpath + "/" + ver.String()
	subRef, hasSub := byName["refs/tags/"+subTagName]
	rootRef, hasRoot := byName["refs/tags/"+ver.String()]
	if !hasSub && !hasRoot {
		return nil, nil, "", fmt.Errorf("%w: neither %s nor %s tag found at %s", ErrVersionNotFound, subTagName, ver, origin.CanonicalRepoURL)
	}

	var subCommit, rootCommit object.Commit
	var subTag, rootTag object.Tag
	var subHasManifest, rootHasSubpath, rootHasManifest bool

	if hasSub {
		var err error
		subCommit, subTag, err = peelToCommit(ctx, r, subRef.ID)
		if err != nil {
			return nil, nil, "", err
		}
		_, subHasManifest, err = inspectSubpathAtCommit(ctx, r, subCommit, origin.Subpath)
		if err != nil {
			return nil, nil, "", err
		}
		if !subHasManifest {
			return nil, nil, "", fmt.Errorf("%w: tag %s exists at %s, but %s/%s is absent at that commit", ErrVersionNotFound, subTagName, origin.CanonicalRepoURL, origin.Subpath, config.ManifestFileName)
		}
	}

	if hasRoot {
		var err error
		rootCommit, rootTag, err = peelToCommit(ctx, r, rootRef.ID)
		if err != nil {
			if errors.Is(err, ErrVersionNotFound) {
				if !hasSub {
					return nil, nil, "", err
				}
				hasRoot = false
			} else {
				return nil, nil, "", err
			}
		} else {
			rootHasSubpath, rootHasManifest, err = inspectSubpathAtCommit(ctx, r, rootCommit, origin.Subpath)
			if err != nil {
				return nil, nil, "", err
			}
		}
	}

	// Ambiguity check (`REQ-mod-git-layouts`): fail if BOTH `<subpath>/vX.Y.Z` and `vX.Y.Z` claim a `<subpath>/pb.yaml` release!
	if hasSub && hasRoot && rootHasManifest {
		return nil, nil, "", fmt.Errorf("%w: ambiguous tags %q and %q both contain %s/%s at %s", ErrAmbiguousLayout, subTagName, ver.String(), origin.Subpath, config.ManifestFileName, origin.CanonicalRepoURL)
	}
	if hasSub {
		return subCommit, subTag, subTagName, nil
	}
	// Only `vX.Y.Z` exists: valid ONLY for Layout 3 (synthesized subpath where `<subpath>` exists and `<subpath>/pb.yaml` does NOT exist)!
	if rootHasManifest {
		return nil, nil, "", fmt.Errorf("%w: %s/%s exists at %s, so release must be tagged %s rather than %s", ErrVersionNotFound, origin.Subpath, config.ManifestFileName, origin.CanonicalRepoURL, subTagName, ver)
	}
	if !rootHasSubpath {
		return nil, nil, "", fmt.Errorf("%w: subpath %q does not exist at tag %s in %s", ErrVersionNotFound, origin.Subpath, ver, origin.CanonicalRepoURL)
	}
	return rootCommit, rootTag, ver.String(), nil
}

func resolveReleaseCommit(
	ctx context.Context,
	peer transport.Peer,
	listRes *transport.ListResult,
	quar *transport.FetchQuarantine,
	origin Origin,
	ver mod.Version,
) (object.Commit, object.Tag, string, error) {
	byName := make(map[string]transport.ServedRef, len(listRes.Refs))
	for _, r := range listRes.Refs {
		byName[r.Name.String()] = r
	}

	var wants []object.ID
	if origin.Subpath == "" {
		ref, ok := byName["refs/tags/"+ver.String()]
		if !ok {
			return nil, nil, "", fmt.Errorf("%w: tag %s not found at %s", ErrVersionNotFound, ver, origin.CanonicalRepoURL)
		}
		wants = append(wants, ref.ID)
	} else {
		subTagName := origin.Subpath + "/" + ver.String()
		subRef, hasSub := byName["refs/tags/"+subTagName]
		rootRef, hasRoot := byName["refs/tags/"+ver.String()]
		if !hasSub && !hasRoot {
			return nil, nil, "", fmt.Errorf("%w: neither %s nor %s tag found at %s", ErrVersionNotFound, subTagName, ver, origin.CanonicalRepoURL)
		}
		if hasSub {
			wants = append(wants, subRef.ID)
		}
		if hasRoot && (!hasSub || rootRef.ID != subRef.ID) {
			wants = append(wants, rootRef.ID)
		}
	}
	if err := FetchSkeleton(ctx, peer, listRes, quar, wants, true); err != nil {
		return nil, nil, "", err
	}
	return evaluateReleaseTagLayout(ctx, quar.UnionView(), origin, ver, byName)
}

func resolvePseudoCommit(
	ctx context.Context,
	peer transport.Peer,
	listRes *transport.ListResult,
	quar *transport.FetchQuarantine,
	origin Origin,
	ver mod.Version,
) (object.Commit, error) {
	_, hashPrefix12, ok := ver.Pseudo()
	if !ok {
		return nil, fmt.Errorf("%w: %s is not a canonical pseudo-version", ErrVersionNotFound, ver)
	}

	// Fetch commit+tree DAG (`blob:none`, full history without blobs) for all advertised tips so we can
	// resolve `hashPrefix12` unambiguously and verify the exact highest SemVer ancestor release (`REQ-mod-pseudo-versions`).
	if err := FetchAllTipsSkeleton(ctx, peer, listRes, quar); err != nil {
		if errors.Is(err, errEmptyAdvertisedRefs) {
			return nil, fmt.Errorf("%w: empty repository %s", ErrVersionNotFound, origin.CanonicalRepoURL)
		}
		return nil, err
	}

	resolvedID, err := object.ResolvePrefixKind(ctx, quar.UnionView(), hashPrefix12, object.KindCommit)
	if err != nil {
		return nil, fmt.Errorf("%w: resolving commit prefix %s in %s: %v", ErrVersionNotFound, hashPrefix12, origin.CanonicalRepoURL, err)
	}
	obj, err := quar.UnionView().Object(ctx, resolvedID)
	if err != nil {
		return nil, err
	}
	commitObj, ok := obj.(object.Commit)
	if !ok {
		return nil, fmt.Errorf("%w: prefix %s in %s resolved to %s, want commit", ErrVersionNotFound, hashPrefix12, origin.CanonicalRepoURL, obj.Kind())
	}

	// Determine layout tag namespace at `commitObj` (`REQ-mod-git-layouts`, `REQ-mod-pseudo-versions`).
	tagNamespace := ""
	if origin.Subpath != "" {
		hasSubpath, hasManifest, sErr := inspectSubpathAtCommit(ctx, quar.UnionView(), commitObj, origin.Subpath)
		if sErr != nil {
			return nil, sErr
		}
		if !hasSubpath {
			return nil, fmt.Errorf("%w: subpath %q absent at commit %s", ErrVersionNotFound, origin.Subpath, commitObj.ID())
		}
		if hasManifest {
			tagNamespace = origin.Subpath + "/"
		}
	}

	ancestors, err := collectAncestorCommitIDs(ctx, quar.UnionView(), commitObj)
	if err != nil {
		return nil, err
	}

	byName := make(map[string]transport.ServedRef, len(listRes.Refs))
	for _, r := range listRes.Refs {
		byName[r.Name.String()] = r
	}

	// Find highest valid SemVer release/prerelease tag in `refs/tags/<tagNamespace>` reachable in `ancestors`.
	var highestAncestor *mod.Version
	wantPrefix := "refs/tags/" + tagNamespace
	for _, ref := range listRes.Refs {
		rawVer, hasPrefix := strings.CutPrefix(ref.Name.String(), wantPrefix)
		if !hasPrefix || strings.Contains(rawVer, "/") {
			continue
		}
		tv, vErr := mod.ParseVersion(rawVer)
		if vErr != nil || tv.IsPseudo() {
			continue
		}
		c, _, resolvedTagName, lErr := evaluateReleaseTagLayout(ctx, quar.UnionView(), origin, tv, byName)
		if lErr != nil {
			if errors.Is(lErr, ErrVersionNotFound) {
				continue
			}
			return nil, lErr
		}
		if resolvedTagName != tagNamespace+tv.String() || !ancestors[c.ID()] {
			continue
		}
		if highestAncestor == nil || mod.Compare(tv, *highestAncestor) > 0 {
			cp := tv
			highestAncestor = &cp
		}
	}

	committer, err := commitObj.Committer(ctx)
	if err != nil {
		return nil, err
	}
	if err := mod.VerifyPseudoBase(ver, committer.When.Time().UTC(), commitObj.ID().String(), highestAncestor); err != nil {
		return nil, err
	}
	return commitObj, nil
}

var errEmptyAdvertisedRefs = errors.New("remote repository has no advertised references")

// FetchSkeleton fetches a `blob:none` commit+tree skeleton for `wantIDs` into `quar`
// (depth 1 when `shallow` is true, full commit+tree history without blobs otherwise).
func FetchSkeleton(
	ctx context.Context,
	peer transport.Peer,
	listing *transport.ListResult,
	quar *transport.FetchQuarantine,
	wantIDs []object.ID,
	shallow bool,
) error {
	fopts := transport.DefaultFetchOptions()
	fopts.Format = listing.Format
	fopts.Quarantine = quar
	fopts.Listing = listing
	fopts.WantIDs = wantIDs
	fopts.FilterSpec = "blob:none"
	fopts.Negotiator = transport.NegotiationNoop
	fopts.UnpromotedDelivery = true
	fopts.NoProgress = true
	if shallow {
		fopts.Depth = transport.DepthSpec{Deepen: 1}
	}
	_, err := peer.Fetch(ctx, fopts)
	return err
}

// FetchAllTipsSkeleton fetches the full `blob:none` commit+tree skeleton across all
// non-unborn advertised references in `listing` into `quar`.
func FetchAllTipsSkeleton(
	ctx context.Context,
	peer transport.Peer,
	listing *transport.ListResult,
	quar *transport.FetchQuarantine,
) error {
	var tipWants []object.ID
	seen := make(map[object.ID]bool)
	for _, r := range listing.Refs {
		if !r.Unborn && r.ID.IsSet() && !seen[r.ID] {
			seen[r.ID] = true
			tipWants = append(tipWants, r.ID)
		}
	}
	if len(tipWants) == 0 {
		return errEmptyAdvertisedRefs
	}
	return FetchSkeleton(ctx, peer, listing, quar, tipWants, false)
}

// FetchBlobs selectively fetches `blobIDs` into `quar`.
func FetchBlobs(
	ctx context.Context,
	peer transport.Peer,
	listing *transport.ListResult,
	quar *transport.FetchQuarantine,
	blobIDs []object.ID,
) error {
	fopts := transport.DefaultFetchOptions()
	fopts.Format = listing.Format
	fopts.Quarantine = quar
	fopts.Listing = listing
	fopts.WantIDs = blobIDs
	fopts.Refetch = true
	fopts.Negotiator = transport.NegotiationNoop
	fopts.UnpromotedDelivery = true
	fopts.NoProgress = true
	_, err := peer.Fetch(ctx, fopts)
	return err
}

// DialRemoteRepo opens a `transport.Peer` to `rawRepoURL` (`https://`, `ssh://`, SCP, or `file://`),
// honoring `PBSSH`, `PBNETRC`, `SSH_AUTH_SOCK`, `SSH_KNOWN_HOSTS`, `HOME`, and machine `config.yaml`
// settings while failing closed on malformed configuration or credential files.
func DialRemoteRepo(
	ctx context.Context,
	rawRepoURL string,
	base *ClientOptions,
	getenv func(string) string,
) (transport.Peer, error) {
	var co ClientOptions
	if base != nil {
		co = *base
	}
	if getenv == nil && co.Getenv != nil {
		getenv = co.Getenv
	}
	envLookup := getenv
	if envLookup == nil {
		envLookup = os.Getenv
	}

	parsedAddr, err := transport.ParseAddress(rawRepoURL)
	if err != nil {
		return nil, err
	}
	switch parsedAddr.Kind() {
	case transport.AddressHTTPS, transport.AddressSSH, transport.AddressFile, transport.AddressLocal:
	default:
		return nil, fmt.Errorf("disallowed Git remote scheme %q in %q (allowed: https, ssh, file)", parsedAddr.Kind(), parsedAddr.Redacted())
	}

	isFileURL := parsedAddr.Kind() == transport.AddressFile || parsedAddr.Kind() == transport.AddressLocal
	isHTTPSURL := parsedAddr.Kind() == transport.AddressHTTPS

	sshMatchers := co.SSHMatchers
	netrc := co.Netrc
	sshCarrier := co.SSHCarrier

	if !isFileURL {
		homeDir := resolveHomeDir(getenv)
		var ms *config.MachineSettings
		if netrc == nil || sshMatchers.IsZero() {
			var mErr error
			ms, mErr = config.LoadMachineSettingsWithEnv(runtime.GOOS, envLookup)
			if mErr != nil {
				return nil, mErr
			}
		}
		if sshMatchers.IsZero() && ms != nil {
			sshSetting, sErr := ms.Resolve(config.KeySSH, "", false)
			if sErr != nil {
				return nil, sErr
			}
			if sshSetting.Value != "" {
				parsed, cErr := CompileSSHMatchers(sshSetting.Value)
				if cErr != nil {
					return nil, cErr
				}
				sshMatchers = parsed
			}
		}
		if isHTTPSURL {
			if canonicalURL, dialURL, host, repoPath, dialRepoPath, pErr := ParseCanonicalRepoURL(rawRepoURL); pErr == nil {
				if ep, ok := sshMatchers.Resolve(host + "/" + repoPath); ok {
					origin := Origin{
						CanonicalRepoURL: canonicalURL,
						HTTPSDialURL:     dialURL,
						Host:             host,
						RepoPath:         repoPath,
						DialRepoPath:     dialRepoPath,
						SSHEndpoint:      ep,
					}
					rawRepoURL = origin.SSHDialURLWithEndpoint(ep, "")
					isHTTPSURL = false
				}
			}
		} else if modPath, origUser, host, repoPath, dialRepoPath, ok := parseSSHAddressForMatcher(rawRepoURL); ok {
			if ep, matched := sshMatchers.Resolve(modPath); matched && !ep.IsZero() {
				effectiveEP := ep
				if effectiveEP.User == "" {
					effectiveEP.User = origUser
				}
				origin := Origin{
					Host:         host,
					RepoPath:     repoPath,
					DialRepoPath: dialRepoPath,
					SSHEndpoint:  effectiveEP,
				}
				rawRepoURL = origin.SSHDialURLWithEndpoint(effectiveEP, "")
			}
		}
		if !isHTTPSURL && sshCarrier == nil {
			sc, sErr := defaultSSHCarrierWithProgramData(
				lookupSSHAuthSock(getenv),
				envLookup("SSH_KNOWN_HOSTS"),
				homeDir,
				lookupProgramData(envLookup),
			)
			if sErr != nil {
				return nil, sErr
			}
			sshCarrier = sc
		}
		if isHTTPSURL && netrc == nil && ms != nil {
			ns, nErr := ms.Resolve(config.KeyNetrc, "", false)
			if nErr != nil {
				return nil, nErr
			}
			loaded, lErr := LoadHTTPSNetrc(ns.Value, homeDir)
			if lErr != nil {
				return nil, lErr
			}
			netrc = loaded
		}
	}

	var dialSSH transport.Carrier
	if !isFileURL && !isHTTPSURL {
		dialSSH = sshCarrier
	}
	return dialGitTransport(ctx, rawRepoURL, gitDialConfig{
		rootCAs:            co.RootCAs,
		sshCarrier:         dialSSH,
		allowFile:          true,
		useHTTPSCreds:      isHTTPSURL,
		enableHostGitCreds: true,
		netrc:              netrc,
		getenv:             getenv,
	})
}

func collectAncestorCommitIDs(ctx context.Context, r object.Reader, tip object.Commit) (map[object.ID]bool, error) {
	boundTip, ok := object.BindReader(tip, r).(object.Commit)
	if !ok {
		return nil, fmt.Errorf("failed to bind reader to commit %s", tip.ID())
	}
	ancestors := make(map[object.ID]bool)
	def := revision.WalkDefinition{
		Starts:  []object.Commit{boundTip},
		Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
	}
	seq, _ := revision.WalkSeq(ctx, def)
	for entry, err := range seq {
		if err != nil {
			return nil, err
		}
		ancestors[entry.Commit.ID()] = true
	}
	return ancestors, nil
}

func peelToCommit(ctx context.Context, r object.Reader, id object.ID) (object.Commit, object.Tag, error) {
	obj, err := r.Object(ctx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) {
			return nil, nil, fmt.Errorf("%w: tag target %s not present as a commit/tag skeleton", ErrVersionNotFound, id)
		}
		return nil, nil, err
	}
	bound := object.BindReader(obj, r)
	var firstTag object.Tag
	if bound.Kind() == object.KindTag {
		firstTag, _ = bound.(object.Tag)
	}
	commitObj, err := revision.PeelToCommit(ctx, bound)
	if err != nil {
		var uErr *object.UnexpectedObjectTypeError
		if errors.As(err, &uErr) {
			return nil, nil, fmt.Errorf("%w: object %s peeled to %s, want commit", ErrVersionNotFound, id, uErr.Actual)
		}
		if errors.Is(err, object.ErrNotFound) {
			return nil, nil, fmt.Errorf("%w: tag target %s not present as a commit/tag skeleton", ErrVersionNotFound, id)
		}
		return nil, nil, err
	}
	return commitObj, firstTag, nil
}

func lookupSubtree(ctx context.Context, r object.Reader, root object.Tree, subpath string) (object.Tree, error) {
	boundRoot, ok := object.BindReader(root, r).(object.Tree)
	if !ok {
		return nil, fmt.Errorf("failed to bind reader to tree %s", root.ID())
	}
	res, err := revision.LookupTreePath(ctx, boundRoot, subpath+"/")
	if err != nil {
		return nil, err
	}
	tr, ok := res.Object.(object.Tree)
	if !ok {
		return nil, fmt.Errorf("%q is not a tree", subpath)
	}
	return tr, nil
}

// hasCandidateCommitSignature reports whether raw commit bytes carry at least
// one unfolded signature header for format ("gpgsig" or "gpgsig-sha256")
// containing a complete ASCII-armored block recognized by git-go/object/signature,
// preserving existential evaluation across mixed-format or partially malformed
// co-signatures (`REQ-trust-existential`).
func hasCandidateCommitSignature(format object.Format, raw []byte) bool {
	headers, _, hasSep, err := object.InspectHeaders(raw)
	if err != nil || !hasSep {
		return false
	}
	selectedName := signature.HeaderName(format)
	for _, h := range headers {
		if h.Name == selectedName && containsCompleteSignatureArmor(h.Value) {
			return true
		}
	}
	return false
}

// hasCandidateTagSignature reports whether raw tag bytes end their message body
// with a complete ASCII-armored signature block recognized by
// git-go/object/signature, ignoring unclosed prose markers earlier in the tag
// message and refusing header-only gpgsig tags without a body signature.
func hasCandidateTagSignature(raw []byte) bool {
	_, body, hasSep, err := object.InspectHeaders(raw)
	if err != nil || !hasSep {
		return false
	}
	bodyStr := string(body)
	boundary, ok := signature.FindTagBoundary(bodyStr)
	if !ok {
		return false
	}
	return hasCompleteTrailingSignatureArmor(bodyStr[boundary:])
}

func defaultSignatureArmorBlocks() []signature.ArmorBlock {
	var blocks []signature.ArmorBlock
	for _, f := range signature.DefaultFormats() {
		blocks = append(blocks, f.ArmorBlocks()...)
	}
	return blocks
}

func containsCompleteSignatureArmor(text string) bool {
	blocks := defaultSignatureArmorBlocks()
	inBlock := false
	var closeMarker string
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSuffix(line, "\r")
		if !inBlock {
			for _, b := range blocks {
				if strings.HasPrefix(trimmed, b.OpenMarker) {
					inBlock = true
					closeMarker = b.CloseMarker
					break
				}
			}
		} else if trimmed == closeMarker {
			return true
		}
	}
	return false
}

func hasCompleteTrailingSignatureArmor(tail string) bool {
	firstLine, rest, hasNL := strings.Cut(tail, "\n")
	if !hasNL {
		return false
	}
	firstTrimmed := strings.TrimSuffix(firstLine, "\r")
	var closeMarker string
	for _, b := range defaultSignatureArmorBlocks() {
		if strings.HasPrefix(firstTrimmed, b.OpenMarker) {
			closeMarker = b.CloseMarker
			break
		}
	}
	if closeMarker == "" {
		return false
	}
	closed := false
	for line := range strings.SplitSeq(rest, "\n") {
		trimmed := strings.TrimSuffix(line, "\r")
		if !closed {
			if trimmed == closeMarker {
				closed = true
			}
		} else if strings.TrimSpace(trimmed) != "" {
			return false
		}
	}
	return closed
}

// ResolveGitDiscoveryOptions translates upward repository-discovery boundary
// environment variables (`GIT_CEILING_DIRECTORIES` and
// `GIT_DISCOVERY_ACROSS_FILESYSTEM`) via git-go/host into
// git.DiscoverOptions without inheriting ambient `GIT_DIR` / `GIT_WORK_TREE`
// hook overrides that would bypass upward worktree discovery.
func ResolveGitDiscoveryOptions(ctx context.Context, getenv func(string) string) (git.DiscoverOptions, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	envMap := make(map[string]string)
	for _, k := range []string{
		"GIT_CEILING_DIRECTORIES",
		"GIT_DISCOVERY_ACROSS_FILESYSTEM",
	} {
		if v := getenv(k); v != "" {
			envMap[k] = v
		}
	}
	hostEnv := githost.NewEnvironment(githost.EnvironmentOptions{
		Env: envMap,
		EvalSymlinks: func(_ context.Context, p string) (string, error) {
			return filepath.EvalSymlinks(p)
		},
	})
	de, err := githost.ResolveDiscoveryEnv(ctx, hostEnv)
	if err != nil {
		return git.DiscoverOptions{}, err
	}
	opts := git.DefaultDiscoverOptions()
	opts.CeilingDirs = de.CeilingDirs
	opts.LiteralCeilingDirs = de.LiteralCeilingDirs
	opts.AcrossFilesystem = de.AcrossFilesystem
	return opts, nil
}

// LocalGitRef describes one local Git reference discovered offline via `git-go`.
type LocalGitRef struct {
	Name string
	Kind string // "branch", "tag", or "remote branch"
}

var errLocalRefLimit = errors.New("local ref limit reached")

// ListLocalGitRefs discovers the enclosing local Git repository for `dir` and
// enumerates local branches, tags, and remote tracking branches strictly offline
// via `git-go` (never invoking host `git` or the network). Results are capped at
// `limit` (defaulting to 512 when <= 0), prioritized as branches, tags, then
// remote tracking branches, and deduplicated by display name.
func ListLocalGitRefs(ctx context.Context, dir string, getenv func(string) string, limit int) (refs []LocalGitRef, hasHEAD bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 {
		limit = 512
	}
	absDir, err := config.EvalExistingPath(dir)
	if err != nil {
		return nil, false, err
	}
	discOpts, err := ResolveGitDiscoveryOptions(ctx, getenv)
	if err != nil {
		return nil, false, err
	}
	layout, err := git.Discover(ctx, absDir, discOpts)
	if err != nil {
		return nil, false, err
	}
	repo, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = gitdir.Close(repo) }()

	refStore := repo.References()
	if refStore == nil {
		return nil, false, nil
	}
	if headRes, hErr := reference.Resolve(ctx, refStore, reference.MustNewName("HEAD")); hErr == nil && !headRes.Unborn && headRes.ID.IsSet() {
		hasHEAD = true
	}

	seen := make(map[string]bool)
	scanPrefix := func(prefix, kind string, skipRemoteHEAD bool) error {
		if len(refs) >= limit {
			return nil
		}
		scanErr := refStore.Each(ctx, prefix, func(r reference.Ref) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if r.Broken {
				return nil
			}
			short, ok := strings.CutPrefix(r.Name, prefix)
			if !ok || short == "" {
				return nil
			}
			if skipRemoteHEAD && strings.HasSuffix(short, "/HEAD") {
				return nil
			}
			if seen[short] {
				return nil
			}
			seen[short] = true
			refs = append(refs, LocalGitRef{Name: short, Kind: kind})
			if len(refs) >= limit {
				return errLocalRefLimit
			}
			return nil
		})
		if errors.Is(scanErr, errLocalRefLimit) {
			return nil
		}
		return scanErr
	}

	for _, spec := range []struct {
		prefix         string
		kind           string
		skipRemoteHEAD bool
	}{
		{"refs/heads/", "branch", false},
		{"refs/tags/", "tag", false},
		{"refs/remotes/", "remote branch", true},
	} {
		if sErr := scanPrefix(spec.prefix, spec.kind, spec.skipRemoteHEAD); sErr != nil {
			if ctx.Err() != nil {
				return refs, hasHEAD, ctx.Err()
			}
			// Degrade gracefully across corrupt/unreadable ref namespaces.
			continue
		}
	}
	return refs, hasHEAD, nil
}

// DefaultSSHCarrier constructs an in-process SSH `transport.Carrier` combining the
// host SSH agent (`SSH_AUTH_SOCK` Unix socket or Windows named pipe, defaulting
// opportunistically to `\\.\pipe\openssh-ssh-agent` when `sshAuthSock` is empty on
// Windows) with readable unencrypted `~/.ssh/{id_ed25519,id_ecdsa,id_rsa}` keys in
// a single deduplicated `publickey` method and `known_hosts` verification (`REQ-mod-private-transport`).
func DefaultSSHCarrier(sshAuthSock, sshKnownHostsEnv, homeDir string) (transport.Carrier, error) {
	sock := strings.TrimSpace(sshAuthSock)
	return defaultSSHCarrierWithProgramData(opt.FromCond(sock, sock != ""), sshKnownHostsEnv, homeDir, lookupProgramData(os.Getenv))
}

func lookupSSHAuthSock(getenv func(string) string) opt.Val[string] {
	if getenv == nil {
		raw, isSet := os.LookupEnv("SSH_AUTH_SOCK")
		return opt.FromCond(strings.TrimSpace(raw), isSet)
	}
	sock := strings.TrimSpace(getenv("SSH_AUTH_SOCK"))
	return opt.FromCond(sock, sock != "")
}

func lookupProgramData(envLookup func(string) string) string {
	if pd := strings.TrimSpace(envLookup("ProgramData")); pd != "" {
		return pd
	}
	return strings.TrimSpace(envLookup("PROGRAMDATA"))
}

func defaultSSHCarrierWithProgramData(sshAuthSock opt.Val[string], sshKnownHostsEnv, homeDir, programData string) (transport.Carrier, error) {
	verifier, err := buildKnownHostsVerifier(sshKnownHostsEnv, homeDir, programData)
	if err != nil {
		return nil, err
	}
	var envMap map[string]string
	if sock, isSet := sshAuthSock.Get(); isSet {
		envMap = map[string]string{"SSH_AUTH_SOCK": sock}
	}
	hostEnv := githost.NewEnvironment(githost.EnvironmentOptions{
		Env:                  envMap,
		HomeDir:              opt.FromCond(homeDir, homeDir != ""),
		Clock:                githost.DefaultClock(),
		GOOS:                 runtime.GOOS,
		OpenWindowsNamedPipe: githost.OpenWindowsNamedPipe,
	})
	copts := tssh.DefaultCarrierOptions()
	copts.HostKeyVerifier = verifier
	copts.Auth = cfgremote.NewDefaultSSHAuthProvider(hostEnv, cfgfile.NewHostFileReader(cfgfile.AllowAnyPath()))
	return tssh.NewCarrier(copts), nil
}
