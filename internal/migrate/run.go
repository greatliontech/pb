package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/greatliontech/provenance"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/dep"
	"github.com/greatliontech/pb/internal/fetch"
)

// Fact represents one deterministic line in `pb migrate`'s stdout report (`REQ-mig-invocation`).
type Fact struct {
	Source string
	Mapped bool
	Text   string
}

// String renders `<Source> -> <Text>` when `Mapped` is true, or `<Source> !! <Text>` when unmapped.
func (f Fact) String() string {
	if f.Mapped {
		return f.Source + " -> " + f.Text
	}
	return f.Source + " !! " + f.Text
}

func mapped(source, form string) Fact {
	return Fact{Source: oneLine(source), Mapped: true, Text: oneLine(form)}
}

func unmapped(source, why string) Fact {
	return Fact{Source: oneLine(source), Mapped: false, Text: oneLine(why)}
}

// oneLine strips terminal ANSI/OSC escape sequences and control bytes and collapses whitespace
// onto a single printable line so remote error banners cannot corrupt terminal output (`REQ-mig-invocation`).
func oneLine(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c == 0x1b:
			i++
			switch {
			case i < len(text) && text[i] == '[':
				for i++; i < len(text) && text[i] >= 0x20 && text[i] < 0x40; i++ {
				}
			case i < len(text) && strings.IndexByte("]PX_^", text[i]) >= 0:
				for i++; i < len(text); i++ {
					if text[i] == 0x07 {
						break
					}
					if text[i] == 0x1b && i+1 < len(text) && text[i+1] == '\\' {
						i++
						break
					}
					if text[i] == '\n' || text[i] == '\r' {
						i--
						break
					}
				}
				continue
			default:
				for ; i < len(text) && text[i] >= 0x20 && text[i] <= 0x2f; i++ {
				}
			}
			if i >= len(text) || text[i] < 0x30 || text[i] > 0x7e {
				i--
			}
		case c == '\n':
			b.WriteByte('\n')
		case c < 0x20 || c == 0x7f:
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
		}
	}
	for _, line := range strings.Split(b.String(), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			return strings.Join(fields, " ")
		}
	}
	return ""
}

// bufSource captures all Buf configuration files read from `cfgDir`.
type bufSource struct {
	File        *bufFile
	Work        *bufWork
	Members     map[string]*bufFile
	MemberLocks map[string]*bufLock
	Templates   []string
	Rel         string   // `cfgDir` relative to resolution root `Dir` ("." when equal)
	BufFiles    []string // sorted resolution-root-relative paths of all Buf files read (for `--remove-buf`)
}

// Rooted joins a `cfgDir`-relative path onto `s.Rel` (returning `"."` or a clean slash path).
func (s *bufSource) Rooted(p string) string {
	return path.Join(s.Rel, p)
}

type declaredModule struct {
	dir     string // clean slash path of the module's include root relative to `cfgDir`
	bufDir  string // clean slash path of the directory holding this module's `buf.yaml` relative to `cfgDir`
	spelled string
	mod     *bufModule
	version string
	from    string
	in      string
	file    *bufFile
}

