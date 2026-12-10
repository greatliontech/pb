package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/greatliontech/pb/internal/check"
	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/schema"
)

const (
	completionTimeout          = 500 * time.Millisecond
	completionGitRefLimit      = 512
	maxCompletionLockFileBytes = 16 << 20 // 16 MiB
)

var (
	supportedPlatforms = []string{
		"darwin/amd64",
		"darwin/arm64",
		"linux/amd64",
		"linux/arm64",
		"windows/amd64",
		"windows/arm64",
	}

	formatCompletions = []cobra.Completion{
		cobra.CompletionWithDesc("text", "human-readable diagnostics on stderr"),
		cobra.CompletionWithDesc("json", "NDJSON diagnostics on stdout"),
	}

	generateFormatCompletions = []cobra.Completion{
		cobra.CompletionWithDesc("text", "drift summary or unified diffs on stdout"),
		cobra.CompletionWithDesc("json", "NDJSON drift records on stdout"),
	}

	outdatedFormatCompletions = []cobra.Completion{
		cobra.CompletionWithDesc("text", "aligned outdated dependency table on stdout"),
		cobra.CompletionWithDesc("json", "NDJSON outdated dependency records on stdout"),
	}

	payloadEncodingCompletions = []cobra.Completion{
		cobra.CompletionWithDesc("bin", "Protobuf binary wire format"),
		cobra.CompletionWithDesc("json", "canonical ProtoJSON"),
		cobra.CompletionWithDesc("textproto", "Protobuf text format"),
	}

	runnerCompletions = []cobra.Completion{
		cobra.CompletionWithDesc("auto", "native OS sandbox first, container fallback when needed"),
		cobra.CompletionWithDesc("native", "native OS sandbox only"),
		cobra.CompletionWithDesc("docker", "Docker container runner"),
		cobra.CompletionWithDesc("podman", "Podman container runner"),
	}

	pluginPullCompletions = []cobra.Completion{
		cobra.CompletionWithDesc("if-not-present", "pull OCI plugin image only when missing from cache"),
		cobra.CompletionWithDesc("always", "always check OCI registry for plugin image updates"),
		cobra.CompletionWithDesc("never", "strictly offline; fail if plugin image is not cached"),
	}

	stdinNameCompletions = []cobra.Completion{
		cobra.CompletionWithDesc("file.proto", "Protobuf source file"),
		cobra.CompletionWithDesc("pb.yaml", "module manifest"),
		cobra.CompletionWithDesc("pb.work", "multi-module workspace file"),
		cobra.CompletionWithDesc("rules.rules.yaml", "CEL rule definitions"),
		cobra.CompletionWithDesc("suite.test.yaml", "declarative rule test suite"),
		cobra.CompletionWithDesc("pb/config.yaml", "machine settings file"),
	}

	shellCompletions = []cobra.Completion{
		cobra.CompletionWithDesc("bash", "generate bash completion script"),
		cobra.CompletionWithDesc("zsh", "generate zsh completion script"),
		cobra.CompletionWithDesc("fish", "generate fish completion script"),
		cobra.CompletionWithDesc("powershell", "generate PowerShell completion script"),
	}
)

const (
	cobraBashSpecialCharCalls = "    __pb_handle_special_char \"$cur\" :\n    __pb_handle_special_char \"$cur\" ="
	pbBashSpecialCharsCall    = "    __pb_handle_special_chars \"$cur\""

	cobraBashSpecialCharFn = `__pb_handle_special_char()
{
    local comp="$1"
    local char=$2
    if [[ "$comp" == *${char}* && "$COMP_WORDBREAKS" == *${char}* ]]; then
        local word=${comp%"${comp##*${char}}"}
        local idx=${#COMPREPLY[*]}
        while ((--idx >= 0)); do
            COMPREPLY[idx]=${COMPREPLY[idx]#"$word"}
        done
    fi
}`

	pbBashSpecialCharsFn = `__pb_handle_special_chars()
{
    local comp="$1"
    local word=""
    local char cand
    for char in : =; do
        if [[ "$comp" == *${char}* && "$COMP_WORDBREAKS" == *${char}* ]]; then
            cand=${comp%"${comp##*${char}}"}
            if (( ${#cand} > ${#word} )); then
                word="$cand"
            fi
        fi
    done
    if [[ -n "$word" ]]; then
        local idx=${#COMPREPLY[*]}
        while ((--idx >= 0)); do
            COMPREPLY[idx]=${COMPREPLY[idx]#"$word"}
        done
    fi
}`
)

