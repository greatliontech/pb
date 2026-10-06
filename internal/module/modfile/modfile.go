// Package modfile parses, validates, and canonically emits the module file
// (pb.yaml): distributed identity/dependencies and root-only local replacements.
// Parsing goes through the YAML AST so the
// accepted surface is the schema's, not the parser's: exactly one document,
// no merge keys, deps present only as a non-empty mapping. Emission is
// hand-rolled because the byte form is contractual (REQ-modfile-emission)
// and must not drift with a marshaller. Validated module paths and versions
// are plain-scalar-safe, so the emitter never needs quoting.
package modfile

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/greatliontech/pb/internal/module/version"

	"github.com/greatliontech/pb/internal/contractfile"
	"github.com/greatliontech/pb/internal/module"
)

// ErrInvalid is wrapped by every module-file rejection other than an
// identity mismatch.
var ErrInvalid = errors.New("invalid module file")

// ErrIdentityMismatch is wrapped when a module file's declared path differs
// from the path the module is required and fetched under
// (REQ-modfile-identity).
var ErrIdentityMismatch = errors.New("module identity mismatch")

// File is a parsed module declaration: published identity/requirements and
// local directory replacements that active main modules contribute.
type File struct {
	Module string
	Deps   map[string]string
	// Replace maps module paths to relative or absolute source directories. Only
	// active main modules give these directives authority; dependencies do not.
	Replace map[string]string
}

// FromFileSet derives the module facts of a module root's file set, keyed
// by root-relative path. A module file at the root declares the module —
// parsed and identity-checked against the path the module is required
// under — and its absence synthesizes one (REQ-resolve-synthesis):
// identity is the required path and no dependencies are declared. Only
// the root module file decides; a module file deeper in the tree belongs
// to a nested module, whose exclusion is the archive contract's concern.
func FromFileSet(required string, files map[string][]byte) (*File, error) {
	if err := module.ValidatePath(required); err != nil {
		return nil, err
	}
	data, ok := files[module.ModuleFileName]
	if !ok {
		return &File{Module: required}, nil
	}
	f, err := Parse(data)
	if err != nil {
		return nil, err
	}
	if err := CheckIdentity(f, required); err != nil {
		return nil, err
	}
	return f, nil
}

type rawFile struct {
	Module  string            `yaml:"module"`
	Deps    map[string]string `yaml:"deps"`
	Replace map[string]string `yaml:"replace"`
}