func (s *bufSource) declarations() ([]declaredModule, error) {
	if s == nil || (s.File == nil && s.Work == nil) {
		return nil, ErrNoBufConfig
	}
	if s.Work != nil && s.File != nil && s.File.Version == "v2" {
		return nil, fmt.Errorf("%w: v2 %s cannot coexist beside %s", ErrInvalidBuf, BufFileName, BufWorkFileName)
	}
	var decls []declaredModule
	if s.Work != nil {
		for i, d := range s.Work.Directories {
			from := fmt.Sprintf("%s directories[%d]", BufWorkFileName, i)
			dir, err := cleanRelUnder(d, "the configuration's directory")
			if err != nil {
				return nil, fmt.Errorf("%s: %w", from, err)
			}
			mod := &bufModule{Path: ".", SpelledPath: "."}
			member := s.Members[dir]
			ver := "v1"
			if member != nil {
				if !isBufV1Family(member.Version) || len(member.Modules) != 1 {
					return nil, fmt.Errorf("%w: %s: %s must be a single-module v1/v1beta1 %s", ErrInvalidBuf, from, path.Join(dir, BufFileName), BufFileName)
				}
				mod = &member.Modules[0]
				ver = member.Version
			}
			// If a v1beta1 workspace member specified a single `build.roots: [sub]`, its include dir is `path.Join(dir, sub)`.
			effDir := dir
			if mod.Path != "" && mod.Path != "." {
				subClean, cErr := cleanRelUnder(mod.Path, dir)
				if cErr != nil {
					return nil, fmt.Errorf("%s: %w", path.Join(dir, BufFileName), cErr)
				}
				effDir = path.Join(dir, subClean)
			}
			decls = append(decls, declaredModule{
				dir:     effDir,
				bufDir:  dir,
				spelled: d,
				mod:     mod,
				version: ver,
				from:    from,
				in:      path.Join(dir, BufFileName),
				file:    member,
			})
		}
	} else {
		for i := range s.File.Modules {
			m := &s.File.Modules[i]
			from := BufFileName
			if m.FromKey != "" {
				from = m.FromKey
			} else if s.File.Version == "v2" {
				from = fmt.Sprintf("%s modules[%d]", BufFileName, i)
			}
			dir, err := cleanRelUnder(m.Path, "the configuration's directory")
			if err != nil {
				return nil, fmt.Errorf("%s: %w", from, err)
			}
			in := BufFileName
			if s.File.Version == "v2" {
				in = from
			}
			decls = append(decls, declaredModule{
				dir:     dir,
				bufDir:  ".",
				spelled: m.SpelledPath,
				mod:     m,
				version: s.File.Version,
				from:    from,
				in:      in,
				file:    s.File,
			})
		}
	}

	seen := make(map[string]string, len(decls))
	for _, d := range decls {
		if prior, dup := seen[d.dir]; dup {
			return nil, fmt.Errorf("%s: module at %q is declared twice (first by %s)", d.from, d.dir, prior)
		}
		for _, other := range slices.Sorted(maps.Keys(seen)) {
			prior := seen[other]
			if pathContains(other, d.dir) || pathContains(d.dir, other) {
				return nil, fmt.Errorf("%s: module %q nests with module %q (%s); nested module roots are forbidden", d.from, d.dir, other, prior)
			}
		}
		seen[d.dir] = d.from
	}
	return decls, nil
}

// migLayout holds the target `pb.yaml` and optional `pb.work` files constructed during migration.
type migLayout struct {
	Rel                  string
	SingleModule         bool
	SingleIncludeDir     string                      // rooted include dir in single-module mode ("." or `root: <subdir>`)
	Modules              map[string]*config.Manifest // manifestDir ("." in single-module, `<rootedDir>` in multi-module) -> Manifest
	MemberManifestDir    map[string]string           // rooted buf member dir (`src.Rooted(d.bufDir)`) -> manifest key in `Modules`
	RootConsumer         *config.Manifest            // non-nil only in multi-module mode when `generate` is present
	Workspace            *config.WorkFile            // non-nil ONLY when `len(decls) > 1` (`REQ-mig-invocation`)
	OrderedModuleDirs    []string                    // rooted module directories in declaration order
	OrderedModulePaths   []string                    // declared module paths in declaration order
	RulesetVersion       string
	Names                map[string]string // workspace BSR name -> pb module path
	DepPaths             map[string]string // dependency BSR name -> pb module path
	UnresolvedDeps       map[string]bool   // BSR names whose dependency resolution failed in `resolveDeps`
	UnresolvedGenSources map[string]bool   // `inputs[].module` fact source keys already reported unmapped by `resolveDeps`
	Versions             map[string]string // pb module path -> version
	HonorsComments       map[string]bool   // rooted module dir -> true when Buf honored `buf:lint:ignore`
	Facts                []Fact
}

// IsMultiModule reports whether the layout governs multiple modules (`pb.work` emitted).
func (l *migLayout) IsMultiModule() bool {
	return !l.SingleModule
}

func (l *migLayout) manifestFor(rootedModuleDir string) *config.Manifest {
	if l.SingleModule {
		return l.Modules["."]
	}
	return l.Modules[rootedModuleDir]
}

func (l *migLayout) memberManifestDir(rootedBufDir string) string {
	if l.SingleModule {
		return "."
	}
	if mDir, ok := l.MemberManifestDir[rootedBufDir]; ok {
		return mDir
	}
	return rootedBufDir
}

func (l *migLayout) resolveBSRModulePath(bsrName string) (string, bool) {
	if p, ok := l.Names[bsrName]; ok {
		return p, true
	}
	p, ok := l.DepPaths[bsrName]
	return p, ok
}

