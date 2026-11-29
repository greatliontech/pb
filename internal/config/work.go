package config

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/goccy/go-yaml/ast"
)

// WorkFile represents a parsed, validated `pb.work` workspace configuration (`REQ-cfg-work-schema`).
type WorkFile struct {
	Use     []string
	Replace map[string]ReplaceTarget
	Trust   *TrustConfig
}

// ParseWork parses and validates `pb.work`.
func ParseWork(data []byte) (*WorkFile, error) {
	doc, err := Doc(data)
	if err != nil {
		return nil, fmt.Errorf("pb.work: %w", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("%w: pb.work: missing required key(s): use", ErrInvalidSchema)
	}
	wf := &WorkFile{}
	err = WalkMapping(doc, "pb.work", nil,
		Field{Name: "use", Required: true, Read: func(n ast.Node) error {
			rawList, err := SingleLineList(n, "pb.work.use", false)
			if err != nil {
				return err
			}
			seen := make(map[string]struct{}, len(rawList))
			for i, raw := range rawList {
				dir, err := ValidateCleanRelDir(raw)
				if err != nil {
					return fmt.Errorf("%w: pb.work.use[%d]: %v", ErrInvalidSchema, i, err)
				}
				if _, dup := seen[dir]; dup {
					return fmt.Errorf("%w: pb.work.use[%d]: duplicate directory %q", ErrInvalidSchema, i, dir)
				}
				seen[dir] = struct{}{}
				wf.Use = append(wf.Use, dir)
			}
			return nil
		}},
		Field{Name: "replace", Read: func(n ast.Node) error {
			rep, err := parseReplaceMap(n, "pb.work.replace")
			if err != nil {
				return err
			}
			wf.Replace = rep
			return nil
		}},
		Field{Name: "trust", Read: func(n ast.Node) error {
			tc, err := parseTrustConfig(n, "pb.work.trust")
			if err != nil {
				return err
			}
			wf.Trust = tc
			return nil
		}},
	)
	if err != nil {
		return nil, err
	}
	return wf, nil
}

// FormatWork emits `pb.work` canonically and verifies round-trip idempotence.
func FormatWork(wf *WorkFile) ([]byte, error) {
	if wf == nil {
		return nil, fmt.Errorf("%w: nil work file", ErrInvalidSchema)
	}
	out := formatWorkRaw(wf)
	reparsed, err := ParseWork(out)
	if err != nil {
		return nil, err
	}
	out2 := formatWorkRaw(reparsed)
	if !reflect.DeepEqual(out, out2) {
		return nil, fmt.Errorf("%w: pb.work emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}

func formatWorkRaw(wf *WorkFile) []byte {
	var w Writer
	sortedUse := slices.Clone(wf.Use)
	slices.Sort(sortedUse)
	w.StringList("use", sortedUse)
	if len(wf.Replace) > 0 {
		writeReplaceMap(&w, wf.Replace)
	}
	if wf.Trust != nil {
		w.Mapping("trust", func() { writeTrustConfig(&w, wf.Trust) })
	}
	return w.Bytes()
}

// MemberManifest pairs a workspace `use` directory (`"."` or clean subpath) with its parsed Manifest.
type MemberManifest struct {
	UseDir   string
	Manifest *Manifest
}

// resolveWorkspaceTrust resolves the effective TrustConfig across a workspace (`REQ-trust-policy-eval`):
// `pb.work`'s `trust` overrides member `trust` blocks; when `pb.work` omits `trust`, identical
// member `trust` blocks apply while conflicting member `trust` blocks fail closed naming the conflict.
func resolveWorkspaceTrust(wf *WorkFile, members []MemberManifest) (*TrustConfig, error) {
	if wf != nil && wf.Trust != nil {
		return wf.Trust, nil
	}
	var chosen *TrustConfig
	var chosenOwner string
	for _, m := range members {
		if m.Manifest == nil || m.Manifest.Trust == nil {
			continue
		}
		if chosen == nil {
			chosen = m.Manifest.Trust
			chosenOwner = m.UseDir
			continue
		}
		if !trustEqual(chosen, m.Manifest.Trust) {
			return nil, fmt.Errorf("%w: workspace members %q and %q declare conflicting trust policies; set trust in pb.work to resolve", ErrInvalidSchema, chosenOwner, m.UseDir)
		}
	}
	if chosen != nil {
		return chosen, nil
	}
	return &TrustConfig{Posture: PostureAllowUnsigned}, nil
}

func trustEqual(a, b *TrustConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	pa, pb := a.Posture, b.Posture
	if pa == "" {
		pa = PostureAllowUnsigned
	}
	if pb == "" {
		pb = PostureAllowUnsigned
	}
	return pa == pb && a.AllowLocal == b.AllowLocal && a.MinTier == b.MinTier &&
		slices.EqualFunc(a.Modules, b.Modules, trustRuleEqual) &&
		slices.EqualFunc(a.Plugins, b.Plugins, trustRuleEqual)
}

func trustRuleEqual(a, b TrustRule) bool {
	pa, pb := a.Posture, b.Posture
	if pa == "" {
		pa = PostureRequireProvenance
	}
	if pb == "" {
		pb = PostureRequireProvenance
	}
	return a.Prefix == b.Prefix && pa == pb && a.Issuer == b.Issuer && a.SAN == b.SAN && slices.Equal(a.Keys, b.Keys)
}
