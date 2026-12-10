package config

import (
	"bytes"
	"fmt"
	"math"
	"strings"

	"github.com/goccy/go-yaml/ast"
)

// ExpectedDiag describes one expected diagnostic entry under `cases[].want` in `*.test.yaml` (`REQ-rule-test-runner`).
type ExpectedDiag struct {
	Rule         string
	Severity     string // "", "error", or "warning"
	Path         string
	HasLine      bool
	Line         int
	HasColumn    bool
	Column       int
	HasEndLine   bool
	EndLine      int
	HasEndColumn bool
	EndColumn    int
	HasMessage   bool
	Message      string
	Base         bool
}

// TestCase describes one declarative `lint` or `breaking` test case in `*.test.yaml` (`REQ-rule-test-runner`).
type TestCase struct {
	Name         string
	Rules        []string
	Severity     map[string]string
	HasParams    bool
	Params       ParamValue // Kind == ParamMap when HasParams is true
	Files        map[string]string
	DepsFiles    map[string]string
	OldFiles     map[string]string // non-nil when `old_files` was declared (may be empty `{}`)
	OldDepsFiles map[string]string
	NewFiles     map[string]string // non-nil when `new_files` was declared (may be empty `{}`)
	NewDepsFiles map[string]string
	Want         []ExpectedDiag
	WantFixed    map[string]string
}

// TestSuite represents a parsed, validated `*.test.yaml` declarative rule test suite (`REQ-rule-test-runner`).
type TestSuite struct {
	Rules []string
	Cases []TestCase
}

// ParseTestSuite parses and validates a `*.test.yaml` declarative rule test suite.
func ParseTestSuite(data []byte) (*TestSuite, error) {
	ts, _, err := ParseTestSuiteWithDoc(data, "test suite")
	return ts, err
}

// ParseTestSuiteWithDoc parses and validates a `*.test.yaml` file and returns its AST root mapping.
func ParseTestSuiteWithDoc(data []byte, label string) (*TestSuite, *ast.MappingNode, error) {
	if strings.TrimSpace(label) == "" {
		label = "test suite"
	}
	doc, err := Doc(data)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	if doc == nil {
		return nil, nil, fmt.Errorf("%w: %s: missing required key: cases", ErrInvalidSchema, label)
	}
	suite := &TestSuite{}
	err = WalkMapping(doc, label, nil,
		Field{Name: "rules", Read: func(n ast.Node) error {
			list, lErr := SingleLineList(n, label+".rules", false)
			if lErr != nil {
				return lErr
			}
			suite.Rules = list
			return nil
		}},
		Field{Name: "cases", Required: true, Read: func(n ast.Node) error {
			seq, ok := n.(*ast.SequenceNode)
			if !ok || len(seq.Values) == 0 {
				return fmt.Errorf("%w: %s.cases must be a non-empty list", ErrInvalidSchema, label)
			}
			seenCase := make(map[string]bool, len(seq.Values))
			for i, item := range seq.Values {
				where := fmt.Sprintf("%s.cases[%d]", label, i)
				tc, cErr := parseTestCaseNode(item, where)
				if cErr != nil {
					return cErr
				}
				if seenCase[tc.Name] {
					return fmt.Errorf("%w: %s: duplicate test case name %q", ErrInvalidSchema, where, tc.Name)
				}
				seenCase[tc.Name] = true
				suite.Cases = append(suite.Cases, tc)
			}
			return nil
		}},
	)
	if err != nil {
		return nil, nil, err
	}
	return suite, doc, nil
}