func (l *migLayout) findOwningModule(rootRel string) (ownerIncludeDir, ownerModulePath, modRel string, ok bool) {
	if l.SingleModule {
		inc := l.SingleIncludeDir
		modPath := l.Modules["."].Module
		if rootRel == inc {
			return inc, modPath, ".", true
		}
		if pathContains(inc, rootRel) {
			rel := rootRel
			if inc != "." {
				rel = strings.TrimPrefix(rootRel, inc+"/")
			}
			return inc, modPath, rel, true
		}
		return "", "", "", false
	}
	for i, dir := range l.OrderedModuleDirs {
		modPath := l.OrderedModulePaths[i]
		if rootRel == dir {
			return dir, modPath, ".", true
		}
		if pathContains(dir, rootRel) {
			rel := rootRel
			if dir != "." {
				rel = strings.TrimPrefix(rootRel, dir+"/")
			}
			return dir, modPath, rel, true
		}
	}
	return "", "", "", false
}

// AttachGenerate attaches `gc` (and `trust.allow_local: true` when `allowLocal` is true)
// to root `pb.yaml` in single-module mode or to `.` consumer `pb.yaml` + `pb.work` in multi-module mode.
func (l *migLayout) AttachGenerate(gc *config.GenerateConfig, allowLocal bool) {
	if l.SingleModule {
		rootM := l.Modules["."]
		rootM.Generate = gc
		if allowLocal {
			if rootM.Trust == nil {
				rootM.Trust = &config.TrustConfig{Posture: config.PostureAllowUnsigned}
			}
			rootM.Trust.AllowLocal = true
		}
		return
	}
	var consumerDeps map[string]string
	for modPath, ver := range l.Versions {
		if modPath == Ruleset || slices.Contains(l.OrderedModulePaths, modPath) {
			continue
		}
		if consumerDeps == nil {
			consumerDeps = make(map[string]string)
		}
		consumerDeps[modPath] = ver
	}
	l.RootConsumer = &config.Manifest{
		Root:     ".",
		Deps:     consumerDeps,
		Generate: gc,
	}
	if !slices.Contains(l.Workspace.Use, ".") {
		l.Workspace.Use = append([]string{"."}, l.Workspace.Use...)
	}
	if allowLocal {
		if l.Workspace.Trust == nil {
			l.Workspace.Trust = &config.TrustConfig{Posture: config.PostureAllowUnsigned}
		}
		l.Workspace.Trust.AllowLocal = true
	}
}

// buildLayout constructs the target `Layout` from `src` and `baseModulePath` (`REQ-mig-invocation`):
// - Single-module repos (including subdirectory modules via `root: <subdir>`) produce ONE root `pb.yaml` and NO `pb.work`!
// - Multi-module repos (`len(decls) > 1`) produce `pb.work` + `<dir>/pb.yaml` per module!
func buildLayout(src *bufSource, baseModulePath string) (*migLayout, error) {
	if src == nil {
		return nil, ErrNoBufConfig
	}
	decls, err := src.declarations()
	if err != nil {
		return nil, err
	}
	if baseModulePath == "" {
		return nil, fmt.Errorf("%w (pass --module <module-path>)", ErrNoModulePath)
	}
	if err := config.ValidateModulePath(baseModulePath); err != nil {
		return nil, err
	}

	single := len(decls) == 1
	l := &migLayout{
		Rel:               src.Rel,
		SingleModule:      single,
		Modules:           make(map[string]*config.Manifest, len(decls)),
		MemberManifestDir: make(map[string]string, len(decls)),
		Names:             make(map[string]string),
	}
	if !single {
		l.Workspace = &config.WorkFile{}
	}

	if src.File != nil && src.File.SharedName != "" {
		l.Facts = append(l.Facts, unmapped(BufFileName+" name "+src.File.SharedName, "v1beta1 shared BSR name cannot identify multiple build.roots modules"))
	}

	for _, d := range decls {
		rootedDir := src.Rooted(d.dir)
		rootedBufDir := src.Rooted(d.bufDir)
		if single {
			l.MemberManifestDir[rootedBufDir] = "."
			rootSub := "."
			if rootedDir != "." {
				validRoot, rErr := config.ValidateRootSubdir(rootedDir)
				if rErr != nil {
					return nil, fmt.Errorf("%s: %w", d.from, rErr)
				}
				rootSub = validRoot
			}
			l.SingleIncludeDir = rootSub
			l.OrderedModuleDirs = []string{rootSub}
			l.OrderedModulePaths = []string{baseModulePath}
			l.Modules["."] = &config.Manifest{
				Module: baseModulePath,
				Root:   rootSub,
			}
			desc := config.ManifestFileName + " module: " + baseModulePath
			if rootSub != "." {
				desc += ", root: " + rootSub
			}
			l.Facts = append(l.Facts, mapped(d.from+" "+d.spelled, desc))
			if d.mod.Name != "" {
				l.Names[d.mod.Name] = baseModulePath
				l.Facts = append(l.Facts, mapped(d.in+".name "+d.mod.Name, "module: "+baseModulePath))
			}
		} else {
			mp := baseModulePath
			if rootedDir != "." {
				mp = baseModulePath + "/" + rootedDir
				if vErr := config.ValidateModulePath(mp); vErr != nil {
					return nil, fmt.Errorf("%s: %w", d.from, vErr)
				}
			}
			l.MemberManifestDir[rootedBufDir] = rootedDir
			l.OrderedModuleDirs = append(l.OrderedModuleDirs, rootedDir)
			l.OrderedModulePaths = append(l.OrderedModulePaths, mp)
			l.Modules[rootedDir] = &config.Manifest{
				Module: mp,
				Root:   ".",
			}
			l.Workspace.Use = append(l.Workspace.Use, rootedDir)
			l.Facts = append(l.Facts, mapped(d.from+" "+d.spelled, path.Join(rootedDir, config.ManifestFileName)+" module: "+mp))
			if d.mod.Name != "" {
				l.Names[d.mod.Name] = mp
				l.Facts = append(l.Facts, mapped(d.in+".name "+d.mod.Name, "module: "+mp))
			}
		}

		exclKey := "excludes"
		if isBufV1Family(d.version) {
			exclKey = "build.excludes"
		}
		for _, e := range d.mod.Excludes {
			l.Facts = append(l.Facts, unmapped(d.in+"."+exclKey+" "+e, "a pb module's archive packages all entries under its include root without path exclusions"))
		}
		for _, inc := range d.mod.Includes {
			l.Facts = append(l.Facts, unmapped(d.in+".includes "+inc, "a pb module's archive packages all entries under its include root without path inclusions"))
		}
	}
	return l, nil
}