// Parse decodes and validates module-file bytes (REQ-modfile-schema):
// exactly one YAML document whose top level is a mapping with exactly the
// keys module and optional nonempty deps/replace maps; no merge keys
// (their expansion differs between YAML 1.1 and 1.2 parsers, and a
// content-addressed contract file must read identically everywhere). The
// module value is a valid module path, every dependency key a valid module
// path, and every dependency value a valid version (REQ-modfile-versions).
func Parse(data []byte) (*File, error) {
	mapping, err := contractfile.Doc(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if mapping == nil {
		return nil, fmt.Errorf("%w: missing module key", ErrInvalid)
	}
	if err := checkMappingShape(mapping); err != nil {
		return nil, err
	}
	var raw rawFile
	if err := yaml.NodeToValue(mapping, &raw, yaml.Strict()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	f := &File{Module: raw.Module, Deps: raw.Deps, Replace: raw.Replace}
	if err := validate(f); err != nil {
		return nil, err
	}
	return f, nil
}

// checkMappingShape enforces the schema at the AST level: keys are exactly
// module (+ deps/replace), and each optional value is a non-empty mapping (a
// null or empty value is "present without dependencies", which the schema
// excludes). The values themselves are the strict decode's to read.
func checkMappingShape(mapping *ast.MappingNode) error {
	return contractfile.Mapping(mapping, "", ErrInvalid,
		contractfile.Field{Name: "module"},
		contractfile.Field{Name: "deps", Read: func(n ast.Node) error {
			// Null, sequence, and scalar values all fail the mapping
			// assertion; an empty mapping decodes to a non-nil empty map
			// that validate rejects with the same message.
			if _, ok := n.(*ast.MappingNode); !ok {
				return fmt.Errorf("%w: deps must be a non-empty mapping", ErrInvalid)
			}
			return nil
		}},
		contractfile.Field{Name: "replace", Read: func(n ast.Node) error {
			if _, ok := n.(*ast.MappingNode); !ok {
				return fmt.Errorf("%w: replace must be a non-empty mapping", ErrInvalid)
			}
			return nil
		}},
	)
}

// validate checks a File's content against the schema; Parse accepts and
// Encode emits exactly the files that pass it.
func validate(f *File) error {
	if f.Module == "" {
		return fmt.Errorf("%w: missing module key", ErrInvalid)
	}
	if err := module.ValidatePath(f.Module); err != nil {
		return fmt.Errorf("%w: module: %v", ErrInvalid, err)
	}
	if f.Deps != nil && len(f.Deps) == 0 {
		return fmt.Errorf("%w: deps must be a non-empty mapping", ErrInvalid)
	}
	for p, v := range f.Deps {
		if err := module.ValidatePath(p); err != nil {
			return fmt.Errorf("%w: dep: %v", ErrInvalid, err)
		}
		if err := checkVersion(v); err != nil {
			return fmt.Errorf("%w: dep %q: %v", ErrInvalid, p, err)
		}
	}
	if f.Replace != nil && len(f.Replace) == 0 {
		return fmt.Errorf("%w: replace must be a non-empty mapping", ErrInvalid)
	}
	for _, p := range slices.Sorted(maps.Keys(f.Replace)) {
		dir := f.Replace[p]
		if err := module.ValidatePath(p); err != nil {
			return fmt.Errorf("%w: replace: %v", ErrInvalid, err)
		}
		if strings.ContainsAny(dir, "\\\r\n\x00") || !(IsAbsoluteDirectory(dir) || dir == "." || dir == ".." || strings.HasPrefix(dir, "./") || strings.HasPrefix(dir, "../")) {
			return fmt.Errorf("%w: replace %q: %q is not an absolute or explicit relative directory", ErrInvalid, p, dir)
		}
	}
	return nil
}

// IsAbsoluteDirectory recognizes portable slash-spelled absolute selectors,
// including Windows drive paths even when a manifest is read on another OS.
// Applying a selector still requires that it is absolute on the active host.
func IsAbsoluteDirectory(s string) bool {
	return strings.HasPrefix(s, "/") || len(s) >= 3 && s[1] == ':' && s[2] == '/' && (s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z')
}

// checkVersion enforces REQ-modfile-versions: a full v-prefixed semver
// version, optionally with a prerelease (which covers pseudo-versions), and
// no build metadata. Version grammar has one home, internal/module/version.
func checkVersion(v string) error {
	if _, err := version.Parse(v); err != nil {
		return fmt.Errorf("version %q is not a canonical vX.Y.Z[-prerelease] version", v)
	}
	return nil
}

// Encode renders the file canonically (REQ-modfile-emission): UTF-8, LF,
// two-space indent, module first, then deps and replace sorted by key.
// The file is validated first — Encode never emits what Parse rejects.
func Encode(f *File) ([]byte, error) {
	if err := validate(f); err != nil {
		return nil, err
	}
	return contractfile.Emit(func(w *contractfile.Writer) {
		w.Scalar("module", f.Module)
		if len(f.Deps) > 0 {
			w.Mapping("deps", func() {
				for _, p := range slices.Sorted(maps.Keys(f.Deps)) {
					w.Scalar(p, f.Deps[p])
				}
			})
		}
		if len(f.Replace) > 0 {
			w.Mapping("replace", func() {
				for _, p := range slices.Sorted(maps.Keys(f.Replace)) {
					w.Scalar(p, f.Replace[p])
				}
			})
		}
	}, Parse, f, func(a, b *File) bool {
		return a.Module == b.Module && maps.Equal(a.Deps, b.Deps) && maps.Equal(a.Replace, b.Replace)
	}, ErrInvalid)
}

// CheckIdentity enforces REQ-modfile-identity: the declared module path
// must equal the path the module is required and fetched under.
func CheckIdentity(f *File, required string) error {
	if f.Module != required {
		return fmt.Errorf("%w: file declares %q, required as %q", ErrIdentityMismatch, f.Module, required)
	}
	return nil
}
