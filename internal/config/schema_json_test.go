package config_test

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/greatliontech/pb/internal/config"
)

func loadJSONSchema(t *testing.T, filename string) map[string]any {
	t.Helper()
	path := filepath.Join("..", "..", "schemas", filename)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("invalid JSON in %s: %v", path, err)
	}
	if got := root["$schema"]; got != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("%s: $schema = %v, want Draft 2020-12 URI", filename, got)
	}
	return root
}

// validateDraft202012 evaluates the subset of JSON Schema Draft 2020-12 keywords
// used across `schemas/*.schema.json` against a decoded JSON/YAML value.
func validateDraft202012(root, schema map[string]any, val any, path string) error {
	if ref, ok := schema["$ref"].(string); ok {
		target, err := resolveLocalRef(root, ref)
		if err != nil {
			return err
		}
		if err := validateDraft202012(root, target, val, path); err != nil {
			return err
		}
	}

	if wantType, ok := schema["type"].(string); ok {
		if !matchesJSONType(wantType, val) {
			return fmt.Errorf("%s: expected JSON type %s, got %T (%v)", path, wantType, val, val)
		}
	}

	if c, hasConst := schema["const"]; hasConst {
		if !jsonEqual(c, val) {
			return fmt.Errorf("%s: expected const %v, got %v", path, c, val)
		}
	}

	if enums, ok := schema["enum"].([]any); ok {
		matched := false
		for _, e := range enums {
			if jsonEqual(e, val) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: value %v not in enum %v", path, val, enums)
		}
	}

	if s, isStr := val.(string); isStr {
		if minLen, ok := schema["minLength"].(float64); ok && len([]rune(s)) < int(minLen) {
			return fmt.Errorf("%s: string length %d < minLength %d", path, len([]rune(s)), int(minLen))
		}
		if pat, ok := schema["pattern"].(string); ok {
			re, err := regexp.Compile(pat)
			if err != nil {
				return fmt.Errorf("%s: invalid regex %q: %v", path, pat, err)
			}
			if !re.MatchString(s) {
				return fmt.Errorf("%s: string %q does not match pattern %q", path, s, pat)
			}
		}
	}

	if num, ok := asFloat64(val); ok {
		if minVal, hasMin := schema["minimum"].(float64); hasMin && num < minVal {
			return fmt.Errorf("%s: number %v < minimum %v", path, num, minVal)
		}
		if maxVal, hasMax := schema["maximum"].(float64); hasMax && num > maxVal {
			return fmt.Errorf("%s: number %v > maximum %v", path, num, maxVal)
		}
	}

	if arr, isArr := val.([]any); isArr {
		if minItems, ok := schema["minItems"].(float64); ok && len(arr) < int(minItems) {
			return fmt.Errorf("%s: array len %d < minItems %d", path, len(arr), int(minItems))
		}
		if uniq, ok := schema["uniqueItems"].(bool); ok && uniq {
			for i := 0; i < len(arr); i++ {
				for j := i + 1; j < len(arr); j++ {
					if jsonEqual(arr[i], arr[j]) {
						return fmt.Errorf("%s: duplicate array element at %d and %d", path, i, j)
					}
				}
			}
		}
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for i, elem := range arr {
				if err := validateDraft202012(root, itemSchema, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}

	if obj, isObj := val.(map[string]any); isObj {
		if minProps, ok := schema["minProperties"].(float64); ok && len(obj) < int(minProps) {
			return fmt.Errorf("%s: object has %d properties, want >= %d", path, len(obj), int(minProps))
		}
		if reqList, ok := schema["required"].([]any); ok {
			for _, r := range reqList {
				rk := r.(string)
				if _, exists := obj[rk]; !exists {
					return fmt.Errorf("%s: missing required property %q", path, rk)
				}
			}
		}
		if depReq, ok := schema["dependentRequired"].(map[string]any); ok {
			for k, depsAny := range depReq {
				if _, hasK := obj[k]; !hasK {
					continue
				}
				for _, d := range depsAny.([]any) {
					dk := d.(string)
					if _, hasD := obj[dk]; !hasD {
						return fmt.Errorf("%s: property %q requires %q", path, k, dk)
					}
				}
			}
		}
		if pnameSchema, ok := schema["propertyNames"].(map[string]any); ok {
			for k := range obj {
				if err := validateDraft202012(root, pnameSchema, k, path+".<key:"+k+">"); err != nil {
					return err
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for k, v := range obj {
			if propSchema, declared := props[k]; declared {
				if err := validateDraft202012(root, propSchema.(map[string]any), v, path+"."+k); err != nil {
					return err
				}
				continue
			}
			switch addl := schema["additionalProperties"].(type) {
			case bool:
				if !addl {
					return fmt.Errorf("%s: unknown property %q", path, k)
				}
			case map[string]any:
				if err := validateDraft202012(root, addl, v, path+"."+k); err != nil {
					return err
				}
			}
		}
	}

	if allOf, ok := schema["allOf"].([]any); ok {
		for _, sub := range allOf {
			if err := validateDraft202012(root, sub.(map[string]any), val, path); err != nil {
				return err
			}
		}
	}
	if anyOf, ok := schema["anyOf"].([]any); ok {
		matched := false
		for _, sub := range anyOf {
			if validateDraft202012(root, sub.(map[string]any), val, path) == nil {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: failed all anyOf branches", path)
		}
	}
	if oneOf, ok := schema["oneOf"].([]any); ok {
		matches := 0
		for _, sub := range oneOf {
			if validateDraft202012(root, sub.(map[string]any), val, path) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: matched %d oneOf branches, want 1", path, matches)
		}
	}
	if notSchema, ok := schema["not"].(map[string]any); ok {
		if validateDraft202012(root, notSchema, val, path) == nil {
			return fmt.Errorf("%s: matched forbidden 'not' schema", path)
		}
	}
	if ifSchema, ok := schema["if"].(map[string]any); ok {
		if validateDraft202012(root, ifSchema, val, path) == nil {
			if thenSchema, hasThen := schema["then"].(map[string]any); hasThen {
				if err := validateDraft202012(root, thenSchema, val, path); err != nil {
					return err
				}
			}
		} else if elseSchema, hasElse := schema["else"].(map[string]any); hasElse {
			if err := validateDraft202012(root, elseSchema, val, path); err != nil {
				return err
			}
		}
	}

	return nil
}

func resolveLocalRef(root map[string]any, ref string) (map[string]any, error) {
	name, ok := strings.CutPrefix(ref, "#/$defs/")
	if !ok {
		return nil, fmt.Errorf("unsupported $ref %q", ref)
	}
	defs, _ := root["$defs"].(map[string]any)
	target, ok := defs[name].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unresolved $ref %q", ref)
	}
	return target, nil
}

func asFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	default:
		return 0, false
	}
}

func matchesJSONType(want string, v any) bool {
	switch want {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := asFloat64(v)
		return ok
	case "integer":
		switch x := v.(type) {
		case int, int64, uint64:
			return true
		case float64:
			return !math.IsNaN(x) && !math.IsInf(x, 0) && math.Trunc(x) == x
		default:
			return false
		}
	default:
		return false
	}
}

func jsonEqual(a, b any) bool {
	if fa, okA := asFloat64(a); okA {
		if fb, okB := asFloat64(b); okB {
			return fa == fb
		}
	}
	return reflect.DeepEqual(a, b)
}

func yamlToJSONValue(t *testing.T, yml string) any {
	t.Helper()
	jsonBytes, err := yaml.YAMLToJSON([]byte(yml))
	if err != nil {
		t.Fatalf("YAMLToJSON failed: %v\n%s", err, yml)
	}
	var out any
	if err := json.Unmarshal(jsonBytes, &out); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	return out
}

func sortedPropertyKeys(obj map[string]any) []string {
	props, _ := obj["properties"].(map[string]any)
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestJSONSchemasStructureAndParserParity(t *testing.T) {
	t.Parallel()

	pbSchema := loadJSONSchema(t, "pb.schema.json")
	workSchema := loadJSONSchema(t, "pb.work.schema.json")
	rulesSchema := loadJSONSchema(t, "pb.rules.schema.json")
	testSchema := loadJSONSchema(t, "pb.test.schema.json")
	cfgSchema := loadJSONSchema(t, "pb.config.schema.json")

	// 1. Verify top-level key sets match internal/config's exact schemas.
	if got, want := sortedPropertyKeys(pbSchema), []string{"breaking", "deps", "generate", "lint", "module", "replace", "root", "rulesets", "trust"}; !slices.Equal(got, want) {
		t.Fatalf("pb.schema.json root keys = %v, want %v", got, want)
	}
	if got, want := sortedPropertyKeys(workSchema), []string{"replace", "trust", "use"}; !slices.Equal(got, want) {
		t.Fatalf("pb.work.schema.json root keys = %v, want %v", got, want)
	}
	if got, want := sortedPropertyKeys(rulesSchema), []string{"celEnv", "functions", "imports", "rules"}; !slices.Equal(got, want) {
		t.Fatalf("pb.rules.schema.json root keys = %v, want %v", got, want)
	}
	if got, want := sortedPropertyKeys(testSchema), []string{"cases", "rules"}; !slices.Equal(got, want) {
		t.Fatalf("pb.test.schema.json root keys = %v, want %v", got, want)
	}
	if got, want := sortedPropertyKeys(cfgSchema), []string{"cache", "netrc", "noproxy", "plugin_pull", "proxy", "runner", "ssh", "trusted_root"}; !slices.Equal(got, want) {
		t.Fatalf("pb.config.schema.json root keys = %v, want %v", got, want)
	}

	// 2. Differential positive/negative agreement between JSON Schemas and Go parsers.
	t.Run("pb.yaml", func(t *testing.T) {
		validManifest := `module: github.com/acme/payments
root: proto
deps:
  github.com/googleapis/googleapis: v1.0.0
replace:
  github.com/acme/shared: ../shared
lint:
  enable:
    - PACKAGE_VERSION_SUFFIX
  severity:
    PACKAGE_VERSION_SUFFIX: warning
  ignore:
    - paths:
        - legacy/**
breaking:
  against: pinned
generate:
  clean: true
  plugins:
    - ref: ghcr.io/acme/protoc-gen-go:v1.36.0
      out: gen/go
      files:
        - acme/v1/*.proto
  overrides:
    - files:
        - acme/v1/*.proto
        - acme/v2/*.proto
      except:
        - github.com/googleapis/googleapis
      option: go_package_prefix
      value: github.com/acme/payments/gen/go
trust:
  posture: require-provenance
  min_tier: Strong
  modules:
    - prefix: github.com/acme/
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/*
`
		if _, err := config.ParseManifest([]byte(validManifest)); err != nil {
			t.Fatalf("ParseManifest(valid) failed: %v", err)
		}
		if err := validateDraft202012(pbSchema, pbSchema, yamlToJSONValue(t, validManifest), "$"); err != nil {
			t.Fatalf("pb.schema.json rejected valid manifest: %v", err)
		}

		moreValidManifests := []string{
			`module: github.com/acme/payments
rulesets:
  local_rules: ./rules
  at_local: ./rules@v1
  parent_rules: ../shared
  dot_rules: .
  abs_rules: /opt/pb/rules
  win_rules: C:/pb/rules
  remote_rules: github.com/acme/rules@v1.0.0
  pre_rules: github.com/acme/rules@v0.1.0-rc.1
  pseudo_rules: github.com/acme/rules@v0.0.0-20260101000000-abcdef012345
  ws_rules: github.com/acme/ws_rules
generate:
  plugins:
    - ref: localhost/protoc-gen-go:dev
      out: gen/a
    - ref: localhost:5000/acme/protoc-gen-go:v1
      out: gen/b
    - ref: registry:5000/acme/protoc-gen-go:v1
      out: gen/c
    - ref: docker.io/library/protoc-gen-go:v1
      out: gen/d
trust:
  modules:
    - prefix: github.com/acme/
  plugins:
    - prefix: localhost/
      posture: allow-unsigned
    - prefix: ghcr.io/acme/
      issuer: https://token.actions.githubusercontent.com
      san: https://github.com/acme/*
    - prefix: ghcr.io/greatliontech/pb-plugins
    - prefix: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go
      posture: require-provenance
`,
			`module: github.com/acme/payments
breaking:
  disallow_comment_ignores: true
trust:
  plugins:
    - prefix: ghcr.io/greatliontech/pb-plugins/
      posture: require-provenance
`,
			`module: github.com/acme/payments
rulesets: {}
`,
		}
		for _, vm := range moreValidManifests {
			if _, err := config.ParseManifest([]byte(vm)); err != nil {
				t.Fatalf("ParseManifest(valid extra) failed: %v", err)
			}
			if err := validateDraft202012(pbSchema, pbSchema, yamlToJSONValue(t, vm), "$"); err != nil {
				t.Fatalf("pb.schema.json rejected valid manifest: %v", err)
			}
		}

		invalidManifests := []struct {
			name string
			yml  string
		}{
			{
				name: "scalar_override_files_rejected",
				yml: `module: github.com/acme/payments
generate:
  plugins:
    - local: protoc-gen-go
      out: gen
  overrides:
    - files: acme/v1/*.proto
      option: go_package
      value: example.com/pkg
`,
			},
			{
				name: "plugin_opt_empty_scalar_rejected",
				yml:  "module: github.com/acme/payments\ngenerate:\n  plugins:\n    - local: protoc-gen-go\n      out: gen\n      opt: \"\"\n",
			},
			{
				name: "plugin_ref_port_zero_rejected",
				yml:  "module: github.com/acme/payments\ngenerate:\n  plugins:\n    - ref: localhost:0/acme/p:v1\n      out: gen\n",
			},
			{
				name: "plugin_ref_port_overflow_rejected",
				yml:  "module: github.com/acme/payments\ngenerate:\n  plugins:\n    - ref: localhost:65536/acme/p:v1\n      out: gen\n",
			},
			{
				name: "trust_prefix_double_slash_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  modules:\n    - prefix: github.com/acme//\n      posture: allow-unsigned\n",
			},
			{
				name: "trust_prefix_whitespace_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  modules:\n    - prefix: \"github.com/acme \"\n      posture: allow-unsigned\n",
			},
			{
				name: "severity_key_control_char_rejected",
				yml:  "module: github.com/acme/payments\nlint:\n  severity:\n    \"FOO\\f\": warning\n",
			},
			{
				name: "root_without_module_rejected",
				yml:  "root: proto\n",
			},
			{
				name: "root_parent_traversal_rejected",
				yml:  "module: github.com/acme/payments\nroot: a/../b\n",
			},
			{
				name: "root_drive_letter_rejected",
				yml:  "module: github.com/acme/payments\nroot: C:/proto\n",
			},
			{
				name: "override_module_and_except_rejected",
				yml: `module: github.com/acme/payments
generate:
  plugins:
    - local: protoc-gen-go
      out: gen
  overrides:
    - files:
        - "*.proto"
      module: github.com/acme/payments
      except:
        - github.com/acme/other
      option: go_package
      preserve: true
`,
			},
			{
				name: "removed_lint_rulesets_rejected",
				yml: `module: github.com/acme/payments
lint:
  rulesets:
    - path: ./rules
      alias: r
`,
			},
			{
				name: "removed_breaking_rulesets_rejected",
				yml: `module: github.com/acme/payments
breaking:
  rulesets:
    - path: ./rules
      alias: r
`,
			},
			{
				name: "invalid_ruleset_alias_rejected",
				yml:  "module: github.com/acme/payments\nrulesets:\n  1bad: ./rules\n",
			},
			{
				name: "hyphen_ruleset_alias_rejected",
				yml:  "module: github.com/acme/payments\nrulesets:\n  my-rules: ./rules\n",
			},
			{
				name: "bare_relative_ruleset_path_rejected",
				yml:  "module: github.com/acme/payments\nrulesets:\n  r: rules\n",
			},
			{
				name: "latest_query_ruleset_rejected",
				yml:  "module: github.com/acme/payments\nrulesets:\n  r: github.com/acme/rules@latest\n",
			},
			{
				name: "invalid_ruleset_version_rejected",
				yml:  "module: github.com/acme/payments\nrulesets:\n  r: github.com/acme/rules@notsemver\n",
			},
			{
				name: "ruleset_list_rejected",
				yml:  "module: github.com/acme/payments\nrulesets:\n  - ./rules\n",
			},
			{
				name: "backslash_ruleset_path_rejected",
				yml:  "module: github.com/acme/payments\nrulesets:\n  r: \"./bad\\\\path\"\n",
			},
			{
				name: "win_backslash_ruleset_path_rejected",
				yml:  "module: github.com/acme/payments\nrulesets:\n  r: \"C:\\\\pb\\\\rules\"\n",
			},
			{
				name: "plugin_ref_uppercase_rejected",
				yml:  "module: github.com/acme/payments\ngenerate:\n  plugins:\n    - ref: GHCR.IO/acme/plugin:v1\n      out: gen\n",
			},
			{
				name: "plugin_ref_docker_short_name_rejected",
				yml:  "module: github.com/acme/payments\ngenerate:\n  plugins:\n    - ref: docker.io/ubuntu:v1\n      out: gen\n",
			},
			{
				name: "plugin_ref_single_label_host_rejected",
				yml:  "module: github.com/acme/payments\ngenerate:\n  plugins:\n    - ref: ubuntu/plugin:v1\n      out: gen\n",
			},
			{
				name: "plugin_ref_dotdot_segment_rejected",
				yml:  "module: github.com/acme/payments\ngenerate:\n  plugins:\n    - ref: ghcr.io/acme/../plugin:v1\n      out: gen\n",
			},
			{
				name: "trust_issuer_without_san_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  modules:\n    - prefix: github.com/acme/\n      issuer: https://issuer.example\n",
			},
			{
				name: "trust_oidc_and_keys_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  modules:\n    - prefix: github.com/acme/\n      issuer: https://issuer.example\n      san: https://github.com/acme/*\n      keys:\n        - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n",
			},
			{
				name: "trust_allow_unsigned_with_issuer_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  modules:\n    - prefix: github.com/acme/\n      posture: allow-unsigned\n      issuer: https://issuer.example\n      san: https://github.com/acme/*\n",
			},
			{
				name: "trust_plugin_require_provenance_without_identity_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  plugins:\n    - prefix: ghcr.io/acme/\n",
			},
			{
				name: "trust_plugin_pb_plugins_lookalike_without_identity_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  plugins:\n    - prefix: ghcr.io/greatliontech/pb-plugins-evil/\n",
			},
			{
				name: "trust_plugin_org_too_broad_without_identity_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  plugins:\n    - prefix: ghcr.io/greatliontech/\n",
			},
			{
				name: "trust_plugin_pb_plugins_bare_tag_without_identity_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  plugins:\n    - prefix: ghcr.io/greatliontech/pb-plugins:v1\n",
			},
			{
				name: "trust_plugin_pb_plugins_allow_unsigned_with_issuer_rejected",
				yml:  "module: github.com/acme/payments\ntrust:\n  plugins:\n    - prefix: ghcr.io/greatliontech/pb-plugins/\n      posture: allow-unsigned\n      issuer: https://token.actions.githubusercontent.com\n      san: https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main\n",
			},
			{
				name: "unknown_top_key_rejected",
				yml:  "module: github.com/acme/payments\nextra_key: true\n",
			},
			{
				name: "semver_numeric_prerelease_leading_zero_rejected",
				yml:  "module: github.com/acme/payments\ndeps:\n  github.com/acme/common: v1.0.0-01\n",
			},
			{
				name: "replace_invalid_bare_word_rejected",
				yml:  "module: github.com/acme/payments\nreplace:\n  github.com/acme/common: vendor/common\n",
			},
			{
				name: "replace_invalid_semver_prerelease_leading_zero_rejected",
				yml:  "module: github.com/acme/payments\nreplace:\n  github.com/acme/common: github.com/acme/fork@v1.0.0-01\n",
			},
		}
		for _, tc := range invalidManifests {
			if _, err := config.ParseManifest([]byte(tc.yml)); err == nil {
				t.Fatalf("%s: expected ParseManifest to fail", tc.name)
			}
			if err := validateDraft202012(pbSchema, pbSchema, yamlToJSONValue(t, tc.yml), "$"); err == nil {
				t.Fatalf("%s: expected pb.schema.json to fail", tc.name)
			}
		}
	})

	t.Run("pb.work", func(t *testing.T) {
		validWork := `use:
  - api
  - billing
replace:
  github.com/acme/common: ./common
trust:
  posture: allow-unsigned
  plugins:
    - prefix: ghcr.io/greatliontech/pb-plugins/
      posture: require-provenance
`
		if _, err := config.ParseWork([]byte(validWork)); err != nil {
			t.Fatalf("ParseWork(valid) failed: %v", err)
		}
		if err := validateDraft202012(workSchema, workSchema, yamlToJSONValue(t, validWork), "$"); err != nil {
			t.Fatalf("pb.work.schema.json rejected valid pb.work: %v", err)
		}

		for _, bad := range []string{
			"replace:\n  github.com/acme/a: ./a\n",
			"use: []\n",
			"use:\n  - a\ndeps: {}\n",
			"use:\n  - a\ntrust:\n  plugins:\n    - prefix: ghcr.io/acme/\n",
			"use:\n  - a\ntrust:\n  plugins:\n    - prefix: ghcr.io/greatliontech/pb-plugins-evil/\n",
			"use:\n  - a\ntrust:\n  plugins:\n    - prefix: ghcr.io/greatliontech/\n",
			"use:\n  - a/../b\n",
			"use:\n  - a\nreplace:\n  github.com/acme/common: vendor/common\n",
			"use:\n  - a\nreplace:\n  github.com/acme/common: github.com/acme/fork@v1.0.0-01\n",
		} {
			if _, err := config.ParseWork([]byte(bad)); err == nil {
				t.Fatalf("expected ParseWork(%q) to fail", bad)
			}
			if err := validateDraft202012(workSchema, workSchema, yamlToJSONValue(t, bad), "$"); err == nil {
				t.Fatalf("expected pb.work.schema.json(%q) to fail", bad)
			}
		}
	})

	t.Run("pb.rules", func(t *testing.T) {
		validRules := `celEnv: 1
functions:
  - name: nonEmpty
    params:
      - name: s
        type: string
    returns: bool
    cel: s != ""
rules:
  - id: MSG_NAMED
    kind: lint
    target: message
    severity: error
    tags:
      - STYLE
    params:
      - name: suffix
        type: string
        default: Msg
    cel: nonEmpty(message.name)
    message:
      cel: '"bad message " + message.name'
    fix:
      span: name
      replacement_cel: 'message.name + params.suffix'
  - id: PKG_FIX
    kind: lint
    target: file
    severity: error
    cel: 'file.package == "acme"'
    message: bad pkg
    fix:
      span: package
      replacement_cel: '"acme"'
`
		if _, err := config.ParseRuleFile([]byte(validRules)); err != nil {
			t.Fatalf("ParseRuleFile(valid) failed: %v", err)
		}
		if err := validateDraft202012(rulesSchema, rulesSchema, yamlToJSONValue(t, validRules), "$"); err != nil {
			t.Fatalf("pb.rules.schema.json rejected valid rules file: %v", err)
		}

		for _, bad := range []string{
			"celEnv: 2\nrules: []\n",
			"celEnv: 1\nrules:\n  - id: X\n    kind: custom\n    target: file\n    severity: error\n    cel: 'true'\n    message: x\n",
			"celEnv: 1\nimports:\n  - path: ./local\n    version: v1.0.0\n    alias: l\nrules: []\n",
			"celEnv: 1\nimports:\n  - path: github.com/acme/rules\n    version: v1.0.0-01\n    alias: l\nrules: []\n",
			"celEnv: 1\nimports:\n  - path: \"bad\\\\path\"\n    alias: l\nrules: []\n",
			"celEnv: 1\nrules:\n  - id: X\n    kind: breaking\n    target: message\n    severity: error\n    cel: 'true'\n    message: x\n    fix:\n      replacement_cel: '\"A\"'\n",
			"celEnv: 1\nrules:\n  - id: X\n    kind: lint\n    target: set\n    severity: error\n    cel: 'true'\n    message: x\n    fix:\n      replacement_cel: '\"A\"'\n",
			"celEnv: 1\nrules:\n  - id: X\n    kind: lint\n    target: message\n    severity: error\n    cel: 'true'\n    message: x\n    fix:\n      span: package\n      replacement_cel: '\"A\"'\n",
			"celEnv: 1\nrules:\n  - id: X\n    kind: lint\n    target: file\n    severity: error\n    cel: 'true'\n    message: x\n    fix:\n      span: name\n      replacement_cel: '\"A\"'\n",
			"celEnv: 1\nrules:\n  - id: X\n    kind: lint\n    target: package\n    severity: error\n    cel: 'true'\n    message: x\n    fix:\n      span: file\n      replacement_cel: '\"A\"'\n",
		} {
			if _, err := config.ParseRuleFile([]byte(bad)); err == nil {
				t.Fatalf("expected ParseRuleFile(%q) to fail", bad)
			}
			if err := validateDraft202012(rulesSchema, rulesSchema, yamlToJSONValue(t, bad), "$"); err == nil {
				t.Fatalf("expected pb.rules.schema.json(%q) to fail", bad)
			}
		}
	})

	t.Run("pb.test", func(t *testing.T) {
		validSuite := `rules:
  - MSG_NAMED
cases:
  - name: lint_case
    params:
      suffix: Record
    files:
      a/v1/user.proto: |
        syntax = "proto3";
        message User {}
    want:
      - rule: MSG_NAMED
        severity: error
        path: a/v1/user.proto
        line: 2
        column: 1
        message: bad message User
  - name: breaking_case
    old_files:
      a/v1/user.proto: |
        syntax = "proto3";
        message User {}
    new_files: {}
`
		if _, err := config.ParseTestSuite([]byte(validSuite)); err != nil {
			t.Fatalf("ParseTestSuite(valid) failed: %v", err)
		}
		if err := validateDraft202012(testSchema, testSchema, yamlToJSONValue(t, validSuite), "$"); err != nil {
			t.Fatalf("pb.test.schema.json rejected valid suite: %v", err)
		}

		for _, bad := range []string{
			"cases: []\n",
			"cases:\n  - name: neither_files_nor_old_new\n",
			"cases:\n  - name: both_lint_and_breaking\n    files:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n    old_files:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n",
			"cases:\n  - name: bad_ext\n    files:\n      not_proto.txt: hi\n",
			"cases:\n  - name: bare_dot_proto\n    files:\n      \".proto\": hi\n",
			"cases:\n  - name: dir_bare_dot_proto\n    files:\n      \"a/.proto\": hi\n",
			"cases:\n  - name: slash_dot_proto\n    files:\n      \"/.proto\": hi\n",
			"cases:\n  - name: space_stem_proto\n    files:\n      \" .proto\": hi\n",
			"cases:\n  - name: dir_space_stem_proto\n    files:\n      \"a/ .proto\": hi\n",
			"cases:\n  - name: dotdot_proto\n    files:\n      \"a/../b.proto\": hi\n",
			"cases:\n  - name: drive_proto\n    files:\n      \"C:/a.proto\": hi\n",
			"cases:\n  - name: overflow_line\n    files:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n    want:\n      - rule: R\n        line: 2147483648\n        message: boom\n",
			"cases:\n  - name: lint_with_old_deps\n    files:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n    old_deps_files:\n      d.proto: \"syntax = \\\"proto3\\\";\"\n",
			"cases:\n  - name: lint_with_new_deps\n    files:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n    new_deps_files:\n      d.proto: \"syntax = \\\"proto3\\\";\"\n",
			"cases:\n  - name: breaking_with_deps_files\n    old_files:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n    deps_files:\n      d.proto: \"syntax = \\\"proto3\\\";\"\n",
			"cases:\n  - name: breaking_with_want_fixed\n    old_files:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n    want_fixed:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n",
		} {
			if _, err := config.ParseTestSuite([]byte(bad)); err == nil {
				t.Fatalf("expected ParseTestSuite(%q) to fail", bad)
			}
			if err := validateDraft202012(testSchema, testSchema, yamlToJSONValue(t, bad), "$"); err == nil {
				t.Fatalf("expected pb.test.schema.json(%q) to fail", bad)
			}
		}
	})

	t.Run("pb.config", func(t *testing.T) {
		validCfg := `proxy: https://proxy.corp.internal,direct
noproxy: github.com/acme/*
cache: /var/cache/pb
ssh: github.com/acme/*=ssh.github.com:443
runner: docker
plugin_pull: if-not-present
`
		if _, err := config.ParseMachineConfig([]byte(validCfg)); err != nil {
			t.Fatalf("ParseMachineConfig(valid) failed: %v", err)
		}
		if err := validateDraft202012(cfgSchema, cfgSchema, yamlToJSONValue(t, validCfg), "$"); err != nil {
			t.Fatalf("pb.config.schema.json rejected valid machine config: %v", err)
		}

		for _, bad := range []string{"runner: kubernetes\n", "plugin_pull: eager\n", "unknown_setting: x\n", "cache: \"   \"\n"} {
			if _, err := config.ParseMachineConfig([]byte(bad)); err == nil {
				t.Fatalf("expected ParseMachineConfig(%q) to fail", bad)
			}
			if err := validateDraft202012(cfgSchema, cfgSchema, yamlToJSONValue(t, bad), "$"); err == nil {
				t.Fatalf("expected pb.config.schema.json(%q) to fail", bad)
			}
		}
	})
}