// readSource reads `buf.yaml`, `buf.work.yaml`, member `buf.yaml`/`buf.lock` files, `buf.gen.yaml`,
// `buf.gen.*.yaml` templates, and `buf.lock` from `cfgDir` (`REQ-mig-invocation`).
func readSource(rootDir, cfgRel string) (*bufSource, *bufGen, []genTemplate, *bufLock, error) {
	cfgDir := filepath.Join(rootDir, filepath.FromSlash(cfgRel))
	var bufFiles []string
	recordBufFile := func(relToCfg string) {
		relRoot := path.Join(cfgRel, relToCfg)
		if !slices.Contains(bufFiles, relRoot) {
			bufFiles = append(bufFiles, relRoot)
		}
	}
	readOpt := func(relToCfg string) ([]byte, bool, error) {
		abs := filepath.Join(cfgDir, filepath.FromSlash(relToCfg))
		info, err := os.Lstat(abs)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("stat %s: %w", relToCfg, err)
		}
		if info.IsDir() {
			return nil, false, nil
		}
		data, rErr := os.ReadFile(abs)
		if rErr != nil {
			return nil, false, fmt.Errorf("reading %s: %w", relToCfg, rErr)
		}
		recordBufFile(relToCfg)
		return data, true, nil
	}

	src := &bufSource{Rel: cfgRel}
	if b, ok, err := readOpt(BufFileName); err != nil {
		return nil, nil, nil, nil, err
	} else if ok {
		f, pErr := parseBufFile(b)
		if pErr != nil {
			return nil, nil, nil, nil, pErr
		}
		src.File = f
	}

	if b, ok, err := readOpt(BufWorkFileName); err != nil {
		return nil, nil, nil, nil, err
	} else if ok {
		w, pErr := parseBufWork(b)
		if pErr != nil {
			return nil, nil, nil, nil, pErr
		}
		src.Work = w
		src.Members = make(map[string]*bufFile)
		for _, rawDir := range w.Directories {
			memberDir, cErr := cleanRelUnder(rawDir, "the configuration's directory")
			if cErr != nil {
				return nil, nil, nil, nil, fmt.Errorf("%s: %w", BufWorkFileName, cErr)
			}
			mb, mOK, mErr := readOpt(path.Join(memberDir, BufFileName))
			if mErr != nil {
				return nil, nil, nil, nil, mErr
			}
			if mOK {
				mf, pErr := parseBufFile(mb)
				if pErr != nil {
					return nil, nil, nil, nil, fmt.Errorf("%s: %w", path.Join(memberDir, BufFileName), pErr)
				}
				src.Members[memberDir] = mf
			}
			lb, lOK, lErr := readOpt(path.Join(memberDir, BufLockFileName))
			if lErr != nil {
				return nil, nil, nil, nil, lErr
			}
			if lOK {
				ml, pErr := parseBufLock(lb)
				if pErr != nil {
					return nil, nil, nil, nil, fmt.Errorf("%s: %w", path.Join(memberDir, BufLockFileName), pErr)
				}
				if src.MemberLocks == nil {
					src.MemberLocks = make(map[string]*bufLock)
				}
				src.MemberLocks[memberDir] = ml
			}
		}
	}

	if src.File == nil && src.Work == nil {
		return nil, nil, nil, nil, fmt.Errorf("%w at %s (expected %s or %s)", ErrNoBufConfig, cfgDir, BufFileName, BufWorkFileName)
	}

	var genCfg *bufGen
	if b, ok, err := readOpt(BufGenFileName); err != nil {
		return nil, nil, nil, nil, err
	} else if ok {
		g, pErr := parseBufGenNamed(b, BufGenFileName)
		if pErr != nil {
			return nil, nil, nil, nil, pErr
		}
		genCfg = g
	}

	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("reading %s: %w", cfgDir, err)
	}
	for _, de := range entries {
		if !de.IsDir() && isGenTemplate(de.Name()) {
			src.Templates = append(src.Templates, de.Name())
		}
	}
	sort.Strings(src.Templates)

	var templates []genTemplate
	for _, tName := range src.Templates {
		tb, _, tErr := readOpt(tName)
		if tErr != nil {
			return nil, nil, nil, nil, tErr
		}
		tg, pErr := parseBufGenNamed(tb, tName)
		if pErr != nil {
			return nil, nil, nil, nil, pErr
		}
		templates = append(templates, genTemplate{Name: tName, Gen: tg})
	}

	var lockCfg *bufLock
	if b, ok, err := readOpt(BufLockFileName); err != nil {
		return nil, nil, nil, nil, err
	} else if ok {
		l, pErr := parseBufLock(b)
		if pErr != nil {
			return nil, nil, nil, nil, pErr
		}
		lockCfg = l
	}

	sort.Strings(bufFiles)
	src.BufFiles = bufFiles
	return src, genCfg, templates, lockCfg, nil
}

