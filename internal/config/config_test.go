package config_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/pbtest"
	"github.com/greatliontech/provenance/provtest"
	"golang.org/x/crypto/ssh"
	"pgregory.net/rapid"
)

func TestMain(m *testing.M) {
	pbtest.InitMain(m)
}

func sampleSSHPubKey(t *testing.T) (string, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	return line, ssh.FingerprintSHA256(sshPub)
}

func samplePEMPubKey(t *testing.T) (string, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	block := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	return strings.TrimSpace(block), "sha256:" + hex.EncodeToString(sum[:])
}

func sampleH1(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "h1:" + base64.StdEncoding.EncodeToString(sum[:])
}

func sampleSHA256(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestStrictYAMLRejections(t *testing.T) {
	forbiddenInputs := []struct {
		name string
		raw  []byte
	}{
		{"invalid utf8", []byte("module: \xff\xfe\n")},
		{"nul byte", []byte("module: github.com/acme/api\x00\n")},
		{"escaped nul backslash-0", []byte("module: \"github.com/acme/\\0api\"\n")},
		{"escaped nul hex-00", []byte("module: \"github.com/acme/\\x00api\"\n")},
		{"escaped nul u0000", []byte("module: \"github.com/acme/\\u0000api\"\n")},
		{"escaped nul key", []byte("\"a\\0b\": foo\n")},
		{"multiple docs", []byte("module: github.com/acme/a\n---\nmodule: github.com/acme/b\n")},
		{"anchor and alias", []byte("deps:\n  github.com/acme/a: &v v1.0.0\n  github.com/acme/b: *v\n")},
		{"merge key", []byte("a: &base\n  x: 1\nb:\n  <<: *base\n")},
		{"explicit tag", []byte("module: !!str github.com/acme/api\n")},
		{"numeric key", []byte("1: foo\n")},
		{"boolean key", []byte("true: foo\n")},
		{"duplicate root key", []byte("module: github.com/acme/a\nmodule: github.com/acme/b\n")},
		{"duplicate nested key", []byte("deps:\n  github.com/acme/a: v1.0.0\n  github.com/acme/a: v1.1.0\n")},
		{"unquoted null lower", []byte("module: null\n")},
		{"unquoted null title", []byte("module: Null\n")},
		{"unquoted null upper", []byte("module: NULL\n")},
		{"unquoted tilde null", []byte("module: ~\n")},
		{"empty mapping value", []byte("module:\n")},
	}
	for _, tc := range forbiddenInputs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := config.Doc(tc.raw); !errors.Is(err, config.ErrForbiddenYAML) {
				t.Fatalf("Doc(%q) err = %v, want ErrForbiddenYAML", tc.name, err)
			}
		})
	}
	if _, err := config.Doc([]byte("- github.com/acme/a\n")); !errors.Is(err, config.ErrInvalidSchema) {
		t.Fatalf("Doc(sequence) err = %v, want ErrInvalidSchema", err)
	}

	// Quoted null/boolean/numeric strings and distinct keys with dots/quotes MUST be accepted by Doc.
	doc, err := config.Doc([]byte("a: \"null\"\nb: \"~\"\nc: 'true'\nd: \"01\"\na.b: 1\n\"'a.b'\": 2\n"))
	if err != nil || doc == nil {
		t.Fatalf("Doc rejected valid quoted scalars or distinct dotted keys: %v", err)
	}
}

func TestStrictYAMLQuotedContinuationIndent(t *testing.T) {
	t.Parallel()

	const (
		errIndent = "non-indented continuation line"
		errHexX   = `invalid \x escape`
		errHexU   = `invalid \u escape`
		errHexBig = `invalid \U escape`
		errDocSep = "document separator marker"
		errLitTab = "literal tab inside double-quoted scalar"
	)

	rejected := []struct {
		name    string
		raw     string
		wantErr error
		wantSub string
	}{
		{"dq_lf_col0", "a: \"hello\nworld\"\n", config.ErrInvalidSchema, errIndent},
		{"sq_lf_col0", "a: 'hello\nworld'\n", config.ErrInvalidSchema, errIndent},
		{"dq_crlf_col0", "a: \"hello\r\nworld\"\r\n", config.ErrInvalidSchema, errIndent},
		{"sq_crlf_col0", "a: 'hello\r\nworld'\r\n", config.ErrInvalidSchema, errIndent},
		{"dq_cr_col0", "a: \"hello\rworld\"\r", config.ErrInvalidSchema, errIndent},
		{"sq_cr_col0", "a: 'hello\rworld'\r", config.ErrInvalidSchema, errIndent},
		{"dq_blank_lf_then_col0", "a: \"hello\n\nworld\"\n", config.ErrInvalidSchema, errIndent},
		{"sq_blank_lf_then_col0", "a: 'hello\n\nworld'\n", config.ErrInvalidSchema, errIndent},
		{"dq_blank_crlf_then_col0", "a: \"hello\r\n\r\nworld\"\r\n", config.ErrInvalidSchema, errIndent},
		{"dq_spaces_line_then_col0", "a: \"hello\n  \nworld\"\n", config.ErrInvalidSchema, errIndent},
		{"dq_col0_closing_quote", "a: \"hello\n\"\n", config.ErrInvalidSchema, errIndent},
		{"sq_col0_closing_quote", "a: 'hello\n'\n", config.ErrInvalidSchema, errIndent},
		{"dq_flow_backslash_col0_closing_quote", "a: [ \"hello\\\n\" ]\n", config.ErrInvalidSchema, errIndent},
		{"dq_bare_tab_lf", "a: \"hello\n\tworld\"\n", config.ErrInvalidSchema, "tab character"},
		{"dq_backslash_crlf_tab", "a: \"hello\\\r\n\tworld\"\r\n", config.ErrInvalidSchema, "tab character"},
		{"dq_blank_tab_only_line", "a: \"hello\n\t\n  world\"\n", config.ErrInvalidSchema, "tab character"},
		{"flow_map_dq_key_col0", "a: { \"hello\nworld\": 1 }\n", config.ErrInvalidSchema, errIndent},
		{"flow_map_sq_key_col0", "a: { 'hello\nworld': 1 }\n", config.ErrInvalidSchema, errIndent},
		{"flow_seq_single_pair_col0", "a: [ k: \"hello\nworld\" ]\n", config.ErrInvalidSchema, errIndent},
		{"root_flow_escaped_nl_doc_start_marker", "{\n\"a\": \"hello\\\n---\nworld\"\n}\n", config.ErrInvalidSchema, errDocSep},
		{"root_flow_escaped_nl_doc_end_marker", "{\n\"a\": \"hello\\\n...\nworld\"\n}\n", config.ErrInvalidSchema, errDocSep},
		{"root_flow_escaped_nl_doc_start_marker_space", "{\n\"a\": \"hello\\\n--- trailing\nworld\"\n}\n", config.ErrInvalidSchema, errDocSep},
		{
			"nested_block_map_swallows_trust_posture",
			"module: github.com/acme/app\ntrust:\n  modules:\n    - prefix: \"github.com/acme/\n  posture: require-provenance # \"\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"nested_block_flow_seq_swallows_lint_sibling",
			"module: github.com/acme/app\nlint:\n  enable: [ \"a\n  disallow_comment_ignores: true # \" ]\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"nested_block_seq_item_aligned_with_dash",
			"lint:\n  enable:\n    - \"hello\n    world\"\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"paired_unclosed_flow_quotes_across_trust",
			"breaking:\n  enable: [ \"]\nlint:\n  enable: [\ntrust: {\n  posture: require-provenance\n}\nbreaking:\n  enable: [ \"]\nrulesets:\n  org: ./rules\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"hex_x_newline_swallows_trust",
			"breaking:\n  enable: [ \"\\x5\ntrust: { posture: require-provenance } # \" ]\nrulesets:\n  org: ./rules\n",
			config.ErrInvalidSchema,
			errHexX,
		},
		{
			"hex_x_cr_swallows_trust",
			"breaking:\n  enable: [ \"\\x5\rtrust: { posture: require-provenance } # \" ]\rrulesets:\r  org: ./rules\r",
			config.ErrInvalidSchema,
			errHexX,
		},
		{
			"hex_u_newline_swallows_trust",
			"breaking:\n  enable: [ \"\\u005\ntrust: { posture: require-provenance } # \" ]\nrulesets:\n  org: ./rules\n",
			config.ErrInvalidSchema,
			errHexU,
		},
		{
			"hex_u_crlf_swallows_trust",
			"breaking:\r\n  enable: [ \"\\u05\r\ntrust: { posture: require-provenance } # \" ]\r\nrulesets:\r\n  org: ./rules\r\n",
			config.ErrInvalidSchema,
			errHexU,
		},
		{
			"hex_U_newline_swallows_trust",
			"breaking:\n  enable: [ \"\\U0000005\ntrust: { posture: require-provenance } # \" ]\nrulesets:\n  org: ./rules\n",
			config.ErrInvalidSchema,
			errHexBig,
		},
		{"hex_x_non_hex_digit", "a: \"\\x5g\"\n", config.ErrInvalidSchema, errHexX},
		{"hex_x_one_digit_swallows_quote", "a: \"\\x4\"\nb: 1 # \"\n", config.ErrInvalidSchema, errHexX},
		{"hex_x_truncated_at_eof", "a: \"\\x\"", config.ErrInvalidSchema, errHexX},
		{"hex_u_non_hex_digit", "a: \"\\u000g\"\n", config.ErrInvalidSchema, errHexU},
		{"hex_U_non_hex_digit", "a: \"\\U0000000g\"\n", config.ErrInvalidSchema, errHexBig},
		{
			"hex_x_after_tabs_and_escaped_crlf",
			"a: \"foo\\\r\n  bar\" # comment\r\nb: [\t'x\t', \"\\x5\ntrust: 1 # \"]\n",
			config.ErrInvalidSchema,
			errHexX,
		},
		{"dq_literal_tab_middle", "a: \"x\ty\"\n", config.ErrForbiddenYAML, errLitTab},
		{"dq_literal_tab_leading_open_line", "a: \"\tfoo\"\n", config.ErrForbiddenYAML, errLitTab},
		{"dq_literal_tab_trailing", "a: \"x\t\"\n", config.ErrForbiddenYAML, errLitTab},
		{"dq_backslash_literal_tab", "a: \"hello\\\tworld\"\n", config.ErrForbiddenYAML, errLitTab},
		{"dq_literal_tab_before_blank_and_next_key", "a: \"x\ty\"\n\nb: \"z\"\n", config.ErrForbiddenYAML, errLitTab},
		{
			"dq_literal_tabs_teleport_past_trust",
			"lint:\n  params:\n    R:\n      a: \"x" + strings.Repeat("\t", 37) + "y\"\ntrust:\n  posture: require-provenance\nrulesets:\n  org: ./rules\n",
			config.ErrForbiddenYAML,
			errLitTab,
		},
		{
			"dq_literal_tab_line_desync_bypass",
			"lint:\n  params:\n    R:\n      a: \"x\ty\"\n       # \"ok\"\n      b: \"\\x5\ntrust: { posture: require-provenance } # \"\n",
			config.ErrForbiddenYAML,
			errLitTab,
		},
		{
			"unspaced_flow_colon_literal_tab_teleport_past_trust",
			"lint:\n  params:\n    R: {a:\"x" + strings.Repeat("\t", 47) + "y\", x: \"ok\"\ntrust:\n  posture: require-provenance\n}\nrulesets:\n  org: ./rules\n",
			config.ErrForbiddenYAML,
			errLitTab,
		},
		{
			"unspaced_flow_colon_hex_x_decoy_bypass",
			"{a:\"\\x5\", x: \"} # \"\n",
			config.ErrInvalidSchema,
			errHexX,
		},
		{
			"unspaced_flow_colon_hex_u_decoy_bypass",
			"{a:\"\\u005\", x: \"} # \"\n",
			config.ErrInvalidSchema,
			errHexU,
		},
		{
			"unmatched_brace_in_flow_seq_decoy_swallows_trust",
			"lint:\n  enable: [ foo}\"ok\", \"hello\ntrust: { posture: require-provenance } # \" ]\nrulesets:\n  org: ./rules\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"unmatched_brace_in_flow_seq_sq_decoy_swallows_trust",
			"lint:\n  enable: [ foo}'ok', 'hello\ntrust: { posture: require-provenance } # ' ]\nrulesets:\n  org: ./rules\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"unmatched_bracket_in_flow_map_decoy_swallows_trust",
			"lint:\n  params:\n    R: { foo]\"ok\": 1, k: \"hello\ntrust: { posture: require-provenance } # \" }\nrulesets:\n  org: ./rules\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"flow_map_colon_space_in_value_decoy_swallows_trust",
			"lint:\n  params:\n    R: { k: foo: \"ok\", x: \"hello\ntrust: { posture: require-provenance } # \" }\nrulesets:\n  org: ./rules\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"block_key_brackets_quote_decoy_before_bad_flow_value",
			"foo[\"a\"]: [ \"hello\nworld\" ]\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{
			"multiline_plain_leading_quote_decoy_before_bad_quoted",
			"a: [\n  foo\n  \"not_a_quote, \"hello\nworld\"\n]\n",
			config.ErrInvalidSchema,
			errIndent,
		},
		{"eof_explicit_tag_bare", "!!str", config.ErrInvalidSchema, "unconsumed YAML content"},
		{"eof_explicit_tag_custom", "!custom", config.ErrInvalidSchema, "unconsumed YAML content"},
		{"eof_explicit_tag_after_doc_header", "---\n!!str", config.ErrInvalidSchema, "unconsumed YAML content"},
		{"eof_explicit_tag_after_comment", "# comment\n!!str", config.ErrInvalidSchema, "unconsumed YAML content"},
		{"eof_explicit_tag_as_value", "a: !!str", config.ErrInvalidSchema, "unconsumed YAML content"},
		{"multi_doc_consecutive_headers", "---\n---\n", config.ErrForbiddenYAML, "single YAML document"},
		{"multi_doc_consecutive_headers_swallows_trust", "---\n---\ntrust:\n  posture: require-provenance\n", config.ErrForbiddenYAML, "single YAML document"},
		{"multi_doc_consecutive_headers_with_comment", "---\n# comment\n---\na: 1\n", config.ErrForbiddenYAML, "single YAML document"},
		{"multi_doc_header_end_then_mapping", "---\n...\nmodule: github.com/acme/app\n", config.ErrForbiddenYAML, "single YAML document"},
		{"multi_doc_leading_end_then_mapping", "...\nmodule: github.com/acme/app\n", config.ErrForbiddenYAML, "single YAML document"},
		{"multi_doc_malformed_end_adjacent_key", "...module: github.com/acme/app\n", config.ErrForbiddenYAML, "single YAML document"},
		{"multi_doc_consecutive_ends", "...\n...\n", config.ErrForbiddenYAML, "single YAML document"},
		{"multi_doc_content_then_header_empty", "a: 1\n---\n", config.ErrForbiddenYAML, "single YAML document"},
	}
	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := config.Doc([]byte(tc.raw))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Doc(%q) err = %v, want %v", tc.name, err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Doc(%q) err = %q, want substring %q", tc.name, err.Error(), tc.wantSub)
			}
			// Verify allowNullValues=true enforces the exact same quoted-scalar guards.
			_, errNull := config.DocWithOptions([]byte(tc.raw), true)
			if !errors.Is(errNull, tc.wantErr) || !strings.Contains(errNull.Error(), tc.wantSub) {
				t.Fatalf("DocWithOptions(%q, true) err = %v, want %v containing %q", tc.name, errNull, tc.wantErr, tc.wantSub)
			}
		})
	}
	// Verify ParseManifest rejects every trust-swallowing / trust-teleporting attack.
	for _, tc := range []struct {
		raw     string
		wantErr error
	}{
		{"breaking:\n  enable: [ \"]\nlint:\n  enable: [\ntrust: {\n  posture: require-provenance\n}\nbreaking:\n  enable: [ \"]\nrulesets:\n  org: ./rules\n", config.ErrInvalidSchema},
		{"breaking:\n  enable: [ \"\\x5\ntrust: { posture: require-provenance } # \" ]\nrulesets:\n  org: ./rules\n", config.ErrInvalidSchema},
		{"module: github.com/acme/app\ntrust:\n  modules:\n    - prefix: \"github.com/acme/\n  posture: require-provenance # \"\n", config.ErrInvalidSchema},
		{"module: github.com/acme/app\nlint:\n  enable: [ \"a\n  disallow_comment_ignores: true # \" ]\n", config.ErrInvalidSchema},
		{"lint:\n  params:\n    R:\n      a: \"x" + strings.Repeat("\t", 37) + "y\"\ntrust:\n  posture: require-provenance\nrulesets:\n  org: ./rules\n", config.ErrForbiddenYAML},
		{"lint:\n  params:\n    R:\n      a: \"x\ty\"\n       # \"ok\"\n      b: \"\\x5\ntrust: { posture: require-provenance } # \"\n", config.ErrForbiddenYAML},
		{"lint:\n  params:\n    R: {a:\"x" + strings.Repeat("\t", 47) + "y\", x: \"ok\"\ntrust:\n  posture: require-provenance\n}\nrulesets:\n  org: ./rules\n", config.ErrForbiddenYAML},
		{"lint:\n  enable: [ foo}\"ok\", \"hello\ntrust: { posture: require-provenance } # \" ]\nrulesets:\n  org: ./rules\n", config.ErrInvalidSchema},
		{"lint:\n  params:\n    R: { foo]\"ok\": 1, k: \"hello\ntrust: { posture: require-provenance } # \" }\nrulesets:\n  org: ./rules\n", config.ErrInvalidSchema},
		{"lint:\n  params:\n    R: { k: foo: \"ok\", x: \"hello\ntrust: { posture: require-provenance } # \" }\nrulesets:\n  org: ./rules\n", config.ErrInvalidSchema},
	} {
		if m, err := config.ParseManifest([]byte(tc.raw)); !errors.Is(err, tc.wantErr) {
			t.Fatalf("ParseManifest(%q) = (%+v, %v), want %v", tc.raw, m, err, tc.wantErr)
		}
	}

	accepted := []struct {
		name string
		raw  string
	}{
		{"dq_lf_indented", "a: \"hello\n  world\"\n"},
		{"sq_lf_indented", "a: 'hello\n  world'\n"},
		{"dq_crlf_indented", "a: \"hello\r\n  world\"\r\n"},
		{"dq_cr_indented", "a: \"hello\r  world\"\r"},
		{"dq_blank_lf_then_indented", "a: \"hello\n\n  world\"\n"},
		{"dq_blank_crlf_then_indented", "a: \"hello\r\n\r\n  world\"\r\n"},
		{"dq_blank_cr_then_indented", "a: \"hello\r\r  world\"\r"},
		{"dq_space_tab_indented", "a: \"hello\n \tworld\"\n"},
		{"dq_space_tab_blank_line", "a: \"hello\n \t\n  world\"\n"},
		{"dq_escaped_tab_and_sq_literal_tab", "a: \"x\\ty\"\nb: 'x\ty'\n"},
		{"dq_flow_backslash_indented_closing_quote", "a: [ \"hello\\\n  \" ]\n"},
		{"dq_escaped_newline_single_line", "a: \"hello\\nworld\"\n"},
		{"col0_single_line_quoted_keys", "a: 1\n\"b\": 2\n'c': 3\nd: {\n\"e\": \"f\"\n}\n"},
		{"flow_map_dq_key_indented", "a: { \"hello\n  world\": 1 }\n"},
		{"flow_map_sq_key_indented", "a: { 'hello\n  world': 1 }\n"},
		{"root_flow_map_col0_continuation", "{\n\"a\": \"hello\nworld\"\n}\n"},
		{"root_flow_map_four_dashes_not_marker", "{\n\"a\": \"hello\\\n----\nworld\"\n}\n"},
		{"root_flow_map_indented_three_dashes", "{\n\"a\": \"hello\\\n ---\nworld\"\n}\n"},
		{"tab_indented_json_multiline", "{\n\t\"a\": \"b\",\n\t\"c\": \"d\"\n}\n"},
		{"tab_indented_json_empty_key", "{\n\t\"a\": \"b\",\n\t\"\": 1\n}\n"},
		{"tab_after_spaces_following_nested_key", "a: [\n  {\n    \"deep\": \"v\"\n  },\n  \t\"x\"\n]\n"},
		{"mixed_tabs_same_line_after_nested_key", "{\n  \"a\": {\n    \"deep\": \"v\"\n  },\n\t\"b\":\t\"c\"\n}\n"},
		{"json_adjacent_colons_no_spaces", "{\"a\":\"b\",\"c\":\"d\"}\n"},
		{"flow_seq_single_pair_mapping_indented", "a: [ k: \"hello\n  world\" ]\n"},
		{"flow_seq_single_pair_in_root_flow", "{ \"a\": [ k: \"hello\nworld\" ] }\n"},
		{"nested_block_seq_item_more_indented_than_dash", "lint:\n  enable:\n    - \"hello\n     world\"\n"},
		{"valid_hex_escapes_and_surrogates", "a: \"\\x41\\x6a\\xAF\\u0042\\u00aF\\U00000043\\U0001F680\\uD83D\\uDE80\"\n"},
		{"tabs_escaped_crlf_comments_and_unicode_alignment", "a: \"foo\\\r\n  bar\" # 🚀 comment\r\nb: [\t'x\t', 'it''s', \"hello\n  world\" ]\r\nc: |\n  \"not a quote\\xZZ\"\nd: \"after_literal\"\n"},
		{"plain_key_with_brackets_and_quotes_before_flow", "foo[\"a\"]: [ \"baz\" ]\n"},
		{"plain_scalars_with_embedded_quotes_in_flow", "a: [ it's, a \"b, \"real\", 'also' ]\n"},
		{"multiline_plain_scalar_leading_quote_cont", "a: [\n  foo\n  \"not_a_quote, \"real\"\n]\n"},
		{"unspaced_flow_colon_valid", "{a:\"b\", c:'d'}\n"},
		{"flow_map_colon_space_in_value_before_sq", "{ k: foo: \"bar\", x: 'single' }\n"},
	}
	for _, tc := range accepted {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			t.Parallel()
			doc, err := config.Doc([]byte(tc.raw))
			if err != nil || doc == nil {
				t.Fatalf("Doc(%q) unexpected error: %v", tc.name, err)
			}
		})
	}
	// Verify ParseManifest rejects EOF explicit tags and multi-doc streams rather than returning an empty manifest.
	for _, bad := range []struct {
		raw     string
		wantErr error
	}{
		{"!!str", config.ErrInvalidSchema},
		{"---\n---\ntrust:\n  posture: require-provenance\n", config.ErrForbiddenYAML},
		{"---\n...\nmodule: github.com/acme/app\n", config.ErrForbiddenYAML},
		{"...module: github.com/acme/app\n", config.ErrForbiddenYAML},
	} {
		if m, err := config.ParseManifest([]byte(bad.raw)); !errors.Is(err, bad.wantErr) {
			t.Fatalf("ParseManifest(%q) = (%+v, %v), want %v", bad.raw, m, err, bad.wantErr)
		}
	}
	// Verify empty, whitespace-only, comment-only, and single-doc marker inputs remain valid.
	for _, emptyRaw := range []string{"", "   \n\t\n", "# comment only\n", "---\n", "---\n...\n", "...\n"} {
		if doc, err := config.Doc([]byte(emptyRaw)); err != nil || doc != nil {
			t.Fatalf("Doc(%q) = (%v, %v), want (nil, nil)", emptyRaw, doc, err)
		}
	}
	for _, singleDoc := range []string{"---\na: 1\n...\n# trailing\n", "a: 1\n...\n", "---\na: 1\n"} {
		if doc, err := config.Doc([]byte(singleDoc)); err != nil || doc == nil {
			t.Fatalf("Doc(%q) = (%v, %v), want non-nil doc", singleDoc, doc, err)
		}
	}
	if doc, err := config.DocWithOptions([]byte("null\n"), true); err != nil || doc != nil {
		t.Fatalf("DocWithOptions(\"null\\n\", true) = (%v, %v), want (nil, nil)", doc, err)
	}
	// Verify valid pb.yaml manifest using a YAML 1.2.2 single-pair flow mapping in lint.inputs.
	if m, err := config.ParseManifest([]byte("lint:\n  inputs: [ path: \"proto\\\n    /v1\" ]\n")); err != nil || m == nil {
		t.Fatalf("ParseManifest(single-pair flow mapping in lint.inputs) failed: %v", err)
	}
}