// writeBashCompletion generates Cobra's Bash v2 script and replaces its two
// independent `:` and `=` prefix-stripping calls with a single rightmost-wordbreak
// stripper so `<registry>/<repo>:<tag>=<path>` completions (containing both `:`
// and `=`) do not duplicate the `:<tag>=` segment in Bash.
func writeBashCompletion(root *cobra.Command, out io.Writer) error {
	var buf bytes.Buffer
	if err := root.GenBashCompletionV2(&buf, true); err != nil {
		return err
	}
	script := buf.String()
	if strings.Contains(script, cobraBashSpecialCharCalls) && strings.Contains(script, cobraBashSpecialCharFn) {
		script = strings.Replace(script, cobraBashSpecialCharCalls, pbBashSpecialCharsCall, 1)
		script = strings.Replace(script, cobraBashSpecialCharFn, pbBashSpecialCharsFn, 1)
	}
	_, err := io.WriteString(out, script)
	return err
}

func completionContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	base := cmd.Context()
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(base, completionTimeout)
}

func filterCompletions(candidates []cobra.Completion, toComplete string) []cobra.Completion {
	var out []cobra.Completion
	for _, c := range candidates {
		val, _, _ := strings.Cut(c, "\t")
		if strings.HasPrefix(val, toComplete) {
			out = append(out, c)
		}
	}
	return out
}

func staticCompletionFunc(candidates []cobra.Completion) cobra.CompletionFunc {
	return func(_ *cobra.Command, _ []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func registerWorldFlagCompletions(cmd *cobra.Command) {
	if cmd.Flags().Lookup("include") != nil {
		_ = cmd.MarkFlagDirname("include")
	}
	if cmd.Flags().Lookup("config") != nil {
		_ = cmd.MarkFlagFilename("config", "yaml", "yml")
	}
}

func registerFormatFlagCompletion(cmd *cobra.Command) {
	_ = cmd.RegisterFlagCompletionFunc("format", staticCompletionFunc(formatCompletions))
}

func registerAgainstFlagCompletion(cmd *cobra.Command, env *cliEnv) {
	_ = cmd.RegisterFlagCompletionFunc("against", completeAgainstFlag(env))
}

func registerPlatformFlagCompletions(cmd *cobra.Command, env *cliEnv) {
	_ = cmd.RegisterFlagCompletionFunc("platform", completePlatformFlag(env, "platform", true))
	_ = cmd.RegisterFlagCompletionFunc("base", completePlatformFlag(env, "base", false))
	_ = cmd.RegisterFlagCompletionFunc("entrypoint", cobra.NoFileCompletions)
	_ = cmd.RegisterFlagCompletionFunc("executable", cobra.NoFileCompletions)
}

// completionProject holds local, offline-discovered project metadata for shell completion.
type completionProject struct {
	workDir      string
	layout       *config.ProjectLayout
	manifests    []*config.Manifest // active manifest(s) for cwd or --config
	allManifests []*config.Manifest // all workspace member manifests (or single active manifest)
	lock         *config.LockFile
}

func loadCompletionProject(env *cliEnv, cmd *cobra.Command) completionProject {
	wd, err := env.effectiveWorkDir()
	if err != nil {
		return completionProject{}
	}
	proj := completionProject{workDir: wd}

	if cmd != nil && cmd.Flags().Lookup("config") != nil {
		if cfgPath, gErr := cmd.Flags().GetString("config"); gErr == nil && strings.TrimSpace(cfgPath) != "" {
			// When --config is explicitly given, never fall back to ambient wd discovery or wd's pb.lock.
			m, cfgDir, oErr := loadConfigOverride(wd, cfgPath)
			if oErr != nil || m == nil {
				return proj
			}
			proj.manifests = []*config.Manifest{m}
			proj.allManifests = []*config.Manifest{m}
			proj.lock = readLockFileQuiet(filepath.Join(cfgDir, config.LockFileName))
			return proj
		}
	}

	if cmd != nil && cmd.Flags().Lookup("include") != nil {
		if includeDirs, iErr := cmd.Flags().GetStringArray("include"); iErr == nil && len(includeDirs) > 0 {
			// Explicit -I / --include without --config enters manifest-free mode.
			return proj
		}
	}

	layout, err := config.Discover(wd)
	if err != nil || layout == nil {
		return proj
	}
	proj.layout = layout
	proj.lock = readLockFileQuiet(layout.LockPath)

	switch layout.Mode {
	case config.ModeStandalone:
		if layout.RootManifest != nil {
			proj.manifests = []*config.Manifest{layout.RootManifest}
			proj.allManifests = proj.manifests
		}
	case config.ModeWorkspace:
		for _, member := range layout.Members {
			if member.Manifest == nil {
				continue
			}
			proj.allManifests = append(proj.allManifests, member.Manifest)
			if layout.ActiveMember == "." || member.UseDir == layout.ActiveMember {
				proj.manifests = append(proj.manifests, member.Manifest)
			}
		}
	}
	return proj
}

func readLockFileQuiet(path string) *config.LockFile {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxCompletionLockFileBytes {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxCompletionLockFileBytes+1))
	if err != nil || int64(len(raw)) > maxCompletionLockFileBytes {
		return nil
	}
	lf, err := config.ParseLock(raw)
	if err != nil {
		return nil
	}
	return lf
}

func sameCleanPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca := filepath.Clean(a)
	if eval, err := config.EvalExistingPath(ca); err == nil {
		ca = eval
	}
	cb := filepath.Clean(b)
	if eval, err := config.EvalExistingPath(cb); err == nil {
		cb = eval
	}
	return ca == cb
}

