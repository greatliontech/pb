package migrate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/greatliontech/glob"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
)

// catalogRegistry is the OCI registry prefix hosting the `pb-plugins` catalog (`REQ-mig-generation`).
const catalogRegistry = config.PBPluginsOCIRoot

// Catalog lists the 73 canonical BSR plugin names mapped to `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>`
// (`REQ-mig-generation`, verified by `TestSpecTablesAndRulesetCorpusSync`).
var Catalog = []string{
	"buf.build/anthropics/buffa",
	"buf.build/anthropics/connect-rust",
	"buf.build/apple/swift",
	"buf.build/bufbuild/connect-es",
	"buf.build/bufbuild/connect-go",
	"buf.build/bufbuild/connect-kotlin",
	"buf.build/bufbuild/connect-query",
	"buf.build/bufbuild/connect-swift",
	"buf.build/bufbuild/connect-swift-mocks",
	"buf.build/bufbuild/connect-web",
	"buf.build/bufbuild/es",
	"buf.build/bufbuild/grpc-py",
	"buf.build/bufbuild/knit-ts",
	"buf.build/bufbuild/protoschema-bigquery",
	"buf.build/bufbuild/protoschema-jsonschema",
	"buf.build/bufbuild/protoschema-pubsub",
	"buf.build/bufbuild/py",
	"buf.build/bufbuild/validate-cpp",
	"buf.build/bufbuild/validate-go",
	"buf.build/bufbuild/validate-java",
	"buf.build/community/chrusty-jsonschema",
	"buf.build/community/google-gnostic-openapi",
	"buf.build/community/mercari-grpc-federation",
	"buf.build/community/mfridman-go-json",
	"buf.build/community/mitchellh-go-json",
	"buf.build/community/planetscale-vtprotobuf",
	"buf.build/community/pseudomuto-doc",
	"buf.build/community/roadrunner-server-php-grpc",
	"buf.build/community/scalapb-scala",
	"buf.build/community/scalapb-zio-grpc",
	"buf.build/community/stephenh-ts-proto",
	"buf.build/community/sudorandom-connect-openapi",
	"buf.build/community/timostamm-protobuf-ts",
	"buf.build/connectrpc/dart",
	"buf.build/connectrpc/es",
	"buf.build/connectrpc/go",
	"buf.build/connectrpc/gosimple",
	"buf.build/connectrpc/kotlin",
	"buf.build/connectrpc/py",
	"buf.build/connectrpc/python",
	"buf.build/connectrpc/query-es",
	"buf.build/connectrpc/rust",
	"buf.build/connectrpc/swift",
	"buf.build/connectrpc/swift-mocks",
	"buf.build/grpc-ecosystem/gateway",
	"buf.build/grpc-ecosystem/openapiv2",
	"buf.build/grpc-ecosystem/openapiv3",
	"buf.build/grpc/cpp",
	"buf.build/grpc/csharp",
	"buf.build/grpc/go",
	"buf.build/grpc/java",
	"buf.build/grpc/kotlin",
	"buf.build/grpc/node",
	"buf.build/grpc/objc",
	"buf.build/grpc/php",
	"buf.build/grpc/python",
	"buf.build/grpc/ruby",
	"buf.build/grpc/swift",
	"buf.build/grpc/swift-protobuf",
	"buf.build/grpc/web",
	"buf.build/pluginrpc/go",
	"buf.build/protocolbuffers/cpp",
	"buf.build/protocolbuffers/csharp",
	"buf.build/protocolbuffers/dart",
	"buf.build/protocolbuffers/go",
	"buf.build/protocolbuffers/java",
	"buf.build/protocolbuffers/js",
	"buf.build/protocolbuffers/kotlin",
	"buf.build/protocolbuffers/objc",
	"buf.build/protocolbuffers/php",
	"buf.build/protocolbuffers/pyi",
	"buf.build/protocolbuffers/python",
	"buf.build/protocolbuffers/ruby",
}

// catalogRepository maps `buf.build/<owner>/<plugin>` to `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>`.
func catalogRepository(bsrName string) string {
	return catalogRegistry + strings.TrimPrefix(bsrName, "buf.build")
}

func inPluginCatalog(bsrName string) bool {
	i := sort.SearchStrings(Catalog, bsrName)
	return i < len(Catalog) && Catalog[i] == bsrName
}

var pluginUnmodeledReasons = map[string]string{
	"strategy":      "pb generates deterministically over the configured request set",
	"types":         "pb filters inputs by file/module globs rather than descriptor type names",
	"exclude_types": "pb filters inputs by file/module globs rather than descriptor type names",
	"revision":      "pb pins OCI plugins by content-addressed sha256 image digest in pb.lock",
	"protoc_path":   "pb compiles descriptors natively without invoking external protoc",
	"remote":        "Buf v1 alpha server-side execution is unsupported; pb executes plugins locally in a sandbox",
}

// genTemplate pairs a `buf.gen.<name>.yaml` filename with its parsed `*BufGen`.
type genTemplate struct {
	Name string
	Gen  *bufGen
}

// statFunc reports whether a resolution-root-relative slash path exists on disk and whether it is a directory.
type statFunc func(rel string) (exists, isDir bool)

func isValidJobName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

type tagListingResult struct {
	tags    map[string]bool
	highest string
	err     error
}

func listCatalogTags(ctx context.Context, repo string, tags fetch.OCITagLister, cache map[string]tagListingResult) tagListingResult {
	if tags == nil {
		return tagListingResult{err: errors.New("no OCI registry tag lister configured")}
	}
	if cache != nil {
		if res, seen := cache[repo]; seen {
			return res
		}
	}
	if err := ctx.Err(); err != nil {
		return tagListingResult{err: err}
	}
	all, err := tags(ctx, repo)
	if err != nil {
		res := tagListingResult{err: err}
		if cache != nil && ctx.Err() == nil {
			cache[repo] = res
		}
		return res
	}
	tagSet := make(map[string]bool, len(all))
	for _, t := range all {
		tagSet[t] = true
	}
	res := tagListingResult{
		tags:    tagSet,
		highest: fetch.HighestPluginVersionTag(all),
	}
	if cache != nil {
		cache[repo] = res
	}
	return res
}

func resolveOCIPluginRef(ctx context.Context, key, bsrName, version string, repl Replacements, tags fetch.OCITagLister, cache map[string]tagListingResult) (string, Fact, error) {
	if ref, ok := repl.Plugins[bsrName]; ok {
		return ref, mapped(key, "ref: "+ref+" (--plugin)"), nil
	}
	if !inPluginCatalog(bsrName) {
		return "", unmapped(key, "not in the plugin catalog: pass --plugin "+bsrName+"=<registry>/<repo>:<tag>"), nil
	}
	repo := catalogRepository(bsrName)
	if version != "" {
		ref := repo + ":" + version
		if err := config.ValidateOCIPluginRef(ref); err != nil {
			return "", unmapped(key, "invalid OCI tag for version "+version+" ("+err.Error()+"): pass --plugin "+bsrName+"=<registry>/<repo>:<tag>"), nil
		}
		if tags != nil {
			res := listCatalogTags(ctx, repo, tags, cache)
			if res.err != nil && ctx.Err() != nil {
				return "", Fact{}, ctx.Err()
			}
			if res.err == nil && !res.tags[version] {
				if res.highest != "" {
					return "", unmapped(key, "tag "+version+" is not published in "+repo+" (highest published: "+res.highest+"): pass --plugin "+bsrName+"="+repo+":"+res.highest), nil
				}
				return "", unmapped(key, "tag "+version+" is not published in "+repo+" (no published v* tag found): pass --plugin "+bsrName+"=<registry>/<repo>:<tag>"), nil
			}
		}
		return ref, mapped(key, "ref: "+ref+" (catalog)"), nil
	}
	res := listCatalogTags(ctx, repo, tags, cache)
	if res.err != nil && ctx.Err() != nil {
		return "", Fact{}, ctx.Err()
	}
	switch {
	case res.err != nil:
		return "", unmapped(key, "listing tags for "+repo+" failed ("+oneLine(res.err.Error())+"): specify a version or pass --plugin "+bsrName+"=<registry>/<repo>:<tag>"), nil
	case res.highest == "":
		return "", unmapped(key, "no published v* tag found in "+repo+": pass --plugin "+bsrName+"=<registry>/<repo>:<tag>"), nil
	default:
		ref := repo + ":" + res.highest
		return ref, mapped(key, "ref: "+ref+" (catalog highest tag)"), nil
	}
}

