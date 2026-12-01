// Package format rewrites Protobuf source files (proto2, proto3, and editions
// 2023..2026) and pb YAML contract files (pb.yaml, pb.work, *.rules.yaml,
// *.test.yaml, and machine pb/config.yaml) into their zero-configuration
// canonical form (docs/specs/formatting.md), delegating .proto formatting to
// github.com/greatliontech/protoc-go/format.
package format

import (
	"errors"
	"fmt"

	protofmt "github.com/greatliontech/protoc-go/format"
)

// ErrParse is wrapped by a formatting error when an input file cannot be parsed.
var ErrParse = errors.New("does not parse")

// Format returns the canonical form of a .proto file's source
// (REQ-fmt-verb, REQ-fmt-normalization, REQ-fmt-layout-and-comments),
// naming name in any parse error.
func Format(name string, src []byte) ([]byte, error) {
	out, err := protofmt.FormatWithOptions(src, protofmt.Options{File: name})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrParse, err)
	}
	return out, nil
}
