package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	protoast "github.com/bufbuild/protocompile/ast"
	protoparser "github.com/bufbuild/protocompile/parser"
	protoreporter "github.com/bufbuild/protocompile/reporter"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

// WellKnownTypes is Buf's BSR module for embedded well-known types (`REQ-mig-deps`).
const WellKnownTypes = "buf.build/protocolbuffers/wellknowntypes"

// DepEntry describes one BSR-to-Git entry in `Dependencies` (`REQ-mig-deps`).
type DepEntry struct {
	Path string
	Deps []string
}

// Dependencies maps known BSR module names to their Git origin module paths and
// transitive synthesized-module BSR dependencies (`REQ-mig-deps`, verified by `TestDependencyTableMatchesSpec`).
var Dependencies = map[string]DepEntry{
	"buf.build/bufbuild/protovalidate":         {Path: "github.com/bufbuild/protovalidate/proto/protovalidate"},
	"buf.build/cncf/xds":                       {Path: "github.com/cncf/xds", Deps: []string{"buf.build/envoyproxy/protoc-gen-validate", "buf.build/google/cel-spec", "buf.build/googleapis/googleapis"}},
	"buf.build/envoyproxy/envoy":               {Path: "github.com/envoyproxy/envoy/api", Deps: []string{"buf.build/cncf/xds", "buf.build/envoyproxy/protoc-gen-validate", "buf.build/googleapis/googleapis", "buf.build/opencensus/opencensus", "buf.build/opentelemetry/opentelemetry", "buf.build/prometheus/client-model"}},
	"buf.build/envoyproxy/protoc-gen-validate": {Path: "github.com/bufbuild/protoc-gen-validate"},
	"buf.build/google/cel-spec":                {Path: "github.com/google/cel-spec/proto", Deps: []string{"buf.build/googleapis/googleapis"}},
	"buf.build/googleapis/googleapis":          {Path: "github.com/googleapis/googleapis"},
	"buf.build/grpc-ecosystem/grpc-gateway":    {Path: "github.com/grpc-ecosystem/grpc-gateway", Deps: []string{"buf.build/googleapis/googleapis"}},
	"buf.build/grpc/grpc":                      {Path: "github.com/grpc/grpc-proto", Deps: []string{"buf.build/googleapis/googleapis"}},
	"buf.build/opencensus/opencensus":          {Path: "github.com/census-instrumentation/opencensus-proto/src"},
	"buf.build/opentelemetry/opentelemetry":    {Path: "github.com/open-telemetry/opentelemetry-proto"},
	"buf.build/prometheus/client-model":        {Path: "github.com/prometheus/client_model"},
	WellKnownTypes:                             {},
}

// BundledImports maps Buf-bundled non-WKT `.proto` imports to their canonical Git origin modules
// (`REQ-mig-imports`, verified by `TestBundledImportsMatchSpec`).
var BundledImports = map[string]string{
	"google/protobuf/go_features.proto": "github.com/protocolbuffers/protobuf-go/src",
}

// DepOverride represents a `--dep <bsr>=<path>[@<version>]` override (`REQ-mig-invocation`, `REQ-mig-deps`).
type DepOverride struct {
	Path    string
	Version string
}

// Replacements holds invocation `--dep` and `--plugin` overrides (`REQ-mig-invocation`).
type Replacements struct {
	Deps    map[string]DepOverride
	Plugins map[string]string
}

// Replace parses and records one `--dep <name>=<path>[@<version>]` or `--plugin <name>=<ref>` flag.
func (r *Replacements) Replace(flag, value string) error {
	name, target, ok := strings.Cut(value, "=")
	if !ok || name == "" || target == "" {
		return fmt.Errorf("--%s %q: expected <name>=<target>", flag, value)
	}
	switch flag {
	case "dep":
		modPath, verStr, hasVer := strings.Cut(target, "@")
		if err := config.ValidateModulePath(modPath); err != nil {
			return fmt.Errorf("--dep %q: %v", value, err)
		}
		if hasVer {
			if _, err := mod.ParseVersion(verStr); err != nil {
				return fmt.Errorf("--dep %q: %v", value, err)
			}
		}
		if r.Deps == nil {
			r.Deps = make(map[string]DepOverride)
		}
		if _, dup := r.Deps[name]; dup {
			return fmt.Errorf("--dep %q: %s is specified more than once", value, name)
		}
		r.Deps[name] = DepOverride{Path: modPath, Version: verStr}
	case "plugin":
		if err := config.ValidateOCIPluginRef(target); err != nil {
			return fmt.Errorf("--plugin %q: %v", value, err)
		}
		if r.Plugins == nil {
			r.Plugins = make(map[string]string)
		}
		if _, dup := r.Plugins[name]; dup {
			return fmt.Errorf("--plugin %q: %s is specified more than once", value, name)
		}
		r.Plugins[name] = target
	default:
		return fmt.Errorf("unknown replacement flag --%s", flag)
	}
	return nil
}

