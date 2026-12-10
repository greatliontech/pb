package lsp

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/greatliontech/provenance/provtest"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
)

func indentYAMLBlock(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = prefix + l
		}
	}
	return strings.Join(lines, "\n")
}

func TestParseManifestRulesetsResilientFlowForms(t *testing.T) {
	t.Parallel()

	sshKey := provtest.NewSSHKey(t)
	pgpKey := provtest.NewOpenPGPKey(t)
	pgpArmor := provtest.PublicKeyBlock(t, pgpKey)

	cases := []struct {
		name         string
		raw          string
		wantNil      bool
		wantRulesets map[string]config.RulesetTarget
		checkTrust   func(t *testing.T, tr *config.TrustConfig)
	}{
		{
			name: "closing_brace_with_inline_comment",
			raw: "module: github.com/acme/app\n" +
				"rulesets: {\n" +
				"  org: ./rules\n" +
				"} # local rules\n" +
				"lint:\n" +
				"  enable:\n" +
				"    - org:\n" +
				"  bad: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "zero_indented_flow_entry",
			raw: "module: github.com/acme/app\n" +
				"rulesets: {\n" +
				"org: ./rules,\n" +
				"ext: github.com/acme/rules@v1.2.3\n" +
				"}\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
				"ext": {Path: "github.com/acme/rules", Version: "v1.2.3"},
			},
		},
		{
			name: "opening_brace_on_next_line_indented_closing_col_zero",
			raw: "module: github.com/acme/app\n" +
				"rulesets: # inline comment with { brace\n" +
				"  {\n" +
				"org: ./rules\n" +
				"} # done\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "single_line_flow_on_next_line_indented",
			raw: "module: github.com/acme/app\n" +
				"rulesets:\n" +
				"  { org: ./rules }\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "quoted_braces_and_escaped_quotes_in_flow",
			raw: "module: github.com/acme/app\n" +
				"rulesets: {\n" +
				"  a: \"./dir}1\",\n" +
				"  b: './dir}''2'\n" +
				"} # end\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"a": {Path: "./dir}1"},
				"b": {Path: "./dir}'2"},
			},
		},
		{
			name: "block_plain_scalars_with_bracket_and_quote_after_space",
			raw: "module: github.com/acme/app\n" +
				"rulesets:\n" +
				"  a: ./rules[1\n" +
				"  b: ./my 'rules\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"a": {Path: "./rules[1"},
				"b": {Path: "./my 'rules"},
			},
		},
		{
			name: "flow_plain_scalar_with_quote_after_space",
			raw: "module: github.com/acme/app\n" +
				"rulesets: {\n" +
				"  org: ./my 'rules\n" +
				"}\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./my 'rules"},
			},
		},
		{
			name: "double_quoted_eol_backslash_continuation",
			raw: "module: github.com/acme/app\n" +
				"rulesets: {\n" +
				"  org: \"./rules\\\n" +
				"  \"\n" +
				"}\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "trust_with_ssh_comment_brackets_and_openpgp_block_scalar_before_rulesets",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  posture: require-provenance\n" +
				"  modules:\n" +
				"    - prefix: github.com/acme/\n" +
				"      keys:\n" +
				"        - " + strings.TrimSpace(sshKey.Public()) + " [ops 'ci\n" +
				"        - |\n" +
				indentYAMLBlock(pgpArmor, "          ") + "\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
			checkTrust: func(t *testing.T, tr *config.TrustConfig) {
				t.Helper()
				if tr == nil || len(tr.Modules) != 1 || len(tr.Modules[0].Keys) != 2 {
					t.Fatalf("expected TrustConfig with both SSH and OpenPGP keys preserved, got %+v", tr)
				}
			},
		},
		{
			name: "broken_lint_unclosed_bracket_before_rulesets",
			raw: "module: github.com/acme/app\n" +
				"lint:\n" +
				"  enable: [\n" +
				"rulesets:\n" +
				"  org: ./rules\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "bare_cr_line_endings_no_panic",
			raw:  "a: 1\rb: 2\rrulesets:\r  org: ./rules\rlint:\r  enable: [",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "broken_lint_unclosed_flow_map_with_key_before_rulesets",
			raw: "module: github.com/acme/app\n" +
				"lint:\n" +
				"  severity: { org:\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"breaking:\n" +
				"  enable:\n" +
				"    - org:\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "broken_lint_unclosed_bracket_before_trust_with_ssh_bracket_and_rulesets_with_bracket",
			raw: "module: github.com/acme/app\n" +
				"lint:\n" +
				"  enable: [\n" +
				"trust:\n" +
				"  posture: require-provenance\n" +
				"  modules:\n" +
				"    - prefix: github.com/acme/\n" +
				"      keys:\n" +
				"        - " + strings.TrimSpace(sshKey.Public()) + " [ops 'ci\n" +
				"rulesets:\n" +
				"  org: ./rules[1\n" +
				"breaking:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules[1"},
			},
			checkTrust: func(t *testing.T, tr *config.TrustConfig) {
				t.Helper()
				if tr == nil || len(tr.Modules) != 1 || len(tr.Modules[0].Keys) != 1 {
					t.Fatalf("expected TrustConfig preserved after broken lint, got %+v", tr)
				}
			},
		},
		{
			name: "broken_trust_unclosed_bracket_falls_back_to_rulesets_only",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  modules: [\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"lint:\n" +
				"  enable:\n" +
				"    - org:\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "unclosed_quote_on_non_cursor_line_before_quoted_rulesets",
			raw: "module: github.com/acme/app\n" +
				"lint:\n" +
				"  ignore:\n" +
				"    - \"acme/v1/\n" +
				"rulesets:\n" +
				"  org: \"./rules\"\n" +
				"breaking:\n" +
				"  enable:\n" +
				"    - org:\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "unclosed_single_quote_in_lint_before_quoted_rulesets",
			raw: "module: github.com/acme/app\n" +
				"lint:\n" +
				"  ignore:\n" +
				"    - 'acme/v1/\n" +
				"rulesets:\n" +
				"  org: './rules'\n" +
				"breaking:\n" +
				"  enable:\n" +
				"    - org:\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "unclosed_quote_in_lint_preserves_quoted_trust_and_rulesets",
			raw: "module: github.com/acme/app\n" +
				"lint:\n" +
				"  ignore:\n" +
				"    - \"acme/v1/\n" +
				"trust:\n" +
				"  posture: require-provenance\n" +
				"  modules:\n" +
				"    - prefix: github.com/acme/\n" +
				"      issuer: \"https://token.actions.githubusercontent.com\"\n" +
				"      san: \"https://github.com/acme/*\"\n" +
				"rulesets:\n" +
				"  org: github.com/acme/rules@v1.0.0\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "github.com/acme/rules", Version: "v1.0.0"},
			},
			checkTrust: func(t *testing.T, tr *config.TrustConfig) {
				t.Helper()
				if tr == nil || tr.Posture != config.PostureRequireProvenance || len(tr.Modules) != 1 {
					t.Fatalf("expected TrustConfig preserved after unclosed quote in lint, got %+v", tr)
				}
			},
		},
		{
			name: "unclosed_flow_and_quote_in_lint_before_flow_rulesets",
			raw: "module: github.com/acme/app\n" +
				"lint:\n" +
				"  severity: { org: \"err\n" +
				"rulesets: {\n" +
				"  org: \"./rules\"\n" +
				"}\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "unclosed_quote_in_trust_pairing_with_eol_quote_still_recovers_rulesets",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  modules:\n" +
				"    - prefix: \"unclosed\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"breaking:\n" +
				"  against: \"\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "stray_col_zero_closing_bracket_after_rulesets",
			raw: "module: github.com/acme/app\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"]\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "open_brace_in_trust_mismatched_by_closing_bracket_recovers_rulesets",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  modules: { prefix:\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"breaking:\n" +
				"  enable: ]\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "open_brace_in_lint_and_closing_bracket_in_breaking_recovers_rulesets",
			raw: "module: github.com/acme/app\n" +
				"lint:\n" +
				"  severity: { org:\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"breaking:\n" +
				"  enable: ]\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "broken_trust_unclosed_brace_paired_after_rulesets_recovers_rulesets",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  posture: {\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"}\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "broken_trust_flow_quote_paired_after_rulesets_recovers_rulesets",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  modules:\n" +
				"    - prefix: github.com/acme/\n" +
				"      keys: [ \"unclosed\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"lint:\n" +
				"  enable: [ \"]\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "broken_trust_unquoted_zero_indented_flow_swallowing_rulesets",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  modules:\n" +
				"    - {\n" +
				"prefix:\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"}\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "broken_trust_unquoted_zero_indented_flow_swallowing_non_tracked_module",
			raw: "lint:\n" +
				"  enable: [\n" +
				"trust:\n" +
				"  modules:\n" +
				"    - {\n" +
				"prefix:\n" +
				"module: github.com/acme/app\n" +
				"}\n" +
				"rulesets:\n" +
				"  org: ./rules\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "broken_trust_unquoted_zero_indented_flow_swallowing_second_trust",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  posture: allow-unsigned\n" +
				"  modules:\n" +
				"    - {\n" +
				"prefix:\n" +
				"trust:\n" +
				"  posture: require-provenance\n" +
				"}\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
			checkTrust: func(t *testing.T, tr *config.TrustConfig) {
				t.Helper()
				if tr == nil || tr.Posture != config.PostureRequireProvenance {
					t.Fatalf("expected valid second trust (require-provenance), not corrupted first trust, got %+v", tr)
				}
			},
		},
		{
			name: "broken_trust_flow_quote_paired_in_breaking_does_not_fabricate_trust",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  posture: allow-unsigned\n" +
				"  modules:\n" +
				"    - { prefix: \"unclosed\n" +
				"breaking:\n" +
				"  against: \" }\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
		},
		{
			name: "broken_flow_quoted_rulesets_swallowing_trust_returns_nil",
			raw: "module: github.com/acme/app\n" +
				"rulesets: {\n" +
				"  org: \"./rules\n" +
				"trust:\n" +
				"  posture: require-provenance\n" +
				"breaking:\n" +
				"  against: \" }\n" +
				"lint:\n" +
				"  enable: [\n",
			wantNil: true,
		},
		{
			name: "flow_rulesets_with_col_zero_alias_named_trust_preserved",
			raw: "module: github.com/acme/app\n" +
				"rulesets: {\n" +
				"trust: ./rules\n" +
				"}\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"trust": {Path: "./rules"},
			},
		},
		{
			name: "nested_flow_maps_in_trust_preserved_with_following_block_keys",
			raw: "module: github.com/acme/app\n" +
				"trust:\n" +
				"  posture: require-provenance\n" +
				"  modules: [\n" +
				"    {\n" +
				"prefix: github.com/acme/,\n" +
				"issuer: \"https://token.actions.githubusercontent.com\",\n" +
				"san: 'https://github.com/acme/*'\n" +
				"} # close item\n" +
				"  ] # close modules\n" +
				"  plugins:\n" +
				"    - prefix: ghcr.io/acme/\n" +
				"      issuer: https://token.actions.githubusercontent.com\n" +
				"      san: https://github.com/acme/*\n" +
				"rulesets: {\n" +
				"  org: ./rules\n" +
				"} # local\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
			checkTrust: func(t *testing.T, tr *config.TrustConfig) {
				t.Helper()
				if tr == nil {
					t.Fatal("expected TrustConfig to be preserved, got nil")
				}
				if tr.Posture != config.PostureRequireProvenance {
					t.Fatalf("trust.posture = %q, want require-provenance", tr.Posture)
				}
				if len(tr.Modules) != 1 || tr.Modules[0].Prefix != "github.com/acme/" {
					t.Fatalf("trust.modules = %+v, want 1 rule for github.com/acme/", tr.Modules)
				}
				if len(tr.Plugins) != 1 || tr.Plugins[0].Prefix != "ghcr.io/acme/" {
					t.Fatalf("trust.plugins = %+v, want 1 rule for ghcr.io/acme/", tr.Plugins)
				}
			},
		},
		{
			name: "top_level_flow_trust_with_inline_comment_on_closing_brace",
			raw: "module: github.com/acme/app\n" +
				"trust: {\n" +
				"  posture: require-provenance,\n" +
				"  modules: [{ prefix: github.com/acme/, issuer: https://token.actions.githubusercontent.com, san: https://github.com/acme/* }]\n" +
				"} # trust done\n" +
				"rulesets:\n" +
				"  org: ./rules\n" +
				"lint:\n" +
				"  enable: [\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
			checkTrust: func(t *testing.T, tr *config.TrustConfig) {
				t.Helper()
				if tr == nil || tr.Posture != config.PostureRequireProvenance || len(tr.Modules) != 1 {
					t.Fatalf("unexpected trust config: %+v", tr)
				}
			},
		},
		{
			name: "paired_unclosed_flow_quotes_around_trust_recovers_both_trust_and_rulesets",
			raw: "breaking:\n" +
				"  enable: [ \"]\n" +
				"lint:\n" +
				"  enable: [\n" +
				"trust: {\n" +
				"  posture: require-provenance,\n" +
				"  modules: [{ prefix: github.com/acme/, issuer: https://token.actions.githubusercontent.com, san: https://github.com/acme/* }]\n" +
				"} # trust done\n" +
				"module: github.com/acme/app\n" +
				"breaking:\n" +
				"  enable: [ \"]\n" +
				"rulesets:\n" +
				"  org: ./rules\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
			checkTrust: func(t *testing.T, tr *config.TrustConfig) {
				t.Helper()
				if tr == nil || tr.Posture != config.PostureRequireProvenance || len(tr.Modules) != 1 {
					t.Fatalf("expected valid trust recovered despite surrounding paired unclosed quotes, got %+v", tr)
				}
			},
		},
		{
			name: "hex_escape_newline_in_breaking_does_not_swallow_trust_or_rulesets",
			raw: "breaking:\n" +
				"  enable: [ \"\\x5\n" +
				"trust: { posture: require-provenance } # \" ]\n" +
				"rulesets:\n" +
				"  org: ./rules\n",
			wantRulesets: map[string]config.RulesetTarget{
				"org": {Path: "./rules"},
			},
			checkTrust: func(t *testing.T, tr *config.TrustConfig) {
				t.Helper()
				if tr == nil || tr.Posture != config.PostureRequireProvenance {
					t.Fatalf("expected valid trust recovered despite \\x5\\n escape in breaking, got %+v", tr)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Pass offset 0 so the line-blanking pass cannot repair the
			// broken `lint:` block, forcing `extractTrackedManifest` to execute.
			m := parseManifestRulesetsResilient([]byte(tc.raw), 0)
			if tc.wantNil {
				if m != nil {
					t.Fatalf("expected nil manifest, got %+v for:\n%s", m, tc.raw)
				}
				return
			}
			if m == nil {
				t.Fatalf("parseManifestRulesetsResilient returned nil for:\n%s", tc.raw)
			}
			if len(m.Rulesets) != len(tc.wantRulesets) {
				t.Fatalf("rulesets = %+v, want %+v", m.Rulesets, tc.wantRulesets)
			}
			for alias, want := range tc.wantRulesets {
				if got, ok := m.Rulesets[alias]; !ok || got != want {
					t.Fatalf("rulesets[%q] = %+v (ok=%v), want %+v", alias, got, ok, want)
				}
			}
			if tc.checkTrust != nil {
				tc.checkTrust(t, m.Trust)
			} else if m.Trust != nil {
				t.Fatalf("expected nil trust, got %+v", m.Trust)
			}
		})
	}
}

