package schema

import "strings"

type wellKnownImportPrefix struct {
	prefix string // exact path when !isDir, else directory prefix ending in "/"
	isDir  bool
	module string
}

// wellKnownImportPrefixes maps pairwise prefix-free third-party Protobuf import
// prefixes to their canonical `pb` module paths from `REQ-mig-deps`, so
// unsatisfied-import errors can suggest `pb dep get <module>@latest`.
var wellKnownImportPrefixes = []wellKnownImportPrefix{
	{prefix: "buf/validate/", isDir: true, module: "github.com/bufbuild/protovalidate/proto/protovalidate"},
	{prefix: "validate/validate.proto", isDir: false, module: "github.com/bufbuild/protoc-gen-validate"},
	{prefix: "cel/expr/", isDir: true, module: "github.com/google/cel-spec/proto"},
	{prefix: "google/api/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "google/bytestream/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "google/cloud/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "google/geo/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "google/iam/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "google/logging/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "google/longrunning/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "google/rpc/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "google/type/", isDir: true, module: "github.com/googleapis/googleapis"},
	{prefix: "protoc-gen-openapiv2/", isDir: true, module: "github.com/grpc-ecosystem/grpc-gateway"},
	{prefix: "grpc/", isDir: true, module: "github.com/grpc/grpc-proto"},
	{prefix: "opentelemetry/proto/", isDir: true, module: "github.com/open-telemetry/opentelemetry-proto"},
	{prefix: "opencensus/proto/", isDir: true, module: "github.com/census-instrumentation/opencensus-proto/src"},
	{prefix: "io/prometheus/client/", isDir: true, module: "github.com/prometheus/client_model"},
	{prefix: "xds/", isDir: true, module: "github.com/cncf/xds"},
	{prefix: "udpa/", isDir: true, module: "github.com/cncf/xds"},
	{prefix: "envoy/", isDir: true, module: "github.com/envoyproxy/envoy/api"},
}

// SuggestModuleForImport returns the canonical external module path for a
// well-known third-party `.proto` import path, or ("", false) when unrecognized.
func SuggestModuleForImport(importPath string) (string, bool) {
	if importPath == "" || strings.HasPrefix(importPath, "google/protobuf/") {
		return "", false
	}
	for _, entry := range wellKnownImportPrefixes {
		if entry.isDir {
			if strings.HasPrefix(importPath, entry.prefix) {
				return entry.module, true
			}
		} else if importPath == entry.prefix {
			return entry.module, true
		}
	}
	return "", false
}

// WellKnownImportHintModules returns every unique module path referenced by
// `SuggestModuleForImport`.
func WellKnownImportHintModules() []string {
	seen := make(map[string]bool, len(wellKnownImportPrefixes))
	out := make([]string, 0, len(wellKnownImportPrefixes))
	for _, entry := range wellKnownImportPrefixes {
		if !seen[entry.module] {
			seen[entry.module] = true
			out = append(out, entry.module)
		}
	}
	return out
}

// FormatUnsatisfiedImportHint returns an actionable `" (try: pb dep get <module>@latest)"`
// suffix for well-known third-party imports, or `""` when no hint applies.
func FormatUnsatisfiedImportHint(importPath string) string {
	modPath, ok := SuggestModuleForImport(importPath)
	if !ok {
		return ""
	}
	return " (try: pb dep get " + modPath + "@latest)"
}