func parseTestCaseNode(n ast.Node, where string) (TestCase, error) {
	var tc TestCase
	err := WalkMapping(n, where, nil,
		Field{Name: "name", Required: true, Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".name")
			if err != nil {
				return err
			}
			tc.Name = s
			return nil
		}},
		Field{Name: "rules", Read: func(v ast.Node) error {
			list, err := SingleLineList(v, where+".rules", false)
			if err != nil {
				return err
			}
			tc.Rules = list
			return nil
		}},
		Field{Name: "severity", Read: func(v ast.Node) error {
			sm, err := parseSeverityMap(v, where+".severity")
			if err != nil {
				return err
			}
			tc.Severity = sm
			return nil
		}},
		Field{Name: "params", Read: func(v ast.Node) error {
			if _, ok := v.(*ast.MappingNode); !ok {
				return fmt.Errorf("%w: %s.params must be a mapping", ErrInvalidSchema, where)
			}
			pv, err := ParseParamValue(v, where+".params")
			if err != nil {
				return err
			}
			tc.HasParams = true
			tc.Params = pv
			return nil
		}},
		Field{Name: "files", Read: func(v ast.Node) error {
			fm, err := parseTestProtoFileMap(v, where+".files", false)
			if err != nil {
				return err
			}
			tc.Files = fm
			return nil
		}},
		Field{Name: "deps_files", Read: func(v ast.Node) error {
			fm, err := parseTestProtoFileMap(v, where+".deps_files", true)
			if err != nil {
				return err
			}
			tc.DepsFiles = fm
			return nil
		}},
		Field{Name: "old_files", Read: func(v ast.Node) error {
			fm, err := parseTestProtoFileMap(v, where+".old_files", true)
			if err != nil {
				return err
			}
			tc.OldFiles = fm
			return nil
		}},
		Field{Name: "old_deps_files", Read: func(v ast.Node) error {
			fm, err := parseTestProtoFileMap(v, where+".old_deps_files", true)
			if err != nil {
				return err
			}
			tc.OldDepsFiles = fm
			return nil
		}},
		Field{Name: "new_files", Read: func(v ast.Node) error {
			fm, err := parseTestProtoFileMap(v, where+".new_files", true)
			if err != nil {
				return err
			}
			tc.NewFiles = fm
			return nil
		}},
		Field{Name: "new_deps_files", Read: func(v ast.Node) error {
			fm, err := parseTestProtoFileMap(v, where+".new_deps_files", true)
			if err != nil {
				return err
			}
			tc.NewDepsFiles = fm
			return nil
		}},
		Field{Name: "want", Read: func(v ast.Node) error {
			seq, ok := v.(*ast.SequenceNode)
			if !ok {
				return fmt.Errorf("%w: %s.want must be a list", ErrInvalidSchema, where)
			}
			for i, item := range seq.Values {
				wd, wErr := parseTestExpectedDiag(item, fmt.Sprintf("%s.want[%d]", where, i))
				if wErr != nil {
					return wErr
				}
				tc.Want = append(tc.Want, wd)
			}
			return nil
		}},
		Field{Name: "want_fixed", Read: func(v ast.Node) error {
			fm, err := parseTestProtoFileMap(v, where+".want_fixed", false)
			if err != nil {
				return err
			}
			tc.WantFixed = fm
			return nil
		}},
	)
	if err != nil {
		return TestCase{}, err
	}

	hasLintFiles := len(tc.Files) > 0
	hasBrkFiles := tc.OldFiles != nil || tc.NewFiles != nil
	if hasLintFiles == hasBrkFiles {
		return TestCase{}, fmt.Errorf("%w: %s (%s): must specify either `files` (for lint) or `old_files`/`new_files` (for breaking), not both or neither",
			ErrInvalidSchema, where, tc.Name)
	}
	if hasLintFiles && (tc.OldDepsFiles != nil || tc.NewDepsFiles != nil) {
		return TestCase{}, fmt.Errorf("%w: %s (%s): lint test cases cannot specify `old_deps_files` or `new_deps_files`",
			ErrInvalidSchema, where, tc.Name)
	}
	if hasBrkFiles && (tc.DepsFiles != nil || len(tc.WantFixed) > 0) {
		return TestCase{}, fmt.Errorf("%w: %s (%s): breaking test cases cannot specify `deps_files` or `want_fixed`",
			ErrInvalidSchema, where, tc.Name)
	}
	return tc, nil
}

func parseTestProtoFileMap(n ast.Node, where string, allowEmpty bool) (map[string]string, error) {
	m, ok := n.(*ast.MappingNode)
	if !ok {
		return nil, fmt.Errorf("%w: %s must be a mapping of .proto paths to contents", ErrInvalidSchema, where)
	}
	if !allowEmpty && len(m.Values) == 0 {
		return nil, fmt.Errorf("%w: %s must not be empty", ErrInvalidSchema, where)
	}
	out := make(map[string]string, len(m.Values))
	for _, kv := range m.Values {
		p := kv.Key.(*ast.StringNode).Value
		if err := ValidateCleanSubpath(p); err != nil || !IsProtoFileName(p) ||
			strings.TrimSpace(p) != p || strings.TrimSpace(strings.TrimSuffix(pathLeaf(p), ".proto")) == "" {
			return nil, fmt.Errorf("%w: %s: key %q must be a clean relative <stem>.proto path", ErrInvalidSchema, where, p)
		}
		txt, ok := TextScalar(kv.Value, false)
		if !ok {
			return nil, fmt.Errorf("%w: %s[%s] must be a string scalar", ErrInvalidSchema, where, p)
		}
		out[p] = txt
	}
	return out, nil
}