func TestParseManifestRulesetsResilientProperty(t *testing.T) {
	t.Parallel()

	sshPub := strings.TrimSpace(provtest.NewSSHKey(t).Public())
	pgpArmor := provtest.PublicKeyBlock(t, provtest.NewOpenPGPKey(t))

	type rsEntry struct {
		alias  string
		yamlV  string
		target config.RulesetTarget
	}
	entryPool := []rsEntry{
		{alias: "org", yamlV: "./rules", target: config.RulesetTarget{Path: "./rules"}},
		{alias: "pb_1", yamlV: "./rules@v1", target: config.RulesetTarget{Path: "./rules@v1"}},
		{alias: "br", yamlV: `"./rules[1"`, target: config.RulesetTarget{Path: "./rules[1"}},
		{alias: "sp", yamlV: `"./my 'rules"`, target: config.RulesetTarget{Path: "./my 'rules"}},
		{alias: "brace", yamlV: `"./dir}1"`, target: config.RulesetTarget{Path: "./dir}1"}},
		{alias: "sq", yamlV: `'./dir}''2'`, target: config.RulesetTarget{Path: "./dir}'2"}},
		{alias: "win", yamlV: "C:/pb/rules", target: config.RulesetTarget{Path: "C:/pb/rules"}},
		{alias: "ext", yamlV: "github.com/acme/rules@v1.2.3", target: config.RulesetTarget{Path: "github.com/acme/rules", Version: "v1.2.3"}},
		{alias: "ws", yamlV: "github.com/acme/ws_rules", target: config.RulesetTarget{Path: "github.com/acme/ws_rules"}},
		{alias: "no", yamlV: "./kw_rules", target: config.RulesetTarget{Path: "./kw_rules"}},
		{alias: "true", yamlV: "./bool_rules", target: config.RulesetTarget{Path: "./bool_rules"}},
		{alias: "trust", yamlV: "./trust_alias_rules", target: config.RulesetTarget{Path: "./trust_alias_rules"}},
	}

	validTrustBlocks := []string{
		"trust:\n" +
			"  posture: require-provenance\n" +
			"  modules:\n" +
			"    - prefix: github.com/acme/\n" +
			"      keys:\n" +
			"        - " + sshPub + " [ops 'ci\n" +
			"        - |\n" +
			indentYAMLBlock(pgpArmor, "          ") + "\n",
		"trust:\n" +
			"  posture: require-provenance\n" +
			"  modules: [\n" +
			"    {\n" +
			"prefix: github.com/acme/,\n" +
			"issuer: \"https://token.actions.githubusercontent.com\",\n" +
			"san: 'https://github.com/acme/*'\n" +
			"} # close item\n" +
			"  ] # close modules\n" +
			"  plugins:\n" +
			"    - prefix: ghcr.io/acme/\n" +
			"      issuer: https://token.actions.githubusercontent.com\n" +
			"      san: https://github.com/acme/*\n",
		"trust: {\n" +
			"  posture: require-provenance,\n" +
			"  modules: [{ prefix: github.com/acme/, issuer: https://token.actions.githubusercontent.com, san: https://github.com/acme/* }]\n" +
			"} # trust done\n",
	}
	parsedValidTrusts := make([]*config.TrustConfig, len(validTrustBlocks))
	for i, tb := range validTrustBlocks {
		m, err := config.ParseManifest([]byte("module: github.com/acme/app\n" + tb))
		if err != nil || m.Trust == nil {
			t.Fatalf("failed to pre-parse validTrustBlocks[%d]: %v", i, err)
		}
		parsedValidTrusts[i] = m.Trust
	}

	brokenTrustBlocks := []string{
		"trust:\n  modules: [\n    - unknown_field: [\n",
		"trust:\n  posture: {\n",
		"trust:\n  modules:\n    - prefix: github.com/acme/\n      keys: [ \"unclosed\n",
		"trust:\n  modules:\n    - prefix: \"unclosed\n",
		"trust:\n  posture: allow-unsigned\n  modules:\n    - { prefix: \"unclosed\n",
		"trust:\n  modules:\n    - {\nprefix:\n",
	}

	brokenNeighborBlocks := []string{
		"lint:\n  enable: [\n",
		"lint:\n  enable:\n    - org:\n",
		"lint:\n  severity: { org:\n",
		"lint:\n  severity: { org: \"err\n",
		"lint:\n  ignore:\n    - \"acme/v1/\n",
		"lint:\n  ignore:\n    - 'acme/v1/\n",
		"breaking:\n  enable: ]\n",
		"breaking:\n  against: \"\n",
		"breaking:\n  against: \" }\n",
		"breaking:\n  enable: [ \"]\n",
		"]\n",
		"}\n",
	}

	rapid.Check(t, func(rt *rapid.T) {
		nEntries := rapid.IntRange(1, 4).Draw(rt, "nEntries")
		perm := rapid.Permutation(entryPool).Draw(rt, "entries")[:nEntries]
		wantRS := make(map[string]config.RulesetTarget, nEntries)
		for _, e := range perm {
			wantRS[e.alias] = e.target
		}

		keyForm := rapid.SampledFrom([]string{"rulesets", `"rulesets"`, "'rulesets'"}).Draw(rt, "keyForm")
		rsStyle := rapid.IntRange(0, 5).Draw(rt, "rsStyle")
		formatKey := func(alias string) string {
			if alias == "no" || alias == "true" {
				return `"` + alias + `"`
			}
			return alias
		}
		var rsBlock strings.Builder
		switch rsStyle {
		case 0: // block mapping
			rsBlock.WriteString(keyForm + ":\n")
			for _, e := range perm {
				rsBlock.WriteString("  " + formatKey(e.alias) + ": " + e.yamlV + "\n")
			}
		case 1: // single-line flow
			rsBlock.WriteString(keyForm + ": { ")
			for i, e := range perm {
				if i > 0 {
					rsBlock.WriteString(", ")
				}
				rsBlock.WriteString(formatKey(e.alias) + ": " + e.yamlV)
			}
			rsBlock.WriteString(" }\n")
		case 2: // multi-line indented flow with trailing comment
			rsBlock.WriteString(keyForm + ": {\n")
			for i, e := range perm {
				comma := ","
				if i == len(perm)-1 {
					comma = ""
				}
				rsBlock.WriteString("  " + formatKey(e.alias) + ": " + e.yamlV + comma + "\n")
			}
			rsBlock.WriteString("} # rulesets end\n")
		case 3: // multi-line zero-indented flow
			rsBlock.WriteString(keyForm + ": {\n")
			for i, e := range perm {
				comma := ","
				if i == len(perm)-1 {
					comma = ""
				}
				rsBlock.WriteString(formatKey(e.alias) + ": " + e.yamlV + comma + "\n")
			}
			rsBlock.WriteString("}\n")
		case 4: // next-line indented flow with brace in header comment
			rsBlock.WriteString(keyForm + ": # { comment\n  {\n")
			for i, e := range perm {
				comma := ","
				if i == len(perm)-1 {
					comma = ""
				}
				rsBlock.WriteString(formatKey(e.alias) + ": " + e.yamlV + comma + "\n")
			}
			rsBlock.WriteString("} # done\n")
		case 5: // block mapping with unquoted plain scalars (brackets & apostrophes)
			rsBlock.WriteString(keyForm + ":\n")
			wantRS = map[string]config.RulesetTarget{
				"a": {Path: "./rules[1"},
				"b": {Path: "./my 'rules"},
			}
			rsBlock.WriteString("  a: ./rules[1\n  b: ./my 'rules\n")
		}

		// Trust block: 0 = omitted, 1 = valid, 2 = broken.
		trustMode := rapid.IntRange(0, 2).Draw(rt, "trustMode")
		var trustText string
		var wantTrust *config.TrustConfig
		switch trustMode {
		case 1:
			idx := rapid.IntRange(0, len(validTrustBlocks)-1).Draw(rt, "validTrustIdx")
			trustText = validTrustBlocks[idx]
			wantTrust = parsedValidTrusts[idx]
		case 2:
			idx := rapid.IntRange(0, len(brokenTrustBlocks)-1).Draw(rt, "brokenTrustIdx")
			trustText = brokenTrustBlocks[idx]
		}

		// Always include at least one unclosed broken section so ParseManifest(raw) fails.
		sections := []string{
			"module: github.com/acme/app\n",
			rsBlock.String(),
			"lint:\n  enable: [\n",
		}
		if trustText != "" {
			sections = append(sections, trustText)
		}
		nExtra := rapid.IntRange(0, 3).Draw(rt, "nExtraBroken")
		for i := 0; i < nExtra; i++ {
			b := rapid.SampledFrom(brokenNeighborBlocks).Draw(rt, "brokenNeighbor")
			sections = append(sections, b)
		}
		ordered := rapid.Permutation(sections).Draw(rt, "sectionOrder")
		doc := strings.Join(ordered, "")

		eol := rapid.SampledFrom([]string{"\n", "\r\n", "\r"}).Draw(rt, "eol")
		if eol != "\n" {
			doc = strings.ReplaceAll(doc, "\n", eol)
		}

		offset := rapid.SampledFrom([]int{0, len(doc) / 2, len(doc)}).Draw(rt, "offset")
		m := parseManifestRulesetsResilient([]byte(doc), offset)
		if m == nil {
			rt.Fatalf("parseManifestRulesetsResilient returned nil (offset=%d):\n%q", offset, doc)
		}
		if !maps.Equal(m.Rulesets, wantRS) {
			rt.Fatalf("rulesets mismatch:\n got: %+v\nwant: %+v\ndoc:\n%q", m.Rulesets, wantRS, doc)
		}
		if trustMode == 1 {
			if !reflect.DeepEqual(m.Trust, wantTrust) {
				rt.Fatalf("valid trust lost or altered:\n got: %+v\nwant: %+v\ndoc:\n%q", m.Trust, wantTrust, doc)
			}
		} else if m.Trust != nil {
			rt.Fatalf("expected nil trust for trustMode=%d, got %+v\ndoc:\n%q", trustMode, m.Trust, doc)
		}
	})
}

