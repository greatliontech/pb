// Package schema implements pb's unified source graph, embedded well-known
// type authority, closure-only protoc-go compilation, isolated descriptor
// and extension registries, deterministic FileDescriptorSet builds, atomic
// .proto exports, dynamic payload conversion, and owned file listing
// (docs/specs/schema.md).
package schema

import (
	"fmt"
	"maps"
	"sync"

	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/wkt"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// WellKnownPaths returns the sorted 20 standard `google/protobuf/*.proto`
// import paths resolved exclusively from `pb`'s embedded toolchain bundle (`REQ-schema-wkt-authority`).
func WellKnownPaths() []string {
	return wkt.Paths()
}

// IsWellKnownImport reports whether `importPath` is one of the 20 embedded
// `google/protobuf/*.proto` well-known type sources (`REQ-schema-wkt-authority`).
func IsWellKnownImport(importPath string) bool {
	return wkt.Contains(importPath)
}

func wellKnownBytes(importPath string) ([]byte, bool) {
	if !wkt.Contains(importPath) {
		return nil, false
	}
	raw, err := wkt.Resolver().Open(importPath)
	if err != nil {
		return nil, false
	}
	return raw, true
}

// WellKnownSet returns a fresh map of all 20 embedded `google/protobuf/*.proto`
// import paths to their `.proto` source bytes.
func WellKnownSet() (map[string][]byte, error) {
	paths := wkt.Paths()
	res := wkt.Resolver()
	out := make(map[string][]byte, len(paths))
	for _, p := range paths {
		raw, err := res.Open(p)
		if err != nil {
			return nil, fmt.Errorf("embedded well-known imports: reading %s: %w", p, err)
		}
		out[p] = raw
	}
	return out, nil
}

var compileEmbeddedWKTOnce = sync.OnceValues(func() (map[string]protoreflect.FileDescriptor, error) {
	paths := wkt.Paths()
	res, err := compile.Compile(paths, compile.Options{
		IncludeStandardImports: true,
		IncludeImports:         true,
		IncludeSourceInfo:      true,
		RetainSourceOptions:    true,
	})
	if err != nil {
		return nil, fmt.Errorf("compiling embedded well-known imports: %w", err)
	}
	out := make(map[string]protoreflect.FileDescriptor, len(paths))
	for _, cf := range res.Files() {
		if df := cf.Descriptor(); df != nil {
			out[cf.Path()] = df
		}
	}
	return out, nil
})

// CompileEmbeddedWellKnownFiles returns a fresh map of all 20 standard embedded
// `google/protobuf/*.proto` `FileDescriptor`s with full `SourceCodeInfo` and
// `RETENTION_SOURCE` options (`REQ-schema-wkt-authority`, `REQ-schema-registry-isolation`).
func CompileEmbeddedWellKnownFiles() (map[string]protoreflect.FileDescriptor, error) {
	cached, err := compileEmbeddedWKTOnce()
	if err != nil {
		return nil, err
	}
	return maps.Clone(cached), nil
}