// Options configures `Run` (`pb migrate`, `REQ-mig-invocation`).
type Options struct {
	Dir               string // resolution root where `pb.yaml` / `pb.work` / `pb.lock` are written (defaults to cwd)
	BufDir            string // `--dir <dir>` containing Buf configuration relative to `Dir` (defaults to ".")
	ModulePath        string // `--module <path>` (optional; derived from Git `origin` when empty)
	Replacements      Replacements
	NoRewriteComments bool // `--no-rewrite-comments`
	RemoveBuf         bool // `--remove-buf`
	Out               io.Writer

	// Optional dependency-resolution, registry, and tidy overrides for hermetic tests and CLI wiring.
	discovery       discovery
	pluginTags      fetch.OCITagLister
	Tidy            func(ctx context.Context) error
	CacheDir        string
	Cache           *fetch.Cache
	Client          *fetch.Client
	ClientOptions   *fetch.ClientOptions
	MachineSettings *config.MachineSettings
	TrustedRoot     *provenance.TrustedRoot
	OCITransport    http.RoundTripper
	OCIAuth         map[string]authn.AuthConfig
	PluginPullFlag  string
	PluginPullSet   bool
	Getenv          func(string) string
}

// Run executes `pb migrate` end-to-end (`REQ-mig-invocation`, `REQ-mig-rules-and-comments`,
// `REQ-mig-deps`, `REQ-mig-imports`, `REQ-mig-generation`).
func Run(ctx context.Context, opts Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rawGetenv := opts.Getenv
	outWriter := opts.Out
	if outWriter == nil {
		outWriter = io.Discard
	}

	rootDir := opts.Dir
	if rootDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		rootDir = wd
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return err
	}
	rootDir = absRoot

	cfgRel := "."
	if opts.BufDir != "" {
		c, cErr := cleanRelUnder(filepath.ToSlash(opts.BufDir), "the project root")
		if cErr != nil {
			return fmt.Errorf("--dir: %w", cErr)
		}
		cfgRel = c
	}
	cfgDir := filepath.Join(rootDir, filepath.FromSlash(cfgRel))

	src, genCfg, templates, lockCfg, err := readSource(rootDir, cfgRel)
	if err != nil {
		return err
	}
	if err := checkNoEnclosingPBProject(rootDir); err != nil {
		return err
	}

	modulePath := opts.ModulePath
	if modulePath == "" {
		modulePath, err = fetch.OriginPath(ctx, rootDir, rawGetenv)
		if err != nil {
			return fmt.Errorf("%w (pass --module <module-path>)", err)
		}
	} else if err := config.ValidateModulePath(modulePath); err != nil {
		return fmt.Errorf("--module %q: %v", modulePath, err)
	}

	l, err := buildLayout(src, modulePath)
	if err != nil {
		return err
	}

	// Build default `fetch.Client`, `Discovery`, and `TagLister` when not overridden by caller.
	env, err := fetch.BootstrapEnv(fetch.BootstrapOptions{
		MachineSettings: opts.MachineSettings,
		TrustedRoot:     opts.TrustedRoot,
		Cache:           opts.Cache,
		CacheDir:        opts.CacheDir,
		Getenv:          rawGetenv,
	})
	if err != nil {
		return err
	}
	ms := env.MachineSettings
	tr := env.TrustedRoot
	cacheDir := env.CacheDir

	disc := opts.discovery
	client := opts.Client
	if disc == nil {
		if client == nil {
			client, err = fetch.NewClientFromSettings(ms, env.Cache, tr, nil, nil, opts.ClientOptions, rawGetenv)
			if err != nil {
				return err
			}
		}
		disc = newClientDiscovery(client)
	}

	pullRes, err := ms.Resolve(config.KeyPluginPull, opts.PluginPullFlag, opts.PluginPullSet)
	if err != nil {
		return err
	}
	if _, err := fetch.ParsePullPolicy(pullRes.Value); err != nil {
		return err
	}

	tagLister := opts.pluginTags
	if tagLister == nil {
		if pullRes.Value == "never" {
			tagLister = func(ctx context.Context, _ string) ([]string, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return nil, errors.New("OCI tag listing disabled by plugin_pull=never")
			}
		} else {
			tagLister = fetch.NewOCITagLister(opts.OCITransport, opts.OCIAuth, rawGetenv)
		}
	}

	facts := slices.Clone(l.Facts)

	depFacts, err := resolveDeps(ctx, disc, src, lockCfg, genCfg, templates, opts.Replacements, l)
	if err != nil {
		return err
	}
	facts = append(facts, depFacts...)

	impFacts, err := resolveImplicitImports(ctx, rootDir, cfgDir, src, disc, opts.Replacements, l)
	if err != nil {
		return err
	}
	facts = append(facts, impFacts...)

	ruleFacts, err := resolveRules(src, l)
	if err != nil {
		return err
	}
	facts = append(facts, ruleFacts...)

	statRel := func(rel string) (exists, isDir bool) {
		fi, sErr := os.Stat(filepath.Join(rootDir, filepath.FromSlash(rel)))
		if sErr != nil {
			return false, false
		}
		return true, fi.IsDir()
	}
	genFacts, err := resolveGeneration(ctx, genCfg, templates, opts.Replacements, l, tagLister, statRel)
	if err != nil {
		return err
	}
	facts = append(facts, genFacts...)
	facts = append(facts, collectUnmodeledFacts(src, genCfg, templates, lockCfg)...)

	// Format all target `pb.yaml` and `pb.work` files BEFORE checking/writing disk.
	type plannedFile struct {
		relPath string
		data    []byte
	}
	var planned []plannedFile
	addPlanned := func(rel string, data []byte, fErr error) error {
		if fErr != nil {
			return fmt.Errorf("%s: %w", rel, fErr)
		}
		planned = append(planned, plannedFile{relPath: rel, data: data})
		return nil
	}

	if l.RootConsumer != nil {
		b, fErr := config.FormatManifest(l.RootConsumer)
		if fErr == nil {
			b = append([]byte(config.ManifestSchemaHeader), b...)
		}
		if err := addPlanned(config.ManifestFileName, b, fErr); err != nil {
			return err
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(l.Modules)) {
		b, fErr := config.FormatManifest(l.Modules[dir])
		if fErr == nil {
			b = append([]byte(config.ManifestSchemaHeader), b...)
		}
		if err := addPlanned(path.Join(dir, config.ManifestFileName), b, fErr); err != nil {
			return err
		}
	}
	if l.Workspace != nil {
		b, fErr := config.FormatWork(l.Workspace)
		if fErr == nil {
			b = append([]byte(config.WorkSchemaHeader), b...)
		}
		if err := addPlanned(config.WorkFileName, b, fErr); err != nil {
			return err
		}
	}

	// Pre-write refusal check (`REQ-mig-invocation`): fail before writing anything if ANY target
	// `pb.yaml`, `pb.work`, or `pb.lock` already exists!
	var checkPaths []string
	addCheckPath := func(rel string) {
		if !slices.Contains(checkPaths, rel) {
			checkPaths = append(checkPaths, rel)
		}
	}
	addCheckPath(config.ManifestFileName)
	addCheckPath(config.WorkFileName)
	addCheckPath(config.LockFileName)
	for _, pf := range planned {
		addCheckPath(pf.relPath)
	}
	for _, dir := range l.OrderedModuleDirs {
		if dir != "." {
			addCheckPath(path.Join(dir, config.ManifestFileName))
			addCheckPath(path.Join(dir, config.WorkFileName))
			addCheckPath(path.Join(dir, config.LockFileName))
		}
	}
	sort.Strings(checkPaths)

	for _, rel := range checkPaths {
		abs := filepath.Join(rootDir, filepath.FromSlash(rel))
		if _, sErr := os.Lstat(abs); sErr == nil {
			return fmt.Errorf("%w: %s already exists", ErrTargetExists, rel)
		} else if !errors.Is(sErr, fs.ErrNotExist) && !errors.Is(sErr, os.ErrNotExist) {
			return sErr
		}
	}

	printReport := func(finalErr error) error {
		hasUnmapped := false
		for _, f := range facts {
			if !f.Mapped {
				hasUnmapped = true
			}
			if _, wErr := fmt.Fprintln(outWriter, f.String()); wErr != nil {
				return wErr
			}
		}
		if finalErr != nil {
			return finalErr
		}
		if hasUnmapped {
			return ErrUnmapped
		}
		return nil
	}

	// Sort planned files deterministically and write atomically.
	sort.Slice(planned, func(i, j int) bool { return planned[i].relPath < planned[j].relPath })
	for _, pf := range planned {
		abs := filepath.Join(rootDir, filepath.FromSlash(pf.relPath))
		if wErr := config.WriteAtomicRegularFileMkdir(abs, pf.data, 0o644); wErr != nil {
			return printReport(fmt.Errorf("writing %s: %w", pf.relPath, wErr))
		}
		facts = append(facts, mapped(pf.relPath, "written"))
	}

	// Rewrite Buf-honored `// buf:lint:ignore <ID>` leading comments unless `--no-rewrite-comments` is given.
	if opts.NoRewriteComments {
		facts = append(facts, mapped("--no-rewrite-comments", "suppression comments left untouched"))
	} else {
		commentFacts, cErr := rewriteOwnedProtoComments(rootDir, cfgDir, src, l)
		facts = append(facts, commentFacts...)
		if cErr != nil {
			return printReport(fmt.Errorf("rewriting suppression comments: %w", cErr))
		}
	}

	// Run `tidy` (`pb dep tidy`) to pin `pb.lock` (`REQ-mig-invocation`).
	runTidy := opts.Tidy
	if runTidy == nil {
		runTidy = func(tCtx context.Context) error {
			_, tErr := dep.TidyProject(tCtx, dep.TidyOptions{
				WorkingDir:                rootDir,
				CacheDir:                  cacheDir,
				Cache:                     opts.Cache,
				Client:                    opts.Client, // note: nil lets TidyProject build a fresh client with the newly written TrustConfig!
				ClientOptions:             opts.ClientOptions,
				MachineSettings:           ms,
				TrustedRoot:               tr,
				OCITransport:              opts.OCITransport,
				OCIAuth:                   opts.OCIAuth,
				PluginPullFlag:            opts.PluginPullFlag,
				PluginPullSet:             opts.PluginPullSet,
				PruneUnreachableOverrides: true,
				Getenv:                    rawGetenv,
			})
			return tErr
		}
	}
	if tErr := runTidy(ctx); tErr != nil {
		return printReport(fmt.Errorf("pb dep tidy failed after writing manifests: %w", tErr))
	}
	if _, sErr := os.Lstat(filepath.Join(rootDir, config.LockFileName)); sErr == nil {
		facts = append(facts, mapped(config.LockFileName, "written"))
	}

	// `--remove-buf`: remove `buf.*` files ONLY when `--remove-buf` is set AND zero unmapped facts occurred AND `tidy` passed!
	hasAnyUnmapped := false
	for _, f := range facts {
		if !f.Mapped {
			hasAnyUnmapped = true
			break
		}
	}
	if opts.RemoveBuf && !hasAnyUnmapped {
		for _, bfRel := range src.BufFiles {
			abs := filepath.Join(rootDir, filepath.FromSlash(bfRel))
			if rErr := os.Remove(abs); rErr != nil && !errors.Is(rErr, fs.ErrNotExist) {
				return printReport(fmt.Errorf("removing %s: %w", bfRel, rErr))
			}
			facts = append(facts, mapped(bfRel, "removed (--remove-buf)"))
		}
	}

	return printReport(nil)
}

