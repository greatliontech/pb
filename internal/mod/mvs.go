package mod

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/pb/internal/config"
)

// Requirement pairs a module path with a parsed minimum Version.
type Requirement struct {
	Path    string
	Version Version
}

// String formats `<path>@<version>`.
func (r Requirement) String() string {
	return r.Path + "@" + r.Version.String()
}

// DepsToRequirements parses a `deps` map (`<module-path> -> <version>`) into
// deterministically Path-sorted Requirement entries.
func DepsToRequirements(deps map[string]string) ([]Requirement, error) {
	if len(deps) == 0 {
		return nil, nil
	}
	out := make([]Requirement, 0, len(deps))
	for p, vs := range deps {
		v, err := ParseVersion(vs)
		if err != nil {
			return nil, fmt.Errorf("deps[%s]: %w", p, err)
		}
		out = append(out, Requirement{Path: p, Version: v})
	}
	slices.SortFunc(out, func(a, b Requirement) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// Edge represents one directed requirement edge in the MVS graph.
// Requirer is empty (`""`) for a standalone root without a declared module path,
// a bare module path (`"github.com/acme/api"`) for an owned workspace/root module,
// or `"<path>@<version>"` for an external dependency node.
type Edge struct {
	Requirer string
	Path     string
	Version  Version
}

// ResolvedReplace holds a resolved replacement entry anchored to an absolute filesystem path
// when `IsDir()` is true, or a `<Module>@<Version>` fork otherwise.
type ResolvedReplace struct {
	AbsDir  string
	RawDir  string
	Module  string
	Version Version
	Owner   string // `"pb.work"` or the declaring `use` directory
}

// IsDir reports whether the replacement resolves to a local filesystem directory.
func (r ResolvedReplace) IsDir() bool { return r.AbsDir != "" }

// ComposeReplacements merges `pb.work` and member `pb.yaml` replacements (`REQ-mod-replacements`):
// - Active owned workspace/root module paths cannot be replaced.
// - `pb.work` replacements override member replacements.
// - Conflicting member replacements for the same module path fail closed unless `pb.work` overrides that path.
// - Relative directory paths resolve from the declaring file's own directory!
func ComposeReplacements(rootDir string, work *config.WorkFile, members []config.MemberManifest) (map[string]ResolvedReplace, error) {
	ownedModules := make(map[string]string, len(members))
	for _, m := range members {
		if m.Manifest != nil && m.Manifest.Module != "" {
			if prev, dup := ownedModules[m.Manifest.Module]; dup {
				return nil, fmt.Errorf("%w: workspace members %q and %q declare identical module path %q", ErrReplaceConflict, prev, m.UseDir, m.Manifest.Module)
			}
			ownedModules[m.Manifest.Module] = m.UseDir
		}
	}

	out := make(map[string]ResolvedReplace)
	if work != nil {
		for modPath, t := range work.Replace {
			if owner, isOwned := ownedModules[modPath]; isOwned {
				return nil, fmt.Errorf("%w: pb.work cannot replace active workspace module %q (member %q)", ErrReplaceConflict, modPath, owner)
			}
			rr, err := resolveReplaceTarget(rootDir, "pb.work", t)
			if err != nil {
				return nil, err
			}
			out[modPath] = rr
		}
	}

	memberSeen := make(map[string]ResolvedReplace)
	for _, m := range members {
		if m.Manifest == nil || len(m.Manifest.Replace) == 0 {
			continue
		}
		memberBase := filepath.Join(rootDir, filepath.FromSlash(m.UseDir))
		for modPath, t := range m.Manifest.Replace {
			if owner, isOwned := ownedModules[modPath]; isOwned {
				return nil, fmt.Errorf("%w: member %q cannot replace active workspace module %q (member %q)", ErrReplaceConflict, m.UseDir, modPath, owner)
			}
			if _, overridden := out[modPath]; overridden {
				continue // pb.work takes precedence (`REQ-mod-replacements`)
			}
			rr, err := resolveReplaceTarget(memberBase, m.UseDir, t)
			if err != nil {
				return nil, err
			}
			if prev, exists := memberSeen[modPath]; exists {
				if !sameResolvedReplace(prev, rr) {
					return nil, fmt.Errorf("%w: members %q and %q declare conflicting replacements for %q (%s vs %s); override in pb.work", ErrReplaceConflict, prev.Owner, m.UseDir, modPath, formatRR(prev), formatRR(rr))
				}
				continue
			}
			memberSeen[modPath] = rr
		}
	}

	for modPath, rr := range memberSeen {
		out[modPath] = rr
	}
	return out, nil
}

func resolveReplaceTarget(baseDir, owner string, t config.ReplaceTarget) (ResolvedReplace, error) {
	if t.IsDir() {
		p := filepath.FromSlash(t.Dir)
		if !filepath.IsAbs(p) {
			p = filepath.Join(baseDir, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return ResolvedReplace{}, err
		}
		cleanAbs := filepath.Clean(abs)
		if eval, eErr := config.EvalExistingPath(cleanAbs); eErr == nil {
			cleanAbs = eval
		}
		return ResolvedReplace{AbsDir: cleanAbs, RawDir: t.Dir, Owner: owner}, nil
	}
	v, err := ParseVersion(t.Version)
	if err != nil {
		return ResolvedReplace{}, err
	}
	return ResolvedReplace{Module: t.Module, Version: v, Owner: owner}, nil
}

func sameResolvedReplace(a, b ResolvedReplace) bool {
	if a.IsDir() != b.IsDir() {
		return false
	}
	if a.IsDir() {
		return a.AbsDir == b.AbsDir
	}
	return a.Module == b.Module && a.Version.String() == b.Version.String()
}

func formatRR(r ResolvedReplace) string {
	if r.IsDir() {
		return r.AbsDir
	}
	return r.Module + "@" + r.Version.String()
}

// LoadFunc loads the declared requirements of external module `path@v` (already
// projected through active `replace` directives by the caller when applicable).
type LoadFunc func(path string, v Version) ([]Requirement, error)

// RootModule represents one root/workspace consumer or module contributing initial requirements.
type RootModule struct {
	Name         string // module path if declared, else relative directory name (e.g. "." or "sdk/go")
	Requirements []Requirement
}

// Graph traverses the reachable requirement graph deterministically (`REQ-mod-pure-mvs`),
// returning all edges in breadth-first lexical order. Owned workspace module paths in
// `ownedModules` are terminal working-tree nodes and are not expanded via `load`.
func Graph(roots []RootModule, ownedModules map[string]bool, load LoadFunc) ([]Edge, error) {
	type node struct {
		path string
		ver  string
	}
	est := max(len(roots)*4, 16)
	edges := make([]Edge, 0, est)
	visited := make(map[node]bool, est)
	queue := make([]Edge, 0, est)

	sortedRoots := roots
	if len(roots) > 1 && !slices.IsSortedFunc(roots, func(a, b RootModule) int { return strings.Compare(a.Name, b.Name) }) {
		sortedRoots = slices.Clone(roots)
		slices.SortFunc(sortedRoots, func(a, b RootModule) int { return strings.Compare(a.Name, b.Name) })
	}
	for _, rm := range sortedRoots {
		for _, req := range sortedRequirementsView(rm.Requirements) {
			queue = append(queue, Edge{Requirer: rm.Name, Path: req.Path, Version: req.Version})
		}
	}

	for head := 0; head < len(queue); head++ {
		e := queue[head]
		edges = append(edges, e)
		if ownedModules[e.Path] {
			continue
		}
		verStr := e.Version.String()
		n := node{path: e.Path, ver: verStr}
		if visited[n] {
			continue
		}
		visited[n] = true
		reqs, err := load(e.Path, e.Version)
		if err != nil {
			reqFrom := e.Requirer
			if reqFrom == "" {
				reqFrom = "root"
			}
			return nil, fmt.Errorf("loading requirements of %s@%s (required by %s): %w", e.Path, verStr, reqFrom, err)
		}
		if len(reqs) == 0 {
			continue
		}
		requirer := e.Path + "@" + verStr
		for _, r := range sortedRequirementsView(reqs) {
			queue = append(queue, Edge{Requirer: requirer, Path: r.Path, Version: r.Version})
		}
	}
	return edges, nil
}

// BuildList computes pure Minimal Version Selection (`REQ-mod-pure-mvs`):
// the maximum required version per reachable non-owned module path, sorted by path,
// with zero artificial SemVer major-version crossing failures.
func BuildList(roots []RootModule, ownedModules map[string]bool, load LoadFunc) ([]Requirement, []Edge, error) {
	edges, err := Graph(roots, ownedModules, load)
	if err != nil {
		return nil, nil, err
	}
	selected := make(map[string]Version)
	for _, e := range edges {
		if ownedModules[e.Path] {
			continue
		}
		if cur, ok := selected[e.Path]; !ok || Compare(e.Version, cur) > 0 {
			selected[e.Path] = e.Version
		}
	}
	list := make([]Requirement, 0, len(selected))
	for path, ver := range selected {
		list = append(list, Requirement{Path: path, Version: ver})
	}
	slices.SortFunc(list, func(a, b Requirement) int { return strings.Compare(a.Path, b.Path) })
	return list, edges, nil
}

// MinimalDeps computes the minimal `pb.yaml` `deps` map (`REQ-mod-minimal-deps`):
// every module in `directImports` at its `targetSelected` version PLUS only those
// transitive modules in `targetSelected` whose version strictly exceeds what MVS over
// `directImports` alone selects — producing zero `// indirect` clutter while keeping
// MVS a pure function of `pb.yaml` files. `targetSelected` must contain only external
// (non-owned) modules belonging to `ownerName`'s reachable `.proto` import closure.
func MinimalDeps(ownerName string, directImports []string, targetSelected map[string]Version, ownedSiblingVersions map[string]Version, ownedModules map[string]bool, load LoadFunc) (map[string]string, error) {
	directSet := make(map[string]bool, len(directImports))
	var baseReqs []Requirement
	out := make(map[string]string, len(directImports))

	for _, imp := range directImports {
		if directSet[imp] {
			continue
		}
		directSet[imp] = true
		if ownedModules[imp] {
			ver, ok := ownedSiblingVersions[imp]
			if !ok || !ver.IsValid() {
				return nil, fmt.Errorf("workspace sibling %q imported by %q requires an explicit declared version in deps", imp, ownerName)
			}
			out[imp] = ver.String()
			continue
		}
		ver, ok := targetSelected[imp]
		if !ok {
			return nil, fmt.Errorf("direct import provider %q has no selected version in build list", imp)
		}
		baseReqs = append(baseReqs, Requirement{Path: imp, Version: ver})
		out[imp] = ver.String()
	}

	// Iteratively add transitive floors in lexical path order until BuildList(baseReqs)
	// reaches every `targetSelected` floor needed by the closure.
	for {
		implied, _, err := BuildList([]RootModule{{Name: ownerName, Requirements: baseReqs}}, ownedModules, load)
		if err != nil {
			return nil, err
		}
		impliedMap := make(map[string]Version, len(implied))
		for _, r := range implied {
			impliedMap[r.Path] = r.Version
		}
		added := false
		paths := make([]string, 0, len(targetSelected))
		for p := range targetSelected {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		for _, p := range paths {
			if ownedModules[p] || directSet[p] {
				continue
			}
			want := targetSelected[p]
			got, present := impliedMap[p]
			if !present || Compare(want, got) > 0 {
				baseReqs = append(baseReqs, Requirement{Path: p, Version: want})
				out[p] = want.String()
				directSet[p] = true
				added = true
				break
			}
		}
		if !added {
			break
		}
	}
	return out, nil
}

// GetRequest specifies one `<Path>@<Version>` (or `None: true` for `<Path>@none`) request to `pb dep get`.
type GetRequest struct {
	Path    string
	Version Version
	None    bool
}

// DowngradeBlockedError reports the shortest external dependency chain preventing a requested downgrade or `@none`.
type DowngradeBlockedError struct {
	Target string
	Wanted string // version string or "none"
	Actual Version
	Chain  []string
}

func (e *DowngradeBlockedError) Error() string {
	if !e.Actual.IsValid() {
		return fmt.Sprintf("%s: cannot set %s to %s (directly imported via %s)", ErrDowngradeBlocked, e.Target, e.Wanted, strings.Join(e.Chain, " -> "))
	}
	return fmt.Sprintf("%s: cannot set %s to %s (selected %s via %s)", ErrDowngradeBlocked, e.Target, e.Wanted, e.Actual, strings.Join(e.Chain, " -> "))
}

func (e *DowngradeBlockedError) Unwrap() error { return ErrDowngradeBlocked }

// ApplyGet applies explicit upgrades, honest downgrades, and `@none` removals to an
// owned requirement set (`REQ-mod-minimal-deps`), lowering or pruning owned transitive
// requirements that force a downgraded target higher when possible, or failing with
// `*DowngradeBlockedError` naming the exact external chain when an unlowerable requirement blocks it.
func ApplyGet(ownerName string, current []Requirement, directUsed map[string]bool, requests []GetRequest, ownedModules map[string]bool, load LoadFunc) ([]Requirement, error) {
	displayOwner := ownerName
	if displayOwner == "" {
		displayOwner = "."
	}
	reqs := make(map[string]Version, len(current))
	for _, r := range current {
		reqs[r.Path] = r.Version
	}

	for _, gr := range requests {
		if gr.None {
			if directUsed[gr.Path] {
				actual := reqs[gr.Path]
				if !actual.IsValid() {
					if list, _, err := BuildList([]RootModule{{Name: ownerName, Requirements: current}}, ownedModules, load); err == nil {
						for _, r := range list {
							if r.Path == gr.Path {
								actual = r.Version
								break
							}
						}
					}
				}
				chainLeaf := gr.Path
				if actual.IsValid() {
					chainLeaf = gr.Path + "@" + actual.String()
				}
				return nil, &DowngradeBlockedError{
					Target: gr.Path,
					Wanted: "none",
					Actual: actual,
					Chain:  []string{displayOwner, chainLeaf},
				}
			}
			delete(reqs, gr.Path)
			continue
		}
		reqs[gr.Path] = gr.Version
	}

	// For any downgrade or @none request, check if another owned requirement in `reqs`
	// transitively requires `gr.Path` above `gr.Version` (or at all for `@none`).
	// If that owned requirement is NOT in `directUsed` and was NOT explicitly requested,
	// prune that redundant owned floor first; if an owned direct requirement (or explicit request)
	// still forces `gr.Path` higher, report the exact shortest chain!
	explicit := make(map[string]GetRequest, len(requests))
	for _, gr := range requests {
		explicit[gr.Path] = gr
	}

	for {
		rootList := mapToRequirements(reqs)
		list, edges, err := BuildList([]RootModule{{Name: ownerName, Requirements: rootList}}, ownedModules, load)
		if err != nil {
			return nil, err
		}
		selected := make(map[string]Version, len(list))
		for _, r := range list {
			selected[r.Path] = r.Version
		}

		prunedOwned := false
		for _, gr := range requests {
			sel, isSelected := selected[gr.Path]
			violated := (gr.None && isSelected) || (!gr.None && isSelected && Compare(sel, gr.Version) > 0)
			if !violated {
				continue
			}
			// Find which top-level owned requirement in `reqs` reaches `gr.Path@sel`.
			offenderRoot, chain := findViolatingChain(ownerName, displayOwner, gr, sel, edges)
			if offenderRoot != "" && offenderRoot != gr.Path && !directUsed[offenderRoot] {
				if _, wasExplicit := explicit[offenderRoot]; !wasExplicit {
					delete(reqs, offenderRoot)
					prunedOwned = true
					break
				}
			}
			wanted := "none"
			if !gr.None {
				wanted = gr.Version.String()
			}
			return nil, &DowngradeBlockedError{
				Target: gr.Path,
				Wanted: wanted,
				Actual: sel,
				Chain:  chain,
			}
		}
		if !prunedOwned {
			return mapToRequirements(reqs), nil
		}
	}
}

// VerifyGetAcrossRoots validates that every explicit downgrade or `@none` request
// in `requests` is satisfied in the full build list across all workspace `roots`.
// If any root directly or transitively forces a requested target above its requested
// version (or still selects it on `@none`), it returns a `*DowngradeBlockedError`
// carrying the shortest deterministic blocking chain.
func VerifyGetAcrossRoots(roots []RootModule, requests []GetRequest, ownedModules map[string]bool, load LoadFunc) error {
	if len(requests) == 0 {
		return nil
	}
	list, edges, err := BuildList(roots, ownedModules, load)
	if err != nil {
		return err
	}
	selected := make(map[string]Version, len(list))
	for _, r := range list {
		selected[r.Path] = r.Version
	}
	for _, gr := range requests {
		sel, isSelected := selected[gr.Path]
		violated := (gr.None && isSelected) || (!gr.None && isSelected && Compare(sel, gr.Version) > 0)
		if !violated {
			continue
		}
		_, chain := findViolatingChainFromRoots(roots, gr, sel, edges)
		wanted := "none"
		if !gr.None {
			wanted = gr.Version.String()
		}
		return &DowngradeBlockedError{
			Target: gr.Path,
			Wanted: wanted,
			Actual: sel,
			Chain:  chain,
		}
	}
	return nil
}

func findViolatingChain(ownerName, displayOwner string, gr GetRequest, sel Version, edges []Edge) (string, []string) {
	return findViolatingChainFromRoots([]RootModule{{Name: ownerName}}, gr, sel, edges, displayOwner)
}

func findViolatingChainFromRoots(roots []RootModule, gr GetRequest, sel Version, edges []Edge, overrideDisplay ...string) (string, []string) {
	adj := make(map[string][]Edge)
	for _, e := range edges {
		adj[e.Requirer] = append(adj[e.Requirer], e)
	}
	for k := range adj {
		slices.SortFunc(adj[k], func(a, b Edge) int {
			if c := strings.Compare(a.Path, b.Path); c != 0 {
				return c
			}
			return Compare(a.Version, b.Version)
		})
	}
	type state struct {
		node  string
		root  string
		chain []string
	}
	type rootSeed struct {
		name    string
		display string
	}
	seeds := make([]rootSeed, 0, len(roots))
	for i, rm := range roots {
		disp := rm.Name
		if i < len(overrideDisplay) && overrideDisplay[i] != "" {
			disp = overrideDisplay[i]
		}
		if disp == "" {
			disp = "."
		}
		seeds = append(seeds, rootSeed{name: rm.Name, display: disp})
	}
	slices.SortFunc(seeds, func(a, b rootSeed) int {
		if c := strings.Compare(a.display, b.display); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
	q := make([]state, 0, len(seeds))
	seen := make(map[string]bool, len(seeds))
	for _, s := range seeds {
		if seen[s.name] {
			continue
		}
		seen[s.name] = true
		q = append(q, state{node: s.name, chain: []string{s.display}})
	}
	for head := 0; head < len(q); head++ {
		cur := q[head]
		for _, e := range adj[cur.node] {
			root := cur.root
			if root == "" {
				root = e.Path
			}
			targetNode := e.Path + "@" + e.Version.String()
			nextChain := append(slices.Clone(cur.chain), targetNode)
			if e.Path == gr.Path && (gr.None || Compare(e.Version, gr.Version) > 0) && Compare(e.Version, sel) == 0 {
				return root, nextChain
			}
			if !seen[targetNode] {
				seen[targetNode] = true
				q = append(q, state{node: targetNode, root: root, chain: nextChain})
			}
		}
	}
	fallbackDisp := "."
	if len(seeds) > 0 {
		fallbackDisp = seeds[0].display
	}
	return "", []string{fallbackDisp, gr.Path + "@" + sel.String()}
}

func cmpRequirement(a, b Requirement) int {
	if c := strings.Compare(a.Path, b.Path); c != 0 {
		return c
	}
	return Compare(a.Version, b.Version)
}

func mapToRequirements(m map[string]Version) []Requirement {
	out := make([]Requirement, 0, len(m))
	for p, v := range m {
		out = append(out, Requirement{Path: p, Version: v})
	}
	slices.SortFunc(out, cmpRequirement)
	return out
}

func sortedRequirementsView(reqs []Requirement) []Requirement {
	if len(reqs) <= 1 || slices.IsSortedFunc(reqs, cmpRequirement) {
		return reqs
	}
	out := slices.Clone(reqs)
	slices.SortFunc(out, cmpRequirement)
	return out
}

// GraphLines renders `pb dep graph` lines (`<requirer> <target>`) sorted lexically (`REQ-mod-minimal-deps`).
func GraphLines(edges []Edge, ownedModules map[string]bool) []string {
	lines := make([]string, 0, len(edges))
	seen := make(map[string]struct{}, len(edges))
	for _, e := range edges {
		req := e.Requirer
		if req == "" {
			req = "."
		}
		target := e.Path + "@" + e.Version.String()
		if ownedModules[e.Path] {
			target = e.Path
		}
		line := req + " " + target
		if _, dup := seen[line]; !dup {
			seen[line] = struct{}{}
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	return lines
}

// WhyChain computes the shortest lexically least requirement chain from any root
// in `roots` to `targetPath` across `edges` (`REQ-mod-minimal-deps`), returning `nil` if unreachable.
func WhyChain(roots []string, edges []Edge, targetPath string) []string {
	adj := make(map[string][]Edge)
	for _, e := range edges {
		adj[e.Requirer] = append(adj[e.Requirer], e)
	}
	for k := range adj {
		slices.SortFunc(adj[k], func(a, b Edge) int {
			if c := strings.Compare(a.Path, b.Path); c != 0 {
				return c
			}
			return Compare(a.Version, b.Version)
		})
	}

	sortedRoots := slices.Clone(roots)
	slices.Sort(sortedRoots)

	type item struct {
		node  string
		chain []string
	}
	var q []item
	visited := make(map[string]bool)
	for _, r := range sortedRoots {
		label := r
		if label == "" {
			label = "."
		}
		if r != "" && r == targetPath {
			return []string{label}
		}
		visited[r] = true
		q = append(q, item{node: r, chain: []string{label}})
	}

	for head := 0; head < len(q); head++ {
		cur := q[head]
		for _, e := range adj[cur.node] {
			nodeLabel := e.Path + "@" + e.Version.String()
			nextChain := append(slices.Clone(cur.chain), nodeLabel)
			if e.Path == targetPath {
				return nextChain
			}
			if !visited[nodeLabel] {
				visited[nodeLabel] = true
				q = append(q, item{node: nodeLabel, chain: nextChain})
			}
		}
	}
	return nil
}
