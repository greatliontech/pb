package config

import (
	"bytes"
	"testing"
)

func TestSpellFastPathParity(t *testing.T) {
	cases := []string{
		"",
		" ",
		" lead",
		"trail ",
		"y", "Y", "yes", "Yes", "YES",
		"n", "N", "no", "No", "NO",
		"on", "On", "ON", "off", "Off", "OFF",
		"true", "True", "TRUE", "false", "False", "FALSE",
		"null", "Null", "NULL",
		"~", "<<", "=", "---", "...",
		"0", "1", "-1", "+1", ".5", "0x10", "0o7", "1_000", "2026-01-01",
		".inf", "-.inf", "+.inf", ".nan", ".Inf", ".NaN",
		"inf", "Inf", "INF", "infinity", "Infinity", "nan", "NaN", "NAN",
		"style", "lint", "error", "warning", "message",
		"v0.1.1", "v1.2.0-rc.1+build.4",
		"github.com/greatliontech/pb-rules",
		"/usr/local/bin/pb",
		"_leading_underscore",
		"message name must be PascalCase",
		"two  spaces  inside",
		"a - b",
		"a + b",
		"foo: bar",
		"foo:",
		"foo # comment",
		"foo#bar",
		"a[0]", "a{b}", "a, b", "a\"b", "a'b", "a\\b",
		"s.matches(\"^[A-Z]\")",
		"line1\nline2",
		"tab\there",
		"nul\x00byte",
		"nel\u0085char",
		"ls\u2028char",
		"ps\u2029char",
		"café",
		"true1", "null_value", "yes-please", "no/thanks", "on.off",
	}
	for _, s := range cases {
		got := Spell(s)
		want := spellViaParser(s)
		if got != want {
			t.Errorf("Spell(%q) = %q, spellViaParser = %q", s, got, want)
		}
	}
}

func FuzzSpellMatchesParserOracle(f *testing.F) {
	seeds := []string{
		"", " ", "a", "y", "yes", "n", "no", "on", "off", "true", "false", "null",
		"Inf", "NaN", "v1.2.3", "github.com/acme/foo", "message must be PascalCase",
		"a  b", "a - b", "a: b", "a # b", "foo\nbar", "foo\tbar", "123", ".inf",
		"---", "...", "@at", "_under", "/slash", "a+b-c.d/e_f 0", "NO", "TrUe",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if len(v) > 16<<10 {
			return
		}
		got := Spell(v)
		want := spellViaParser(v)
		if got != want {
			t.Fatalf("Spell(%q) = %q, want %q", v, got, want)
		}
	})
}

func FuzzParseAndFormatManifestYAML(f *testing.F) {
	seeds := []string{
		"module: github.com/acme/payments\n",
		"module: github.com/acme/payments\nroot: proto\ndeps:\n  github.com/acme/common: v1.0.0\n",
		"# comment\ntrust:\n  posture: require-provenance\n  allow_local: false\n",
		"a: &x\n  b: *x\n",
		"---\nmodule: a\n---\nmodule: b\n",
		"module: !tag foo\n",
		"",
		":\n  - [\n",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 16<<10 {
			return
		}
		_, _ = ParseManifest(data)
		out1, err := FormatManifestSource(data)
		if err != nil {
			return
		}
		out2, err := FormatManifestSource(out1)
		if err != nil {
			t.Fatalf("second FormatManifestSource failed on %q: %v", out1, err)
		}
		if !bytes.Equal(out1, out2) {
			t.Fatalf("FormatManifestSource not idempotent:\nfirst:\n%s\nsecond:\n%s", out1, out2)
		}
	})
}
