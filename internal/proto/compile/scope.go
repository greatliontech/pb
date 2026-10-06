package compile

import (
	"context"

	"github.com/greatliontech/pb/internal/proto/importcheck"
	"github.com/greatliontech/pb/internal/proto/modfiles"
)

// sourceFailure retains the source identity for a parse failure. The CLI labels
// it by module; the editor can reparse the same source to collect all positions.
type sourceFailure struct {
	module int
	file   string
	err    error
}

// EntryFiles lists the build's own source files in module order and each
// module's sorted source order, without parsing their contents.
func EntryFiles(mods []modfiles.Module) []string {
	var files []string
	for _, m := range mods {
		if m.Local {
			files = append(files, m.Protos()...)
		}
	}
	return files
}

// scanScope reads imports only in the entries' reachable source closure. Tidy's
// whole-module import view is deliberately separate: it reconciles declarations,
// not a single consuming schema. Missing imports remain in the referring view so
// the shared satisfaction checker can report every reached missing edge.
func scanScope(ctx context.Context, mods []modfiles.Module, entries []string) ([]importcheck.Module, []sourceFailure, error) {
	views := make([]importcheck.Module, len(mods))
	providers := map[string][]int{}
	for i, m := range mods {
		views[i] = importcheck.Module{Path: m.Path, Label: m.Label(), Files: map[string][]string{}}
		for _, p := range m.Protos() {
			providers[p] = append(providers[p], i)
		}
	}
	queue := append([]string(nil), entries...)
	seen := map[string]bool{}
	var failures []sourceFailure
	for next := 0; next < len(queue); next++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		p := queue[next]
		if seen[p] || modfiles.WellKnown(p) {
			continue
		}
		seen[p] = true
		// Do not choose between duplicate providers. Every reached candidate is
		// inspected and the ordinary provider-index check rejects the ambiguity.
		for _, i := range providers[p] {
			imports, err := importcheck.Imports(p, mods[i].Files[p])
			if err != nil {
				failures = append(failures, sourceFailure{module: i, file: p, err: err})
			}
			views[i].Files[p] = imports
			queue = append(queue, imports...)
		}
	}
	return views, failures, nil
}
