package format

import (
	"fmt"
	"path/filepath"

	"github.com/greatliontech/pb/internal/config"
)

// fileKind classifies a file supported by `pb fmt`.
type fileKind uint8

const (
	kindUnsupported fileKind = iota
	kindProto
	kindManifest // pb.yaml
	kindWork     // pb.work
	kindRuleFile // *.rules.yaml
)

// classifyFile identifies whether `name` is a `.proto`, `pb.yaml`, `pb.work`, or `*.rules.yaml` file.
func classifyFile(name string) fileKind {
	base := filepath.Base(filepath.ToSlash(name))
	switch {
	case base == config.ManifestFileName:
		return kindManifest
	case base == config.WorkFileName:
		return kindWork
	case config.IsRuleFileName(base):
		return kindRuleFile
	case config.IsProtoFileName(base):
		return kindProto
	default:
		return kindUnsupported
	}
}

// IsSupportedFile reports whether `name` is formatted by `pb fmt`.
func IsSupportedFile(name string) bool {
	return classifyFile(name) != kindUnsupported
}

// FormatFile formats a `.proto`, `pb.yaml`, `pb.work`, or `*.rules.yaml` source buffer
// into its zero-configuration canonical comment-preserving form (`REQ-fmt-verb`).
func FormatFile(name string, src []byte) ([]byte, error) {
	switch classifyFile(name) {
	case kindProto:
		return Format(name, src)
	case kindManifest:
		out, err := config.FormatManifestSource(src)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
		}
		return out, nil
	case kindWork:
		out, err := config.FormatWorkSource(src)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
		}
		return out, nil
	case kindRuleFile:
		out, err := config.FormatRuleFileSource(src)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrParse, name, err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: %s: unsupported file type (expected .proto, pb.yaml, pb.work, or *.rules.yaml)", ErrParse, name)
	}
}