// resolveGeneration translates `buf.gen.yaml` (into default `generate`) and `buf.gen.<name>.yaml`
// templates (into `generate.jobs.<name>`), mapping remote/local plugins, `inputs`, `clean`, and
// `v1`/`v1beta1`/`v2` `managed` mode (`REQ-mig-generation`).
func resolveGeneration(
	ctx context.Context,
	gen *bufGen,
	templates []genTemplate,
	repl Replacements,
	l *migLayout,
	tags fetch.OCITagLister,
	stat statFunc,
) ([]Fact, error) {
	if gen == nil && len(templates) == 0 {
		if err := unusedReplacements("plugin", repl.Plugins, nil, "no "+BufGenFileName+" or buf.gen.*.yaml exists"); err != nil {
			return nil, err
		}
		return nil, nil
	}

	type genUnit struct {
		fileName string
		jobName  string // "" for default `buf.gen.yaml`, `<name>` for `buf.gen.<name>.yaml`
		gen      *bufGen
	}
	var units []genUnit
	if gen != nil {
		units = append(units, genUnit{fileName: BufGenFileName, gen: gen})
	}
	for _, t := range templates {
		jn, _ := genTemplateJobName(t.Name)
		units = append(units, genUnit{fileName: t.Name, jobName: jn, gen: t.Gen})
	}

	namedBSRPlugins := make(map[string]bool)
	for _, u := range units {
		for _, p := range u.gen.Plugins {
			if p.Remote != "" {
				name, _ := bsrSplit(p.Remote)
				namedBSRPlugins[name] = true
			}
		}
	}
	if err := unusedReplacements("plugin", repl.Plugins, namedBSRPlugins, "no generation file names such a plugin"); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(repl.Plugins)) {
		if err := config.ValidateOCIPluginRef(repl.Plugins[name]); err != nil {
			return nil, fmt.Errorf("--plugin %s=%s: %v", name, repl.Plugins[name], err)
		}
	}

	var facts []Fact
	tagCache := make(map[string]tagListingResult)
	gc := &config.GenerateConfig{}
	sawAnyLocal := false

	for _, u := range units {
		if u.jobName != "" && !isValidJobName(u.jobName) {
			facts = append(facts, unmapped(u.fileName, fmt.Sprintf("template name %q is not a valid generate.jobs.<name> identifier ([A-Za-z0-9_-]+)", u.jobName)))
			continue
		}

		job, usedLocal, unitFacts, ok, err := translateGenJob(ctx, u.fileName, u.jobName, u.gen, repl, l, tags, tagCache, stat)
		if err != nil {
			return nil, err
		}
		facts = append(facts, unitFacts...)
		if usedLocal {
			sawAnyLocal = true
		}
		if !ok {
			continue
		}
		if u.jobName == "" {
			gc.GenerateJob = job
		} else {
			if gc.Jobs == nil {
				gc.Jobs = make(map[string]config.GenerateJob)
			}
			gc.Jobs[u.jobName] = job
		}
	}

	if len(gc.Plugins) == 0 && len(gc.Jobs) == 0 {
		return facts, nil
	}

	l.AttachGenerate(gc, sawAnyLocal)
	if sawAnyLocal {
		targetFile := config.ManifestFileName
		if l.IsMultiModule() {
			targetFile = config.WorkFileName
		}
		facts = append(facts, mapped("local plugin execution", targetFile+" trust.allow_local: true"))
	}
	return facts, nil
}

func translateGenJob(
	ctx context.Context,
	fileName string,
	jobName string,
	g *bufGen,
	repl Replacements,
	l *migLayout,
	tags fetch.OCITagLister,
	tagCache map[string]tagListingResult,
	stat statFunc,
) (config.GenerateJob, bool, []Fact, bool, error) {
	var facts []Fact
	report := func(f Fact) { facts = append(facts, f) }

	targetPrefix := "generate"
	if jobName != "" {
		targetPrefix = "generate.jobs." + jobName
		report(mapped(fileName, targetPrefix))
	}

	var inputFacts []Fact
	inputs, hasExplicitInputs, inputsAllUnmapped, err := translateGenInputs(fileName, targetPrefix, g, l, stat, func(f Fact) {
		inputFacts = append(inputFacts, f)
	})
	if err != nil {
		return config.GenerateJob{}, false, nil, false, err
	}

	// In multi-module workspaces, `./pb.yaml` is a consumer manifest without `module:`, so `inputs`
	// must explicitly list the workspace modules when `buf.gen.yaml` omitted `inputs` (`REQ-codegen-inputs`).
	if !hasExplicitInputs && !inputsAllUnmapped && l.IsMultiModule() {
		for _, modPath := range l.OrderedModulePaths {
			inputs = append(inputs, config.InputSpec{Module: modPath})
		}
	}

	var plugins []config.PluginSpec
	usedLocal := false
	for i, p := range g.Plugins {
		key := fmt.Sprintf("%s plugins[%d]", fileName, i)
		var spec config.PluginSpec
		kept := true

		switch {
		case p.Remote != "":
			bsrName, ver := bsrSplit(p.Remote)
			ref, fact, rErr := resolveOCIPluginRef(ctx, key+".remote "+p.Remote, bsrName, ver, repl, tags, tagCache)
			if rErr != nil {
				return config.GenerateJob{}, false, nil, false, rErr
			}
			report(fact)
			spec.Ref = ref
			kept = ref != ""

		case len(p.Local) > 0:
			if strings.TrimSpace(p.Local[0]) == "" {
				report(unmapped(key+".local", "empty local command"))
				kept = false
				break
			}
			if reason := unportableLocalPluginReason(p.Local); reason != "" {
				report(unmapped(key+".local "+strings.Join(p.Local, " "), reason))
				kept = false
				break
			}
			if slices.ContainsFunc(p.Local, func(s string) bool {
				return s == "" || strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
			}) {
				report(unmapped(key+".local "+strings.Join(p.Local, " "), "pb.yaml local plugin arguments must be non-empty single-line strings without control characters"))
				kept = false
				break
			}
			spec.Local = slices.Clone(p.Local)
			report(mapped(key+".local "+strings.Join(p.Local, " "), targetPrefix+".plugins.local: "+strings.Join(p.Local, " ")))

		case p.ProtocBuiltin != "":
			bsr := "buf.build/protocolbuffers/" + p.ProtocBuiltin
			if inPluginCatalog(bsr) {
				report(unmapped(key+".protoc_builtin "+p.ProtocBuiltin, "pb executes standalone plugins without external protoc builtins; use OCI plugin "+catalogRepository(bsr)))
			} else {
				report(unmapped(key+".protoc_builtin "+p.ProtocBuiltin, "pb executes standalone plugins without external protoc builtins; configure a standalone OCI or local plugin in pb.yaml"))
			}
			kept = false

		default:
			kept = false
		}

		if kept {
			outRel := path.Join(l.Rel, p.Out)
			if path.IsAbs(p.Out) || outRel == ".." || strings.HasPrefix(outRel, "../") {
				report(unmapped(key+".out "+p.Out, "output path "+p.Out+" escapes the resolution root"))
				kept = false
			} else if cleanOut, vErr := config.ValidateCleanRelDir(outRel); vErr != nil {
				report(unmapped(key+".out "+p.Out, "invalid output directory: "+vErr.Error()))
				kept = false
			} else {
				spec.Out = cleanOut
				report(mapped(key+".out "+p.Out, targetPrefix+".plugins.out: "+cleanOut))
			}
		}

		if kept && len(p.Opt) > 0 {
			spec.Opt = slices.Clone(p.Opt)
			joined := spec.Parameter()
			report(mapped(key+".opt "+joined, targetPrefix+".plugins.opt: "+joined))
		}
		if kept && p.IncludeImports {
			spec.IncludeImports = true
			report(mapped(key+".include_imports true", targetPrefix+".plugins.include_imports: true"))
		}
		if kept && p.IncludeWKT {
			spec.IncludeWKT = true
			report(mapped(key+".include_wkt true", targetPrefix+".plugins.include_wkt: true"))
		}
		if kept {
			if len(spec.Local) > 0 {
				usedLocal = true
			}
			plugins = append(plugins, spec)
		}

		for _, uKey := range p.Unmodeled {
			leaf := uKey
			if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
				leaf = leaf[dot+1:]
			}
			reason, known := pluginUnmodeledReasons[leaf]
			if !known {
				reason = "unmodeled Buf plugin key"
			}
			report(unmapped(key+"."+leaf, reason))
		}
	}

	facts = append(facts, inputFacts...)

	if len(plugins) == 0 {
		if g.Clean {
			report(mapped(fileName+" clean true", "nothing: no plugins mapped in "+fileName))
		}
		if g.Managed != nil {
			if !g.Managed.Enabled {
				_, fs := translateManagedOverrides(fileName, targetPrefix, g.Managed, l)
				facts = append(facts, fs...)
			} else {
				report(unmapped(fileName+" managed", "no plugins mapped in "+fileName))
			}
		}
		report(unmapped(fileName+" plugins", "no plugin mapped in "+fileName))
		return config.GenerateJob{}, false, facts, false, nil
	}

	if inputsAllUnmapped {
		if g.Clean {
			report(mapped(fileName+" clean true", "nothing: no inputs mapped in "+fileName))
		}
		if g.Managed != nil {
			if !g.Managed.Enabled {
				_, fs := translateManagedOverrides(fileName, targetPrefix, g.Managed, l)
				facts = append(facts, fs...)
			} else {
				report(unmapped(fileName+" managed", "no inputs mapped in "+fileName))
			}
		}
		return config.GenerateJob{}, false, facts, false, nil
	}

	if g.Clean {
		report(mapped(fileName+" clean true", targetPrefix+".clean: true"))
	}
	overrides, mgFacts := translateManagedOverrides(fileName, targetPrefix, g.Managed, l)
	facts = append(facts, mgFacts...)

	job := config.GenerateJob{
		Inputs:    inputs,
		Clean:     g.Clean,
		Plugins:   plugins,
		Overrides: overrides,
	}
	return job, usedLocal, facts, true, nil
}

