// Package schema implements pb's unified source graph, embedded well-known
// type authority, closure-only protocompile compilation, isolated descriptor
// and extension registries, deterministic FileDescriptorSet builds, atomic
// .proto exports, dynamic payload conversion, and owned file listing
// (docs/specs/schema.md).
package schema

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"

	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/wellknownimports"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// The exact 14 standard protoc google/protobuf/*.proto well-known type sources
// (`REQ-schema-wkt-authority`). External language feature files such as
// `google/protobuf/go_features.proto` are deliberately excluded and resolve
// through explicit module `deps` or `-I` roots like any other import.
var standardWellKnownPathList = []string{
	"google/protobuf/any.proto",
	"google/protobuf/api.proto",
	"google/protobuf/compiler/plugin.proto",
	"google/protobuf/cpp_features.proto",
	"google/protobuf/descriptor.proto",
	"google/protobuf/duration.proto",
	"google/protobuf/empty.proto",
	"google/protobuf/field_mask.proto",
	"google/protobuf/java_features.proto",
	"google/protobuf/source_context.proto",
	"google/protobuf/struct.proto",
	"google/protobuf/timestamp.proto",
	"google/protobuf/type.proto",
	"google/protobuf/wrappers.proto",
}

// WellKnownPaths returns the sorted 14 standard `google/protobuf/*.proto`
// import paths resolved exclusively from `pb`'s embedded toolchain bundle (`REQ-schema-wkt-authority`).
func WellKnownPaths() []string {
	return slices.Clone(standardWellKnownPathList)
}

// IsWellKnownImport reports whether `importPath` is one of the 14 embedded
// `google/protobuf/*.proto` well-known type sources (`REQ-schema-wkt-authority`).
func IsWellKnownImport(importPath string) bool {
	_, found := slices.BinarySearch(standardWellKnownPathList, importPath)
	return found
}

func embeddedWKTProbe() protocompile.Resolver {
	return wellknownimports.WithStandardImports(
		protocompile.ResolverFunc(func(string) (protocompile.SearchResult, error) {
			return protocompile.SearchResult{}, protoregistry.NotFound
		}),
	)
}

func readEmbeddedWKTs() (map[string][]byte, error) {
	probe := embeddedWKTProbe()
	discovered := make(map[string][]byte, len(standardWellKnownPathList))
	var walk func(dir string) error
	walk = func(dir string) error {
		res, err := probe.FindFileByPath(dir)
		if err != nil {
			return fmt.Errorf("embedded well-known imports: %s: %w", dir, err)
		}
		d, ok := res.Source.(fs.ReadDirFile)
		if !ok {
			if c, ok := res.Source.(io.Closer); ok {
				_ = c.Close()
			}
			return fmt.Errorf("embedded well-known imports: %s is not a directory", dir)
		}
		entries, err := d.ReadDir(-1)
		_ = d.Close()
		if err != nil {
			return fmt.Errorf("embedded well-known imports: reading %s: %w", dir, err)
		}
		for _, e := range entries {
			p := path.Join(dir, e.Name())
			if e.IsDir() {
				if err := walk(p); err != nil {
					return err
				}
				continue
			}
			if path.Ext(p) != ".proto" {
				continue
			}
			fres, err := probe.FindFileByPath(p)
			if err != nil {
				return fmt.Errorf("embedded well-known imports: opening %s: %w", p, err)
			}
			raw, rErr := io.ReadAll(fres.Source)
			if c, ok := fres.Source.(io.Closer); ok {
				_ = c.Close()
			}
			if rErr != nil {
				return fmt.Errorf("embedded well-known imports: reading %s: %w", p, rErr)
			}
			discovered[p] = raw
		}
		return nil
	}
	if err := walk("google"); err != nil {
		return nil, err
	}

	gotPaths := slices.Sorted(maps.Keys(discovered))
	if !slices.Equal(gotPaths, standardWellKnownPathList) {
		return nil, fmt.Errorf("embedded well-known set %v does not match canonical 14-file set %v", gotPaths, standardWellKnownPathList)
	}
	return discovered, nil
}

