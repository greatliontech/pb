package genrequest

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/glob"
	"google.golang.org/protobuf/types/pluginpb"
)

// LocalFileInput binds an explicit local file pattern. Format is empty (filename
// conventions) or binpb. Directory/module selectors and stdin are separate input
// kinds, not implicit fallbacks of this adapter. Patterns use slash separators
// and the glob package's escaping, including on Windows.
type LocalFileInput struct {
	Source string
	Format string
}

// LocalFiles is a captured local-file binding. Its private byte trees cannot be
// changed by callers; Prepare performs no filesystem reads. It may be reused for
// different job selections or prepared concurrently.
type LocalFiles struct {
	contexts  []SourceContext
	inputs    []SourceInput
	artifacts []Artifact
}

// Prepare compiles selected jobs against this captured binding using the same
// contextual collision, closure and all-jobs validation rules as PrepareSources.
func (b *LocalFiles) Prepare(ctx context.Context, jobs map[string]SourceJob, selected []string) (map[string]*pluginpb.CodeGeneratorRequest, error) {
	return PrepareSources(ctx, b.contexts, b.inputs, b.artifacts, jobs, selected)
}

// CaptureLocalFiles reads local files relative to an explicit invocation CWD.
// Includes are ordered literal directory roots; omission selects CWD, never the
// input's parent. Explicit roots replace that default. Source patterns select
// files, not directories. No module discovery, remote acquisition, acceptance or
// ambient filesystem import lookup occurs. Selected roots may themselves be
// symlinks; discovered links within them do not supply source content. Captured
// bytes are retained, but only selected jobs' required closures are parsed by Prepare.
// Explicit source filenames must name ordinary members of the selected roots;
// explicit descriptor artifacts use their separate file-selection semantics.
// Capture is not an atomic multi-file filesystem transaction: once captured,
// ordinary edits neither refresh nor invalidate the binding.
func CaptureLocalFiles(ctx context.Context, cwd string, inputs []LocalFileInput, includes []string) (*LocalFiles, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(cwd) {
		return nil, fmt.Errorf("local files: invocation CWD must be absolute")
	}
	if len(inputs) == 0 {
		return nil, fmt.Errorf("local files: no inputs")
	}
	b := new(LocalFiles)
	var sources []string
	seenArtifacts := map[string]bool{}
	for _, input := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if input.Source == "" || input.Source == "-" || publishedLocator(input.Source) {
			return nil, fmt.Errorf("local input %q: expected a local file pattern", input.Source)
		}
		if input.Format != "" && input.Format != "binpb" {
			return nil, fmt.Errorf("local input %q: unsupported format %q", input.Source, input.Format)
		}
		files, err := localMatches(ctx, cwd, input.Source, includes)
		if err != nil {
			return nil, fmt.Errorf("local input %q: %w", input.Source, err)
		}
		for _, matched := range files {
			name := matched.path
			switch {
			case input.Format == "binpb" || strings.HasSuffix(name, ".binpb"):
				identity, err := filepath.EvalSymlinks(name)
				if err != nil {
					return nil, fmt.Errorf("descriptor %q: %w", name, err)
				}
				if seenArtifacts[identity] {
					continue
				}
				file, err := openLocalRead(nil, name)
				if err != nil {
					return nil, fmt.Errorf("descriptor %q: %w", name, err)
				}
				data, err := readMemberFile(file, matched.info)
				if err != nil {
					return nil, fmt.Errorf("descriptor %q: %w", name, err)
				}
				seenArtifacts[identity] = true
				b.artifacts = append(b.artifacts, Artifact{Identity: identity, Data: data})
			case strings.HasSuffix(name, ".proto"):
				sources = append(sources, name)
			default:
				return nil, fmt.Errorf("local input %q: unsupported file %q", input.Source, name)
			}
		}
	}
	if len(sources) == 0 {
		if len(includes) != 0 {
			return nil, fmt.Errorf("include roots require loose source inputs")
		}
		return b, nil
	}
	if len(includes) == 0 {
		includes = []string{cwd}
	}
	c := SourceContext{Identity: "local-files", OrderedRoots: true}
	var roots []localSourceRoot
	for _, include := range includes {
		if include == "" {
			return nil, fmt.Errorf("empty include root")
		}
		anchor := include
		if !filepath.IsAbs(anchor) {
			anchor = filepath.Join(cwd, anchor)
		}
		anchor = filepath.Clean(anchor)
		identity, err := filepath.EvalSymlinks(anchor)
		if err != nil {
			return nil, fmt.Errorf("include root %q: %w", include, err)
		}
		roots = append(roots, localSourceRoot{anchor, identity})
		if slices.ContainsFunc(c.Roots, func(r SourceRoot) bool { return r.Identity == identity }) {
			continue
		}
		root, err := os.OpenRoot(identity)
		if err != nil {
			return nil, fmt.Errorf("include root %q: %w", include, err)
		}
		captured := SourceRoot{Identity: identity}
		// Import names have no suffix restriction. Capture bytes independently
		// of starting-file classification; parsing remains job-closure scoped.
		err = walkLocal(ctx, root, ".", func(string) bool { return true }, func(string) bool { return true }, func(parent *os.Root, name, path string, info fs.FileInfo) error {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("source %q is not a regular file", path)
			}
			file, err := openLocalRead(parent, name)
			if err != nil {
				return err
			}
			data, err := readMemberFile(file, info)
			if err != nil {
				return err
			}
			captured.Files = append(captured.Files, SourceFile{Path: path, Data: data})
			return nil
		})
		closeErr := root.Close()
		if err != nil {
			return nil, fmt.Errorf("include root %q: %w", include, err)
		}
		if closeErr != nil {
			return nil, closeErr
		}
		c.Roots = append(c.Roots, captured)
	}
	starts := SourceInput{Context: c.Identity}
	for _, name := range sources {
		_, logical, found, err := selectLocalRoot(roots, name, func(candidate localSourceRoot, logical string) (bool, error) {
			for _, root := range c.Roots {
				if root.Identity == candidate.identity {
					return slices.ContainsFunc(root.Files, func(file SourceFile) bool { return file.Path == logical }), nil
				}
			}
			return false, nil
		})
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("source input %q is not an ordinary member of the selected include roots; linked files or directories do not supply source content; select an ordinary source through an explicit include root", name)
		}
		starts.Paths = append(starts.Paths, logical)
	}
	slices.Sort(starts.Paths)
	starts.Paths = slices.Compact(starts.Paths)
	b.contexts = []SourceContext{c}
	b.inputs = []SourceInput{starts}
	return b, nil
}