// effectiveReplacements computes the effective replace map (`pb.work` winning over member manifests).
func effectiveReplacements(proj completionProject) map[string]config.ReplaceTarget {
	eff := make(map[string]config.ReplaceTarget)
	for _, m := range proj.allManifests {
		if m == nil {
			continue
		}
		for modPath, rt := range m.Replace {
			eff[modPath] = rt
		}
	}
	if proj.layout != nil && proj.layout.Work != nil {
		for modPath, rt := range proj.layout.Work.Replace {
			eff[modPath] = rt
		}
	}
	return eff
}

// forkOnlyReplacementTargets returns module paths that appear solely as
// cross-path `<other-module>@<version>` replacement targets (not declared in
// any manifest `deps` or external `rulesets`). Those paths are recorded in
// `pb.lock` as fetched coordinates but do not appear as logical module paths in
// `World.BuildList`, `World.Edges`, or `pb dep update` targets.
func forkOnlyReplacementTargets(proj completionProject, eff map[string]config.ReplaceTarget) map[string]bool {
	declared := make(map[string]bool)
	for _, m := range proj.allManifests {
		if m == nil {
			continue
		}
		for modPath := range m.Deps {
			declared[modPath] = true
		}
		for _, r := range m.RulesetImports() {
			if r.Path != "" && !config.IsLocalOrAbsPath(r.Path) {
				declared[r.Path] = true
			}
		}
	}
	out := make(map[string]bool)
	for modPath, rt := range eff {
		if !rt.IsDir() && rt.Module != "" && rt.Module != modPath && !declared[rt.Module] {
			out[rt.Module] = true
		}
	}
	return out
}

// highestLockVersions returns the highest SemVer version per module path across `lock.Modules`.
func highestLockVersions(lock *config.LockFile) map[string]string {
	out := make(map[string]string)
	if lock == nil {
		return out
	}
	for _, pin := range lock.Modules {
		if pin.Path == "" {
			continue
		}
		prev, exists := out[pin.Path]
		if !exists {
			out[pin.Path] = pin.Version
			continue
		}
		pv, pErr := mod.ParseVersion(prev)
		cv, cErr := mod.ParseVersion(pin.Version)
		if pErr == nil && cErr == nil {
			if mod.Compare(cv, pv) > 0 {
				out[pin.Path] = pin.Version
			}
		} else if pin.Version > prev {
			out[pin.Path] = pin.Version
		}
	}
	return out
}

func canUsePinnedBaseline(proj completionProject) bool {
	if proj.lock == nil || len(proj.lock.Modules) == 0 {
		return false
	}
	lockedMods := make(map[string]bool, len(proj.lock.Modules))
	for _, pin := range proj.lock.Modules {
		if pin.Path != "" {
			lockedMods[pin.Path] = true
		}
	}
	for _, m := range proj.manifests {
		if m == nil {
			continue
		}
		targetMod := m.Module
		if targetMod == "" && m.Breaking != nil {
			for _, in := range m.Breaking.Inputs {
				if in.Module != "" {
					targetMod = in.Module
					break
				}
			}
		}
		if targetMod != "" && lockedMods[targetMod] {
			return true
		}
	}
	return false
}