func TestParseManifestRulesetsResilientDuplicateSections(t *testing.T) {
	t.Parallel()

	dupRulesets := "module: github.com/acme/app\nrulesets:\n  a: ./a\nrulesets:\n  b: ./b\nlint:\n  enable: [\n"
	if m := parseManifestRulesetsResilient([]byte(dupRulesets), 0); m != nil {
		t.Fatalf("duplicate rulesets sections must return nil, got %+v", m)
	}

	dupTrust := "module: github.com/acme/app\n" +
		"trust:\n  posture: require-provenance\n" +
		"trust:\n  posture: allow-unsigned\n" +
		"rulesets:\n  org: ./rules\n" +
		"lint:\n  enable: [\n"
	m := parseManifestRulesetsResilient([]byte(dupTrust), 0)
	if m == nil || m.Rulesets["org"].Path != "./rules" {
		t.Fatalf("expected rulesets recovered despite duplicate trust, got %+v", m)
	}
	if m.Trust != nil {
		t.Fatalf("duplicate trust sections must drop trust (nil), got %+v", m.Trust)
	}
}

func TestParseManifestRulesetsResilientArbitraryBytesNeverPanics(t *testing.T) {
	t.Parallel()

	alphabet := []string{
		"rulesets:", `"rulesets":`, "'rulesets':", "trust:", "lint:", "breaking:", "module:",
		"org:", "./rules", "{", "}", "[", "]", `"`, "'", "\\", "#", ":", "|", ">", "-",
		" ", "  ", "\t", "\n", "\r\n", "\r", "\x00", "\xff", "a", ",",
	}
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 40).Draw(rt, "tokens")
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(rapid.SampledFrom(alphabet).Draw(rt, "tok"))
		}
		raw := []byte(b.String())
		offset := rapid.IntRange(-1, len(raw)+1).Draw(rt, "offset")
		m := parseManifestRulesetsResilient(raw, offset)
		if m != nil {
			if _, err := config.FormatManifest(m); err != nil {
				rt.Fatalf("resilient parser returned invalid manifest (%v) for %q: %+v", err, raw, m)
			}
		}
	})
}