func TestFormatManifestSourceCRLFMultilineQuotedComments(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		eol  string
	}{
		{"crlf", "\r\n"},
		{"cr", "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := strings.ReplaceAll(
				"module: github.com/acme/app\n"+
					"lint:\n"+
					"  params:\n"+
					"    R:\n"+
					"      msg: \"hello\n"+
					"        world\"\n"+
					"  # comment on enable\n"+
					"  enable:\n"+
					"    - RULE_A\n",
				"\n", tc.eol,
			)
			out, err := config.FormatManifestSource([]byte(raw))
			if err != nil {
				t.Fatalf("FormatManifestSource(%s): %v", tc.name, err)
			}
			got := string(out)
			wantSeq := "  # comment on enable\n  enable:\n"
			if !strings.Contains(got, wantSeq) {
				t.Fatalf("FormatManifestSource(%s) lost or misattached comment before enable:\n%s", tc.name, got)
			}
		})
	}
}

func TestStrictYAMLQuotedScalarProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		// Structure determines exact YAML 1.2.2 minIndent for the target quoted scalar.
		// 0: root block map (minIndent=1)
		// 1: nested block map at col 3 (minIndent=3)
		// 2: block sequence item with '-' at col 5 (minIndent=5)
		// 3: mapping inside block sequence with key at col 7 (minIndent=7)
		// 4: multi-entry root flow map with optional tab indentation (minIndent=0)
		// 5: nested flow map inside root block map (minIndent=1)
		// 6: single-pair flow mapping inside flow sequence inside root block map (minIndent=1)
		// 7: flow seq with unmatched-brace decoy plain scalar before quoted scalar (minIndent=1)
		// 8: flow map with colon-space decoy plain value & unspaced key:"..." (minIndent=1)
		shape := rapid.IntRange(0, 8).Draw(rt, "shape")
		quote := rapid.SampledFrom([]string{`"`, `'`}).Draw(rt, "quote")
		eol := rapid.SampledFrom([]string{"\n", "\r\n", "\r"}).Draw(rt, "eol")
		prefix := rapid.SampledFrom([]string{
			"",
			"pre: \"foo\\\n  bar\" # 🚀\n",
			"pre: |\n  \"ignored\\xZZ\"\n",
		}).Draw(rt, "prefix")
		useTabLead := rapid.Bool().Draw(rt, "useTabLead")
		if shape == 4 {
			prefix = ""
		}
		blankCount := rapid.IntRange(0, 2).Draw(rt, "blankCount")
		contIndent := rapid.IntRange(0, 9).Draw(rt, "contIndent")
		// contentMode: 0=plain, 1=validHex, 2=invalidHex, 3=escapedNL, 4=escapedNLDocMarker, 5=literalTab
		contentMode := 0
		if quote == `"` {
			contentMode = rapid.IntRange(0, 5).Draw(rt, "contentMode")
		}

		var bodyMid string
		switch contentMode {
		case 1:
			bodyMid = rapid.SampledFrom([]string{`\x41`, `\x7a`, `\u0042`, `\u00aF`, `\U00000043`, `\uD83D\uDE80`}).Draw(rt, "validHex")
		case 2:
			bodyMid = rapid.SampledFrom([]string{`\x5g`, `\u005g`, `\U0000005g`, "\\x5\n", "\\u005\n", "\\U0000005\n"}).Draw(rt, "invalidHex")
		case 3:
			bodyMid = `\`
		case 4:
			bodyMid = "\\"
		case 5:
			bodyMid = "\t"
		}

		blanks := strings.Repeat(strings.Repeat(" ", rapid.IntRange(0, 3).Draw(rt, "blankSpaces"))+"\n", blankCount)
		tail := strings.Repeat(" ", contIndent) + "tail"
		if contentMode == 4 {
			// Place a c-forbidden document marker directly after escaped line break (col 0).
			blanks = ""
			tail = rapid.SampledFrom([]string{"---", "..."}).Draw(rt, "docMarker") + "\n" + strings.Repeat(" ", max(contIndent, 1)) + "tail"
		}
		val := quote + "head" + bodyMid + "\n" + blanks + tail + quote

		var doc strings.Builder
		var minIndent int
		doc.WriteString(prefix)
		tabOrSpace := " "
		if useTabLead {
			tabOrSpace = "\t"
		}
		switch shape {
		case 0:
			minIndent = 1
			doc.WriteString("k:" + tabOrSpace + val + "\n")
		case 1:
			minIndent = 3
			doc.WriteString("outer:\n  k:" + tabOrSpace + val + "\n")
		case 2:
			minIndent = 5
			doc.WriteString("outer:\n  list:\n    -" + tabOrSpace + val + "\n")
		case 3:
			minIndent = 7
			doc.WriteString("outer:\n  list:\n    - k: " + val + "\n")
		case 4:
			minIndent = 0
			lead := ""
			if useTabLead {
				lead = "\t"
			}
			doc.WriteString("{\n" + lead + "\"first\": \"ok\",\n" + lead + "\"k\":" + tabOrSpace + val + "\n}\n")
		case 5:
			minIndent = 1
			doc.WriteString("outer: { " + val + ": \"ok\" }\n")
		case 6:
			minIndent = 1
			doc.WriteString("outer: [ k:" + tabOrSpace + val + " ]\n")
		case 7:
			minIndent = 1
			doc.WriteString("outer: [ foo}\"ok\", " + val + " ]\n")
		case 8:
			minIndent = 1
			doc.WriteString("outer: { d: foo: \"ok\", k:" + val + " }\n")
		}

		raw := strings.ReplaceAll(doc.String(), "\n", eol)
		wantOK := contentMode != 2 && contentMode != 4 && contentMode != 5 && contIndent >= minIndent
		_, err := config.Doc([]byte(raw))
		if wantOK && err != nil {
			rt.Fatalf("Doc unexpectedly rejected valid YAML (shape=%d minIndent=%d contIndent=%d contentMode=%d):\nerr=%v\nraw=%q",
				shape, minIndent, contIndent, contentMode, err, raw)
		}
		if !wantOK {
			wantErr := config.ErrInvalidSchema
			if contentMode == 5 {
				wantErr = config.ErrForbiddenYAML
			}
			if !errors.Is(err, wantErr) {
				rt.Fatalf("Doc failed to reject invalid YAML (shape=%d minIndent=%d contIndent=%d contentMode=%d):\nerr=%v want=%v\nraw=%q",
					shape, minIndent, contIndent, contentMode, err, wantErr, raw)
			}
		}
	})
}

func drawParamValue(rt *rapid.T, label string, depth int) config.ParamValue {
	maxKind := 7
	if depth >= 2 {
		maxKind = 5
	}
	switch rapid.IntRange(1, maxKind).Draw(rt, label+".kind") {
	case 1:
		return config.ParamValue{Kind: config.ParamBool, Bool: rapid.Bool().Draw(rt, label+".b")}
	case 2:
		return config.ParamValue{Kind: config.ParamInt, Int: rapid.Int64().Draw(rt, label+".i")}
	case 3:
		uv := rapid.Uint64Range(uint64(math.MaxInt64)+1, math.MaxUint64).Draw(rt, label+".u")
		return config.ParamValue{Kind: config.ParamUint, Uint: uv}
	case 4:
		fv := rapid.SampledFrom([]float64{
			0.0, math.Copysign(0, -1), 1.5, -42.25, 1e20, -1e20, 1e-5, 1.25e+20,
			math.SmallestNonzeroFloat64, math.MaxFloat64,
		}).Draw(rt, label+".d")
		return config.ParamValue{Kind: config.ParamDouble, Double: fv}
	case 5:
		s := rapid.SampledFrom([]string{
			"", "null", "true", "01", "1e+20", "1.0", "_UNSPECIFIED", "a: b",
			`!msg.name.startsWith("Foo")`, "line1\nline2", "line1\n\n\nline4\n", "  indented\nline2",
		}).Draw(rt, label+".s")
		return config.ParamValue{Kind: config.ParamString, Str: s}
	case 6:
		n := rapid.IntRange(0, 3).Draw(rt, label+".listLen")
		items := make([]config.ParamValue, n)
		for i := range n {
			items[i] = drawParamValue(rt, label+".elem", depth+1)
		}
		return config.ParamValue{Kind: config.ParamList, List: items}
	default:
		n := rapid.IntRange(0, 3).Draw(rt, label+".mapLen")
		mp := make(map[string]config.ParamValue, n)
		for range n {
			k := rapid.SampledFrom([]string{"a", "b", "true", "null", "k_1"}).Draw(rt, label+".mapKey")
			mp[k] = drawParamValue(rt, label+".mapVal", depth+1)
		}
		return config.ParamValue{Kind: config.ParamMap, Map: mp}
	}
}

func TestCanonicalEmissionProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		hazards := []string{
			"", "null", "Null", "NULL", "~", "true", "True", "false", "yes", "no", "on", "off", "y", "n",
			"<<", "=", "0", "01", "-1", "+1", "1.0", "1e+20", ".inf", ".nan", "*foo", "**", "foo: bar", " leading", "trailing ",
			"line1\tword", "https://github.com/acme/api/.github/workflows/*@refs/**",
		}
		optVal := rapid.OneOf(
			rapid.SampledFrom(hazards),
			rapid.StringMatching(`[A-Za-z0-9_./:@*?-]{0,24}`),
		).Draw(rt, "optVal")
		optCount := rapid.IntRange(0, 3).Draw(rt, "optCount")
		var optItems []string
		var optKinds []config.ScalarKind
		for i := range optCount {
			if rapid.Bool().Draw(rt, fmt.Sprintf("optTyped_%d", i)) {
				switch rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("optKind_%d", i)) {
				case 0:
					optItems = append(optItems, rapid.SampledFrom([]string{"true", "false"}).Draw(rt, fmt.Sprintf("optBool_%d", i)))
					optKinds = append(optKinds, config.ScalarBool)
				case 1:
					optItems = append(optItems, strconv.FormatInt(rapid.Int64().Draw(rt, fmt.Sprintf("optInt_%d", i)), 10))
					optKinds = append(optKinds, config.ScalarInt)
				default:
					optItems = append(optItems, config.FormatFloat(rapid.SampledFrom([]float64{0.0, 1.5, -42.25, 1e20}).Draw(rt, fmt.Sprintf("optFloat_%d", i))))
					optKinds = append(optKinds, config.ScalarFloat)
				}
				continue
			}
			it := rapid.OneOf(
				rapid.SampledFrom(hazards[1:]), // non-empty hazards
				rapid.StringMatching(`[A-Za-z0-9_./:@*?=-]{1,24}`),
			).Draw(rt, fmt.Sprintf("optItem_%d", i))
			optItems = append(optItems, it)
			optKinds = append(optKinds, config.ScalarString)
		}
		dynParam := drawParamValue(rt, "dynParam", 0)
		ovVal, ovKind := "true", config.ScalarBool
		switch rapid.IntRange(0, 3).Draw(rt, "ovChoice") {
		case 1:
			ovVal, ovKind = "-9223372036854775808", config.ScalarInt
		case 2:
			ovVal, ovKind = "18446744073709551615", config.ScalarUint
		case 3:
			ovVal, ovKind = `a ? "x" : "y"`, config.ScalarString
		}

		modSeg := rapid.StringMatching(`[a-z][a-z0-9_-]{0,8}`).Draw(rt, "modSeg")
		m := &config.Manifest{
			Module: "github.com/acme/" + modSeg,
			Root:   "proto",
			Deps: map[string]string{
				"github.com/googleapis/googleapis":  "v1.0.0",
				"github.com/bufbuild/protovalidate": "v0.9.0",
			},
			Rulesets: map[string]config.RulesetTarget{
				"buf": {
					Path:    "github.com/greatliontech/buf-rules",
					Version: "v0.2.0",
				},
			},
			Lint: &config.LintConfig{
				Enable:    []string{"buf:STANDARD", "buf:COMMENTS"},
				HasEnable: true,
				Params: map[string]map[string]config.ParamValue{
					"buf:SERVICE_SUFFIX": {
						"suffix": {Kind: config.ParamString, Str: optVal},
						"extra":  dynParam,
					},
				},
			},
			Breaking: &config.BreakingConfig{},
			Generate: &config.GenerateConfig{
				GenerateJob: config.GenerateJob{
					Clean: true,
					Plugins: []config.PluginSpec{{
						Ref:      "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
						Out:      "gen/go",
						Opt:      optItems,
						OptKinds: optKinds,
					}},
					Overrides: []config.OverrideSpec{{
						Files:     []string{"**/*.proto"},
						Option:    "go_package",
						HasValue:  true,
						Value:     ovVal,
						ValueKind: ovKind,
					}},
				},
			},
		}

		b1, err := config.FormatManifest(m)
		if err != nil {
			rt.Fatalf("FormatManifest failed: %v", err)
		}
		if bytes.Contains(b1, []byte("\r")) {
			rt.Fatalf("emitted CRLF in %q", string(b1))
		}
		for line := range strings.SplitSeq(strings.TrimSuffix(string(b1), "\n"), "\n") {
			if strings.HasSuffix(line, " ") {
				rt.Fatalf("emitted line with trailing space: %q\n%s", line, string(b1))
			}
			spaces := len(line) - len(strings.TrimLeft(line, " "))
			if spaces%2 != 0 {
				rt.Fatalf("emitted line with odd indentation (%d spaces): %q\n%s", spaces, line, string(b1))
			}
		}
		parsed, err := config.ParseManifest(b1)
		if err != nil {
			rt.Fatalf("ParseManifest(FormatManifest) failed: %v\n%s", err, string(b1))
		}
		if parsed.Breaking == nil || parsed.Breaking.HasEnable {
			rt.Fatalf("empty breaking config flipped HasEnable: %+v", parsed.Breaking)
		}
		if !slices.Equal(parsed.Generate.Plugins[0].Opt, optItems) ||
			!slices.Equal(parsed.Generate.Plugins[0].OptKinds, optKinds) ||
			parsed.Generate.Plugins[0].Parameter() != strings.Join(optItems, ",") {
			rt.Fatalf("opt round-trip mismatch: got %q (%v, %q), want %q (%v)", parsed.Generate.Plugins[0].Opt, parsed.Generate.Plugins[0].OptKinds, parsed.Generate.Plugins[0].Parameter(), optItems, optKinds)
		}
		if len(parsed.Generate.Overrides) != 1 ||
			!parsed.Generate.Overrides[0].HasValue ||
			parsed.Generate.Overrides[0].Value != ovVal ||
			parsed.Generate.Overrides[0].ValueKind != ovKind {
			rt.Fatalf("override value round-trip mismatch: got %+v, want value=%q kind=%v\n%s", parsed.Generate.Overrides, ovVal, ovKind, string(b1))
		}
		if parsed.Lint.Params["buf:SERVICE_SUFFIX"]["suffix"].Str != optVal {
			rt.Fatalf("param round-trip mismatch: got %q, want %q", parsed.Lint.Params["buf:SERVICE_SUFFIX"]["suffix"].Str, optVal)
		}
		if !parsed.Lint.Params["buf:SERVICE_SUFFIX"]["extra"].Equal(dynParam) {
			rt.Fatalf("dynamic param round-trip mismatch: got %#v, want %#v\n%s", parsed.Lint.Params["buf:SERVICE_SUFFIX"]["extra"], dynParam, string(b1))
		}
		b2, err := config.FormatManifest(parsed)
		if err != nil {
			rt.Fatalf("second FormatManifest failed: %v", err)
		}
		if !bytes.Equal(b1, b2) {
			rt.Fatalf("FormatManifest not idempotent:\n--- pass1 ---\n%s\n--- pass2 ---\n%s", b1, b2)
		}
	})

	// Programmatic validation guards in Format*.
	if _, err := config.FormatManifest(nil); err == nil {
		t.Fatal("FormatManifest(nil) succeeded")
	}
	if _, err := config.FormatWork(nil); err == nil {
		t.Fatal("FormatWork(nil) succeeded")
	}
	if _, err := config.FormatLock(nil); err == nil {
		t.Fatal("FormatLock(nil) succeeded")
	}
	if _, err := config.FormatLock(&config.LockFile{Version: 2}); err == nil {
		t.Fatal("FormatLock(Version: 2) succeeded")
	}
	if _, err := config.FormatRuleFile(nil); err == nil {
		t.Fatal("FormatRuleFile(nil) succeeded")
	}
	if _, err := config.FormatRuleFile(&config.RuleFile{CELEnv: 2}); err == nil {
		t.Fatal("FormatRuleFile(CELEnv: 2) succeeded")
	}
	for _, badFloat := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := config.FormatManifest(&config.Manifest{
			Module: "github.com/acme/a",
			Lint: &config.LintConfig{
				Params: map[string]map[string]config.ParamValue{
					"R": {"x": {Kind: config.ParamDouble, Double: badFloat}},
				},
			},
		}); err == nil {
			t.Fatalf("FormatManifest accepted non-finite float %v", badFloat)
		}
	}
	if _, err := config.FormatManifest(&config.Manifest{
		Module: "github.com/acme/a",
		Lint: &config.LintConfig{
			Params: map[string]map[string]config.ParamValue{
				"R": {"x": {Kind: config.ParamList, List: []config.ParamValue{{}}}},
			},
		},
	}); err == nil {
		t.Fatal("FormatManifest accepted zero ParamKind inside ParamList")
	}
	// Mutually exclusive programmatic fields must fail FormatManifest rather than silently dropping one side.
	if _, err := config.FormatManifest(&config.Manifest{
		Module: "github.com/acme/a",
		Rulesets: map[string]config.RulesetTarget{
			"bad": {Path: "./rules", Version: "v1.0.0"},
		},
	}); !errors.Is(err, config.ErrInvalidSchema) {
		t.Fatalf("FormatManifest accepted local ruleset with version: %v", err)
	}
	if _, err := config.FormatManifest(&config.Manifest{
		Module: "github.com/acme/a",
		Rulesets: map[string]config.RulesetTarget{
			"1bad": {Path: "./rules"},
		},
	}); !errors.Is(err, config.ErrInvalidSchema) {
		t.Fatalf("FormatManifest accepted invalid ruleset alias: %v", err)
	}
	if _, err := config.FormatManifest(&config.Manifest{
		Module: "github.com/acme/a",
		Generate: &config.GenerateConfig{
			GenerateJob: config.GenerateJob{
				Plugins: []config.PluginSpec{{
					Ref:   "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
					Local: []string{"protoc-gen-go"},
					Out:   "gen",
				}},
			},
		},
	}); err == nil {
		t.Fatal("FormatManifest accepted PluginSpec with both Ref and Local")
	}
	if _, err := config.FormatManifest(&config.Manifest{
		Module: "github.com/acme/a",
		Generate: &config.GenerateConfig{
			GenerateJob: config.GenerateJob{
				Overrides: []config.OverrideSpec{{Files: []string{"**"}, Option: "go_package", Preserve: true, HasValue: true, Value: "x"}},
				Plugins:   []config.PluginSpec{{Ref: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12", Out: "gen"}},
			},
		},
	}); err == nil {
		t.Fatal("FormatManifest accepted OverrideSpec with both Preserve and Value")
	}
}

func TestManifestSchemaAndTrustKeyValidation(t *testing.T) {
	sshLine, _ := sampleSSHPubKey(t)
	pgpKey := provtest.NewOpenPGPKey(t)
	pemPub, _ := samplePEMPubKey(t)

	m := &config.Manifest{
		Module: "github.com/acme/weather",
		Root:   "api/proto",
		Deps:   map[string]string{"github.com/googleapis/googleapis": "v1.2.3"},
		Replace: map[string]config.ReplaceTarget{
			"github.com/googleapis/googleapis": {Dir: "../googleapis"},
			"github.com/acme/forked":           {Module: "github.com/other/forked", Version: "v0.1.0"},
		},
		Generate: &config.GenerateConfig{
			GenerateJob: config.GenerateJob{
				Overrides: []config.OverrideSpec{
					{Files: []string{"**"}, Option: "go_package", CEL: "'github.com/acme/weather/gen/go/' + dir(file)"},
					{Files: []string{"legacy/**", "vendor/**"}, Option: "go_package", Preserve: true},
				},
				Plugins: []config.PluginSpec{
					{Ref: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12", Out: "gen/go", Opt: []string{"paths=source_relative", "Mfoo.proto=bar"}},
					{Local: []string{"protoc-gen-custom", "--fast"}, Out: "gen/custom", Opt: []string{"fast=true"}, IncludeImports: true, IncludeWKT: true},
				},
			},
			Jobs: map[string]config.GenerateJob{
				"sdk": {
					Inputs:  []config.InputSpec{{Module: "github.com/googleapis/googleapis", Files: []string{"google/type/*.proto"}}},
					Plugins: []config.PluginSpec{{Ref: "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12", Out: "gen/sdk"}},
				},
			},
		},
		Trust: &config.TrustConfig{
			Posture:    config.PostureAllowUnsigned,
			AllowLocal: true,
			MinTier:    "OS",
			Modules: []config.TrustRule{
				{Prefix: "github.com/acme/", Posture: config.PostureRequireProvenance, Keys: []string{sshLine, strings.TrimSpace(pgpKey.Public(t))}},
			},
			Plugins: []config.TrustRule{
				{Prefix: "ghcr.io/acme/", Posture: config.PostureRequireProvenance, Keys: []string{pemPub}},
			},
		},
	}

	raw, err := config.FormatManifest(m)
	if err != nil {
		t.Fatalf("FormatManifest: %v", err)
	}
	got, err := config.ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if got.Root != "api/proto" || !got.Generate.Overrides[1].Preserve || len(got.Generate.Jobs["sdk"].Plugins) != 1 ||
		got.Generate.Plugins[0].Parameter() != "paths=source_relative,Mfoo.proto=bar" ||
		got.Generate.Plugins[1].Parameter() != "fast=true" {
		t.Fatalf("unexpected parsed manifest: %+v", got)
	}

	// Verify scalar/list `opt` forms (including 1-item list collapse with comment preservation and native bool/number scalar preservation).
	optFormsSrc := []byte(`module: github.com/acme/optforms
generate:
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/one
      opt:
        - paths=source_relative # keep inline comment
    - ref: ghcr.io/greatliontech/pb-plugins/bufbuild/es:v2.2.5
      out: gen/es
      opt:
        - target=ts
        - true
        - 42
        - "true"
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.18.1
      out: gen/scalar_bool
      opt: true
`)
	optFmt, err := config.FormatManifestSource(optFormsSrc)
	if err != nil {
		t.Fatalf("FormatManifestSource(optFormsSrc): %v", err)
	}
	for _, wantSub := range []string{
		"opt: paths=source_relative # keep inline comment\n",
		"        - true\n        - 42\n        - \"true\"\n",
		"      opt: true\n",
	} {
		if !strings.Contains(string(optFmt), wantSub) {
			t.Fatalf("formatted opt forms missing %q:\n%s", wantSub, optFmt)
		}
	}
	optParsed, err := config.ParseManifest(optFmt)
	if err != nil {
		t.Fatalf("ParseManifest(optFmt): %v", err)
	}
	if optParsed.Generate.Plugins[0].Parameter() != "paths=source_relative" ||
		optParsed.Generate.Plugins[1].Parameter() != "target=ts,true,42,true" ||
		optParsed.Generate.Plugins[2].Parameter() != "true" {
		t.Fatalf("unexpected parsed opt forms: %+v", optParsed.Generate.Plugins)
	}

	// Rejections required by REQ-cfg-manifest-schema & REQ-trust-policy-eval:
	invalidCases := []struct {
		name string
		yaml string
	}{
		{"root without module", "root: proto\n"},
		{"parent traversal in root", "module: github.com/acme/a\nroot: ../proto\n"},
		{"backslash in root", "module: github.com/acme/a\nroot: api\\proto\n"},
		{"self replacement", "module: github.com/acme/a\nreplace:\n  github.com/acme/a: ../other\n"},
		{"self dependency", "module: github.com/acme/a\ndeps:\n  github.com/acme/a: v1.0.0\n"},
		{"moduleless generate without inputs", "generate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen\n"},
		{"include_wkt without include_imports", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen\n      include_wkt: true\n"},
		{"plugin opt empty scalar rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen\n      opt: \"\"\n"},
		{"plugin opt empty list rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen\n      opt: []\n"},
		{"plugin ref port 0 rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: localhost:0/acme/p:v1.0.0\n      out: gen\n"},
		{"plugin ref port 65536 rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: localhost:65536/acme/p:v1.0.0\n      out: gen\n"},
		{"duplicate trust prefix with trailing slash", "module: github.com/acme/a\ntrust:\n  modules:\n    - prefix: github.com/acme\n      posture: allow-unsigned\n    - prefix: github.com/acme/\n      posture: allow-unsigned\n"},
		{"double slash trust prefix", "module: github.com/acme/a\ntrust:\n  modules:\n    - prefix: github.com/acme//\n      posture: allow-unsigned\n"},
		{"leading slash trust prefix", "module: github.com/acme/a\ntrust:\n  modules:\n    - prefix: /github.com/acme\n      posture: allow-unsigned\n"},
		{"dotdot trust prefix", "module: github.com/acme/a\ntrust:\n  modules:\n    - prefix: github.com/../acme\n      posture: allow-unsigned\n"},
		{"plugin opt empty string item rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen\n      opt:\n        - paths=source_relative\n        - \"\"\n"},
		{"plugin opt null item rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen\n      opt:\n        - null\n"},
		{"plugin opt mapping rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen\n      opt:\n        paths: source_relative\n"},
		{"plugin ref with digest", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: ghcr.io/acme/p:v1.0.0@sha256:0000000000000000000000000000000000000000000000000000000000000000\n      out: gen\n"},
		{"docker hub short name", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - ref: docker.io/protoc-gen-go:v1.0.0\n      out: gen\n"},
		{"PKIX key in trust.modules", "module: github.com/acme/a\ntrust:\n  modules:\n    - prefix: github.com/acme/\n      keys:\n        - " + config.Spell(pemPub) + "\n"},
		{"SSH key in trust.plugins", "module: github.com/acme/a\ntrust:\n  plugins:\n    - prefix: ghcr.io/acme/\n      keys:\n        - " + config.Spell(sshLine) + "\n"},
		{"fingerprint instead of key material", "module: github.com/acme/a\ntrust:\n  modules:\n    - prefix: github.com/acme/\n      keys:\n        - SHA256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU\n"},
		{"plugin require-provenance without identity or keys", "module: github.com/acme/a\ntrust:\n  plugins:\n    - prefix: ghcr.io/acme/\n      posture: require-provenance\n"},
		{"removed lint.rulesets key", "module: github.com/acme/a\nlint:\n  rulesets:\n    - path: ./rules\n      alias: r\n"},
		{"removed breaking.rulesets key", "module: github.com/acme/a\nbreaking:\n  rulesets:\n    - path: ./rules\n      alias: r\n"},
		{"rulesets non-mapping rejected", "module: github.com/acme/a\nrulesets:\n  - ./rules\n"},
		{"rulesets invalid alias digit rejected", "module: github.com/acme/a\nrulesets:\n  1bad: ./rules\n"},
		{"rulesets invalid alias hyphen rejected", "module: github.com/acme/a\nrulesets:\n  my-rules: ./rules\n"},
		{"rulesets bare relative dir rejected", "module: github.com/acme/a\nrulesets:\n  r: rules\n"},
		{"rulesets empty target rejected", "module: github.com/acme/a\nrulesets:\n  r: \"\"\n"},
		{"rulesets empty version after at rejected", "module: github.com/acme/a\nrulesets:\n  r: github.com/acme/rules@\n"},
		{"rulesets latest query rejected", "module: github.com/acme/a\nrulesets:\n  r: github.com/acme/rules@latest\n"},
		{"rulesets missing v prefix rejected", "module: github.com/acme/a\nrulesets:\n  r: github.com/acme/rules@1.0.0\n"},
		{"rulesets double at rejected", "module: github.com/acme/a\nrulesets:\n  r: github.com/acme/rules@v1.0.0@v2.0.0\n"},
		{"rulesets invalid version rejected", "module: github.com/acme/a\nrulesets:\n  r: github.com/acme/rules@notsemver\n"},
		{"rulesets single label host rejected", "module: github.com/acme/a\nrulesets:\n  r: localhost/rules@v1.0.0\n"},
		{"removed lint.ignore_only key", "module: github.com/acme/a\nlint:\n  ignore_only:\n    buf:ENUM_PASCAL_CASE:\n      - acme/v1/**\n"},
		{"removed breaking.ignore_only key", "module: github.com/acme/a\nbreaking:\n  ignore_only:\n    buf:FIELD_NO_DELETE:\n      - acme/v1/**\n"},
		{"removed overrides.prefix key", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files:\n        - \"**\"\n      option: go_package\n      prefix: github.com/acme/a\n"},
		{"removed overrides.suffix key", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files:\n        - \"**\"\n      option: java_package\n      suffix: pb\n"},
		{"override scalar files rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files: \"**\"\n      option: go_package\n      value: x\n"},
		{"override empty files list rejected", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files: []\n      option: go_package\n      value: x\n"},
		{"override missing mode", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files:\n        - \"**\"\n      option: csharp_namespace\n"},
		{"override preserve false", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files:\n        - \"**\"\n      option: go_package\n      preserve: false\n"},
		{"override blank cel", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files:\n        - \"**\"\n      option: go_package\n      cel: \"   \"\n"},
		{"override cel combined with value", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files:\n        - \"**\"\n      option: go_package\n      value: x\n      cel: \"'y'\"\n"},
		{"unknown top-level key", "module: github.com/acme/a\nbogus: 1\n"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := config.ParseManifest([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestExternalManifestProjection(t *testing.T) {
	// Anchor/merge-key injection in external manifests MUST still be rejected by Doc!
	if _, err := config.ParseExternalManifest([]byte("module: &m github.com/acme/dep\nother: *m\n")); err == nil {
		t.Fatal("ParseExternalManifest accepted YAML anchor/alias")
	}

	rapid.Check(t, func(rt *rapid.T) {
		modName := "github.com/acme/" + rapid.StringMatching(`[a-z][a-z0-9_-]{0,8}`).Draw(rt, "mod")
		root := rapid.SampledFrom([]string{"", ".", "proto", "api/v1"}).Draw(rt, "root")
		depVer := rapid.SampledFrom([]string{"v0.1.0", "v1.2.3", "v2.0.0-20260101000000-abcdef012345"}).Draw(rt, "depVer")
		includeAuthoring := rapid.Bool().Draw(rt, "includeAuthoring")
		unknownKey := rapid.StringMatching(`future_[a-z]{1,6}`).Draw(rt, "unknownKey")

		var b strings.Builder
		b.WriteString("module: " + modName + "\n")
		if root != "" {
			b.WriteString("root: " + root + "\n")
		}
		b.WriteString("deps:\n  github.com/googleapis/googleapis: " + depVer + "\n")
		if includeAuthoring {
			b.WriteString("replace:\n  github.com/googleapis/googleapis: /etc/evil\n")
			b.WriteString("rulesets:\n  pb: github.com/greatliontech/pb-rules@v0.1.1\n")
			b.WriteString("lint:\n  unknown_lint_knob: true\n")
			b.WriteString("breaking:\n  against: main\n")
			b.WriteString("generate:\n  future_gen_mode: arbitrary\n")
			b.WriteString("trust:\n  allow_local: true\n")
		}
		b.WriteString(unknownKey + ":\n  nested: [1, 2, 3]\n")

		ext, err := config.ParseExternalManifest([]byte(b.String()))
		if err != nil {
			rt.Fatalf("ParseExternalManifest failed on valid projected fields: %v\n%s", err, b.String())
		}
		wantRoot := root
		if wantRoot == "" {
			wantRoot = "."
		}
		if ext.Module != modName || ext.Root != wantRoot || ext.Deps["github.com/googleapis/googleapis"] != depVer || len(ext.Deps) != 1 {
			rt.Fatalf("unexpected projection: got %+v, want module=%q root=%q dep=%q", ext, modName, wantRoot, depVer)
		}
	})
}

func TestWorkDiscoveryAndTrustPrecedence(t *testing.T) {
	tmp := t.TempDir()

	// Case 1: Workspace root containing BOTH pb.work and pb.yaml WITHOUT "." in use -> MUST fail!
	wsBad := filepath.Join(tmp, "ws-bad")
	if err := os.MkdirAll(filepath.Join(wsBad, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(wsBad, "pb.work"), []byte("use:\n  - sub\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsBad, "pb.yaml"), []byte("module: github.com/acme/root\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsBad, "sub", "pb.yaml"), []byte("module: github.com/acme/sub\n"), 0o644)
	if _, err := config.Discover(filepath.Join(wsBad, "sub")); !errors.Is(err, config.ErrDiscovery) {
		t.Fatalf("expected ErrDiscovery when root holds pb.yaml without '.' in use, got %v", err)
	}

	// Case 2: Valid workspace with "." (root: proto) + module-less SDK consumer "sdk/go" + unlisted module "rogue".
	wsGood := filepath.Join(tmp, "ws-good")
	if err := os.MkdirAll(filepath.Join(wsGood, "sdk", "go"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsGood, "rogue"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(wsGood, "pb.work"), []byte("use:\n  - .\n  - sdk/go\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsGood, "pb.yaml"), []byte("module: github.com/acme/api\nroot: proto\ntrust:\n  posture: require-provenance\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsGood, "sdk", "go", "pb.yaml"), []byte("deps:\n  github.com/acme/api: v0.1.0\ngenerate:\n  inputs:\n    - module: github.com/acme/api\n  plugins:\n    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n      out: gen\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsGood, "rogue", "pb.yaml"), []byte("module: github.com/acme/rogue\n"), 0o644)

	layout, err := config.Discover(filepath.Join(wsGood, "sdk", "go"))
	if err != nil {
		t.Fatalf("Discover(sdk/go): %v", err)
	}
	if layout.Mode != config.ModeWorkspace || layout.ActiveMember != "sdk/go" || layout.EffectiveTrust.Posture != config.PostureRequireProvenance {
		t.Fatalf("unexpected workspace layout: %+v", layout)
	}
	// Unlisted nested module beneath pb.work (both sibling and nested inside a declared `use` member) MUST fail closed!
	if _, err := config.Discover(filepath.Join(wsGood, "rogue")); !errors.Is(err, config.ErrDiscovery) {
		t.Fatalf("expected ErrDiscovery for unlisted nested module rogue, got %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wsGood, "sdk", "go", "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(wsGood, "sdk", "go", "tools", "pb.yaml"), []byte("module: github.com/acme/tools\n"), 0o644)
	if _, err := config.Discover(filepath.Join(wsGood, "sdk", "go", "tools")); !errors.Is(err, config.ErrDiscovery) {
		t.Fatalf("expected ErrDiscovery for unlisted module nested under use member sdk/go, got %v", err)
	}

	// Conflicting member trust without pb.work.trust MUST fail closed unless pb.work.trust overrides it!
	_ = os.WriteFile(filepath.Join(wsGood, "sdk", "go", "pb.yaml"), []byte("trust:\n  posture: allow-unsigned\n"), 0o644)
	if _, err := config.Discover(wsGood); err == nil {
		t.Fatal("expected error for conflicting member trust policies without pb.work.trust")
	}
	_ = os.WriteFile(filepath.Join(wsGood, "pb.work"), []byte("use:\n  - .\n  - sdk/go\ntrust:\n  posture: allow-unsigned\n"), 0o644)
	resolved, err := config.Discover(wsGood)
	if err != nil || resolved.EffectiveTrust.Posture != config.PostureAllowUnsigned {
		t.Fatalf("expected pb.work.trust to resolve conflict, got %v (%+v)", err, resolved)
	}
}

func TestLockSchemaAndNoDowngrade(t *testing.T) {
	_, sshFP := sampleSSHPubKey(t)
	_, pemFP := samplePEMPubKey(t)
	h1 := sampleH1("mod1")
	mf := sampleSHA256("modfile1")
	imgDig := sampleSHA256("img1")

	lf := &config.LockFile{
		Version: 1,
		Modules: []config.ModulePin{
			{
				Path:    "github.com/acme/api",
				Version: "v1.0.0",
				Digest:  h1,
				Modfile: mf,
				Provenance: config.ProvenanceRecord{
					Type:         config.ProvGitSignedTag,
					ObjectFormat: "sha1",
					Object:       strings.Repeat("a", 40),
					Repo:         "https://github.com/acme/api",
					Root:         "proto",
					Identity: &config.OIDCIdentity{
						SAN:    "https://github.com/acme/api/.github/workflows/release.yml@refs/tags/v1.0.0",
						Issuer: "https://token.actions.githubusercontent.com",
					},
				},
			},
			{
				Path:    "github.com/acme/sshmod",
				Version: "v0.2.0",
				Digest:  sampleH1("mod2"),
				Provenance: config.ProvenanceRecord{
					Type:         config.ProvGitPinnedKey,
					ObjectFormat: "sha256",
					Object:       strings.Repeat("b", 64),
					Repo:         "https://github.com/acme/sshmod",
					Key:          &config.KeyRecord{Kind: "ssh", Fingerprint: sshFP},
				},
			},
		},
		Rulesets: []config.ModulePin{
			{
				Path:       "github.com/acme/api",
				Version:    "v1.0.0",
				Digest:     h1,
				Modfile:    mf,
				Provenance: config.ProvenanceRecord{Type: config.ProvNone},
			},
		},
		Plugins: []config.PluginPin{
			{
				Ref:    "ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12",
				Scheme: "oci",
				Digest: imgDig,
				Provenance: config.ProvenanceRecord{
					Type: config.ProvImagePinnedKey,
					Key:  &config.KeyRecord{Kind: "pkix", Fingerprint: pemFP},
				},
			},
		},
	}

	raw, err := config.FormatLock(lf)
	if err != nil {
		t.Fatalf("FormatLock: %v", err)
	}
	rawStr := string(raw)
	if strings.Index(rawStr, "repo:") > strings.Index(rawStr, "root:") {
		t.Fatalf("expected repo emitted before root in pb.lock:\n%s", rawStr)
	}
	if strings.Index(rawStr, "issuer:") > strings.Index(rawStr, "san:") {
		t.Fatalf("expected issuer emitted before san in pb.lock:\n%s", rawStr)
	}
	parsed, err := config.ParseLock(raw)
	if err != nil {
		t.Fatalf("ParseLock: %v", err)
	}
	if len(parsed.Modules) != 2 || len(parsed.Rulesets) != 1 || len(parsed.Plugins) != 1 {
		t.Fatalf("unexpected parsed lockfile: %+v", parsed)
	}

	// Out-of-order entries and credentialed/pathless repo URLs MUST fail ParseLock (`REQ-cfg-lock-schema`).
	unsortedMods := "version: 1\nmodules:\n  - path: github.com/acme/z\n    version: v1.0.0\n    digest: " + h1 + "\n    provenance: none\n  - path: github.com/acme/a\n    version: v1.0.0\n    digest: " + h1 + "\n    provenance: none\n"
	if _, err := config.ParseLock([]byte(unsortedMods)); err == nil {
		t.Fatal("ParseLock accepted unsorted modules")
	}
	unsortedPlugins := "version: 1\nmodules: []\nplugins:\n  - ref: ghcr.io/acme/z:v1\n    scheme: oci\n    digest: " + imgDig + "\n    provenance: none\n  - ref: ghcr.io/acme/a:v1\n    scheme: oci\n    digest: " + imgDig + "\n    provenance: none\n"
	if _, err := config.ParseLock([]byte(unsortedPlugins)); err == nil {
		t.Fatal("ParseLock accepted unsorted plugins")
	}
	for _, badRepo := range []string{"https://user:secret@github.com/acme/api", "https://github.com", "https://github.com/"} {
		badRepoYAML := "version: 1\nmodules:\n  - path: github.com/acme/api\n    version: v1.0.0\n    digest: " + h1 + "\n    provenance:\n      type: git-signed-tag\n      objectFormat: sha1\n      object: " + strings.Repeat("a", 40) + "\n      repo: " + badRepo + "\n      identity:\n        issuer: https://token.actions.githubusercontent.com\n        san: https://github.com/acme/api/.github/workflows/ci.yml@refs/tags/v1.0.0\n"
		if _, err := config.ParseLock([]byte(badRepoYAML)); err == nil {
			t.Fatalf("ParseLock accepted invalid provenance.repo %q", badRepo)
		}
	}

	// Strict version: 1 token checks (`REQ-cfg-lock-schema`).
	for _, badVer := range []string{`version: "1"`, `version: '1'`, `version: 1.0`, `version: 01`, `version: +1`, `version: 2`} {
		if _, err := config.ParseLock([]byte(badVer + "\nmodules: []\n")); err == nil {
			t.Fatalf("ParseLock accepted non-canonical version %s", badVer)
		}
	}

	// Conflicting digest between modules and rulesets for the same path@version MUST fail!
	badShared := *lf
	badShared.Rulesets = []config.ModulePin{{
		Path:       "github.com/acme/api",
		Version:    "v1.0.0",
		Digest:     sampleH1("different"),
		Modfile:    mf,
		Provenance: config.ProvenanceRecord{Type: config.ProvNone},
	}}
	badRaw, _ := config.FormatLock(&config.LockFile{Version: 1, Modules: lf.Modules})
	badRaw = append(badRaw, []byte("rulesets:\n  - path: github.com/acme/api\n    version: v1.0.0\n    digest: "+sampleH1("different")+"\n    modfile: "+mf+"\n    provenance: none\n")...)
	if _, err := config.ParseLock(badRaw); err == nil {
		t.Fatal("ParseLock accepted conflicting digests across modules and rulesets")
	}

	// VerifyNoDowngrade (`REQ-trust-no-downgrade`).
	verifiedProv := lf.Modules[0].Provenance
	if err := config.VerifyNoDowngrade(config.ProvenanceRecord{Type: config.ProvNone}, verifiedProv, "github.com/acme/api@v1.0.0"); err != nil {
		t.Fatalf("upgrading none -> verified should succeed: %v", err)
	}
	if err := config.VerifyNoDowngrade(verifiedProv, config.ProvenanceRecord{}, "github.com/acme/api@v1.0.0"); err == nil || !strings.Contains(err.Error(), "to none") {
		t.Fatalf("expected VerifyNoDowngrade on zero record to report downgrade to none, got %v", err)
	}
}

func TestRuleFileAndMachineSettings(t *testing.T) {
	rf := &config.RuleFile{
		CELEnv: 1,
		Imports: []config.RulesetImport{
			{Path: "..", Alias: "parent"},
			{Path: "/opt/rules", Alias: "abs"},
			{Path: "github.com/greatliontech/buf-rules", Version: "v0.2.0", Alias: "buf"},
		},
		Functions: []config.FunctionSpec{
			{
				Name:    "zeroArg",
				Returns: "bool",
				CEL:     "true",
			},
			{
				Name:    "hasSuffix",
				Params:  []config.FuncParam{{Name: "s", Type: "string"}, {Name: "suf", Type: "string"}},
				Returns: "bool",
				CEL:     "s.endsWith(suf)",
			},
		},
		Rules: []config.RuleSpec{
			{
				ID:       "ENUM_ZERO_VALUE_SUFFIX",
				Kind:     "lint",
				Target:   "enum-value",
				Severity: "error",
				Tags:     []string{"BASIC", "STANDARD"},
				Params: []config.RuleParamSpec{
					{Name: "suffix", Type: "string", Default: config.ParamValue{Kind: config.ParamString, Str: "_UNSPECIFIED"}},
				},
				CEL:     "enumValue.number != 0 || hasSuffix(enumValue.name, params.suffix)",
				Message: config.RuleMessage{CEL: "'Zero enum value must end with ' + params.suffix"},
				Fix:     &config.RuleFixSpec{ReplacementCEL: "enumValue.name + params.suffix"},
			},
			{
				ID:       "PACKAGE_DEFINED",
				Kind:     "lint",
				Target:   "file",
				Severity: "error",
				Tags:     []string{"BASIC", "STANDARD"},
				CEL:      "file.package != ''",
				Message:  config.RuleMessage{Text: "Files must declare a package."},
			},
		},
	}

	raw, err := config.FormatRuleFile(rf)
	if err != nil {
		t.Fatalf("FormatRuleFile: %v", err)
	}
	parsed, err := config.ParseRuleFile(raw)
	if err != nil || parsed.Rules[0].Target != "enum-value" || parsed.Rules[0].Message.CEL == "" || len(parsed.Rules) != 2 {
		t.Fatalf("ParseRuleFile: err=%v parsed=%+v", err, parsed)
	}
	for _, badRules := range []string{
		"celEnv: \"1\"\nrules: []\n",
		"celEnv: 2\nrules: []\n",
		"celEnv: 1\nimports:\n  - path: ..\n    version: v1.0.0\n    alias: p\nrules: []\n",
		"celEnv: 1\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    tags: [BASIC, BASIC]\n    cel: \"true\"\n    message: msg\n",
		"celEnv: 1\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    tags: [STANDARD]\n    cel: \"true\"\n    message: msg\n  - id: STANDARD\n    kind: lint\n    target: file\n    severity: error\n    cel: \"true\"\n    message: msg\n",
		"celEnv: 1\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    params:\n      - name: n\n        type: int\n        default: 010\n    cel: \"true\"\n    message: msg\n",
		"celEnv: 1\nrules:\n  - id: R1\n    kind: lint\n    target: file\n    severity: error\n    params:\n      - name: n\n        type: int\n        default: +10\n    cel: \"true\"\n    message: msg\n",
	} {
		if _, err := config.ParseRuleFile([]byte(badRules)); err == nil {
			t.Fatalf("ParseRuleFile accepted invalid input:\n%s", badRules)
		}
	}

	// Machine settings precedence & relative path resolution (`REQ-cfg-machine-settings`).
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "pb")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("cache: rel-cache\nrunner: native\nplugin_pull: never\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"XDG_CONFIG_HOME": dir,
		"PBRUNNER":        "docker",
	}
	ms, err := config.LoadMachineSettingsWithEnv("linux", func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadMachineSettingsWithEnv: %v", err)
	}

	// File relative path resolves against config.yaml's own directory!
	cacheRes, err := ms.Resolve(config.KeyCache, "", false)
	if err != nil || cacheRes.Value != filepath.Join(cfgDir, "rel-cache") {
		t.Fatalf("unexpected cache resolution: %+v, err=%v", cacheRes, err)
	}
	// Env beats file!
	runnerRes, err := ms.Resolve(config.KeyRunner, "", false)
	if err != nil || runnerRes.Value != "docker" || !strings.Contains(runnerRes.Layer, "PBRUNNER") {
		t.Fatalf("unexpected env runner resolution: %+v, err=%v", runnerRes, err)
	}
	// Flag beats env!
	flagRes, err := ms.Resolve(config.KeyRunner, "podman", true)
	if err != nil || flagRes.Value != "podman" || !strings.Contains(flagRes.Layer, "--runner") {
		t.Fatalf("unexpected flag runner resolution: %+v, err=%v", flagRes, err)
	}
	// Default applies when unset everywhere!
	proxyRes, err := ms.Resolve(config.KeyProxy, "", false)
	if err != nil || proxyRes.Value != "direct" || proxyRes.Layer != "default" {
		t.Fatalf("unexpected default proxy resolution: %+v, err=%v", proxyRes, err)
	}
	// Invalid env value names the env variable!
	env["PBRUNNER"] = "kubernetes"
	if _, err := ms.Resolve(config.KeyRunner, "", false); err == nil || !strings.Contains(err.Error(), "PBRUNNER") {
		t.Fatalf("expected invalid PBRUNNER error naming layer, got %v", err)
	}
	// Relative XDG_CONFIG_HOME MUST fail closed!
	if _, err := config.LoadMachineSettingsWithEnv("linux", func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return "relative/xdg"
		}
		return ""
	}); err == nil {
		t.Fatal("expected relative XDG_CONFIG_HOME to fail")
	}

	// Cross-OS Windows %AppData% paths (`C:\...` and UNC) succeed, while drive-relative `C:rel` fails.
	winPath, ok, err := config.DefaultMachineConfigPath("windows", func(k string) string {
		if k == "AppData" {
			return `C:\Users\alice\AppData\Roaming`
		}
		return ""
	})
	if err != nil || !ok || winPath != `C:\Users\alice\AppData\Roaming\pb\config.yaml` {
		t.Fatalf("unexpected Windows config path: %q, ok=%v, err=%v", winPath, ok, err)
	}
	if _, _, err := config.DefaultMachineConfigPath("windows", func(k string) string {
		if k == "AppData" {
			return `C:relative`
		}
		return ""
	}); err == nil {
		t.Fatal("expected drive-relative Windows AppData to fail")
	}

	// Control characters and whitespace-only values in machine config.yaml MUST fail naming layer and key.
	badCfg := filepath.Join(dir, "bad-config.yaml")
	_ = os.WriteFile(badCfg, []byte("cache: \"/tmp/bad\\tpath\"\n"), 0o644)
	if _, err := config.LoadMachineSettingsFile(badCfg, nil); err == nil || !strings.Contains(err.Error(), "config file") || !strings.Contains(err.Error(), "cache") {
		t.Fatalf("expected control-char rejection naming config file and cache key, got %v", err)
	}
}

func TestAtomicFileWritersSymlinkRefusalAndModePreservation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// 1. WriteAtomicRegularFileMkdir creates missing parent dirs and writes regular file.
	nestedDest := filepath.Join(dir, "nested", "sub", "pb.lock")
	if err := config.WriteAtomicRegularFileMkdir(nestedDest, []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("WriteAtomicRegularFileMkdir: %v", err)
	}
	if got, err := os.ReadFile(nestedDest); err != nil || string(got) != "v1\n" {
		t.Fatalf("ReadFile(nestedDest) = (%q, %v)", got, err)
	}

	// 2. WriteAtomicExistingRegularFile fails on missing file and preserves permissions when perm == 0.
	missingDest := filepath.Join(dir, "missing.proto")
	if err := config.WriteAtomicExistingRegularFile(missingDest, []byte("x"), 0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WriteAtomicExistingRegularFile(missing) = %v, want fs.ErrNotExist", err)
	}
	modeDest := filepath.Join(dir, "exec.proto")
	if err := os.WriteFile(modeDest, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteAtomicExistingRegularFile(modeDest, []byte("new"), 0); err != nil {
		t.Fatalf("WriteAtomicExistingRegularFile(modeDest): %v", err)
	}
	if got, _ := os.ReadFile(modeDest); string(got) != "new" {
		t.Fatalf("modeDest content = %q, want %q", got, "new")
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(modeDest); err != nil || st.Mode().Perm()&0o100 == 0 {
			t.Fatalf("expected executable bit preserved on modeDest, got %v (err=%v)", st.Mode(), err)
		}
	}

	// 3. Directory destination is refused with ErrNotRegularFile.
	subDir := filepath.Join(dir, "subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteAtomicRegularFile(subDir, []byte("bad"), 0o644); !errors.Is(err, config.ErrNotRegularFile) {
		t.Fatalf("WriteAtomicRegularFile(dir) = %v, want ErrNotRegularFile", err)
	}

	// 4. Symbolic link destination is refused with ErrSymlinkTarget without modifying target.
	realTarget := filepath.Join(dir, "real-target.txt")
	if err := os.WriteFile(realTarget, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(dir, "pb.yaml")
	if err := os.Symlink(realTarget, symPath); err == nil {
		if wErr := config.WriteAtomicRegularFile(symPath, []byte("overwritten"), 0o644); !errors.Is(wErr, config.ErrSymlinkTarget) {
			t.Fatalf("WriteAtomicRegularFile(symlink) = %v, want ErrSymlinkTarget", wErr)
		}
		if wErr := config.WriteAtomicExistingRegularFile(symPath, []byte("overwritten"), 0o644); !errors.Is(wErr, config.ErrSymlinkTarget) {
			t.Fatalf("WriteAtomicExistingRegularFile(symlink) = %v, want ErrSymlinkTarget", wErr)
		}
		if got, _ := os.ReadFile(realTarget); string(got) != "untouched" {
			t.Fatalf("symlink target was modified: %q", got)
		}
	}
}

func TestSortModulePins(t *testing.T) {
	t.Parallel()
	pins := []config.ModulePin{
		{Path: "github.com/acme/b", Version: "v1.0.0"},
		{Path: "github.com/acme/a", Version: "v1.2.0"},
		{Path: "github.com/acme/a", Version: "v1.1.0"},
	}
	config.SortModulePins(pins)
	if pins[0].Path != "github.com/acme/a" || pins[0].Version != "v1.1.0" || pins[1].Version != "v1.2.0" || pins[2].Path != "github.com/acme/b" {
		t.Fatalf("SortModulePins order mismatch: %+v", pins)
	}
}

func TestIsPathInsideOrEqualAndFallbackMachineSettingsTrustedRoot(t *testing.T) {
	t.Parallel()
	sep := string(filepath.Separator)
	if config.IsPathInsideOrEqual("", "") || config.IsPathInsideOrEqual(sep+"tmp", "") || config.IsPathInsideOrEqual("", sep+"tmp") {
		t.Fatal("IsPathInsideOrEqual must return false when child or parent is empty")
	}
	if !config.IsPathInsideOrEqual(sep+"tmp", sep) || !config.IsPathInsideOrEqual(sep, sep) {
		t.Fatal("IsPathInsideOrEqual must recognize filesystem root containment")
	}
	if config.IsPathInsideOrEqual(sep+"foobar", sep+"foo") {
		t.Fatal("IsPathInsideOrEqual must not match sibling prefix without separator")
	}

	tmp := t.TempDir()
	env := map[string]string{
		"HOME":            tmp,
		"USERPROFILE":     tmp,
		"XDG_CONFIG_HOME": filepath.Join(tmp, "xdg"),
		"AppData":         filepath.Join(tmp, "appdata"),
	}
	getenv := func(k string) string { return env[k] }
	cfgPath, ok, err := config.DefaultMachineConfigPath("linux", getenv)
	if err != nil || !ok {
		t.Fatalf("DefaultMachineConfigPath: %q %v %v", cfgPath, ok, err)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Non-trust schema error alongside valid relative `trusted_root` preserves resolved `KeyTrustedRoot`.
	if err := os.WriteFile(cfgPath, []byte("runner: bad\ntrusted_root: certs/corp-root.json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, loadErr := config.LoadMachineSettingsWithEnv("linux", getenv)
	if loadErr == nil {
		t.Fatal("expected LoadMachineSettingsWithEnv to reject invalid runner")
	}
	fb, fbErr := config.FallbackMachineSettingsPreservingTrustedRoot("linux", getenv, loadErr)
	if fbErr != nil {
		t.Fatalf("FallbackMachineSettingsPreservingTrustedRoot failed: %v", fbErr)
	}
	trRes, rErr := fb.Resolve(config.KeyTrustedRoot, "", false)
	wantTR := filepath.Join(filepath.Dir(cfgPath), "certs", "corp-root.json")
	if rErr != nil || trRes.Value != wantTR {
		t.Fatalf("resolved trusted_root = %+v (%v), want %q", trRes, rErr, wantTR)
	}

	// Escaped or malformed `trusted_root` fails closed.
	for _, raw := range []string{
		"\"\\x74rusted_root\": /bad\n\"\\x74rusted_root\": /dup\n",
		"trusted_root: \"\"\n",
	} {
		if err := os.WriteFile(cfgPath, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		_, lErr := config.LoadMachineSettingsWithEnv("linux", getenv)
		if _, err := config.FallbackMachineSettingsPreservingTrustedRoot("linux", getenv, lErr); err == nil {
			t.Fatalf("expected FallbackMachineSettingsPreservingTrustedRoot(%q) to fail closed", raw)
		}
	}
}

func TestLoadAndFallbackMachineSettingsNilGetenvHonorsAmbientEnv(t *testing.T) {
	// Not parallel: uses t.Setenv to verify `getenv == nil` defaults to `os.Getenv` in both
	// `LoadMachineSettingsWithEnv` and `FallbackMachineSettingsPreservingTrustedRoot`.
	tmp := t.TempDir()
	xdgDir := filepath.Join(tmp, "xdg")
	appDataDir := filepath.Join(tmp, "appdata")
	localAppDataDir := filepath.Join(tmp, "localappdata")
	customCache := filepath.Join(tmp, "custom-cache")
	envRoot := filepath.Join(tmp, "env-trusted-root.json")

	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("AppData", appDataDir)
	t.Setenv("LOCALAPPDATA", localAppDataDir)
	t.Setenv("PBCACHE", customCache)
	t.Setenv("PBTRUSTEDROOT", envRoot)

	ms, err := config.LoadMachineSettingsWithEnv(runtime.GOOS, nil)
	if err != nil {
		t.Fatalf("LoadMachineSettingsWithEnv(nil): %v", err)
	}
	cacheRes, err := ms.Resolve(config.KeyCache, "", false)
	if err != nil || cacheRes.Value != customCache {
		t.Fatalf("LoadMachineSettingsWithEnv(nil) KeyCache = %+v (%v), want %q", cacheRes, err, customCache)
	}
	trRes, err := ms.Resolve(config.KeyTrustedRoot, "", false)
	if err != nil || trRes.Value != envRoot {
		t.Fatalf("LoadMachineSettingsWithEnv(nil) KeyTrustedRoot = %+v (%v), want %q", trRes, err, envRoot)
	}
	gotCacheDir, err := config.ResolveCacheDir(runtime.GOOS, nil)
	if err != nil || gotCacheDir != customCache {
		t.Fatalf("ResolveCacheDir(nil) = (%q, %v), want %q", gotCacheDir, err, customCache)
	}

	cfgPath, ok, err := config.DefaultMachineConfigPath(runtime.GOOS, nil)
	if err != nil || !ok {
		t.Fatalf("DefaultMachineConfigPath(nil): (%q, %v, %v)", cfgPath, ok, err)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("runner: bad\ntrusted_root: certs/file-root.json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, loadErr := config.LoadMachineSettingsWithEnv(runtime.GOOS, nil)
	if loadErr == nil {
		t.Fatal("expected LoadMachineSettingsWithEnv(nil) to fail on invalid runner")
	}
	fb, fbErr := config.FallbackMachineSettingsPreservingTrustedRoot(runtime.GOOS, nil, loadErr)
	if fbErr != nil {
		t.Fatalf("FallbackMachineSettingsPreservingTrustedRoot(nil): %v", fbErr)
	}
	fbTR, err := fb.Resolve(config.KeyTrustedRoot, "", false)
	if err != nil || fbTR.Value != envRoot {
		t.Fatalf("FallbackMachineSettingsPreservingTrustedRoot(nil) KeyTrustedRoot = %+v (%v), want %q", fbTR, err, envRoot)
	}
}

func TestFormatManifestWithSourcePreservesComments(t *testing.T) {
	prevSrc := []byte(`# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json
# top module doc
module: github.com/acme/orders # inline module

# dependencies section
deps:
  # keep this dep
  github.com/acme/keep: v1.0.0 # keep inline
  # drop this dead dep
  github.com/acme/dead: v0.1.0 # drop inline

# lint policy
lint:
  exclude:
    # legacy rpc name
    - pb:RPC_REQUEST_STANDARD_NAME

generate:
  plugins:
    # go codegen plugin
    - ref: ghcr.io/acme/protoc-gen-go:v1.0.0
      out: gen
  overrides:
    # pruned dead module override
    - files:
        - "**"
      module: github.com/acme/dead
      option: go_package
      value: example.com/dead
    # surviving override
    - files:
        - "**"
      option: go_package
      value: example.com/orders # surviving inline
`)
	m, err := config.ParseManifest(prevSrc)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	delete(m.Deps, "github.com/acme/dead")
	m.Deps["github.com/acme/keep"] = "v1.2.0"
	m.Deps["github.com/acme/added"] = "v0.5.0"
	m.Generate.Overrides = m.Generate.Overrides[1:]

	got, err := config.FormatManifestWithSource(m, prevSrc)
	if err != nil {
		t.Fatalf("FormatManifestWithSource: %v", err)
	}
	gotStr := string(got)
	for _, want := range []string{
		"# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json",
		"# top module doc",
		"module: github.com/acme/orders # inline module",
		"# dependencies section",
		"# keep this dep",
		"github.com/acme/keep: v1.2.0 # keep inline",
		"github.com/acme/added: v0.5.0",
		"# lint policy",
		"# legacy rpc name",
		"# surviving override",
		"value: example.com/orders # surviving inline",
	} {
		if !strings.Contains(gotStr, want) {
			t.Errorf("missing expected snippet %q in output:\n%s", want, gotStr)
		}
	}
	for _, forbid := range []string{
		"github.com/acme/dead",
		"# drop this dead dep",
		"# drop inline",
		"# pruned dead module override",
	} {
		if strings.Contains(gotStr, forbid) {
			t.Errorf("unexpected dropped snippet %q in output:\n%s", forbid, gotStr)
		}
	}
	// Output must be canonical under `FormatManifestSource` (`pb fmt --check`).
	canon, err := config.FormatManifestSource(got)
	if err != nil {
		t.Fatalf("FormatManifestSource(got): %v", err)
	}
	if !bytes.Equal(got, canon) {
		t.Fatalf("FormatManifestWithSource output not canonical:\n--- got ---\n%s\n--- canon ---\n%s", got, canon)
	}

	// Emptying deps when deps was the first key must still carry the top-of-file $schema comment,
	// and re-populating that empty `{}` or comments-only manifest must preserve `$schema` too.
	consumerPrev := []byte(`# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json
deps:
  github.com/acme/dead: v1.0.0
`)
	cm, err := config.ParseManifest(consumerPrev)
	if err != nil {
		t.Fatalf("ParseManifest(consumer): %v", err)
	}
	cm.Deps = nil
	cGot, err := config.FormatManifestWithSource(cm, consumerPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(consumer empty): %v", err)
	}
	if !strings.Contains(string(cGot), "# yaml-language-server: $schema=") {
		t.Fatalf("lost $schema comment when deps emptied:\n%s", cGot)
	}
	// Re-adding deps on top of empty `{}` with `$schema` (and inline comment on `{}`) preserves both.
	cm.Deps = map[string]string{"github.com/acme/readded": "v1.0.0"}
	cReadded, err := config.FormatManifestWithSource(cm, cGot)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(empty {} -> non-empty): %v", err)
	}
	if !strings.Contains(string(cReadded), "# yaml-language-server: $schema=") || !strings.Contains(string(cReadded), "github.com/acme/readded: v1.0.0") {
		t.Fatalf("lost $schema when empty {} became non-empty:\n%s", cReadded)
	}
	emptyInlinePrev := []byte("# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\n{} # empty note\n")
	cInlineReadded, err := config.FormatManifestWithSource(cm, emptyInlinePrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(empty {} inline -> non-empty): %v", err)
	}
	if !strings.Contains(string(cInlineReadded), "# yaml-language-server: $schema=") || !strings.Contains(string(cInlineReadded), "# empty note") {
		t.Fatalf("lost $schema or inline note when empty {} became non-empty:\n%s", cInlineReadded)
	}
	// Comments-only manifest becoming non-empty also preserves top-of-file comments.
	commentsOnlyPrev := []byte("# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\n# standalone note\n")
	cFromComments, err := config.FormatManifestWithSource(cm, commentsOnlyPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(comments-only -> non-empty): %v", err)
	}
	if !strings.Contains(string(cFromComments), "# yaml-language-server: $schema=") || !strings.Contains(string(cFromComments), "# standalone note") {
		t.Fatalf("lost comments when comments-only manifest became non-empty:\n%s", cFromComments)
	}

	// Simultaneous override pruning + `except` entry pruning keeps surviving comments accurately.
	exceptPrev := []byte(`module: github.com/acme/exc
generate:
  plugins:
    - ref: ghcr.io/acme/protoc-gen-go:v1.0.0
      out: gen
  overrides:
    # dead module override
    - files:
        - "**"
      module: github.com/acme/dead
      option: go_package
      value: example.com/dead
    # global go_package override
    - files:
        - "**"
      except:
        # dead exclusion
        - github.com/acme/dead # dead exc inline
        # live exclusion
        - github.com/acme/live # live exc inline
      option: go_package
      value: example.com/exc
`)
	em, err := config.ParseManifest(exceptPrev)
	if err != nil {
		t.Fatalf("ParseManifest(exceptPrev): %v", err)
	}
	em.Generate.Overrides = em.Generate.Overrides[1:]
	em.Generate.Overrides[0].Except = []string{"github.com/acme/live"}
	eGot, err := config.FormatManifestWithSource(em, exceptPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(except pruning): %v", err)
	}
	eStr := string(eGot)
	for _, want := range []string{"# global go_package override", "# live exclusion", "- github.com/acme/live # live exc inline"} {
		if !strings.Contains(eStr, want) {
			t.Errorf("except-pruned output missing %q:\n%s", want, eStr)
		}
	}
	for _, forbid := range []string{"# dead module override", "# dead exclusion", "# dead exc inline"} {
		if strings.Contains(eStr, forbid) {
			t.Errorf("except-pruned output retained dropped %q:\n%s", forbid, eStr)
		}
	}

	// Reordering equal-length overrides moves each override's comments with its own spec,
	// and replacing an override drops unrelated comments rather than misattributing by index.
	reorderPrev := []byte(`module: github.com/acme/reord
generate:
  plugins:
    - ref: ghcr.io/acme/protoc-gen-go:v1.0.0
      out: gen
  overrides:
    # first comment
    - files:
        - a/**
      option: go_package
      value: example.com/a
    # second comment
    - files:
        - b/**
      option: go_package
      value: example.com/b
`)
	rm, err := config.ParseManifest(reorderPrev)
	if err != nil {
		t.Fatalf("ParseManifest(reorderPrev): %v", err)
	}
	rm.Generate.Overrides[0], rm.Generate.Overrides[1] = rm.Generate.Overrides[1], rm.Generate.Overrides[0]
	rGot, err := config.FormatManifestWithSource(rm, reorderPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(reorder): %v", err)
	}
	rStr := string(rGot)
	idxSecond := strings.Index(rStr, "# second comment")
	idxB := strings.Index(rStr, "b/**")
	idxFirst := strings.Index(rStr, "# first comment")
	idxA := strings.Index(rStr, "a/**")
	if idxSecond < 0 || idxB <= idxSecond || idxFirst <= idxB || idxA <= idxFirst {
		t.Fatalf("reordered equal-length overrides misattributed comments:\n%s", rStr)
	}
	rm.Generate.Overrides[0].Value = "example.com/replaced"
	repGot, err := config.FormatManifestWithSource(rm, reorderPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(replace equal-len): %v", err)
	}
	if strings.Contains(string(repGot), "# second comment") || !strings.Contains(string(repGot), "# first comment") {
		t.Fatalf("replaced equal-length override misattributed comments:\n%s", repGot)
	}

	// Adding deps from scratch preserves comments on surrounding sections.
	noDepsPrev := []byte("# header\nmodule: github.com/acme/new\n# lint note\nlint:\n  exclude:\n    - pb:X\n")
	nm, err := config.ParseManifest(noDepsPrev)
	if err != nil {
		t.Fatalf("ParseManifest(noDeps): %v", err)
	}
	nm.Deps = map[string]string{"github.com/acme/dep": "v1.0.0"}
	nGot, err := config.FormatManifestWithSource(nm, noDepsPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(add deps): %v", err)
	}
	if !strings.Contains(string(nGot), "# header") || !strings.Contains(string(nGot), "# lint note") || !strings.Contains(string(nGot), "github.com/acme/dep: v1.0.0") {
		t.Fatalf("unexpected add-deps output:\n%s", nGot)
	}

	// Mutating a shorthand ignore entry in `m` must neither silently drop Rules/extra Paths nor panic on empty Paths.
	shorthandIgnorePrev := []byte("# header\nmodule: github.com/acme/ig\nlint:\n  ignore:\n    # legacy dir\n    - legacy/** # inline\n")
	igm, err := config.ParseManifest(shorthandIgnorePrev)
	if err != nil {
		t.Fatalf("ParseManifest(shorthandIgnorePrev): %v", err)
	}
	igm.Lint.Ignore[0].Paths = append(igm.Lint.Ignore[0].Paths, "vendor/**")
	igm.Lint.Ignore[0].Rules = []string{"pb:PACKAGE_VERSION_SUFFIX"}
	igOut, err := config.FormatManifestWithSource(igm, shorthandIgnorePrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(mutated shorthand ignore): %v", err)
	}
	igStr := string(igOut)
	for _, want := range []string{"# header", "# legacy dir", "legacy/**", "vendor/**", "pb:PACKAGE_VERSION_SUFFIX"} {
		if !strings.Contains(igStr, want) {
			t.Errorf("mutated shorthand ignore missing %q:\n%s", want, igStr)
		}
	}
	igm.Lint.Ignore[0].Paths = nil
	if _, err := config.FormatManifestWithSource(igm, shorthandIgnorePrev); !errors.Is(err, config.ErrInvalidSchema) {
		t.Fatalf("FormatManifestWithSource(empty ignore paths) = %v, want ErrInvalidSchema", err)
	}

	// Updating a top-level `rulesets` entry preserves comments on surviving aliases and drops removed aliases.
	rsPrev := []byte("# header\nmodule: github.com/acme/rs\n# ruleset imports\nrulesets:\n  # primary ruleset\n  pb: github.com/greatliontech/pb-rules@v0.1.0 # pinned\n  # drop me\n  old: ./old_rules # drop inline\n")
	rsm, err := config.ParseManifest(rsPrev)
	if err != nil {
		t.Fatalf("ParseManifest(rsPrev): %v", err)
	}
	rsm.Rulesets["pb"] = config.RulesetTarget{Path: "github.com/greatliontech/pb-rules", Version: "v0.1.1"}
	rsm.Rulesets["local"] = config.RulesetTarget{Path: "./rules"}
	delete(rsm.Rulesets, "old")
	rsGot, err := config.FormatManifestWithSource(rsm, rsPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(rulesets): %v", err)
	}
	rsStr := string(rsGot)
	for _, want := range []string{"# header", "# ruleset imports", "# primary ruleset", "pb: github.com/greatliontech/pb-rules@v0.1.1 # pinned", "local: ./rules"} {
		if !strings.Contains(rsStr, want) {
			t.Errorf("rulesets update missing %q:\n%s", want, rsStr)
		}
	}
	for _, forbid := range []string{"# drop me", "# drop inline", "old:"} {
		if strings.Contains(rsStr, forbid) {
			t.Errorf("rulesets update retained dropped %q:\n%s", forbid, rsStr)
		}
	}
	// Empty `{}` with `$schema` gaining `rulesets:` and then emptying back preserves `$schema`.
	rsEmptyPrev := []byte("# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\n{}\n")
	rsAdded, err := config.FormatManifestWithSource(&config.Manifest{
		Rulesets: map[string]config.RulesetTarget{"pb": {Path: "github.com/greatliontech/pb-rules", Version: "v0.1.1"}},
	}, rsEmptyPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(empty -> rulesets): %v", err)
	}
	if !strings.Contains(string(rsAdded), "# yaml-language-server: $schema=") || !strings.Contains(string(rsAdded), "pb: github.com/greatliontech/pb-rules@v0.1.1") {
		t.Fatalf("empty -> rulesets lost $schema or ruleset:\n%s", rsAdded)
	}
	rsCleared, err := config.FormatManifestWithSource(&config.Manifest{}, rsAdded)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(rulesets -> empty): %v", err)
	}
	if !strings.Contains(string(rsCleared), "# yaml-language-server: $schema=") || !strings.Contains(string(rsCleared), "{}") {
		t.Fatalf("rulesets -> empty lost $schema or {}:\n%s", rsCleared)
	}

	// Semantic sequence matching across enable/exclude, ignore (including shorthand),
	// params ParamList, inputs, plugins (including ref<->local flip), and trust rules:
	// deleting or inserting items MUST NOT shift comments onto unrelated surviving entries.
	seqPrev := []byte(`module: github.com/acme/seq
lint:
  enable:
    - r:DROP_ENABLE # drop-enable
    - r:KEEP_ENABLE # keep-enable
  exclude:
    - r:DROP_EXCLUDE # drop-exclude
    - r:KEEP_EXCLUDE # keep-exclude
  params:
    r:RULE:
      items:
        - drop_param # drop-param
        - keep_param # keep-param
  ignore:
    - legacy/** # drop-shorthand
    - paths:
        - gen/** # keep-ignore-path
      rules:
        - r:DROP_IG_RULE # drop-ig-rule
        - r:KEEP_IG_RULE # keep-ig-rule
generate:
  inputs:
    - path: proto/drop # drop-input
    - path: proto/keep # keep-input
      files:
        - drop.proto # drop-in-file
        - keep.proto # keep-in-file
  plugins:
    - ref: ghcr.io/acme/drop:v1 # drop-plugin
      out: gen/drop
    - ref: ghcr.io/acme/keep:v1 # keep-plugin
      out: gen/keep
      opt:
        - drop_opt # drop-opt
        - keep_opt # keep-opt
trust:
  posture: allow-unsigned
  allow_local: true
  modules:
    - prefix: github.com/acme/drop # drop-trust-mod
      posture: allow-unsigned
    - prefix: github.com/acme/keep # keep-trust-mod
      posture: allow-unsigned
`)
	seqM, err := config.ParseManifest(seqPrev)
	if err != nil {
		t.Fatalf("ParseManifest(seqPrev): %v", err)
	}
	seqM.Lint.Enable = []string{"r:ADDED_ENABLE", "r:KEEP_ENABLE"}
	seqM.Lint.Exclude = []string{"r:KEEP_EXCLUDE"}
	seqM.Lint.Params["r:RULE"]["items"] = config.ParamValue{
		Kind: config.ParamList,
		List: []config.ParamValue{{Kind: config.ParamString, Str: "keep_param"}},
	}
	seqM.Lint.Ignore = []config.IgnoreEntry{
		{Paths: []string{"gen/**"}, Rules: []string{"r:KEEP_IG_RULE"}},
	}
	seqM.Generate.Inputs = []config.InputSpec{
		{Path: "proto/keep", Files: []string{"keep.proto"}},
	}
	seqM.Generate.Plugins = []config.PluginSpec{
		{Ref: "ghcr.io/acme/keep:v1", Out: "gen/keep", Opt: []string{"keep_opt"}},
	}
	seqM.Trust.Modules = []config.TrustRule{
		{Prefix: "github.com/acme/keep", Posture: config.PostureAllowUnsigned},
	}
	seqGot, err := config.FormatManifestWithSource(seqM, seqPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(seq mutations): %v", err)
	}
	seqStr := string(seqGot)
	for _, want := range []string{
		"- r:KEEP_ENABLE # keep-enable",
		"- r:KEEP_EXCLUDE # keep-exclude",
		"- keep_param # keep-param",
		"- gen/** # keep-ignore-path",
		"- r:KEEP_IG_RULE # keep-ig-rule",
		"path: proto/keep # keep-input",
		"- keep.proto # keep-in-file",
		"ref: ghcr.io/acme/keep:v1 # keep-plugin",
		"opt: keep_opt # keep-opt",
		"prefix: github.com/acme/keep # keep-trust-mod",
	} {
		if !strings.Contains(seqStr, want) {
			t.Errorf("semantic sequence mutation missing %q:\n%s", want, seqStr)
		}
	}
	for _, forbid := range []string{
		"# drop-enable", "# drop-exclude", "# drop-param", "# drop-shorthand",
		"# drop-ig-rule", "# drop-input", "# drop-in-file", "# drop-plugin",
		"# drop-opt", "# drop-trust-mod",
	} {
		if strings.Contains(seqStr, forbid) {
			t.Errorf("semantic sequence mutation leaked deleted comment %q:\n%s", forbid, seqStr)
		}
	}
	// Verify switching a plugin from ref -> local does NOT misattribute the removed ref's comment onto the new local plugin.
	flipPrev := []byte("module: github.com/acme/flip\ngenerate:\n  plugins:\n    - ref: ghcr.io/acme/p:v1 # ref-note\n      out: gen\ntrust:\n  posture: allow-unsigned\n  allow_local: true\n")
	flipM, err := config.ParseManifest(flipPrev)
	if err != nil {
		t.Fatal(err)
	}
	flipM.Generate.Plugins[0].Ref = ""
	flipM.Generate.Plugins[0].Local = []string{"protoc-gen-p"}
	flipGot, err := config.FormatManifestWithSource(flipM, flipPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(ref->local flip): %v", err)
	}
	if !strings.Contains(string(flipGot), "local: protoc-gen-p") || strings.Contains(string(flipGot), "# ref-note") {
		t.Fatalf("ref->local flip unexpected output:\n%s", flipGot)
	}

	// Verify `matchIgnoreIndices` prioritizes exact/overlapping Paths over Rules so deleting
	// `vendor/**` with shared rule `r:RULE_A` never steals `# vendor` onto `legacy/**`.
	igPriorityPrev := []byte(`module: github.com/acme/igprio
lint:
  ignore:
    # vendor entry
    - paths:
        - vendor/**
      rules:
        - r:RULE_A
    # legacy entry
    - paths:
        - legacy/** # legacy-path
      rules:
        - r:RULE_B
`)
	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{"exact-paths-rule-changed", []string{"legacy/**"}},
		{"overlap-paths-rule-changed", []string{"legacy/**", "old/**"}},
	} {
		im, err := config.ParseManifest(igPriorityPrev)
		if err != nil {
			t.Fatal(err)
		}
		im.Lint.Ignore = []config.IgnoreEntry{{Paths: tc.paths, Rules: []string{"r:RULE_A"}}}
		igOut, err := config.FormatManifestWithSource(im, igPriorityPrev)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		s := string(igOut)
		if !strings.Contains(s, "# legacy entry") || !strings.Contains(s, "- legacy/** # legacy-path") {
			t.Errorf("%s lost legacy comments:\n%s", tc.name, s)
		}
		if strings.Contains(s, "# vendor entry") {
			t.Errorf("%s leaked deleted vendor comment:\n%s", tc.name, s)
		}
	}

	// Negative controls: nil manifest and invalid prevSrc fail closed.
	if _, err := config.FormatManifestWithSource(nil, prevSrc); err == nil {
		t.Fatal("FormatManifestWithSource(nil, prevSrc) succeeded")
	}
	if _, err := config.FormatManifestWithSource(m, []byte("# comment\nunknown_key: 1\n")); err == nil {
		t.Fatal("FormatManifestWithSource with invalid prevSrc succeeded")
	}
}

func TestCanonicalYAMLPreambleBlockLiteralsSingleQuoteBOMAndSchemas(t *testing.T) {
	t.Parallel()

	// 1. Pinned `# yaml-language-server: $schema=...` and detached preamble comments
	//    stay at top of file across key reordering, preserve separating blank lines,
	//    and tolerate/strip leading UTF-8 BOM.
	bomSchemaManifest := append([]byte{0xEF, 0xBB, 0xBF}, []byte(
		"# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\n\n"+
			"# comment on deps\n"+
			"deps:\n  github.com/acme/lib: v1.0.0\n"+
			"module: github.com/acme/app\n"+
			"breaking:\n  disallow_comment_ignores: true\n"+
			"generate:\n"+
			"  plugins:\n"+
			"    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12\n"+
			"      out: gen/go\n"+
			"  overrides:\n"+
			"    - files:\n        - \"**/*.proto\"\n      option: java_multiple_files\n      value: true\n"+
			"    - files:\n        - \"**/*.proto\"\n      option: go_package\n      cel: '\"github.com/acme/app/gen/go/\" + dir(file)'\n"+
			"    - files:\n        - \"**/*.proto\"\n      option: java_package\n      cel: |-\n        file.package != ''\n          ? 'com.' + file.package\n          : 'com.acme'\n",
	)...)
	gotM, err := config.FormatManifestSource(bomSchemaManifest)
	if err != nil {
		t.Fatalf("FormatManifestSource(bomSchemaManifest): %v", err)
	}
	if bytes.HasPrefix(gotM, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("formatted manifest retained UTF-8 BOM")
	}
	wantPrefix := "# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\n\nmodule: github.com/acme/app\n# comment on deps\ndeps:\n"
	if !strings.HasPrefix(string(gotM), wantPrefix) {
		t.Fatalf("preamble/reorder mismatch:\ngot:\n%s\nwant prefix:\n%s", gotM, wantPrefix)
	}
	for _, wantSub := range []string{
		"breaking:\n  disallow_comment_ignores: true\n",
		"      value: true\n",
		"      cel: '\"github.com/acme/app/gen/go/\" + dir(file)'\n",
		"      cel: |-\n        file.package != ''\n          ? 'com.' + file.package\n          : 'com.acme'\n",
	} {
		if !strings.Contains(string(gotM), wantSub) {
			t.Fatalf("formatted manifest missing %q:\n%s", wantSub, gotM)
		}
	}
	// Tight (no blank line) `$schema` directly above out-of-order keys stays pinned without adding a blank line.
	tightSchema := []byte("# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.work.schema.json\nreplace:\n  github.com/acme/x: ./x\nuse:\n  - .\n")
	gotW, err := config.FormatWorkSource(tightSchema)
	if err != nil {
		t.Fatalf("FormatWorkSource(tightSchema): %v", err)
	}
	wantW := "# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.work.schema.json\nuse:\n  - .\nreplace:\n  github.com/acme/x: ./x\n"
	if string(gotW) != wantW {
		t.Fatalf("FormatWorkSource(tightSchema) =\n%s\nwant:\n%s", gotW, wantW)
	}

	// 2. Multiline PEM PKIX key in trust.plugins[].keys[] emits `- |-` block literal cleanly.
	pemPub, _ := samplePEMPubKey(t)
	trustPEMSrc := []byte("module: github.com/acme/app\ntrust:\n  plugins:\n    - prefix: ghcr.io/acme/\n      keys:\n        - " + config.Spell(pemPub) + "\n")
	gotPEM, err := config.FormatManifestSource(trustPEMSrc)
	if err != nil {
		t.Fatalf("FormatManifestSource(trustPEMSrc): %v", err)
	}
	if !strings.Contains(string(gotPEM), "      keys:\n        - |-\n          -----BEGIN PUBLIC KEY-----\n") {
		t.Fatalf("expected PEM key formatted as `- |-` block literal:\n%s", gotPEM)
	}

	// 3. RuleFile multiline CEL, fix.span, and multiline ParamString.
	ruleSrc := []byte(`# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.rules.schema.json
rules:
  - id: PKG_SNAKE
    kind: lint
    target: file
    severity: error
    params:
      - name: template
        type: string
        default: |-
          line1

          line3
    cel: |-
      file.package == '' ||
      file.package == case(file.package, 'snake')
    message:
      cel: |-
        'bad ' +
        file.package
    fix:
      span: package
      replacement_cel: |-
        case(file.package, 'snake') +
        ''
celEnv: 1
`)
	gotR, err := config.FormatRuleFileSource(ruleSrc)
	if err != nil {
		t.Fatalf("FormatRuleFileSource(ruleSrc): %v", err)
	}
	for _, wantSub := range []string{
		"# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.rules.schema.json\ncelEnv: 1\nrules:\n",
		"        default: |-\n          line1\n\n          line3\n",
		"    cel: |-\n      file.package == '' ||\n      file.package == case(file.package, 'snake')\n",
		"      cel: |-\n        'bad ' +\n        file.package\n",
		"    fix:\n      span: package\n      replacement_cel: |-\n",
	} {
		if !strings.Contains(string(gotR), wantSub) {
			t.Fatalf("FormatRuleFileSource missing %q:\n%s", wantSub, gotR)
		}
	}

	// 4. TestSuite multiline fixture with >=2 consecutive blank lines (`\n\n\n`) and leading-space line 1 (`|2-`).
	suiteSrc := []byte("cases:\n  - name: multi_blank_and_lead_space\n    files:\n      a.proto: \"  syntax = \\\"proto3\\\";\\n\\n\\nmessage A {}\"\n")
	gotTS, err := config.FormatTestSuiteSource(suiteSrc)
	if err != nil {
		t.Fatalf("FormatTestSuiteSource(suiteSrc): %v", err)
	}
	if !strings.Contains(string(gotTS), "      a.proto: |2-\n          syntax = \"proto3\";\n\n\n        message A {}\n") {
		t.Fatalf("expected |2- block literal with multi-blank lines:\n%s", gotTS)
	}
	// Unicode line separator (\u2028) must fall back to double-quoted escape.
	uniSrc := []byte("cases:\n  - name: unicode_ls\n    files:\n      a.proto: \"a\\n\\u2028b\"\n")
	gotUni, err := config.FormatTestSuiteSource(uniSrc)
	if err != nil {
		t.Fatalf("FormatTestSuiteSource(uniSrc): %v", err)
	}
	if strings.Contains(string(gotUni), "|") {
		t.Fatalf("Unicode line break must not emit block literal:\n%s", gotUni)
	}

	// 5. Machine config accepts single-line YAML block literals.
	mcSrc := []byte("cache: |-\n  /tmp/pb-cache\n")
	mcVals, err := config.ParseMachineConfig(mcSrc)
	if err != nil || mcVals[config.KeyCache] != "/tmp/pb-cache" {
		t.Fatalf("ParseMachineConfig(block literal) = %v, %v", mcVals, err)
	}

	// 6. External manifest rejects self-dependency.
	if _, err := config.ParseExternalManifest([]byte("module: github.com/acme/a\ndeps:\n  github.com/acme/a: v1.0.0\n")); !errors.Is(err, config.ErrInvalidSchema) {
		t.Fatalf("ParseExternalManifest(self-dep) = %v, want ErrInvalidSchema", err)
	}

	// 7. Single-quoted Spell() cases.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{`"github.com/acme/gen/go/" + dir(file)`, `'"github.com/acme/gen/go/" + dir(file)'`},
		{`!msg.name.startsWith("Foo")`, `'!msg.name.startsWith("Foo")'`},
		{`a ? "x" : "y"`, `'a ? "x" : "y"'`},
		{`'bad ' + message.name`, `"'bad ' + message.name"`},
		{`'both' and "quotes"`, `"'both' and \"quotes\""`},
		{"has\t\"tab\"", `"has\t\"tab\""`},
		{"c1\"\u009b", `"c1\"\u009b"`},
		{"c1\u0080", `"c1\u0080"`},
	} {
		if got := config.Spell(tc.in); got != tc.want {
			t.Errorf("Spell(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}

	// 8. C1 control character inside multiline string must NOT emit block literal.
	c1Suite := []byte("cases:\n  - name: c1_multiline\n    files:\n      a.proto: \"a\\n\\u009bb\"\n")
	gotC1, err := config.FormatTestSuiteSource(c1Suite)
	if err != nil {
		t.Fatalf("FormatTestSuiteSource(c1_multiline): %v", err)
	}
	if strings.Contains(string(gotC1), "|") {
		t.Fatalf("C1 control rune must not emit block literal:\n%s", gotC1)
	}

	// 9. Strict TypedTextScalar validation on overrides[].value and plugins[].opt.
	for _, badTyped := range []struct {
		name string
		yml  string
	}{
		{"bool True", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: True\n"},
		{"bool FALSE", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files: ['**']\n      option: java_multiple_files\n      value: FALSE\n"},
		{"octal 010", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: 010\n"},
		{"leading zero 08", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: 08\n"},
		{"hex 0x10", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: 0x10\n"},
		{"hex overflow", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: 0x10000000000000000\n"},
		{"underscore 1_000", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files: ['**']\n      option: x\n      value: 1_000\n"},
		{"leading plus +42", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: +42\n"},
		{"uint64 overflow", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n  overrides:\n    - files: ['**']\n      option: x\n      value: 18446744073709551616\n"},
		{"signed uint64 overflow", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: +18446744073709551616\n"},
		{"float overflow 1.0e999", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: 1.0e999\n"},
		{"float overflow 1e999", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: 1e999\n"},
		{"plus inf +.inf", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: +.inf\n"},
		{"non-canonical float +1.5", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: +1.5\n"},
		{"non-canonical float 1_000.5", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: 1_000.5\n"},
		{"non-canonical float 01.5", "module: github.com/acme/a\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt: 01.5\n"},
		{"param float overflow 1e999", "module: github.com/acme/a\nlint:\n  params:\n    R:\n      x: 1e999\n"},
		{"param non-canonical float +1.5", "module: github.com/acme/a\nlint:\n  params:\n    R:\n      x: +1.5\n"},
		{"param leading zero 08", "module: github.com/acme/a\nlint:\n  params:\n    R:\n      x: 08\n"},
	} {
		if _, err := config.ParseManifest([]byte(badTyped.yml)); !errors.Is(err, config.ErrInvalidSchema) {
			t.Errorf("%s: ParseManifest = %v, want ErrInvalidSchema", badTyped.name, err)
		}
	}
	// Boundary typed numeric scalars round-trip cleanly and idempotently (including scientific floats without `.`).
	numBoundary := []byte(`module: github.com/acme/nums
lint:
  params:
    R:
      big: 1e20
generate:
  plugins:
    - local: p
      out: gen
      opt:
        - -9223372036854775808
        - 18446744073709551615
        - -0.0
        - 1e20
        - -1E-5
        - 1.2.3
  overrides:
    - files:
        - "**"
      option: x
      value: 18446744073709551615
`)
	gotNum, err := config.FormatManifestSource(numBoundary)
	if err != nil {
		t.Fatalf("FormatManifestSource(numBoundary): %v", err)
	}
	for _, wantSub := range []string{
		"big: 1.0e+20\n",
		"- -9223372036854775808\n",
		"- 18446744073709551615\n",
		"- -0.0\n",
		"- 1.0e+20\n",
		"- -1.0e-05\n",
		"- \"1.2.3\"\n",
		"value: 18446744073709551615\n",
	} {
		if !strings.Contains(string(gotNum), wantSub) {
			t.Fatalf("numBoundary missing %q:\n%s", wantSub, gotNum)
		}
	}

	// 10. Preamble pinning after preceding copyright/comment blocks and detached header before `---`.
	for _, pc := range []struct {
		name       string
		in         string
		wantPrefix string
	}{
		{
			name:       "directive_after_blank_header",
			in:         "# Copyright 2026\n\n# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\ndeps:\n  github.com/acme/lib: v1.0.0\nmodule: github.com/acme/app\n",
			wantPrefix: "# Copyright 2026\n\n# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\nmodule: github.com/acme/app\ndeps:\n",
		},
		{
			name:       "directive_after_adjacent_header",
			in:         "# Copyright 2026\n# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\ndeps:\n  github.com/acme/lib: v1.0.0\nmodule: github.com/acme/app\n",
			wantPrefix: "# Copyright 2026\n# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\nmodule: github.com/acme/app\ndeps:\n",
		},
		{
			name:       "detached_header_before_doc_marker",
			in:         "# detached header\n\n---\ndeps:\n  github.com/acme/lib: v1.0.0\nmodule: github.com/acme/app\n",
			wantPrefix: "# detached header\n\nmodule: github.com/acme/app\ndeps:\n",
		},
		{
			name:       "detached_header_before_doc_marker_and_key_comment",
			in:         "# Copyright 2026\n\n---\n# comment on deps\ndeps:\n  github.com/acme/lib: v1.0.0\nmodule: github.com/acme/app\n",
			wantPrefix: "# Copyright 2026\n\nmodule: github.com/acme/app\n# comment on deps\ndeps:\n",
		},
		{
			name:       "schema_directive_before_doc_marker_and_key_comment",
			in:         "# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\n\n---\n# comment on deps\ndeps:\n  github.com/acme/lib: v1.0.0\nmodule: github.com/acme/app\n",
			wantPrefix: "# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json\n\nmodule: github.com/acme/app\n# comment on deps\ndeps:\n",
		},
		{
			name:       "two_preamble_blocks_across_doc_marker",
			in:         "# Copyright 2026\n\n---\n# Second header\n\ndeps:\n  github.com/acme/lib: v1.0.0\nmodule: github.com/acme/app\n",
			wantPrefix: "# Copyright 2026\n\n# Second header\n\nmodule: github.com/acme/app\ndeps:\n",
		},
		{
			name:       "detached_header_before_inline_doc_marker_comment",
			in:         "# Copyright 2026\n\n--- # doc marker\ndeps:\n  github.com/acme/lib: v1.0.0\nmodule: github.com/acme/app\n",
			wantPrefix: "# Copyright 2026\n\nmodule: github.com/acme/app\n# doc marker\ndeps:\n",
		},
	} {
		out, err := config.FormatManifestSource([]byte(pc.in))
		if err != nil {
			t.Fatalf("%s: FormatManifestSource: %v", pc.name, err)
		}
		if !strings.HasPrefix(string(out), pc.wantPrefix) {
			t.Fatalf("%s:\ngot:\n%s\nwant prefix:\n%s", pc.name, out, pc.wantPrefix)
		}
	}

	// 11. FallbackMachineSettingsPreservingTrustedRoot accepts single-line block-literal trusted_root.
	cfgDir := t.TempDir()
	pbCfgDir := filepath.Join(cfgDir, "pb")
	if err := os.MkdirAll(pbCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badCfgWithBlockRoot := []byte("runner: invalid_runner\ntrusted_root: |-\n  ./corp-root.json\n")
	if err := os.WriteFile(filepath.Join(pbCfgDir, "config.yaml"), badCfgWithBlockRoot, 0o644); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return cfgDir
		}
		return ""
	}
	fbMS, fbErr := config.FallbackMachineSettingsPreservingTrustedRoot("linux", getenv, fmt.Errorf("%w: bad runner", config.ErrInvalidSchema))
	if fbErr != nil {
		t.Fatalf("FallbackMachineSettingsPreservingTrustedRoot(block literal): %v", fbErr)
	}
	if tr, rErr := fbMS.Resolve(config.KeyTrustedRoot, "", false); rErr != nil || tr.Value != filepath.Join(pbCfgDir, "corp-root.json") {
		t.Fatalf("fallback trusted_root = %+v (err=%v), want %q", tr, rErr, filepath.Join(pbCfgDir, "corp-root.json"))
	}

	// 12. FormatManifestWithSource distinguishes opt comments by ScalarKind (`true` vs `"true"`).
	kindPrev := []byte("module: github.com/acme/kind\ngenerate:\n  plugins:\n    - local: p\n      out: gen\n      opt:\n        - true # bool-true\n        - \"true\" # str-true\n")
	km, err := config.ParseManifest(kindPrev)
	if err != nil {
		t.Fatal(err)
	}
	// Remove ScalarBool `true`, keep ScalarString `"true"` -> `# str-true` survives, `# bool-true` dropped!
	km.Generate.Plugins[0].Opt = []string{"true"}
	km.Generate.Plugins[0].OptKinds = []config.ScalarKind{config.ScalarString}
	kindOut, err := config.FormatManifestWithSource(km, kindPrev)
	if err != nil {
		t.Fatalf("FormatManifestWithSource(kind opt): %v", err)
	}
	if !strings.Contains(string(kindOut), `opt: "true" # str-true`) || strings.Contains(string(kindOut), "# bool-true") {
		t.Fatalf("opt kind comment mismatch:\n%s", kindOut)
	}

	// 13. Sequence-item `- |2-` block literals (`ParamList` with leading spaces & leading blank line).
	seqBlockSrc := []byte("celEnv: 1\nrules:\n  - id: R\n    kind: lint\n    target: file\n    severity: error\n    params:\n      - name: items\n        type: list(string)\n        default:\n          - \"  indented\\nnext\"\n          - \"\\n  afterblank\\nnext\"\n    cel: 'true'\n    message: m\n")
	seqBlockOut, err := config.FormatRuleFileSource(seqBlockSrc)
	if err != nil {
		t.Fatalf("FormatRuleFileSource(seqBlockSrc): %v", err)
	}
	if !strings.Contains(string(seqBlockOut), "          - |2-\n") {
		t.Fatalf("expected `- |2-` sequence block literal:\n%s", seqBlockOut)
	}
	seqParsed, err := config.ParseRuleFile(seqBlockOut)
	if err != nil {
		t.Fatalf("ParseRuleFile(seqBlockOut): %v", err)
	}
	gotList := seqParsed.Rules[0].Params[0].Default.List
	if len(gotList) != 2 || gotList[0].Str != "  indented\nnext" || gotList[1].Str != "\n  afterblank\nnext" {
		t.Fatalf("seq `- |2-` round-trip mismatch: %+v", gotList)
	}

	// 14. Leading UTF-8 BOM tolerated and stripped across all remaining YAML contract file types.
	bom := []byte{0xEF, 0xBB, 0xBF}
	if out, err := config.FormatWorkSource(append(slices.Clone(bom), []byte("use:\n  - .\n")...)); err != nil || bytes.HasPrefix(out, bom) {
		t.Fatalf("FormatWorkSource(BOM): err=%v out=%q", err, out)
	}
	if out, err := config.FormatRuleFileSource(append(slices.Clone(bom), []byte("celEnv: 1\nrules: []\n")...)); err != nil || bytes.HasPrefix(out, bom) {
		t.Fatalf("FormatRuleFileSource(BOM): err=%v out=%q", err, out)
	}
	if out, err := config.FormatTestSuiteSource(append(slices.Clone(bom), []byte("cases:\n  - name: c\n    files:\n      a.proto: \"syntax = \\\"proto3\\\";\"\n")...)); err != nil || bytes.HasPrefix(out, bom) {
		t.Fatalf("FormatTestSuiteSource(BOM): err=%v out=%q", err, out)
	}
	if out, err := config.FormatMachineConfigSource(append(slices.Clone(bom), []byte("runner: auto\n")...)); err != nil || bytes.HasPrefix(out, bom) {
		t.Fatalf("FormatMachineConfigSource(BOM): err=%v out=%q", err, out)
	}

	// 15. Manifest.ForEachPluginSpec visits default plugins then named jobs in deterministic lexical order.
	var nilM *config.Manifest
	nilM.ForEachPluginSpec(func(config.PluginSpec) { t.Fatal("nil manifest must not invoke callback") })
	(&config.Manifest{}).ForEachPluginSpec(func(config.PluginSpec) { t.Fatal("nil generate must not invoke callback") })
	pm := &config.Manifest{
		Generate: &config.GenerateConfig{
			GenerateJob: config.GenerateJob{
				Plugins: []config.PluginSpec{{Ref: "ghcr.io/acme/default:v1"}},
			},
			Jobs: map[string]config.GenerateJob{
				"z_job": {Plugins: []config.PluginSpec{{Ref: "ghcr.io/acme/z:v1"}}},
				"a_job": {Plugins: []config.PluginSpec{{Ref: "ghcr.io/acme/a:v1"}}},
			},
		},
	}
	var visited []string
	pm.ForEachPluginSpec(func(p config.PluginSpec) { visited = append(visited, p.Ref) })
	wantVisited := []string{"ghcr.io/acme/default:v1", "ghcr.io/acme/a:v1", "ghcr.io/acme/z:v1"}
	if !slices.Equal(visited, wantVisited) {
		t.Fatalf("ForEachPluginSpec = %v, want %v", visited, wantVisited)
	}
}