func translateGenInputs(
	fileName string,
	targetPrefix string,
	g *bufGen,
	l *migLayout,
	stat statFunc,
	report func(Fact),
) (inputs []config.InputSpec, hasExplicit bool, allUnmapped bool, err error) {
	if len(g.Inputs) == 0 {
		return nil, false, false, nil
	}

	var out []config.InputSpec
	rooted := func(p string) string { return path.Join(l.Rel, p) }

	addModuleFiles := func(modPath string, fileGlobs []string) {
		for i := range out {
			if out[i].Module == modPath && out[i].Path == "" && out[i].DescriptorSet == "" {
				if len(fileGlobs) == 0 || len(out[i].Files) == 0 {
					out[i].Files = nil
					return
				}
				for _, fg := range fileGlobs {
					if !slices.Contains(out[i].Files, fg) {
						out[i].Files = append(out[i].Files, fg)
					}
				}
				return
			}
		}
		out = append(out, config.InputSpec{Module: modPath, Files: slices.Clone(fileGlobs)})
	}

	for i, in := range g.Inputs {
		key := fmt.Sprintf("%s inputs[%d]", fileName, i)
		switch in.Kind {
		case "directory":
			base, err := cleanRelUnder(in.Value, "the configuration's directory")
			if err != nil {
				report(unmapped(key+".directory "+in.Value, "lies outside the resolution root"))
				continue
			}
			paths := in.Paths
			pkeys := make([]string, len(paths))
			for j, p := range paths {
				pkeys[j] = fmt.Sprintf("%s.paths[%d] %s", key, j, p)
			}
			if len(paths) == 0 {
				if base == "." {
					for _, mp := range l.OrderedModulePaths {
						addModuleFiles(mp, nil)
					}
					report(mapped(key+".directory "+in.Value, targetPrefix+" default project inputs"))
					for j, ep := range in.ExcludePaths {
						report(unmapped(fmt.Sprintf("%s.exclude_paths[%d] %s", key, j, ep), "pb inputs use positive file globs without exclude_paths"))
					}
					reportUnmodeledInputKeys(report, key, in.Unmodeled)
					continue
				}
				paths = []string{base}
				pkeys = []string{key + ".directory " + in.Value}
			}

			for j, p := range paths {
				pkey := pkeys[j]
				relCfg, cErr := cleanRelUnder(p, "the configuration's directory")
				if cErr != nil {
					return nil, false, false, fmt.Errorf("%w: %s: %v", ErrInvalidBuf, pkey, cErr)
				}
				if base != "." && relCfg != base && !pathContains(base, relCfg) {
					return nil, false, false, fmt.Errorf("%w: %s lies outside input directory %s", ErrInvalidBuf, pkey, base)
				}
				relRoot := rooted(relCfg)
				ownerDir, ownerMod, modRel, matchedMod := l.findOwningModule(relRoot)
				if !matchedMod {
					// Check whether `relRoot` is a parent directory containing one or more declared modules.
					var containedMods []string
					for idx, modDir := range l.OrderedModuleDirs {
						if modDir == relRoot || pathContains(relRoot, modDir) {
							containedMods = append(containedMods, l.OrderedModulePaths[idx])
						}
					}
					if len(containedMods) > 0 {
						for _, cm := range containedMods {
							addModuleFiles(cm, nil)
						}
						report(mapped(pkey, targetPrefix+".inputs: modules "+strings.Join(containedMods, ", ")))
						continue
					}
					// Otherwise check if `relRoot` is an ad-hoc local directory inside the project root.
					if exists, isDir := stat(relRoot); exists && isDir {
						if cleanDir, vErr := config.ValidateCleanRelDir(relRoot); vErr == nil {
							out = append(out, config.InputSpec{Path: cleanDir})
							report(mapped(pkey, targetPrefix+".inputs: path "+cleanDir))
							continue
						}
					}
					report(unmapped(pkey, "matches no declared module or local directory"))
					continue
				}
				if ownerDir == relRoot {
					addModuleFiles(ownerMod, nil)
					if !l.IsMultiModule() {
						report(mapped(pkey, targetPrefix+" whole module "+ownerMod))
					} else {
						report(mapped(pkey, targetPrefix+".inputs: module "+ownerMod))
					}
					continue
				}
				exists, isDir := stat(relRoot)
				if !exists {
					report(unmapped(pkey, "path does not exist"))
					continue
				}
				pattern := glob.Quote(modRel)
				if isDir {
					pattern += "/**"
				}
				addModuleFiles(ownerMod, []string{pattern})
				report(mapped(pkey, fmt.Sprintf("%s.inputs: module %s files [%s]", targetPrefix, ownerMod, pattern)))
			}

		case "module":
			bsrName, _ := bsrSplit(in.Value)
			srcKey := key + ".module " + in.Value
			modPath, ok := l.resolveBSRModulePath(bsrName)
			switch {
			case isEmbeddedToolchainBSR(bsrName):
				report(unmapped(srcKey, "embedded well-known types cannot be selected as a standalone module input; use include_wkt: true on the plugin"))
			case !ok:
				if !l.UnresolvedGenSources[srcKey] {
					if l.UnresolvedDeps[bsrName] {
						report(unmapped(srcKey, "dependency "+bsrName+" failed module resolution"))
					} else {
						report(unmapped(srcKey, "not in the dependency table: pass --dep "+bsrName+"=<module-path>[@<version>]"))
					}
				}
			case len(in.Paths) == 0:
				addModuleFiles(modPath, nil)
				report(mapped(srcKey, targetPrefix+".inputs: module "+modPath))
			default:
				var globs []string
				for j, p := range in.Paths {
					pkey := fmt.Sprintf("%s.paths[%d] %s", key, j, p)
					c, cErr := cleanRelUnder(p, "the module")
					if cErr != nil {
						return nil, false, false, fmt.Errorf("%w: %s: %v", ErrInvalidBuf, pkey, cErr)
					}
					pat := bufSubpathGlob(c)
					globs = append(globs, pat)
					report(mapped(pkey, fmt.Sprintf("%s.inputs: module %s files [%s]", targetPrefix, modPath, pat)))
				}
				addModuleFiles(modPath, globs)
			}

		case "proto_file":
			relCfg, cErr := cleanRelUnder(in.Value, "the configuration's directory")
			if cErr != nil {
				report(unmapped(key+".proto_file "+in.Value, "lies outside the resolution root"))
			} else {
				relRoot := rooted(relCfg)
				_, ownerMod, modRel, matchedMod := l.findOwningModule(relRoot)
				if exists, isDir := stat(relRoot); !exists || isDir {
					report(unmapped(key+".proto_file "+in.Value, "file does not exist"))
				} else if matchedMod {
					pat := glob.Quote(modRel)
					addModuleFiles(ownerMod, []string{pat})
					report(mapped(key+".proto_file "+in.Value, fmt.Sprintf("%s.inputs: module %s files [%s]", targetPrefix, ownerMod, pat)))
				} else {
					dirPart := path.Dir(relRoot)
					basePart := path.Base(relRoot)
					out = append(out, config.InputSpec{Path: dirPart, Files: []string{glob.Quote(basePart)}})
					report(mapped(key+".proto_file "+in.Value, fmt.Sprintf("%s.inputs: path %s files [%s]", targetPrefix, dirPart, glob.Quote(basePart))))
				}
			}

		case "binary_image":
			relCfg, cErr := cleanRelUnder(in.Value, "the configuration's directory")
			if cErr != nil {
				report(unmapped(key+".binary_image "+in.Value, "lies outside the resolution root"))
			} else {
				relRoot := rooted(relCfg)
				if err := config.ValidateCleanSubpath(relRoot); err != nil {
					report(unmapped(key+".binary_image "+in.Value, err.Error()))
				} else {
					var globs []string
					for j, p := range in.Paths {
						c, pErr := cleanRelUnder(p, "the descriptor set")
						if pErr != nil {
							return nil, false, false, fmt.Errorf("%w: %s.paths[%d]: %v", ErrInvalidBuf, key, j, pErr)
						}
						if c != "." {
							globs = append(globs, bufSubpathGlob(c))
						}
					}
					out = append(out, config.InputSpec{DescriptorSet: relRoot, Files: globs})
					report(mapped(key+".binary_image "+in.Value, targetPrefix+".inputs: descriptor_set "+relRoot))
				}
			}

		default:
			report(unmapped(key+"."+in.Kind+" "+in.Value, "unsupported Buf input kind "+in.Kind))
		}

		for j, ep := range in.ExcludePaths {
			report(unmapped(fmt.Sprintf("%s.exclude_paths[%d] %s", key, j, ep), "pb inputs use positive file globs without exclude_paths"))
		}
		reportUnmodeledInputKeys(report, key, in.Unmodeled)
	}

	if !l.IsMultiModule() && len(out) == 1 &&
		out[0].Module == l.Modules["."].Module &&
		out[0].Path == "" && out[0].DescriptorSet == "" && len(out[0].Files) == 0 {
		return nil, false, false, nil
	}
	if len(out) == 0 {
		return nil, false, true, nil
	}
	return out, true, false, nil
}