func checkNoEnclosingPBProject(rootDir string) error {
	for _, base := range []string{config.ManifestFileName, config.WorkFileName, config.LockFileName} {
		if _, err := os.Lstat(filepath.Join(rootDir, base)); err == nil {
			return fmt.Errorf("%w: %s already exists", ErrTargetExists, base)
		} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	evalRoot := filepath.Clean(rootDir)
	if resolved, err := config.EvalExistingPath(rootDir); err == nil {
		evalRoot = resolved
	}
	cur := evalRoot
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
		workPath := filepath.Join(cur, config.WorkFileName)
		if _, err := os.Lstat(workPath); err == nil {
			return fmt.Errorf("%w: enclosing %s already exists at %s", ErrTargetExists, config.WorkFileName, workPath)
		} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		manifestPath := filepath.Join(cur, config.ManifestFileName)
		if mb, err := os.ReadFile(manifestPath); err == nil {
			if m, pErr := config.ParseManifest(mb); pErr == nil && m.Module != "" {
				incDir := cur
				if m.Root != "" && m.Root != "." {
					incDir = filepath.Join(cur, filepath.FromSlash(m.Root))
				}
				if resolvedInc, iErr := config.EvalExistingPath(incDir); iErr == nil {
					incDir = resolvedInc
				}
				if rel, rErr := filepath.Rel(incDir, evalRoot); rErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return fmt.Errorf("%w: %s lies inside enclosing module %s (%s)", ErrTargetExists, rootDir, m.Module, manifestPath)
				}
			}
		}
	}
	return nil
}