// WellKnownBytes returns a fresh copy of the embedded `.proto` source for one
// of the 14 standard well-known imports, or `(nil, false)` otherwise.
func WellKnownBytes(importPath string) ([]byte, bool) {
	if !IsWellKnownImport(importPath) {
		return nil, false
	}
	res, err := embeddedWKTProbe().FindFileByPath(importPath)
	if err != nil {
		return nil, false
	}
	raw, rErr := io.ReadAll(res.Source)
	if c, ok := res.Source.(io.Closer); ok {
		_ = c.Close()
	}
	if rErr != nil {
		return nil, false
	}
	return raw, true
}

// WellKnownSet returns a fresh map of all 14 embedded `google/protobuf/*.proto`
// import paths to their `.proto` source bytes.
func WellKnownSet() (map[string][]byte, error) {
	return readEmbeddedWKTs()
}

// embeddedFirstResolver serves the 14 standard WKTs exclusively from `pb`'s
// embedded bundle FIRST, consulting `fallback` only for non-WKT paths (`REQ-schema-wkt-authority`).
type embeddedFirstResolver struct {
	wkt      map[string][]byte
	fallback protocompile.Resolver
}

func newEmbeddedFirstResolver(fallback protocompile.Resolver) (*embeddedFirstResolver, error) {
	wkt, err := readEmbeddedWKTs()
	if err != nil {
		return nil, err
	}
	return &embeddedFirstResolver{wkt: wkt, fallback: fallback}, nil
}

func (r *embeddedFirstResolver) FindFileByPath(p string) (protocompile.SearchResult, error) {
	if IsWellKnownImport(p) {
		raw, ok := r.wkt[p]
		if !ok {
			return protocompile.SearchResult{}, protoregistry.NotFound
		}
		return protocompile.SearchResult{Source: bytes.NewReader(raw)}, nil
	}
	if r.fallback == nil {
		return protocompile.SearchResult{}, protoregistry.NotFound
	}
	return r.fallback.FindFileByPath(p)
}

// CompileEmbeddedWellKnownFiles compiles and returns a fresh map of all 14
// standard embedded `google/protobuf/*.proto` `FileDescriptor`s with full
// `SourceCodeInfo` and `RETENTION_SOURCE` options (`REQ-schema-wkt-authority`,
// `REQ-schema-registry-isolation`).
func CompileEmbeddedWellKnownFiles() (map[string]protoreflect.FileDescriptor, error) {
	return compileEmbeddedWKTs(standardWellKnownPathList)
}

// compileEmbeddedWKTs compiles the requested embedded WKT closure in isolation without
// consulting `protoregistry.GlobalFiles` or `protoregistry.GlobalTypes` (`REQ-schema-registry-isolation`).
func compileEmbeddedWKTs(paths []string) (map[string]protoreflect.FileDescriptor, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	res, err := newEmbeddedFirstResolver(nil)
	if err != nil {
		return nil, err
	}
	comp := protocompile.Compiler{
		Resolver:       res,
		SourceInfoMode: protocompile.SourceInfoStandard,
	}
	linked, err := comp.Compile(context.Background(), paths...)
	if err != nil {
		return nil, fmt.Errorf("compiling embedded well-known imports: %w", err)
	}
	out := make(map[string]protoreflect.FileDescriptor, len(linked))
	var collect func(protoreflect.FileDescriptor)
	collect = func(fd protoreflect.FileDescriptor) {
		if _, ok := out[fd.Path()]; ok {
			return
		}
		imps := fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			collect(imps.Get(i).FileDescriptor)
		}
		out[fd.Path()] = fd
	}
	for _, fd := range linked {
		collect(fd)
	}
	return out, nil
}