func reportUnmodeledInputKeys(report func(Fact), key string, keys []string) {
	for _, uKey := range keys {
		leaf := uKey
		if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
			leaf = leaf[dot+1:]
		}
		report(unmapped(key+"."+leaf, "unmodeled Buf input key"))
	}
}

// --- Managed Mode -> `config.OverrideSpec` (`REQ-mig-generation`, `REQ-codegen-overrides`) ---

func derivedAxisOf(bufOpt string) (baseOpt string, isPrefix bool, ok bool) {
	switch bufOpt {
	case "go_package_prefix":
		return "go_package", true, true
	case "csharp_namespace_prefix":
		return "csharp_namespace", true, true
	case "java_package_prefix":
		return "java_package", true, true
	case "java_package_suffix":
		return "java_package", false, true
	case "php_metadata_namespace_suffix":
		return "php_metadata_namespace", false, true
	case "ruby_package_suffix":
		return "ruby_package", false, true
	default:
		return "", false, false
	}
}

func scopePathGlob(p string) string {
	return bufSubpathGlob(p)
}

type overrideScope struct {
	module string
	path   string
}

func (s overrideScope) contains(t overrideScope) bool {
	return (s.module == "" || s.module == t.module) && (s.path == t.path || pathContains(s.path, t.path))
}

func (s overrideScope) meet(t overrideScope) (overrideScope, bool) {
	m := s.module
	if m == "" {
		m = t.module
	} else if t.module != "" && t.module != m {
		return overrideScope{}, false
	}
	switch {
	case s.path == t.path || pathContains(s.path, t.path):
		return overrideScope{m, t.path}, true
	case pathContains(t.path, s.path):
		return overrideScope{m, s.path}, true
	default:
		return overrideScope{}, false
	}
}

func (s overrideScope) toSpec(option string) config.OverrideSpec {
	return config.OverrideSpec{
		Files:  []string{scopePathGlob(s.path)},
		Module: s.module,
		Option: option,
	}
}

type managedRuleKind int

const (
	mgRuleValue managedRuleKind = iota
	mgRuleDeriveAxis
	mgRuleBareDerived
)

type managedRule struct {
	key    string
	sc     overrideScope
	option string
	value  string
	kind   managedRuleKind
	note   string
}

func (r managedRule) baseOption() string {
	if r.kind == mgRuleDeriveAxis {
		b, _, _ := derivedAxisOf(r.option)
		return b
	}
	return r.option
}

func (r managedRule) label() string {
	return r.key + " for " + r.baseOption()
}

var bufManagedDefaults = []managedRule{
	{option: "cc_enable_arenas", value: "true", kind: mgRuleValue},
	{option: "csharp_namespace", kind: mgRuleBareDerived},
	{option: "java_multiple_files", value: "true", kind: mgRuleValue},
	{option: "java_outer_classname", kind: mgRuleBareDerived},
	{option: "java_package_prefix", value: "com", kind: mgRuleDeriveAxis},
	{option: "objc_class_prefix", kind: mgRuleBareDerived},
	{option: "php_metadata_namespace", kind: mgRuleBareDerived},
	{option: "php_namespace", kind: mgRuleBareDerived},
	{option: "ruby_package", kind: mgRuleBareDerived},
}

type managedDisableRule struct {
	key    string
	option string // "" for all options
	module string // "" for all modules
	path   string // "." for whole module, else clean module-relative path
}

func (d managedDisableRule) drops(r managedRule) bool {
	if d.option == "" {
		return true
	}
	if r.kind == mgRuleDeriveAxis && r.option == d.option {
		return true
	}
	return r.baseOption() == d.option
}