func parseTestExpectedDiag(n ast.Node, where string) (ExpectedDiag, error) {
	var wd ExpectedDiag
	err := WalkMapping(n, where, nil,
		Field{Name: "rule", Required: true, Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".rule")
			if err != nil {
				return err
			}
			wd.Rule = s
			return nil
		}},
		Field{Name: "severity", Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".severity")
			if err != nil {
				return err
			}
			if s != "error" && s != "warning" {
				return fmt.Errorf("%w: %s.severity: invalid severity %q (want error or warning)", ErrInvalidSchema, where, s)
			}
			wd.Severity = s
			return nil
		}},
		Field{Name: "path", Read: func(v ast.Node) error {
			s, ok := TextScalar(v, false)
			if !ok {
				return fmt.Errorf("%w: %s.path must be a string", ErrInvalidSchema, where)
			}
			for _, r := range s {
				if r < 0x20 || r == 0x7f {
					return fmt.Errorf("%w: %s.path must be a single line without control characters", ErrInvalidSchema, where)
				}
			}
			wd.Path = s
			return nil
		}},
		Field{Name: "line", Read: func(v ast.Node) error {
			pos, err := parseBoundedPosUint(v, where+".line")
			if err != nil {
				return err
			}
			wd.HasLine = true
			wd.Line = pos
			return nil
		}},
		Field{Name: "column", Read: func(v ast.Node) error {
			pos, err := parseBoundedPosUint(v, where+".column")
			if err != nil {
				return err
			}
			wd.HasColumn = true
			wd.Column = pos
			return nil
		}},
		Field{Name: "end_line", Read: func(v ast.Node) error {
			pos, err := parseBoundedPosUint(v, where+".end_line")
			if err != nil {
				return err
			}
			wd.HasEndLine = true
			wd.EndLine = pos
			return nil
		}},
		Field{Name: "end_column", Read: func(v ast.Node) error {
			pos, err := parseBoundedPosUint(v, where+".end_column")
			if err != nil {
				return err
			}
			wd.HasEndColumn = true
			wd.EndColumn = pos
			return nil
		}},
		Field{Name: "message", Required: true, Read: func(v ast.Node) error {
			s, err := SingleLine(v, where+".message")
			if err != nil {
				return err
			}
			wd.HasMessage = true
			wd.Message = s
			return nil
		}},
		Field{Name: "base", Read: func(v ast.Node) error {
			b, err := StrictBool(v, where+".base")
			if err != nil {
				return err
			}
			wd.Base = b
			return nil
		}},
	)
	return wd, err
}

func parseBoundedPosUint(n ast.Node, where string) (int, error) {
	u, err := StrictUint(n, where)
	if err != nil {
		return 0, err
	}
	if u > math.MaxInt32 {
		return 0, fmt.Errorf("%w: %s: %d exceeds maximum position %d", ErrInvalidSchema, where, u, math.MaxInt32)
	}
	return int(u), nil
}

// FormatTestSuite emits a `*.test.yaml` suite canonically and verifies round-trip idempotence.
func FormatTestSuite(ts *TestSuite) ([]byte, error) {
	if ts == nil {
		return nil, fmt.Errorf("%w: nil test suite", ErrInvalidSchema)
	}
	if len(ts.Cases) == 0 {
		return nil, fmt.Errorf("%w: test suite cases must not be empty", ErrInvalidSchema)
	}
	for i, tc := range ts.Cases {
		if tc.HasParams {
			if tc.Params.Kind != ParamMap {
				return nil, fmt.Errorf("%w: cases[%d].params must be a mapping", ErrInvalidSchema, i)
			}
			if err := validateParamValue(tc.Params, fmt.Sprintf("cases[%d].params", i)); err != nil {
				return nil, err
			}
		}
	}
	out := emitTestSuite(ts, nil, nil)
	reparsed, _, err := ParseTestSuiteWithDoc(out, "test suite")
	if err != nil {
		return nil, err
	}
	out2 := emitTestSuite(reparsed, nil, nil)
	if !bytes.Equal(out, out2) {
		return nil, fmt.Errorf("%w: test suite emission is not idempotent", ErrInvalidSchema)
	}
	return out, nil
}