// publishedLocator classifies syntax, never existence. Drive-qualified paths
// remain local even on a host that cannot open that drive.
func publishedLocator(s string) bool {
	if filepath.IsAbs(s) || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, `\`) {
		return false
	}
	if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
		return false
	}
	return strings.Contains(s, ":")
}

type localMatch struct {
	path string
	info fs.FileInfo
}

// localMatches peels only the literal directory prefix. It does not clean glob
// syntax or use filepath.Glob, whose escape and recursive semantics differ.
func localMatches(ctx context.Context, cwd, text string, includes []string) ([]localMatch, error) {
	if _, err := glob.Compile(text); err != nil {
		return nil, err
	}
	var literal strings.Builder
	lastSlash, literalSlash := -1, 0
	meta := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch == '\\' {
			i++
			ch = text[i] // Compile validated the escape.
		} else if strings.ContainsRune("*?[{", rune(ch)) {
			meta = true
			break
		}
		literal.WriteByte(ch)
		if ch == '/' {
			lastSlash, literalSlash = i, literal.Len()
		}
	}
	if !meta {
		name := filepath.FromSlash(literal.String())
		if !filepath.IsAbs(name) {
			name = filepath.Join(cwd, name)
		}
		info, err := os.Stat(name)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%q is not a file; directory inputs require module/workspace binding", name)
		}
		return []localMatch{{filepath.Clean(name), info}}, nil
	}
	anchor, pattern := cwd, text
	if lastSlash >= 0 {
		anchor = filepath.FromSlash(literal.String()[:literalSlash])
		if !filepath.IsAbs(anchor) {
			anchor = filepath.Join(cwd, anchor)
		}
		pattern = text[lastSlash+1:]
	}
	p, err := glob.Compile(pattern)
	if err != nil {
		return nil, err
	}
	descendants, err := directoryPatterns(pattern)
	if err != nil {
		return nil, err
	}
	// A literal matcher prefix is an optimization, not a new authority. Select
	// the first root with ordinary directory membership, not merely containment.
	boundary, start := anchor, "."
	includeNames := includes
	if len(includeNames) == 0 {
		includeNames = []string{cwd}
	}
	var roots []localSourceRoot
	for _, include := range includeNames {
		if !filepath.IsAbs(include) {
			include = filepath.Join(cwd, include)
		}
		identity, err := filepath.EvalSymlinks(include)
		if err != nil {
			return nil, err
		}
		roots = append(roots, localSourceRoot{include, identity})
	}
	enclosed := false
	selectedRoot, logical, found, err := selectLocalRoot(roots, anchor, func(root localSourceRoot, path string) (bool, error) {
		enclosed = true
		return ordinaryDirectory(root, path)
	})
	if err != nil {
		return nil, err
	}
	if !found && enclosed {
		return nil, fmt.Errorf("pattern selects no files through ordinary include-root members")
	}
	if found {
		boundary, start = selectedRoot.anchor, logical
	}
	root, err := os.OpenRoot(boundary)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var matches []localMatch
	matchPath := func(path string) string {
		if start == "." {
			return path
		}
		return strings.TrimPrefix(path, start+"/")
	}
	err = walkLocal(ctx, root, start, func(path string) bool {
		return path == start || descendants(matchPath(path))
	}, func(path string) bool { return p.Match(matchPath(path)) }, func(_ *os.Root, _, path string, info fs.FileInfo) error {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%q is not a regular file", path)
		}
		matches = append(matches, localMatch{filepath.Join(boundary, filepath.FromSlash(path)), info})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("pattern selects no files")
	}
	slices.SortFunc(matches, func(a, b localMatch) int { return strings.Compare(a.path, b.path) })
	return matches, nil
}

// walkLocal enumerates ordinary members, opening one directory component at a
// time. A discovered link never adds content. Opened directory identities must
// agree with the nonfollowing membership observation before enumeration starts.
func walkLocal(ctx context.Context, root *os.Root, start string, descend, selectFile func(string) bool, visit func(*os.Root, string, string, fs.FileInfo) error) error {
	current := root
	if start != "." {
		for _, component := range strings.Split(start, "/") {
			info, err := current.Lstat(component)
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			next, err := openMemberDirectory(current, component, info)
			if err != nil {
				return err
			}
			defer next.Close()
			current = next
		}
	}
	var walk func(*os.Root, string) error
	walk = func(dir *os.Root, path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := fs.ReadDir(dir.FS(), ".")
		if err != nil {
			return err
		}
		for _, entry := range entries {
			child := entry.Name()
			if path != "." {
				child = path + "/" + child
			}
			// Skip impossible paths before stat: even resolving an unrelated
			// dangling link or cycle would broaden the pattern's read scope.
			if !selectFile(child) && !descend(child) {
				continue
			}
			info, err := dir.Lstat(entry.Name())
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if info.IsDir() {
				if !descend(child) {
					continue
				}
				nested, err := openMemberDirectory(dir, entry.Name(), info)
				if err != nil {
					return err
				}
				err = walk(nested, child)
				closeErr := nested.Close()
				if err != nil {
					return err
				}
				if closeErr != nil {
					return closeErr
				}
			} else if selectFile(child) {
				if err := visit(dir, entry.Name(), child, info); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(current, start)
}

// readMemberFile owns file. Validate the opened identity before reading bytes:
// an entry replaced by a link to a different file cannot add that target's content.
// Ordinary writes to the same file remain subject to the non-atomic capture rule.
func readMemberFile(file *os.File, expected fs.FileInfo) ([]byte, error) {
	defer file.Close()
	actual, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !actual.Mode().IsRegular() || !os.SameFile(expected, actual) {
		return nil, fmt.Errorf("source member %q changed identity before capture", file.Name())
	}
	return io.ReadAll(file)
}

func openMemberDirectory(parent *os.Root, name string, expected fs.FileInfo) (*os.Root, error) {
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := dir.Stat(".")
	if err != nil || !expected.IsDir() || !os.SameFile(expected, actual) {
		_ = dir.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("source directory %q changed identity before capture", name)
	}
	return dir, nil
}