type emittedOverride struct {
	spec      config.OverrideSpec
	scope     overrideScope
	key       string
	isDerived bool
	hasBare   bool
	prefix    string
	suffix    string
}

const bufPkgVersionCELRegex = `^v(0*[1-9][0-9]{0,8})(test.*|(p(0*[1-9][0-9]{0,8}))?(alpha|beta)(0*[1-9][0-9]{0,8})?)?$`

var phpReservedWordsCELLiteral = func() string {
	words := strings.Fields(`abstract and array arithmeticerror as assertionerror bool break callable case catch
		class clone closure const continue declare default die directory divisionbyzeroerror do echo else
		elseif empty enddeclare endfor endforeach endif endswitch endwhile error errorexception eval
		exception exit extends false final finally float fn for foreach function generator global goto if
		implements include include_once instanceof insteadof int interface isset iterable list match
		namespace new null or parseerror print private protected public require require_once return static
		string switch throw throwable trait true try typeerror unset use var void while xor yield`)
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = strconv.Quote(w)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}()

// managedDerivedCEL synthesizes the deterministic `celEnv: 1` `target: file` expression matching
// Buf's legacy `managed:` derivation rule for `(option, prefix, suffix)` (`REQ-mig-generation`).
func managedDerivedCEL(option, prefix, suffix string) string {
	switch option {
	case "go_package":
		cleanPfx := strings.TrimRight(prefix, "/")
		if cleanPfx == "" && strings.HasPrefix(prefix, "/") {
			cleanPfx = "/"
		}
		qBase := strconv.Quote(cleanPfx)
		qSlash := strconv.Quote(cleanPfx + "/")
		if cleanPfx == "/" {
			qSlash = strconv.Quote("/")
		}
		return fmt.Sprintf(
			`cel.bind(base, dir(file) == "" ? %s : %s + dir(file), cel.bind(parts, file.package == "" ? [] : file.package.split("."), size(parts) >= 2 && parts[size(parts) - 1].matches(%s) ? base + ";" + parts[size(parts) - 2] + parts[size(parts) - 1] : base))`,
			qBase, qSlash, strconv.Quote(bufPkgVersionCELRegex),
		)

	case "java_package":
		expr := "file.package"
		if prefix != "" {
			expr = strconv.Quote(prefix+".") + " + " + expr
		}
		if suffix != "" {
			expr = expr + " + " + strconv.Quote("."+suffix)
		}
		return `file.package == "" ? optional.none() : optional.of(` + expr + `)`

	case "csharp_namespace":
		expr := `file.package.split(".").map(p, case(p, "pascal")).join(".")`
		if prefix != "" {
			expr = strconv.Quote(prefix+".") + " + " + expr
		}
		return `file.package == "" ? optional.none() : optional.of(` + expr + `)`

	case "php_namespace":
		nsExpr := fmt.Sprintf(
			`file.package.split(".").map(p, cel.bind(w, case(p, "pascal"), w.lowerAscii() in %s ? w + "_" : w)).join(%s)`,
			phpReservedWordsCELLiteral, strconv.Quote(`\`),
		)
		return `file.package == "" ? optional.none() : optional.of(` + nsExpr + `)`

	case "php_metadata_namespace":
		sfx := suffix
		if sfx == "" {
			sfx = "GPBMetadata"
		}
		nsExpr := fmt.Sprintf(
			`file.package.split(".").map(p, cel.bind(w, case(p, "pascal"), w.lowerAscii() in %s ? w + "_" : w)).join(%s) + %s`,
			phpReservedWordsCELLiteral, strconv.Quote(`\`), strconv.Quote(`\`+sfx),
		)
		return `file.package == "" ? optional.none() : optional.of(` + nsExpr + `)`

	case "ruby_package":
		expr := `file.package.split(".").map(p, case(p, "pascal")).join("::")`
		if suffix != "" {
			expr += " + " + strconv.Quote("::"+suffix)
		}
		return `file.package == "" ? optional.none() : optional.of(` + expr + `)`

	case "java_outer_classname":
		return `cel.bind(idx, file.name.lastIndexOf("/"), case(idx < 0 ? file.name : file.name.substring(idx + 1), "pascal"))`

	case "objc_class_prefix":
		return fmt.Sprintf(
			`file.package == "" ? optional.none() : cel.bind(parts, file.package.split("."), cel.bind(kept, size(parts) >= 2 && parts[size(parts) - 1].matches(%s) ? parts.slice(0, size(parts) - 1) : parts, cel.bind(init, kept.filter(p, p != "").map(p, p.substring(0, 1).upperAscii()).join(""), size(init) == 0 ? optional.none() : cel.bind(padded, size(init) == 1 ? init + "XX" : (size(init) == 2 ? init + "X" : init), optional.of(padded == "GPB" ? "GPX" : padded)))))`,
			strconv.Quote(bufPkgVersionCELRegex),
		)

	default:
		return ""
	}
}

func translateManagedOverrides(fileName, targetPrefix string, m *bufManaged, l *migLayout) ([]config.OverrideSpec, []Fact) {
	if m == nil {
		return nil, nil
	}
	where := fileName + " managed"
	if !m.Enabled {
		return nil, []Fact{mapped(where+".enabled false", "nothing: managed mode is disabled")}
	}
	var facts []Fact
	report := func(f Fact) { facts = append(facts, f) }

	resolveOverrideMod := func(key, bsrName string) (string, bool) {
		if p, ok := l.resolveBSRModulePath(bsrName); ok {
			return p, true
		}
		if isEmbeddedToolchainBSR(bsrName) {
			report(mapped(key, "nothing: embedded well-known types"))
			return "", false
		}
		if _, inTable := Dependencies[bsrName]; inTable {
			report(mapped(key, "nothing: module "+bsrName+" is absent from the build"))
			return "", false
		}
		report(unmapped(key, "references undeclared BSR module "+bsrName))
		return "", false
	}

	resolveDisableMod := func(key, bsrName string) (string, bool) {
		if p, ok := l.resolveBSRModulePath(bsrName); ok {
			return p, true
		}
		if isEmbeddedToolchainBSR(bsrName) || isV1PluginRef(bsrName) {
			report(mapped(key, "nothing: module "+bsrName+" is absent from the build"))
			return "", false
		}
		report(unmapped(key, "references undeclared BSR module "+bsrName))
		return "", false
	}

	var rules []managedRule
	for _, d := range bufManagedDefaults {
		d.key = where + ".enabled true"
		d.sc = overrideScope{"", "."}
		d.note = " (Buf managed default)"
		rules = append(rules, d)
	}

	var disables []managedDisableRule
	for _, form := range m.Forms {
		key := where + "." + form.Option
		_, _, isAxis := derivedAxisOf(form.Option)
		rk := mgRuleValue
		if isAxis {
			rk = mgRuleDeriveAxis
		}
		if form.Default != "" {
			rules = append(rules, managedRule{
				key:    key + ".default " + form.Default,
				sc:     overrideScope{"", "."},
				option: form.Option,
				value:  form.Default,
				kind:   rk,
			})
		}
		baseOpt := form.Option
		if b, _, ok := derivedAxisOf(form.Option); ok {
			baseOpt = b
		}
		for _, exc := range form.Except {
			if p, ok := resolveDisableMod(key+".except "+exc, exc); ok {
				disables = append(disables, managedDisableRule{
					key:    key + ".except " + exc,
					option: baseOpt,
					module: p,
					path:   ".",
				})
			}
		}
		for _, modName := range slices.Sorted(maps.Keys(form.Override)) {
			k := key + ".override " + modName + "=" + form.Override[modName]
			if p, ok := resolveOverrideMod(k, modName); ok {
				rules = append(rules, managedRule{
					key:    k,
					sc:     overrideScope{p, "."},
					option: form.Option,
					value:  form.Override[modName],
					kind:   rk,
				})
			}
		}
	}

	for i, o := range m.Overrides {
		key := fmt.Sprintf("%s.override[%d]", where, i)
		if o.FieldOption != "" {
			report(unmapped(key+" field_option="+o.FieldOption, "field-level managed overrides have no file-option equivalent"))
			continue
		}
		spelled := ""
		sc := overrideScope{"", "."}
		if o.Module != "" {
			spelled = " module=" + o.Module
			p, ok := resolveOverrideMod(key+" file_option="+o.FileOption+spelled, o.Module)
			if !ok {
				continue
			}
			sc.module = p
		}
		if o.Path != "" {
			cleanP, pErr := cleanRelUnder(o.Path, "the module")
			if pErr != nil {
				report(unmapped(key+" file_option="+o.FileOption+spelled+" path="+o.Path, pErr.Error()))
				continue
			}
			sc.path = cleanP
			spelled += " path=" + o.Path
		}
		if _, _, isAxis := derivedAxisOf(o.FileOption); isAxis {
			rules = append(rules, managedRule{
				key:    key + " file_option=" + o.FileOption + " value=" + o.Value + spelled,
				sc:     sc,
				option: o.FileOption,
				value:  o.Value,
				kind:   mgRuleDeriveAxis,
			})
			continue
		}
		rules = append(rules, managedRule{
			key:    key + " file_option=" + o.FileOption + spelled,
			sc:     sc,
			option: o.FileOption,
			value:  o.Value,
			kind:   mgRuleValue,
		})
	}

	var pathDisables []managedDisableRule
	for _, d := range m.Disables {
		key := fileName + " " + d.Spelled
		if d.FieldOption != "" || d.Field != "" {
			report(unmapped(key, "field-level managed disables have no file-option equivalent"))
			continue
		}
		cleanP := "."
		if d.Path != "" {
			var pErr error
			cleanP, pErr = cleanRelUnder(d.Path, "the module")
			if pErr != nil {
				report(unmapped(key, pErr.Error()))
				continue
			}
		}
		modPath := ""
		if d.Module != "" {
			var ok bool
			modPath, ok = resolveDisableMod(key, d.Module)
			if !ok {
				continue
			}
		}
		md := managedDisableRule{
			key:    key,
			option: d.FileOption,
			module: modPath,
			path:   cleanP,
		}
		if cleanP != "." {
			pathDisables = append(pathDisables, md)
		} else {
			disables = append(disables, md)
		}
	}

	var genericDisables []managedDisableRule
	byModule := make(map[string][]managedDisableRule)
	for _, d := range disables {
		if d.module == "" {
			genericDisables = append(genericDisables, d)
		} else {
			byModule[d.module] = append(byModule[d.module], d)
		}
	}

	admitted := func(r managedRule, ds []managedDisableRule) bool {
		for _, d := range ds {
			if d.drops(r) {
				return false
			}
		}
		return true
	}

	for _, d := range disables {
		var dropped []string
		for _, r := range rules {
			if d.drops(r) && (d.module == "" || r.sc.module == "" || r.sc.module == d.module) {
				dropped = append(dropped, r.label())
			}
		}
		what := "every option"
		if d.option != "" {
			what = d.option
		}
		switch {
		case len(dropped) == 0:
			report(mapped(d.key, "nothing: no rule sets "+what))
		case d.module == "":
			report(mapped(d.key, "dropped "+strings.Join(dropped, ", ")+" across all modules"))
		default:
			report(mapped(d.key, "module "+d.module+" exempted from "+strings.Join(dropped, ", ")))
		}
	}

	var genericRules []managedRule
	for _, r := range rules {
		if admitted(r, genericDisables) {
			genericRules = append(genericRules, r)
		}
	}

	out, fs := evalManagedRuleSequence(targetPrefix, genericRules, "")
	facts = append(facts, fs...)

	for _, modPath := range slices.Sorted(maps.Keys(byModule)) {
		ds := byModule[modPath]
		allOpts := false
		affected := make(map[string]bool)
		for _, d := range ds {
			if d.option == "" {
				allOpts = true
				continue
			}
			base, _, isAxis := derivedAxisOf(d.option)
			if !isAxis {
				base = d.option
			}
			affected[base] = true
		}
		var own []managedRule
		for _, r := range genericRules {
			if !admitted(r, ds) || (r.sc.module != "" && r.sc.module != modPath) || (!allOpts && !affected[r.baseOption()]) {
				continue
			}
			r.sc.module = modPath
			own = append(own, r)
		}
		modOut, mfs := evalManagedRuleSequence(targetPrefix, own, modPath)
		facts = append(facts, mfs...)

		var kept []emittedOverride
		for _, eo := range out {
			if !allOpts && !affected[eo.spec.Option] {
				kept = append(kept, eo)
				continue
			}
			switch {
			case eo.spec.Module == modPath:
				continue
			case eo.spec.Module == "":
				eo.spec.Except = append(slices.Clone(eo.spec.Except), modPath)
			}
			kept = append(kept, eo)
		}
		out = append(kept, modOut...)
	}

	// Apply path-scoped `disable` entries using `preserve: true` (restoring `.proto` authored options)
	// or recomputed remaining axis overrides (`REQ-mig-generation`, `REQ-codegen-overrides`).
	// Process broadest-to-narrowest so more specific path/module disables win over broader ones,
	// and filter surviving rules against every covering path disable simultaneously.
	slices.SortStableFunc(pathDisables, func(a, b managedDisableRule) int {
		if a.path != b.path {
			if pathContains(a.path, b.path) {
				return -1
			}
			if pathContains(b.path, a.path) {
				return 1
			}
			da, db := strings.Count(a.path, "/"), strings.Count(b.path, "/")
			if da != db {
				return da - db
			}
			if a.path < b.path {
				return -1
			}
			return 1
		}
		if (a.module == "") != (b.module == "") {
			if a.module == "" {
				return -1
			}
			return 1
		}
		if a.module < b.module {
			return -1
		}
		if a.module > b.module {
			return 1
		}
		return 0
	})

	droppedByPathDisables := func(r managedRule, targetScope overrideScope) bool {
		for _, other := range pathDisables {
			if !other.drops(r) {
				continue
			}
			otherScope := overrideScope{module: other.module, path: other.path}
			if otherScope.contains(targetScope) {
				return true
			}
		}
		return false
	}

	type pathOptKey struct {
		module  string
		path    string
		baseOpt string
	}
	emittedPathOpts := make(map[pathOptKey]bool)

	for _, pd := range pathDisables {
		pdScope := overrideScope{module: pd.module, path: pd.path}
		var targetBaseOpts []string
		if pd.option == "" {
			seenOpt := make(map[string]bool)
			for _, eo := range out {
				if _, ok := eo.scope.meet(pdScope); ok && !seenOpt[eo.spec.Option] {
					seenOpt[eo.spec.Option] = true
					targetBaseOpts = append(targetBaseOpts, eo.spec.Option)
				}
			}
			slices.Sort(targetBaseOpts)
		} else {
			base := pd.option
			if b, _, isAxis := derivedAxisOf(pd.option); isAxis {
				base = b
			}
			targetBaseOpts = []string{base}
		}

		if len(targetBaseOpts) == 0 {
			report(mapped(pd.key, "nothing: no active override touches "+scopePathGlob(pd.path)))
			continue
		}

		for _, baseOpt := range targetBaseOpts {
			k := pathOptKey{module: pd.module, path: pd.path, baseOpt: baseOpt}
			if emittedPathOpts[k] {
				report(mapped(pd.key, fmt.Sprintf("%s.overrides: merged into files [%s] option %s", targetPrefix, scopePathGlob(pd.path), baseOpt)))
				continue
			}
			emittedPathOpts[k] = true

			// Collect modules that need special handling on `(pd.path, baseOpt)` when `pd.module == ""`:
			// modules with module-wide disables touching `baseOpt`, modules with covering module-scoped
			// path disables touching `baseOpt`, and modules with module-scoped rules touching `baseOpt`.
			specialModSet := make(map[string]bool)
			if pd.module == "" {
				for modPath, ds := range byModule {
					for _, d := range ds {
						if d.option == "" {
							specialModSet[modPath] = true
							break
						}
						dBase := d.option
						if b, _, isAxis := derivedAxisOf(d.option); isAxis {
							dBase = b
						}
						if dBase == baseOpt {
							specialModSet[modPath] = true
							break
						}
					}
				}
				for _, other := range pathDisables {
					if other.module == "" {
						continue
					}
					if other.path != pd.path && !pathContains(other.path, pd.path) {
						continue
					}
					if other.option == "" {
						specialModSet[other.module] = true
						continue
					}
					dBase := other.option
					if b, _, isAxis := derivedAxisOf(other.option); isAxis {
						dBase = b
					}
					if dBase == baseOpt {
						specialModSet[other.module] = true
					}
				}
				for _, r := range genericRules {
					if r.baseOption() == baseOpt && r.sc.module != "" {
						if _, ok := r.sc.meet(pdScope); ok {
							specialModSet[r.sc.module] = true
						}
					}
				}
			}
			specialMods := slices.Sorted(maps.Keys(specialModSet))

			// Collect active rules for `(pd.module, pd.path)` that survive `genericDisables`,
			// module disables, and every covering `pathDisable`.
			var surviving []managedRule
			for _, r := range genericRules {
				if r.baseOption() != baseOpt {
					continue
				}
				if pd.module == "" && r.sc.module != "" {
					continue
				}
				inter, ok := r.sc.meet(pdScope)
				if !ok {
					continue
				}
				if inter.module != "" && !admitted(r, byModule[inter.module]) {
					continue
				}
				if droppedByPathDisables(r, inter) {
					continue
				}
				rCopy := r
				rCopy.sc = inter
				surviving = append(surviving, rCopy)
			}

			// First restore `.proto` authored value on `pdScope`, then apply any surviving axis/value rule on `pdScope`.
			pres := pdScope.toSpec(baseOpt)
			pres.Preserve = true
			out = append(out, emittedOverride{spec: pres, scope: pdScope, key: pd.key})

			var remOut []emittedOverride
			if len(surviving) > 0 {
				remOut, _ = evalManagedRuleSequence(targetPrefix, surviving, pd.module)
				if pd.module == "" && len(specialMods) > 0 {
					for idx := range remOut {
						if remOut[idx].spec.Module == "" {
							remOut[idx].spec.Except = slices.Clone(specialMods)
						}
					}
				}
			}
			if pd.module == "" && len(specialMods) > 0 {
				for _, modPath := range specialMods {
					modScope := overrideScope{module: modPath, path: pd.path}
					var modSurviving []managedRule
					for _, r := range genericRules {
						if r.baseOption() != baseOpt || !admitted(r, byModule[modPath]) {
							continue
						}
						inter, ok := r.sc.meet(modScope)
						if !ok {
							continue
						}
						if droppedByPathDisables(r, inter) {
							continue
						}
						rCopy := r
						rCopy.sc = inter
						modSurviving = append(modSurviving, rCopy)
					}
					if len(modSurviving) > 0 {
						modRemOut, _ := evalManagedRuleSequence(targetPrefix, modSurviving, modPath)
						remOut = append(remOut, modRemOut...)
					}
				}
			}

			if len(remOut) == 0 {
				report(mapped(pd.key, fmt.Sprintf("%s.overrides: files [%s] option %s preserve: true", targetPrefix, strings.Join(pres.Files, ", "), baseOpt)))
			} else {
				out = append(out, remOut...)
				report(mapped(pd.key, fmt.Sprintf("%s.overrides: files [%s] option %s preserve: true + surviving rules", targetPrefix, strings.Join(pres.Files, ", "), baseOpt)))
			}
		}
	}

	specs := make([]config.OverrideSpec, len(out))
	for i, eo := range out {
		specs[i] = eo.spec
	}
	return specs, facts
}

func evalManagedRuleSequence(targetPrefix string, rules []managedRule, forModule string) ([]emittedOverride, []Fact) {
	var out []emittedOverride
	var facts []Fact
	report := func(f Fact) {
		if forModule != "" {
			f.Text += " (for module " + forModule + ")"
		}
		facts = append(facts, f)
	}
	spellSpec := func(eo emittedOverride) string {
		s := eo.spec
		t := targetPrefix + ".overrides: files [" + strings.Join(s.Files, ", ") + "]"
		if s.Module != "" {
			t += " module " + s.Module
		}
		t += " option " + s.Option
		switch {
		case s.Preserve:
			return t + " preserve: true"
		case s.HasValue:
			return t + " value " + s.Value
		default:
			return t + " cel"
		}
	}
	emit := func(eo emittedOverride, note string) {
		out = append(out, eo)
		report(mapped(eo.key, spellSpec(eo)+note))
	}
	settle := func(key string) {
		kept := out[:0]
		var replaced []string
		for i, m := range out {
			covered := false
			for j := i + 1; j < len(out) && !covered; j++ {
				covered = out[j].spec.Option == m.spec.Option && out[j].scope.contains(m.scope)
			}
			if covered {
				replaced = append(replaced, m.key+" ("+m.spec.Option+" on ["+strings.Join(m.spec.Files, ", ")+"])")
				continue
			}
			kept = append(kept, m)
		}
		out = kept
		if len(replaced) > 0 {
			report(mapped(key, "replacing "+strings.Join(replaced, ", ")))
		}
	}

	for _, r := range rules {
		switch r.kind {
		case mgRuleValue:
			s := r.sc.toSpec(r.option)
			s.Value = r.value
			if isManagedBoolOption(r.option) {
				switch strings.ToLower(r.value) {
				case "true":
					s.Value = "true"
					s.ValueKind = config.ScalarBool
				case "false":
					s.Value = "false"
					s.ValueKind = config.ScalarBool
				}
			}
			s.HasValue = true
			emit(emittedOverride{spec: s, scope: r.sc, key: r.key}, r.note)
			settle(r.key)

		case mgRuleBareDerived:
			s := r.sc.toSpec(r.option)
			s.CEL = managedDerivedCEL(r.option, "", "")
			emit(emittedOverride{spec: s, scope: r.sc, key: r.key, isDerived: true, hasBare: true}, r.note)
			settle(r.key)

		case mgRuleDeriveAxis:
			baseOpt, isPrefix, _ := derivedAxisOf(r.option)
			axisName := "suffix"
			if isPrefix {
				axisName = "prefix"
			}
			applyAxis := func(pfx, sfx string) (string, string) {
				if isPrefix {
					return r.value, sfx
				}
				return pfx, r.value
			}
			buildAxisOverride := func(sc overrideScope, pfx, sfx string, hasBare bool) (emittedOverride, string) {
				s := sc.toSpec(baseOpt)
				if pfx == "" && sfx == "" && !hasBare {
					s.Preserve = true
					return emittedOverride{spec: s, scope: sc, key: r.key}, " (empty " + axisName + " -> preserve: true)" + r.note
				}
				s.CEL = managedDerivedCEL(baseOpt, pfx, sfx)
				return emittedOverride{
					spec:      s,
					scope:     sc,
					key:       r.key,
					isDerived: true,
					hasBare:   hasBare,
					prefix:    pfx,
					suffix:    sfx,
				}, r.note
			}
			type pending struct {
				eo   emittedOverride
				note string
			}
			var adds []pending
			covered := false
			for _, m := range out {
				covered = covered || (m.spec.Option == baseOpt && m.scope.contains(r.sc))
			}
			if !covered {
				pfx, sfx := applyAxis("", "")
				eo, note := buildAxisOverride(r.sc, pfx, sfx, false)
				adds = append(adds, pending{eo: eo, note: note})
			}
			for _, m := range out {
				if m.spec.Option != baseOpt {
					continue
				}
				inter, ok := r.sc.meet(m.scope)
				if !ok {
					continue
				}
				var pfx, sfx string
				hasBare := false
				if m.isDerived {
					pfx, sfx, hasBare = m.prefix, m.suffix, m.hasBare
				}
				pfx, sfx = applyAxis(pfx, sfx)
				eo, note := buildAxisOverride(inter, pfx, sfx, hasBare)
				if n := len(adds); n > 0 && adds[n-1].eo.scope == inter {
					adds = adds[:n-1]
				}
				adds = append(adds, pending{eo: eo, note: note})
			}
			for _, a := range adds {
				emit(a.eo, a.note)
			}
			settle(r.key)
		}
	}
	return out, facts
}

func isManagedBoolOption(opt string) bool {
	switch opt {
	case "cc_enable_arenas", "java_multiple_files", "java_string_check_utf8", "deprecated":
		return true
	default:
		return false
	}
}

// unportableLocalPluginReason classifies Buf `local` / `path` plugin commands that
// cannot succeed inside `pb`'s networkless sandbox with an isolated empty temporary
// working directory (`REQ-mig-generation`, `REQ-codegen-sandbox-runner`).
func unportableLocalPluginReason(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	base := strings.ToLower(path.Base(strings.ReplaceAll(strings.TrimSpace(argv[0]), `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".com"} {
		base = strings.TrimSuffix(base, ext)
	}

	sub := ""
	skipNextWrapperFlagVal := false
	for _, a := range argv[1:] {
		if skipNextWrapperFlagVal {
			skipNextWrapperFlagVal = false
			continue
		}
		if base == "cargo" && strings.HasPrefix(a, "+") {
			continue
		}
		if strings.HasPrefix(a, "-") {
			switch a {
			case "-C", "--dir", "--prefix", "--project", "--directory", "--cwd", "--manifest-path", "-w", "--workspace", "--config":
				skipNextWrapperFlagVal = true
			case "-c":
				if base == "deno" || base == "bun" {
					skipNextWrapperFlagVal = true
				}
			}
			continue
		}
		sub = a
		break
	}

	const sandboxHint = "pb executes local plugins inside a networkless sandbox with an empty temp working directory; use an OCI plugin from " + catalogRegistry + "/... or a standalone pre-built binary"

	switch base {
	case "npx", "bunx", "pnpx", "uvx", "pipx":
		return fmt.Sprintf("wrapper command %q requires network/package-manager resolution (%s)", base, sandboxHint)
	case "go":
		if sub == "tool" || sub == "run" {
			return fmt.Sprintf("wrapper command %q requires repo go.mod/module access (%s)", "go "+sub, sandboxHint)
		}
	case "bun":
		if sub == "x" || sub == "run" {
			return fmt.Sprintf("wrapper command %q requires repo package.json/node_modules access (%s)", "bun "+sub, sandboxHint)
		}
	case "deno":
		if sub == "run" || sub == "task" {
			return fmt.Sprintf("wrapper command %q requires repo/network access (%s)", "deno "+sub, sandboxHint)
		}
	case "pnpm":
		if sub != "" {
			return fmt.Sprintf("wrapper command %q requires repo workspace/node_modules access (%s)", "pnpm "+sub, sandboxHint)
		}
	case "yarn":
		if sub != "" {
			return fmt.Sprintf("wrapper command %q requires repo workspace/node_modules access (%s)", "yarn "+sub, sandboxHint)
		}
	case "npm":
		if sub == "exec" || sub == "x" || sub == "run" || sub == "run-script" {
			return fmt.Sprintf("wrapper command %q requires repo package.json/node_modules access (%s)", "npm "+sub, sandboxHint)
		}
	case "poetry":
		if sub == "run" {
			return fmt.Sprintf("wrapper command %q requires repo pyproject.toml/venv access (%s)", "poetry run", sandboxHint)
		}
	case "uv":
		if sub == "run" || sub == "tool" {
			return fmt.Sprintf("wrapper command %q requires repo pyproject.toml/venv access (%s)", "uv "+sub, sandboxHint)
		}
	case "pipenv":
		if sub == "run" {
			return fmt.Sprintf("wrapper command %q requires repo Pipfile/venv access (%s)", "pipenv run", sandboxHint)
		}
	case "bundle":
		if sub == "exec" {
			return fmt.Sprintf("wrapper command %q requires repo Gemfile access (%s)", "bundle exec", sandboxHint)
		}
	case "cargo":
		if sub == "run" {
			return fmt.Sprintf("wrapper command %q requires repo Cargo.toml access (%s)", "cargo run", sandboxHint)
		}
	}

	isInterpreter := false
	switch base {
	case "node", "bun", "deno", "python", "python3", "ruby", "perl", "sh", "bash", "zsh", "pwsh", "powershell", "tsx", "ts-node":
		isInterpreter = true
	}
	isRelPathPrefix := func(s string) bool {
		return strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, `.\`) || strings.HasPrefix(s, `..\`)
	}
	isAbsPath := func(s string) bool {
		if strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\`) {
			return true
		}
		return len(s) >= 3 && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
	}
	scriptConsumed := false
	afterDoubleDash := false
	expectPathFlagVal := false
	for _, a := range argv[1:] {
		if isRelPathPrefix(a) {
			return fmt.Sprintf("relative path argument %q cannot resolve inside the isolated sandbox temp working directory (%s)", a, sandboxHint)
		}
		if expectPathFlagVal {
			expectPathFlagVal = false
			if !isAbsPath(a) {
				return fmt.Sprintf("non-absolute path argument %q for %q cannot resolve inside the isolated sandbox temp working directory (%s)", a, base, sandboxHint)
			}
			continue
		}
		if a == "--" && !afterDoubleDash {
			afterDoubleDash = true
			continue
		}
		if strings.HasPrefix(a, "-") {
			if flagName, flagVal, hasEq := strings.Cut(a, "="); hasEq {
				if isRelPathPrefix(flagVal) {
					return fmt.Sprintf("relative path flag %q cannot resolve inside the isolated sandbox temp working directory (%s)", a, sandboxHint)
				}
				if !afterDoubleDash && isInterpreter && !scriptConsumed {
					if (base == "deno" || base == "bun") && (flagName == "-c" || flagName == "--config" || flagName == "--cwd") && !isAbsPath(flagVal) {
						return fmt.Sprintf("non-absolute path flag %q for %q cannot resolve inside the isolated sandbox temp working directory (%s)", a, base, sandboxHint)
					}
					if flagName == "--eval" || flagName == "--print" {
						scriptConsumed = true
					}
				}
			} else if !afterDoubleDash && isInterpreter && !scriptConsumed {
				switch a {
				case "-c":
					if base == "deno" || base == "bun" {
						expectPathFlagVal = true
					} else {
						scriptConsumed = true
					}
				case "--config", "--cwd":
					if base == "deno" || base == "bun" {
						expectPathFlagVal = true
					}
				case "-e", "--eval", "-p", "--print", "-m", "-Command":
					scriptConsumed = true
				}
			}
			if !afterDoubleDash {
				continue
			}
		}
		if isInterpreter && !scriptConsumed {
			scriptConsumed = true
			if strings.Contains(a, "://") {
				return fmt.Sprintf("remote script URL %q cannot be fetched inside the networkless sandbox (%s)", a, sandboxHint)
			}
			if !isAbsPath(a) {
				return fmt.Sprintf("relative script argument %q for %q cannot resolve inside the isolated sandbox temp working directory (%s)", a, base, sandboxHint)
			}
		}
	}
	return ""
}
