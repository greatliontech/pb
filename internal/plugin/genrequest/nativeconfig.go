package genrequest

import (
	"fmt"
	"maps"
	slashpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/greatliontech/pb/internal/contractfile"
	"github.com/greatliontech/pb/internal/module"
	"github.com/greatliontech/pb/internal/module/modfile"
	"github.com/greatliontech/pb/internal/module/version"
)

// decodeNativeManifest reads the source contract only. Separate authoring files
// are ordinary captured bytes, never configuration activated by source selection.
func decodeNativeManifest(data []byte, directory string) (*ModuleManifest, error) {
	f, err := modfile.Parse(data)
	if err != nil {
		return nil, err
	}
	m := &ModuleManifest{Path: f.Module, Dependencies: f.Deps, Replacements: map[string]ModuleReplacement{}}
	for _, name := range slices.Sorted(maps.Keys(f.Replace)) {
		path := f.Replace[name]
		anchored, err := anchorNativeDirectory(directory, path)
		if err != nil {
			return nil, err
		}
		m.Replacements[name] = ModuleReplacement{Directory: anchored}
	}
	return m, nil
}

// Anchoring does not open replacement targets: unavailable unused and overridden
// declarations are valid. Root aliases are resolved only when content is selected.
func anchorNativeDirectory(base, path string) (string, error) {
	if path == "" || strings.ContainsAny(path, "\\\r\n\x00") {
		return "", fmt.Errorf("invalid directory %q", path)
	}
	if strings.HasPrefix(path, "//") {
		// UNC's server/share is a volume, not two ordinary path components.
		// Clean only its tail so '..' can never replace either component.
		parts := strings.SplitN(path[2:], "/", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" || parts[0] == "." || parts[0] == ".." || parts[0] == "?" || parts[1] == "." || parts[1] == ".." {
			return "", fmt.Errorf("invalid UNC directory %q: requires server/share", path)
		}
		normalized := "//" + parts[0] + "/" + parts[1]
		if len(parts) == 3 {
			tail := slashpath.Clean("/" + parts[2])
			if tail != "/" {
				normalized += tail
			}
		}
		return filepath.FromSlash(normalized), nil
	}
	if modfile.IsAbsoluteDirectory(path) && !filepath.IsAbs(path) {
		// Preserve portable absolute declarations until their effective content
		// is reached. Do not turn a foreign volume into a relative local path.
		if len(path) >= 3 && path[1] == ':' {
			return path[:2] + slashpath.Clean(path[2:]), nil
		}
		return slashpath.Clean(path), nil
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, filepath.FromSlash(path))
	}
	return filepath.Clean(path), nil
}

// Native absoluteness alone is insufficient on Unix: //server/share is
// syntactically absolute there, but cleaning it would consume a different volume.
func nativeAbsoluteDirectory(path string) bool {
	return filepath.IsAbs(path) && (runtime.GOOS == "windows" || !strings.HasPrefix(path, "//"))
}

func decodeNativeWorkspace(data []byte, base string) ([]string, map[string]ModuleReplacement, error) {
	m, err := contractfile.Doc(data)
	if err != nil {
		return nil, nil, err
	}
	invalid := fmt.Errorf("invalid workspace file")
	var members []string
	replacements := map[string]ModuleReplacement{}
	err = contractfile.Mapping(m, "workspace", invalid,
		contractfile.Field{Name: "use", Required: true, Read: func(n ast.Node) error {
			return contractfile.Sequence(n, "use", invalid, func(_ int, n ast.Node) error {
				path, ok := contractfile.String(n)
				if !ok {
					return fmt.Errorf("workspace member must be a directory string")
				}
				path, err := anchorNativeDirectory(base, path)
				if err == nil {
					members = append(members, path)
				}
				return err
			})
		}},
		contractfile.Field{Name: "replace", Read: func(n ast.Node) error {
			mapping, ok := n.(*ast.MappingNode)
			if !ok || len(mapping.Values) == 0 {
				return fmt.Errorf("replace must be a nonempty mapping")
			}
			for _, kv := range mapping.Values {
				name := contractfile.Key(kv.Key)
				if err := module.ValidatePath(name); err != nil {
					return err
				}
				value, ok := contractfile.String(kv.Value)
				if !ok {
					return fmt.Errorf("replacement %q must be a string", name)
				}
				if modfile.IsAbsoluteDirectory(value) || value == "." || value == ".." || strings.HasPrefix(value, "./") || strings.HasPrefix(value, "../") {
					dir, err := anchorNativeDirectory(base, value)
					if err != nil {
						return err
					}
					replacements[name] = ModuleReplacement{Directory: dir}
				} else {
					path, v, ok := strings.Cut(value, "@")
					if !ok {
						return fmt.Errorf("replacement %q requires an explicit directory or module@version", name)
					}
					if err := module.ValidatePath(path); err != nil {
						return err
					}
					if _, err := version.Parse(v); err != nil {
						return err
					}
					replacements[name] = ModuleReplacement{Path: path, Version: v}
				}
			}
			return nil
		}})
	if err == nil && len(members) == 0 {
		err = fmt.Errorf("workspace requires nonempty use")
	}
	return members, replacements, err
}