func collectDeclaredPluginRefs(manifests []*config.Manifest, lock *config.LockFile) []string {
	seen := make(map[string]bool)
	addPlugins := func(ps []config.PluginSpec) {
		for _, p := range ps {
			if p.Ref != "" {
				seen[p.Ref] = true
			}
		}
	}
	for _, m := range manifests {
		if m == nil || m.Generate == nil {
			continue
		}
		addPlugins(m.Generate.Plugins)
		for _, jobName := range slices.Sorted(maps.Keys(m.Generate.Jobs)) {
			addPlugins(m.Generate.Jobs[jobName].Plugins)
		}
	}
	if lock != nil {
		for _, pin := range lock.Plugins {
			if pin.Ref != "" {
				seen[pin.Ref] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func completeInitModule(env *cliEnv, singlePositional bool) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if singlePositional && len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		wd, err := env.effectiveWorkDir()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		ctx, cancel := completionContext(cmd)
		defer cancel()
		modPath, err := fetch.OriginPath(ctx, wd, env.rawGetenv())
		if err != nil || modPath == "" {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return filterCompletions([]cobra.Completion{
			cobra.CompletionWithDesc(modPath, "derived from Git origin"),
		}, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func completeCompletionShell(_ *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return filterCompletions(shellCompletions, toComplete), cobra.ShellCompDirectiveNoFileComp
}

func completeFmtArgs(_ *cobra.Command, _ []string, _ string) ([]cobra.Completion, cobra.ShellCompDirective) {
	return []cobra.Completion{"proto", "yaml", "work"}, cobra.ShellCompDirectiveFilterFileExt
}

func completeExportArgs(env *cliEnv) cobra.CompletionFunc {
	targetFn := completeWorkspaceTargets(env, []string{"proto"})
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return nil, cobra.ShellCompDirectiveFilterDirs
		}
		return targetFn(cmd, args[1:], toComplete)
	}
}

func completeConvertArgs(env *cliEnv) cobra.CompletionFunc {
	targetFn := completeWorkspaceTargets(env, []string{"proto"})
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if ds, err := cmd.Flags().GetString("descriptor-set"); err == nil && strings.TrimSpace(ds) != "" {
			// Positional targets are rejected when --descriptor-set is supplied.
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		if toComplete == "" {
			for _, reqFlag := range []string{"type", "from", "to"} {
				if f := cmd.Flags().Lookup(reqFlag); f != nil && !f.Changed {
					// Keep NoFileComp so Cobra's required-flag suggestions are not
					// reinterpreted as file extensions by ShellCompDirectiveFilterFileExt.
					return nil, cobra.ShellCompDirectiveNoFileComp
				}
			}
		}
		return targetFn(cmd, args, toComplete)
	}
}

func normalizeTargetArg(raw string) string {
	s := filepath.ToSlash(raw)
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimRight(s, "/")
	return s
}

func completeWorkspaceTargets(env *cliEnv, fileExts []string) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		proj := loadCompletionProject(env, cmd)
		if proj.layout != nil && proj.layout.Mode == config.ModeWorkspace && sameCleanPath(proj.workDir, proj.layout.RootDir) {
			used := make(map[string]bool, len(args))
			for _, a := range args {
				used[normalizeTargetArg(a)] = true
			}
			hasDotMember := false
			var candidates []cobra.Completion
			seen := make(map[string]bool)
			for _, member := range proj.layout.Members {
				if member.UseDir == "." {
					hasDotMember = true
					continue
				}
				normDir := normalizeTargetArg(member.UseDir)
				if used[normDir] || seen[normDir] {
					continue
				}
				seen[normDir] = true
				desc := "workspace member"
				if member.Manifest != nil && member.Manifest.Module != "" {
					desc = "workspace member (" + member.Manifest.Module + ")"
				}
				candidates = append(candidates, cobra.CompletionWithDesc(member.UseDir, desc))
			}
			matches := filterCompletions(candidates, toComplete)
			if len(matches) > 0 && (!hasDotMember || toComplete != "") {
				return matches, cobra.ShellCompDirectiveNoFileComp
			}
		}
		exts := make([]cobra.Completion, len(fileExts))
		copy(exts, fileExts)
		return exts, cobra.ShellCompDirectiveFilterFileExt
	}
}

func completeGenerateJob(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if allJobs, err := cmd.Flags().GetBool("all-jobs"); err == nil && allJobs {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		proj := loadCompletionProject(env, cmd)
		manifests := proj.manifests
		if len(args) > 0 {
			manifests = proj.allManifests
		}
		used := make(map[string]bool)
		if already, err := cmd.Flags().GetStringArray("job"); err == nil {
			for _, j := range already {
				used[j] = true
			}
		}

		pluginCounts := make(map[string]int)
		for _, m := range manifests {
			if m == nil || m.Generate == nil {
				continue
			}
			for name, job := range m.Generate.Jobs {
				if len(job.Plugins) == 0 || used[name] {
					continue
				}
				pluginCounts[name] += len(job.Plugins)
			}
		}

		var candidates []cobra.Completion
		for _, name := range slices.Sorted(maps.Keys(pluginCounts)) {
			n := pluginCounts[name]
			noun := "plugins"
			if n == 1 {
				noun = "plugin"
			}
			candidates = append(candidates, cobra.CompletionWithDesc(name, fmt.Sprintf("generate.jobs.%s (%d %s)", name, n, noun)))
		}
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func completeGeneratePluginOverride(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		wd, err := env.effectiveWorkDir()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		if strings.Contains(toComplete, "=") {
			return completeKeyEqPath(wd, toComplete, false)
		}

		proj := loadCompletionProject(env, cmd)
		manifests := proj.manifests
		if len(args) > 0 {
			manifests = proj.allManifests
		}
		used := make(map[string]bool)
		if already, err := cmd.Flags().GetStringArray("plugin-override"); err == nil {
			for _, raw := range already {
				ref, _, _ := strings.Cut(raw, "=")
				if ref != "" {
					used[strings.TrimSpace(ref)] = true
				}
			}
		}

		refs := collectDeclaredPluginRefs(manifests, nil)
		var candidates []cobra.Completion
		for _, ref := range refs {
			if used[ref] {
				continue
			}
			candidates = append(candidates, cobra.CompletionWithDesc(ref+"=", "override OCI plugin with local executable or layout"))
		}
		matches := filterCompletions(candidates, toComplete)
		if len(matches) == 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return matches, cobra.ShellCompDirectiveNoSpace | cobra.ShellCompDirectiveNoFileComp
	}
}

func completePlatformFlag(env *cliEnv, flagName string, completeDirsAfterEq bool) cobra.CompletionFunc {
	return func(cmd *cobra.Command, _ []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if cmd.Flags().Lookup("from") != nil {
			if fromDir, err := cmd.Flags().GetString("from"); err == nil && strings.TrimSpace(fromDir) != "" {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
		}
		if strings.Contains(toComplete, "=") {
			if !completeDirsAfterEq {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			wd, err := env.effectiveWorkDir()
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			return completeKeyEqPath(wd, toComplete, true)
		}

		used := make(map[string]bool)
		if already, err := cmd.Flags().GetStringArray(flagName); err == nil {
			for _, raw := range already {
				if plat, _, hasEq := strings.Cut(strings.TrimSpace(raw), "="); hasEq && plat != "" {
					used[plat] = true
				}
			}
		}

		desc := "target platform rootfs directory"
		if !completeDirsAfterEq {
			desc = "target platform base image (<repo>@sha256:...)"
		}
		var candidates []cobra.Completion
		for _, plat := range supportedPlatforms {
			if used[plat] {
				continue
			}
			candidates = append(candidates, cobra.CompletionWithDesc(plat+"=", desc))
		}
		matches := filterCompletions(candidates, toComplete)
		if len(matches) == 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return matches, cobra.ShellCompDirectiveNoSpace | cobra.ShellCompDirectiveNoFileComp
	}
}

// completeKeyEqPath completes local filesystem paths on the right-hand side of
// `<key>=<path>` flag values so shell completion works consistently across bash,
// zsh, fish, and PowerShell without relying on shell-specific `=` word splitting.
func completeKeyEqPath(workDir, toComplete string, dirsOnly bool) ([]cobra.Completion, cobra.ShellCompDirective) {
	key, rhs, ok := strings.Cut(toComplete, "=")
	if !ok || strings.TrimSpace(key) == "" {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	dirPrefix := ""
	basePrefix := rhs
	sepIdx := -1
	if runtime.GOOS == "windows" {
		sepIdx = strings.LastIndexAny(rhs, `/\`)
	} else {
		sepIdx = strings.LastIndexByte(rhs, '/')
	}
	if sepIdx >= 0 {
		dirPrefix = rhs[:sepIdx+1]
		basePrefix = rhs[sepIdx+1:]
	}

	dirSep := "/"
	if runtime.GOOS == "windows" && strings.HasSuffix(dirPrefix, `\`) {
		dirSep = `\`
	}

	searchDir := workDir
	if dirPrefix != "" {
		nativeDir := dirPrefix
		if runtime.GOOS == "windows" {
			nativeDir = filepath.FromSlash(dirPrefix)
		}
		if filepath.IsAbs(nativeDir) {
			searchDir = nativeDir
		} else {
			searchDir = filepath.Join(workDir, nativeDir)
		}
	}

	entries, err := os.ReadDir(searchDir)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	showHidden := strings.HasPrefix(basePrefix, ".")
	var candidates []cobra.Completion
	anyDir := false
	if basePrefix == "." {
		candidates = append(candidates, key+"="+dirPrefix+"."+dirSep, key+"="+dirPrefix+".."+dirSep)
		anyDir = true
	} else if basePrefix == ".." {
		candidates = append(candidates, key+"="+dirPrefix+".."+dirSep)
		anyDir = true
	}
	for _, entry := range entries {
		name := entry.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		if !strings.HasPrefix(name, basePrefix) {
			continue
		}
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			if st, sErr := os.Stat(filepath.Join(searchDir, name)); sErr == nil && st.IsDir() {
				isDir = true
			}
		}
		if dirsOnly && !isDir {
			continue
		}
		val := key + "=" + dirPrefix + name
		if isDir {
			val += dirSep
			anyDir = true
		}
		candidates = append(candidates, val)
	}
	slices.Sort(candidates)
	if len(candidates) == 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	directive := cobra.ShellCompDirectiveNoFileComp
	if anyDir {
		directive |= cobra.ShellCompDirectiveNoSpace
	}
	return candidates, directive
}

func completeAgainstFlag(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, _ []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		proj := loadCompletionProject(env, cmd)
		var candidates []cobra.Completion
		seen := make(map[string]bool)
		add := func(val, desc string) {
			if val == "" || seen[val] {
				return
			}
			seen[val] = true
			candidates = append(candidates, cobra.CompletionWithDesc(val, desc))
		}
		if canUsePinnedBaseline(proj) {
			add("pinned", "baseline pinned in pb.lock")
		}
		if wd, err := env.effectiveWorkDir(); err == nil {
			ctx, cancel := completionContext(cmd)
			refs, hasHEAD, gErr := fetch.ListLocalGitRefs(ctx, wd, env.rawGetenv(), completionGitRefLimit)
			cancel()
			if gErr == nil {
				if hasHEAD {
					add("HEAD", "current Git HEAD")
				}
				for _, r := range refs {
					add(r.Name, "Git "+r.Kind)
				}
			}
		}
		// Keep ShellCompDirectiveDefault so local directories and .binpb files
		// still complete whenever toComplete doesn't match any Git ref.
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveDefault
	}
}

func completeConvertType(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		wd, err := env.effectiveWorkDir()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		ds, _ := cmd.Flags().GetString("descriptor-set")
		includeDirs, _ := cmd.Flags().GetStringArray("include")
		configPath, _ := cmd.Flags().GetString("config")

		var cfgOverride *config.Manifest
		var cfgDir string
		if strings.TrimSpace(configPath) != "" {
			var cfgErr error
			cfgOverride, cfgDir, cfgErr = loadConfigOverride(wd, configPath)
			if cfgErr != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
		}

		ctx, cancel := completionContext(cmd)
		defer cancel()
		names, err := schema.ListMessageNames(ctx, schema.ListMessageNamesOptions{
			World: schema.WorldOptions{
				WorkingDir:     wd,
				IncludeDirs:    includeDirs,
				ConfigOverride: cfgOverride,
				ConfigDir:      cfgDir,
				Targets:        args,
				Getenv:         env.rawGetenv(),
			},
			Targets:       args,
			DescriptorSet: ds,
			IncludeWKT:    strings.HasPrefix(toComplete, "google.protobuf."),
		})
		if err != nil || len(names) == 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		candidates := make([]cobra.Completion, len(names))
		copy(candidates, names)
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func completeTestRule(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		wd, err := env.effectiveWorkDir()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		includeDirs, _ := cmd.Flags().GetStringArray("include")
		configPath, _ := cmd.Flags().GetString("config")
		used := make(map[string]bool)
		if already, err := cmd.Flags().GetStringArray("rule"); err == nil {
			for _, id := range already {
				used[id] = true
			}
		}

		var cfgOverride *config.Manifest
		var cfgDir string
		if strings.TrimSpace(configPath) != "" {
			var cfgErr error
			cfgOverride, cfgDir, cfgErr = loadConfigOverride(wd, configPath)
			if cfgErr != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
		}

		ctx, cancel := completionContext(cmd)
		defer cancel()
		rules, err := check.ListTestRuleIDs(ctx, check.TestOptions{
			WorkingDir:     wd,
			IncludeDirs:    includeDirs,
			ConfigOverride: cfgOverride,
			ConfigDir:      cfgDir,
			Targets:        args,
			Getenv:         env.rawGetenv(),
		})
		if err != nil || len(rules) == 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var candidates []cobra.Completion
		for _, r := range rules {
			if used[r.ID] {
				continue
			}
			desc := r.Kind
			if r.Target != "" {
				desc = fmt.Sprintf("%s (%s)", r.Kind, r.Target)
			}
			candidates = append(candidates, cobra.CompletionWithDesc(r.ID, desc))
		}
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func completeExportExclude(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, _ []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		proj := loadCompletionProject(env, cmd)
		effRepl := effectiveReplacements(proj)
		forkTargets := forkOnlyReplacementTargets(proj, effRepl)

		disallowed := make(map[string]bool)
		if already, err := cmd.Flags().GetStringArray("exclude"); err == nil {
			for _, ex := range already {
				disallowed[ex] = true
			}
		}
		for modPath := range effRepl {
			disallowed[modPath] = true
		}
		for _, m := range proj.allManifests {
			if m != nil && m.Module != "" {
				disallowed[m.Module] = true
			}
		}

		vers := make(map[string]string)
		for modPath, ver := range highestLockVersions(proj.lock) {
			if !disallowed[modPath] && !forkTargets[modPath] {
				vers[modPath] = ver
			}
		}
		for _, m := range proj.allManifests {
			if m == nil {
				continue
			}
			for modPath, ver := range m.Deps {
				if modPath != "" && !disallowed[modPath] && vers[modPath] == "" {
					vers[modPath] = ver
				}
			}
		}

		var candidates []cobra.Completion
		for _, modPath := range slices.Sorted(maps.Keys(vers)) {
			desc := "external dependency"
			if v := vers[modPath]; v != "" {
				desc = "external dependency (" + v + ")"
			}
			candidates = append(candidates, cobra.CompletionWithDesc(modPath, desc))
		}
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func completeDepWhy(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		proj := loadCompletionProject(env, cmd)
		effRepl := effectiveReplacements(proj)
		forkTargets := forkOnlyReplacementTargets(proj, effRepl)

		descs := make(map[string]string)
		for modPath, ver := range highestLockVersions(proj.lock) {
			if !forkTargets[modPath] {
				descs[modPath] = "pinned " + ver
			}
		}
		for _, m := range proj.allManifests {
			if m == nil {
				continue
			}
			for modPath, ver := range m.Deps {
				if modPath != "" && descs[modPath] == "" {
					descs[modPath] = "direct dep " + ver
				}
			}
			if m.Module != "" && descs[m.Module] == "" {
				descs[m.Module] = "owned module"
			}
		}
		var candidates []cobra.Completion
		for _, modPath := range slices.Sorted(maps.Keys(descs)) {
			candidates = append(candidates, cobra.CompletionWithDesc(modPath, descs[modPath]))
		}
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func completeDepGet(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		proj := loadCompletionProject(env, cmd)
		effRepl := effectiveReplacements(proj)
		forkTargets := forkOnlyReplacementTargets(proj, effRepl)

		pinned := make(map[string]string)
		for _, m := range proj.manifests {
			if m == nil {
				continue
			}
			for modPath, ver := range m.Deps {
				if modPath != "" && pinned[modPath] == "" {
					pinned[modPath] = ver
				}
			}
		}
		for modPath, ver := range highestLockVersions(proj.lock) {
			if !forkTargets[modPath] && pinned[modPath] == "" {
				pinned[modPath] = ver
			}
		}
		for _, m := range proj.allManifests {
			if m == nil {
				continue
			}
			for modPath, ver := range m.Deps {
				if modPath != "" && pinned[modPath] == "" {
					pinned[modPath] = ver
				}
			}
		}

		if modPath, _, hasAt := strings.Cut(toComplete, "@"); hasAt && modPath != "" {
			candidates := []cobra.Completion{
				cobra.CompletionWithDesc(modPath+"@latest", "latest release tag or HEAD pseudo-version"),
				cobra.CompletionWithDesc(modPath+"@none", "remove dependency from pb.yaml"),
			}
			if ver := pinned[modPath]; ver != "" && ver != "latest" && ver != "none" {
				candidates = append(candidates, cobra.CompletionWithDesc(modPath+"@"+ver, "current version"))
			}
			return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
		}

		used := make(map[string]bool, len(args))
		for _, a := range args {
			base, _, _ := strings.Cut(a, "@")
			used[base] = true
		}

		var candidates []cobra.Completion
		for _, modPath := range slices.Sorted(maps.Keys(pinned)) {
			if used[modPath] {
				continue
			}
			desc := "module dependency"
			if ver := pinned[modPath]; ver != "" {
				desc = "current: " + ver
			}
			candidates = append(candidates, cobra.CompletionWithDesc(modPath, desc))
		}
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func completeDepUpdate(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if modPath, _, hasAt := strings.Cut(toComplete, "@"); hasAt && modPath != "" && !strings.Contains(modPath, ":") {
			return filterCompletions([]cobra.Completion{
				cobra.CompletionWithDesc(modPath+"@latest", "latest release tag"),
			}, toComplete), cobra.ShellCompDirectiveNoFileComp
		}

		proj := loadCompletionProject(env, cmd)
		effRepl := effectiveReplacements(proj)
		forkTargets := forkOnlyReplacementTargets(proj, effRepl)

		used := make(map[string]bool, len(args)*2)
		for _, a := range args {
			used[a] = true
			if !strings.Contains(a, ":") {
				base, _, _ := strings.Cut(a, "@")
				used[base] = true
			}
		}

		owned := make(map[string]bool)
		for _, m := range proj.allManifests {
			if m != nil && m.Module != "" {
				owned[m.Module] = true
			}
		}
		isDirReplaced := func(modPath string) bool {
			rt, ok := effRepl[modPath]
			return ok && rt.IsDir()
		}

		descs := make(map[string]string)
		add := func(target, desc string) {
			if target == "" || used[target] {
				return
			}
			if _, exists := descs[target]; !exists {
				descs[target] = desc
			}
		}

		// Scope direct module and ruleset targets to active manifests (matching dep.Update).
		for _, m := range proj.manifests {
			if m == nil {
				continue
			}
			for modPath, ver := range m.Deps {
				if owned[modPath] || isDirReplaced(modPath) {
					continue
				}
				add(modPath, fmt.Sprintf("module dependency (%s)", ver))
			}
			for _, r := range m.RulesetImports() {
				if r.Path == "" || config.IsLocalOrAbsPath(r.Path) || owned[r.Path] || isDirReplaced(r.Path) {
					continue
				}
				add(r.Path, "external ruleset"+formatOptVer(r.Version))
			}
		}
		if proj.lock != nil {
			for modPath, ver := range highestLockVersions(proj.lock) {
				if owned[modPath] || isDirReplaced(modPath) || forkTargets[modPath] {
					continue
				}
				add(modPath, "pinned module"+formatOptVer(ver))
			}
			for _, pin := range proj.lock.Rulesets {
				if !owned[pin.Path] && !isDirReplaced(pin.Path) && !forkTargets[pin.Path] {
					add(pin.Path, "external ruleset"+formatOptVer(pin.Version))
				}
			}
		}
		for _, ref := range collectDeclaredPluginRefs(proj.allManifests, proj.lock) {
			add(ref, "OCI plugin")
		}

		var candidates []cobra.Completion
		for _, target := range slices.Sorted(maps.Keys(descs)) {
			candidates = append(candidates, cobra.CompletionWithDesc(target, cmp.Or(descs[target], "dependency")))
		}
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}

func formatOptVer(ver string) string {
	if ver == "" {
		return ""
	}
	return " (" + ver + ")"
}

func completePluginPushRef(env *cliEnv) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		proj := loadCompletionProject(env, cmd)
		refs := collectDeclaredPluginRefs(proj.allManifests, proj.lock)
		var candidates []cobra.Completion
		for _, ref := range refs {
			candidates = append(candidates, cobra.CompletionWithDesc(ref, "declared OCI plugin reference"))
		}
		return filterCompletions(candidates, toComplete), cobra.ShellCompDirectiveNoFileComp
	}
}