func collectUnmodeledFacts(src *bufSource, genCfg *bufGen, templates []genTemplate, lockCfg *bufLock) []Fact {
	var facts []Fact
	note := func(file string, keys []string) {
		for _, k := range keys {
			facts = append(facts, unmapped(file+" "+k, "unmodeled Buf configuration key"))
		}
	}
	if src.File != nil {
		note(BufFileName, src.File.Unmodeled)
	}
	if src.Work != nil {
		note(BufWorkFileName, src.Work.Unmodeled)
	}
	for _, dir := range slices.Sorted(maps.Keys(src.Members)) {
		note(path.Join(dir, BufFileName), src.Members[dir].Unmodeled)
	}
	if genCfg != nil {
		note(BufGenFileName, genCfg.Unmodeled)
	}
	for _, t := range templates {
		note(t.Name, t.Gen.Unmodeled)
	}
	if lockCfg != nil {
		note(BufLockFileName, lockCfg.Unmodeled)
	}
	for _, dir := range slices.Sorted(maps.Keys(src.MemberLocks)) {
		note(path.Join(dir, BufLockFileName), src.MemberLocks[dir].Unmodeled)
	}
	return facts
}

func rewriteOwnedProtoComments(rootDir, cfgDir string, src *bufSource, l *migLayout) ([]Fact, error) {
	var facts []Fact
	decls, err := src.declarations()
	if err != nil {
		return nil, err
	}
	for _, d := range decls {
		rootedDir := src.Rooted(d.dir)
		if !l.HonorsComments[rootedDir] {
			continue
		}
		protos, pErr := collectModuleProtoFiles(rootDir, cfgDir, d)
		if pErr != nil {
			return facts, pErr
		}
		for _, pf := range protos {
			raw, rErr := os.ReadFile(pf.absPath)
			if rErr != nil {
				return facts, fmt.Errorf("reading %s: %w", pf.rootRel, rErr)
			}
			res := rewriteComments(raw)
			if res.Rewritten == 0 && len(res.Block) == 0 && len(res.Unknown) == 0 {
				continue
			}
			if res.Rewritten > 0 {
				if wErr := config.WriteAtomicExistingRegularFile(pf.absPath, res.Text, 0); wErr != nil {
					return facts, fmt.Errorf("writing %s: %w", pf.rootRel, wErr)
				}
				facts = append(facts, mapped(pf.rootRel, fmt.Sprintf("%d suppression comment(s) rewritten to pb:ignore", res.Rewritten)))
			}
			for _, line := range res.Unknown {
				facts = append(facts, unmapped(fmt.Sprintf("%s:%d", pf.rootRel, line), "buf:lint:ignore names a rule or category absent from "+Ruleset))
			}
			for _, line := range res.Displaced {
				facts = append(facts, unmapped(fmt.Sprintf("%s:%d", pf.rootRel, line), "displaced comment position: pb reads the leading // comment block directly above the finding's declaration line"))
			}
			for _, line := range res.Block {
				facts = append(facts, unmapped(fmt.Sprintf("%s:%d", pf.rootRel, line), "directive inside /* ... */ block comment; pb reads // line comments only"))
			}
		}
	}
	return facts, nil
}
