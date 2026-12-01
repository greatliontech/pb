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
	kindManifest      // pb.yaml
	kindWork          // pb.work
	kindRuleFile      // *.rules.yaml
	kindTestSuite     // *.test.yaml
	kindMachineConfig // explicit pb/config.yaml
)

// classifyFile identifies whether `name` is a `.proto`, `pb.yaml`, `pb.work`, `*.rules.yaml`,
// `*.test.yaml`, or explicit `pb/config.yaml` file.
func classifyFile(name string) fileKind {
	base := filepath.Base(filepath.ToSlash(name))
	switch {
	case base == config.ManifestFileName:
		return kindManifest
	case base == config.WorkFileName:
		return kindWork
	case config.IsRuleFileName(base):
		return kindRuleFile
	case config.IsTestFileName(base):
		return kindTestSuite
	case config.IsMachineConfigPath(name):
		return kindMachineConfig
	case config.IsProtoFileName(base):
		return kindProto
	default:
		return kindUnsupported
	}
}

// IsSupportedFile reports whether `name` is formatted by `pb fmt` when targeted explicitly.
func IsSupportedFile(name string) bool {
	return classifyFile(name) != kindUnsupported
}

// IsDirectoryWalkSupportedFile reports whether `name` is formatted when `pb fmt` walks a directory
// (`.proto`, `pb.yaml`, `pb.work`, `*.rules.yaml`, and `*.test.yaml`, excluding `pb/config.yaml`).
func IsDirectoryWalkSupportedFile(name string) bool {
	k := classifyFile(name)
	return k != kindUnsupported && k != kindMachineConfig
}

// FormatFile formats a `.proto`, `pb.yaml`, `pb.work`, `*.rules.yaml`, `*.test.yaml`, or
// `pb/config.yaml` source buffer into its zero-configuration canonical comment-preserving form (`REQ-fmt-verb`).
func FormatFile(name string, src []byte) ([]byte, error) {
	return formatFileClassified(classifyFile(name), name, src)
}

func formatFileClassified(kind fileKind, displayName string, src []byte) ([]byte, error) {
	switch kind {
	case kindProto:
		return Format(displayName, src)
	case kindManifest:
		out, err := config.FormatManifestSource(src)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrParse, displayName, err)
		}
		return out, nil
	case kindWork:
		out, err := config.FormatWorkSource(src)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrParse, displayName, err)
		}
		return out, nil
	case kindRuleFile:
		out, err := config.FormatRuleFileSource(src)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrParse, displayName, err)
		}
		return out, nil
	case kindTestSuite:
		out, err := config.FormatTestSuiteSource(src)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrParse, displayName, err)
		}
		return out, nil
	case kindMachineConfig:
		out, err := config.FormatMachineConfigSource(src)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrParse, displayName, err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: %s: unsupported file type (expected .proto, pb.yaml, pb.work, *.rules.yaml, *.test.yaml, or pb/config.yaml)", ErrParse, displayName)
	}
}