// Discovery resolves available and latest versions for a `pb` module path (`REQ-mig-deps`).
type Discovery interface {
	Versions(ctx context.Context, modPath string) ([]mod.Version, error)
	Latest(ctx context.Context, modPath string) (mod.Version, error)
}

type clientDiscovery struct {
	client *fetch.Client
}

// NewClientDiscovery adapts a `*fetch.Client` to `Discovery`.
func NewClientDiscovery(client *fetch.Client) Discovery {
	if client == nil {
		return nil
	}
	return clientDiscovery{client: client}
}

func (cd clientDiscovery) Versions(ctx context.Context, modPath string) ([]mod.Version, error) {
	return cd.client.ListVersions(ctx, modPath)
}

func (cd clientDiscovery) Latest(ctx context.Context, modPath string) (mod.Version, error) {
	vi, err := cd.client.Latest(ctx, modPath)
	if err != nil {
		return mod.Version{}, err
	}
	return vi.Version, nil
}

func bsrSplit(s string) (name, ref string) {
	slash := strings.LastIndexByte(s, '/')
	if colon := strings.LastIndexByte(s, ':'); colon > slash {
		return s[:colon], s[colon+1:]
	}
	return s, ""
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func unusedReplacements[V any](flag string, repl map[string]V, declared map[string]bool, why string) error {
	var unused []string
	for _, name := range sortedKeys(repl) {
		if !declared[name] {
			unused = append(unused, name)
		}
	}
	if len(unused) > 0 {
		return fmt.Errorf("--%s %s: %s", flag, strings.Join(unused, ", --"+flag+" "), why)
	}
	return nil
}

func pathKeyedModules(l *Layout) map[string]bool {
	keys := make(map[string]bool)
	for _, p := range BundledImports {
		keys[p] = true
	}
	for _, m := range l.Modules {
		if m.Module != "" {
			keys[m.Module] = true
		}
	}
	return keys
}

// resolveDeps resolves Buf `deps`, `buf.lock`, and generation `inputs[].module` entries across `--dep`,
// workspace siblings, and `Dependencies` (`REQ-mig-deps`, `REQ-mig-generation`), plus the `buf-rules` ruleset version.
func resolveDeps(ctx context.Context, d Discovery, src *Source, lock *BufLock, genCfg *BufGen, templates []Template, repl Replacements, l *Layout) ([]Fact, error) {
	type depSpec struct {
		raw         string
		source      string
		memberDir   string // "" when shared across all modules, else specific member `rootedDir`
		forGenInput bool   // true when sourced solely from `buf.gen.yaml` / `buf.gen.*.yaml` `inputs[].module`
	}
	var specs []depSpec
	if src.Work == nil && src.File != nil {
		for i, dep := range src.File.Deps {
			specs = append(specs, depSpec{
				raw:    dep,
				source: fmt.Sprintf("%s deps[%d] %s", BufFileName, i, dep),
			})
		}
	}
	for _, dir := range sortedKeys(src.Members) {
		for i, dep := range src.Members[dir].Deps {
			specs = append(specs, depSpec{
				raw:       dep,
				source:    fmt.Sprintf("%s/%s deps[%d] %s", dir, BufFileName, i, dep),
				memberDir: src.Rooted(dir),
			})
		}
	}

	type lockSpec struct {
		from      string
		dep       BufLockDep
		memberDir string
	}
	var locked []lockSpec
	if lock != nil {
		for i, dep := range lock.Deps {
			locked = append(locked, lockSpec{
				from: fmt.Sprintf("%s deps[%d] %s %s", BufLockFileName, i, dep.Name, dep.Commit),
				dep:  dep,
			})
		}
	}
	for _, dir := range sortedKeys(src.MemberLocks) {
		for i, dep := range src.MemberLocks[dir].Deps {
			locked = append(locked, lockSpec{
				from:      fmt.Sprintf("%s deps[%d] %s %s", path.Join(dir, BufLockFileName), i, dep.Name, dep.Commit),
				dep:       dep,
				memberDir: src.Rooted(dir),
			})
		}
	}

	// Track which BSR names are required per module (or "" for all modules) and which were already declared.
	declaresByScope := make(map[string]map[string]bool)
	markScope := func(scope, bsrName string) bool {
		if declaresByScope[scope] == nil {
			declaresByScope[scope] = make(map[string]bool)
		}
		if declaresByScope[scope][bsrName] {
			return false
		}
		declaresByScope[scope][bsrName] = true
		return true
	}
	globalSeen := make(map[string]bool)
	for _, sp := range specs {
		name, _ := bsrSplit(sp.raw)
		markScope(sp.memberDir, name)
		globalSeen[name] = true
	}
	for _, ls := range locked {
		if !declaresByScope[""][ls.dep.Name] && !declaresByScope[ls.memberDir][ls.dep.Name] {
			markScope(ls.memberDir, ls.dep.Name)
			specs = append(specs, depSpec{
				raw:       ls.dep.Name,
				source:    ls.from,
				memberDir: ls.memberDir,
			})
			globalSeen[ls.dep.Name] = true
		}
	}

	// Also collect external BSR modules referenced by `buf.gen.yaml` / `buf.gen.*.yaml` `inputs[].module`
	// so SDK-consumer templates without `buf.yaml` `deps` resolve cleanly (`REQ-mig-generation`, `REQ-mig-deps`).
	collectGenModuleInputs := func(fileName string, g *BufGen) {
		if g == nil {
			return
		}
		for idx, in := range g.Inputs {
			if in.Kind != "module" {
				continue
			}
			bsrName, _ := bsrSplit(in.Value)
			if bsrName == WellKnownTypes || l.Names[bsrName] != "" || globalSeen[bsrName] {
				if bsrName != WellKnownTypes {
					globalSeen[bsrName] = true
				}
				continue
			}
			markScope(":gen:", bsrName)
			globalSeen[bsrName] = true
			specs = append(specs, depSpec{
				raw:         in.Value,
				source:      fmt.Sprintf("%s inputs[%d].module %s", fileName, idx, in.Value),
				memberDir:   ":gen:",
				forGenInput: true,
			})
		}
	}
	collectGenModuleInputs(BufGenFileName, genCfg)
	for _, tmpl := range templates {
		if jn, ok := GenTemplateJobName(tmpl.Name); ok && isValidJobName(jn) {
			collectGenModuleInputs(tmpl.Name, tmpl.Gen)
		}
	}

	// Expand transitive synthesized-module BSR dependencies (`REQ-mig-deps`).
	for i := 0; i < len(specs); i++ {
		name, _ := bsrSplit(specs[i].raw)
		scope := specs[i].memberDir
		for _, trans := range Dependencies[name].Deps {
			if declaresByScope[""][trans] || declaresByScope[scope][trans] {
				continue
			}
			markScope(scope, trans)
			globalSeen[trans] = true
			specs = append(specs, depSpec{
				raw:         trans,
				source:      name + "'s dependency " + trans,
				memberDir:   scope,
				forGenInput: specs[i].forGenInput,
			})
		}
	}

	declaredNames := map[string]bool{Ruleset: true}
	for name := range globalSeen {
		declaredNames[name] = true
	}
	for p := range pathKeyedModules(l) {
		declaredNames[p] = true
		if r, ok := repl.Deps[p]; ok && (r.Path != p || r.Version == "") {
			spelled := r.Path
			if r.Version != "" {
				spelled += "@" + r.Version
			}
			return nil, fmt.Errorf("--dep %s=%s: path-keyed override must specify a version on the same path (%s@<version>)", p, spelled, p)
		}
	}
	if r, ok := repl.Deps[Ruleset]; ok && (r.Path != Ruleset || r.Version == "") {
		spelled := r.Path
		if r.Version != "" {
			spelled += "@" + r.Version
		}
		return nil, fmt.Errorf("--dep %s=%s: ruleset override must specify %s@<version>", Ruleset, spelled, Ruleset)
	}
	if err := unusedReplacements("dep", repl.Deps, declaredNames, "the configuration declares no such dependency"); err != nil {
		return nil, err
	}

	versions := make(map[string]string)
	pinnedBy := make(map[string]string)
	for _, name := range sortedKeys(repl.Deps) {
		r := repl.Deps[name]
		if r.Version == "" {
			continue
		}
		if prior, ok := versions[r.Path]; ok {
			if prior != r.Version {
				return nil, fmt.Errorf("--dep %s and --dep %s pin %s at conflicting versions (%s vs %s)", pinnedBy[r.Path], name, r.Path, prior, r.Version)
			}
			continue
		}
		versions[r.Path], pinnedBy[r.Path] = r.Version, name
	}

	discoverLatest := func(modPath string) (mod.Version, error) {
		if d == nil {
			return mod.Version{}, errors.New("no version discovery configured")
		}
		return d.Latest(ctx, modPath)
	}

	var facts []Fact
	l.DepPaths = make(map[string]string)
	l.UnresolvedDeps = make(map[string]bool)
	l.UnresolvedGenSources = make(map[string]bool)
	l.Versions = versions
	declaredAt := make(map[string]Fact)

	for _, sp := range specs {
		name, _ := bsrSplit(sp.raw)
		modPath, from := "", "the dependency table"
		if r, ok := repl.Deps[name]; ok {
			modPath, from = r.Path, "--dep"
		} else if sibPath, ok := l.Names[name]; ok {
			modPath, from = sibPath, "workspace sibling"
		} else if te, ok := Dependencies[name]; ok && te.Path == "" {
			f := mapped(sp.source, "nothing: embedded well-known types")
			facts = append(facts, f)
			if _, seen := declaredAt[name]; !seen {
				declaredAt[name] = f
			}
			continue
		} else {
			modPath = te.Path
		}

		if modPath == "" {
			l.UnresolvedDeps[name] = true
			if sp.forGenInput {
				l.UnresolvedGenSources[sp.source] = true
			}
			f := unmapped(sp.source, "not in the dependency table: pass --dep "+name+"=<module-path>[@<version>]")
			facts = append(facts, f)
			if _, seen := declaredAt[name]; !seen {
				declaredAt[name] = f
			}
			continue
		}

		sibling := ""
		for _, m := range l.Modules {
			if m.Module == modPath {
				sibling = modPath
				break
			}
		}
		if by := pinnedBy[modPath]; by != "" && by != name {
			from += ", at --dep " + by + "'s version"
		}
		ver, ok := versions[modPath]
		if !ok {
			latest, err := discoverLatest(modPath)
			if err != nil {
				l.UnresolvedDeps[name] = true
				if sp.forGenInput {
					l.UnresolvedGenSources[sp.source] = true
				}
				f := unmapped(sp.source, "no version discovered for "+modPath+" ("+oneLine(err.Error())+"): pass --dep "+name+"="+modPath+"@<version>")
				facts = append(facts, f)
				if _, seen := declaredAt[name]; !seen {
					declaredAt[name] = f
				}
				continue
			}
			ver = latest.String()
			versions[modPath] = ver
		}

		for dir, m := range l.Modules {
			if sp.forGenInput {
				if !l.SingleModule {
					continue
				}
			} else if sp.memberDir != "" && dir != sp.memberDir {
				continue
			}
			if m.Module == sibling {
				continue
			}
			if m.Deps == nil {
				m.Deps = make(map[string]string)
			}
			m.Deps[modPath] = ver
		}
		l.DepPaths[name] = modPath
		f := mapped(sp.source, modPath+"@"+ver+" ("+from+")")
		facts = append(facts, f)
		if _, seen := declaredAt[name]; !seen {
			declaredAt[name] = f
		}
	}

	var lockFacts []Fact
	for _, ls := range locked {
		at := declaredAt[ls.dep.Name]
		if at.Source == ls.from {
			continue
		}
		switch {
		case !at.Mapped:
			lockFacts = append(lockFacts, unmapped(ls.from, "pinned nowhere: "+at.Text))
		case l.DepPaths[ls.dep.Name] == "":
			lockFacts = append(lockFacts, mapped(ls.from, at.Text))
		default:
			lockFacts = append(lockFacts, mapped(ls.from, "pinned by tidy in "+config.LockFileName+" over "+l.DepPaths[ls.dep.Name]))
		}
	}

	// Discover `github.com/greatliontech/buf-rules` version (`REQ-mig-rules-and-comments`).
	rv, ok := versions[Ruleset]
	if !ok {
		latest, err := discoverLatest(Ruleset)
		if err != nil {
			facts = append(facts, unmapped(rulesetFactSource, "no version discovered ("+oneLine(err.Error())+"): pass --dep "+Ruleset+"="+Ruleset+"@<version>"))
		} else {
			rv, ok = latest.String(), true
		}
	}
	if ok {
		l.RulesetVersion = rv
		from := "discovered"
		if pinnedBy[Ruleset] != "" {
			from = "--dep"
		}
		facts = append(facts, mapped(rulesetFactSource, "rulesets: path "+Ruleset+" version "+rv+" alias "+RulesetAlias+" ("+from+")"))
	}

	return append(facts, lockFacts...), nil
}

type ownedProtoFile struct {
	absPath    string
	rootRel    string // slash path relative to resolution root `Dir`
	cfgRel     string // slash path relative to `cfgDir`
	importPath string // slash path relative to the module's include root (`decl.dir`)
}

// collectModuleProtoFiles enumerates a declared Buf module's owned regular `.proto` files on disk,
// honoring Buf's `excludes` and `includes` so comment rewrites and implicit-import scans match Buf's file set.
func collectModuleProtoFiles(rootDir, cfgDir string, decl declaredModule) ([]ownedProtoFile, error) {
	narrow := func(spelled []string) ([]string, error) {
		var out []string
		for _, e := range spelled {
			c, err := cleanRelUnder(e, "the module's directory")
			if err != nil {
				return nil, fmt.Errorf("%s: %w", decl.in, err)
			}
			if decl.bufDir != "" && decl.bufDir != "." {
				c = path.Join(decl.bufDir, c)
			}
			out = append(out, c)
		}
		return out, nil
	}
	excludes, err := narrow(decl.mod.Excludes)
	if err != nil {
		return nil, err
	}
	includes, err := narrow(decl.mod.Includes)
	if err != nil {
		return nil, err
	}
	under := func(rel string, dirs []string) bool {
		for _, dir := range dirs {
			if rel == dir || pathContains(dir, rel) {
				return true
			}
		}
		return false
	}

	modAbsDir := filepath.Join(cfgDir, filepath.FromSlash(decl.dir))
	var protos []ownedProtoFile
	walkErr := filepath.WalkDir(modAbsDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "@v" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".proto") || len(d.Name()) <= len(".proto") {
			return nil
		}
		cfgRelOS, rErr := filepath.Rel(cfgDir, p)
		if rErr != nil {
			return rErr
		}
		cfgRel := filepath.ToSlash(cfgRelOS)
		if under(cfgRel, excludes) || (len(includes) > 0 && !under(cfgRel, includes)) {
			return nil
		}
		impOS, iErr := filepath.Rel(modAbsDir, p)
		if iErr != nil {
			return iErr
		}
		rootRelOS, rrErr := filepath.Rel(rootDir, p)
		if rrErr != nil {
			return rrErr
		}
		protos = append(protos, ownedProtoFile{
			absPath:    p,
			rootRel:    filepath.ToSlash(rootRelOS),
			cfgRel:     cfgRel,
			importPath: filepath.ToSlash(impOS),
		})
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) && !errors.Is(walkErr, os.ErrNotExist) {
		return nil, fmt.Errorf("walking %s: %w", modAbsDir, walkErr)
	}
	sort.Slice(protos, func(i, j int) bool { return protos[i].rootRel < protos[j].rootRel })
	return protos, nil
}

// parseProtoImports parses a `.proto` file AST using `protocompile/parser` and extracts all `import` paths.
func parseProtoImports(filename string, raw []byte) ([]string, error) {
	var firstErr error
	handler := protoreporter.NewHandler(protoreporter.NewReporter(func(err protoreporter.ErrorWithPos) error {
		if firstErr == nil {
			firstErr = err
		}
		return err
	}, nil))
	fileNode, err := protoparser.Parse(filename, bytes.NewReader(raw), handler)
	if err != nil {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, err
	}
	var imports []string
	for _, decl := range fileNode.Decls {
		imp, ok := decl.(*protoast.ImportNode)
		if !ok || imp.Name == nil {
			continue
		}
		imports = append(imports, imp.Name.AsString())
	}
	return imports, nil
}

// resolveImplicitImports scans owned `.proto` files and adds cross-workspace sibling modules and
// Buf-bundled non-WKT imports (`BundledImports`) to the importing module's `deps` (`REQ-mig-imports`).
func resolveImplicitImports(ctx context.Context, rootDir, cfgDir string, src *Source, d Discovery, repl Replacements, l *Layout) ([]Fact, error) {
	decls, err := src.declarations()
	if err != nil {
		return nil, err
	}
	if l.Versions == nil {
		l.Versions = make(map[string]string)
	}
	var facts []Fact
	usedPathRepls := make(map[string]bool)

	versionFor := func(modPath string) (string, string, error) {
		if r, ok := repl.Deps[modPath]; ok && r.Version != "" {
			usedPathRepls[modPath] = true
			l.Versions[modPath] = r.Version
			return r.Version, "--dep", nil
		}
		if v, ok := l.Versions[modPath]; ok {
			return v, "declared already", nil
		}
		if d == nil {
			return "", "", errors.New("no version discovery configured")
		}
		latest, err := d.Latest(ctx, modPath)
		if err != nil {
			return "", "", err
		}
		l.Versions[modPath] = latest.String()
		return latest.String(), "discovered", nil
	}

	filesByDir := make(map[string][]ownedProtoFile, len(decls))
	providesByDir := make(map[string]map[string]bool, len(decls))
	for _, decl := range decls {
		protos, err := collectModuleProtoFiles(rootDir, cfgDir, decl)
		if err != nil {
			return nil, err
		}
		filesByDir[decl.dir] = protos
		pset := make(map[string]bool, len(protos))
		for _, pf := range protos {
			pset[pf.importPath] = true
		}
		providesByDir[decl.dir] = pset
	}

	for _, decl := range decls {
		manifest := l.manifestFor(src.Rooted(decl.dir))
		doneProviders := make(map[string]bool)
		for _, pf := range filesByDir[decl.dir] {
			raw, rErr := os.ReadFile(pf.absPath)
			if rErr != nil {
				facts = append(facts, unmapped(pf.rootRel, "imports unread: "+oneLine(rErr.Error())))
				continue
			}
			imps, pErr := parseProtoImports(pf.importPath, raw)
			if pErr != nil {
				facts = append(facts, unmapped(pf.rootRel, "imports unread: "+oneLine(pErr.Error())))
				continue
			}
			for _, imp := range imps {
				if schema.IsWellKnownImport(imp) {
					continue
				}
				provider, why := "", ""
				key := pf.rootRel + " import " + imp
				if bp, ok := BundledImports[imp]; ok {
					provider, why = bp, "Buf-bundled non-WKT import"
				} else {
					var providers []string
					for _, other := range decls {
						if other.dir != decl.dir && providesByDir[other.dir][imp] {
							providers = append(providers, l.manifestFor(src.Rooted(other.dir)).Module)
						}
					}
					if len(providers) > 1 {
						if !doneProviders["ambig:"+imp] {
							doneProviders["ambig:"+imp] = true
							facts = append(facts, unmapped(key, "provided by multiple workspace modules ("+strings.Join(providers, ", ")+")"))
						}
						continue
					}
					if len(providers) == 1 {
						provider, why = providers[0], "workspace sibling import"
					}
				}
				if provider == "" || doneProviders[provider] {
					continue
				}
				if manifest.Deps != nil {
					if _, already := manifest.Deps[provider]; already {
						if _, ok := repl.Deps[provider]; ok {
							usedPathRepls[provider] = true
						}
						doneProviders[provider] = true
						continue
					}
				}
				doneProviders[provider] = true
				ver, from, vErr := versionFor(provider)
				if vErr != nil {
					facts = append(facts, unmapped(key, "no version discovered for "+provider+" ("+oneLine(vErr.Error())+"): pass --dep "+provider+"="+provider+"@<version>"))
					continue
				}
				if manifest.Deps == nil {
					manifest.Deps = make(map[string]string)
				}
				manifest.Deps[provider] = ver
				facts = append(facts, mapped(key, "deps: "+provider+"@"+ver+" ("+why+", "+from+")"))
			}
		}
	}

	var unused []string
	for p := range pathKeyedModules(l) {
		if _, ok := repl.Deps[p]; ok && !usedPathRepls[p] {
			// Also check if `resolveDeps` already consumed `p` via a sibling BSR name.
			alreadyInDeps := false
			for _, m := range l.Modules {
				if _, has := m.Deps[p]; has {
					alreadyInDeps = true
					break
				}
			}
			if !alreadyInDeps {
				unused = append(unused, p)
			}
		}
	}
	slices.Sort(unused)
	if len(unused) > 0 {
		return nil, fmt.Errorf("--dep %s: no file of the configuration imports what it provides", strings.Join(unused, ", --dep "))
	}
	return facts, nil
}
