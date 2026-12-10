package config_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/pbtest"
)

func TestConfigRoundTripCanonicalIdempotenceAndStrictRejectionRapid(t *testing.T) {
	t.Run("ManifestWorkLockAndRuleCanonicalRoundTrip", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			// 1. pb.yaml (Manifest): Format -> Parse -> Format byte-identity + Parse fixed-point!
			m1 := pbtest.GenManifest().Draw(rt, "manifest")
			mb1, err := config.FormatManifest(m1)
			if err != nil {
				rt.Fatalf("FormatManifest(m1): %v", err)
			}
			m2, err := config.ParseManifest(mb1)
			if err != nil {
				rt.Fatalf("ParseManifest(mb1): %v\n%s", err, mb1)
			}
			if m2.Module != m1.Module || m2.Root != m1.Root || !reflect.DeepEqual(m2.Deps, m1.Deps) {
				rt.Fatalf("Manifest core fields mismatch:\ngot:  %+v\nwant: %+v", m2, m1)
			}
			mb2, err := config.FormatManifest(m2)
			if err != nil || !bytes.Equal(mb1, mb2) {
				rt.Fatalf("FormatManifest not byte-idempotent: err=%v\nmb1:\n%s\nmb2:\n%s", err, mb1, mb2)
			}
			m3, err := config.ParseManifest(mb2)
			if err != nil || !reflect.DeepEqual(m2, m3) {
				rt.Fatalf("ParseManifest not fixed-point on canonical YAML: err=%v", err)
			}

			// External manifest projection must agree on Module, Root, and Deps when Module != "".
			if m1.Module != "" {
				ext, err := config.ParseExternalManifest(mb1)
				if err != nil {
					rt.Fatalf("ParseExternalManifest(mb1): %v", err)
				}
				if ext.Module != m1.Module || ext.Root != m1.Root || !reflect.DeepEqual(ext.Deps, m1.Deps) {
					rt.Fatalf("ParseExternalManifest projection mismatch: got %+v, want module=%q root=%q deps=%v",
						ext, m1.Module, m1.Root, m1.Deps)
				}
			}

			// 2. pb.work (WorkFile)
			w1 := pbtest.GenWorkFile().Draw(rt, "work")
			wb1, err := config.FormatWork(w1)
			if err != nil {
				rt.Fatalf("FormatWork(w1): %v", err)
			}
			w2, err := config.ParseWork(wb1)
			if err != nil {
				rt.Fatalf("ParseWork(wb1): %v\n%s", err, wb1)
			}
			if !reflect.DeepEqual(w1, w2) {
				rt.Fatalf("WorkFile round-trip mismatch:\ngot:  %+v\nwant: %+v", w2, w1)
			}
			wb2, err := config.FormatWork(w2)
			if err != nil || !bytes.Equal(wb1, wb2) {
				rt.Fatalf("FormatWork not byte-idempotent: err=%v", err)
			}

			// 3. pb.lock (LockFile)
			l1 := pbtest.GenLockFile().Draw(rt, "lock")
			lb1, err := config.FormatLock(l1)
			if err != nil {
				rt.Fatalf("FormatLock(l1): %v", err)
			}
			l2, err := config.ParseLock(lb1)
			if err != nil {
				rt.Fatalf("ParseLock(lb1): %v\n%s", err, lb1)
			}
			if l1.Version != l2.Version ||
				!reflect.DeepEqual(nonEmptyOrNil(l1.Modules), nonEmptyOrNil(l2.Modules)) ||
				!reflect.DeepEqual(nonEmptyOrNil(l1.Rulesets), nonEmptyOrNil(l2.Rulesets)) ||
				!reflect.DeepEqual(nonEmptyOrNil(l1.Plugins), nonEmptyOrNil(l2.Plugins)) {
				rt.Fatalf("LockFile round-trip mismatch:\ngot:  %+v\nwant: %+v", l2, l1)
			}
			lb2, err := config.FormatLock(l2)
			if err != nil || !bytes.Equal(lb1, lb2) {
				rt.Fatalf("FormatLock not byte-idempotent: err=%v", err)
			}

			// 4. *.rules.yaml (RuleFile)
			r1 := pbtest.GenRuleFile().Draw(rt, "rules")
			rb1, err := config.FormatRuleFile(r1)
			if err != nil {
				rt.Fatalf("FormatRuleFile(r1): %v", err)
			}
			r2, err := config.ParseRuleFile(rb1)
			if err != nil {
				rt.Fatalf("ParseRuleFile(rb1): %v\n%s", err, rb1)
			}
			if !reflect.DeepEqual(r1, r2) {
				rt.Fatalf("RuleFile round-trip mismatch:\ngot:  %+v\nwant: %+v", r2, r1)
			}
			rb2, err := config.FormatRuleFile(r2)
			if err != nil || !bytes.Equal(rb1, rb2) {
				rt.Fatalf("FormatRuleFile not byte-idempotent: err=%v", err)
			}
		})
	})

	t.Run("SpellAndMultilineScalarRoundTrip", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			alphabet := []string{
				"a", " ", "  ", "\"", "'", "\\", ":", "#", "!", "?", "\n", "\n\n", "\t",
				"---", "\u0080", "\u0085", "\u009b", "\u2028", "\u2029", "\ufeff",
				"true", "null", "0", "-", "[", "]",
			}
			n := rapid.IntRange(0, 18).Draw(rt, "len")
			var b bytes.Buffer
			for range n {
				b.WriteString(rapid.SampledFrom(alphabet).Draw(rt, "tok"))
			}
			s := b.String()
			docSrc := []byte("k: " + config.Spell(s) + "\n")
			doc, err := config.Doc(docSrc)
			if err != nil {
				rt.Fatalf("Doc(Spell(%q)) failed: %v\nsrc: %s", s, err, docSrc)
			}
			got, ok := config.TextScalar(doc.Values[0].Value, false)
			if !ok || got != s {
				rt.Fatalf("Spell(%q) round-trip mismatch: got=%q (ok=%v) via %s", s, got, ok, docSrc)
			}

			// Exercise block-literal (`|`, `|-`, `|2`, `|2-`) emission across:
			// 1) map value (`FormatTestSuiteSource` fixture),
			// 2) map value inside a sequence mapping item (`ParamString` default),
			// 3) sequence scalar item (`ParamList` `- |2-` / `- |-`),
			// 4) nested map value inside a sequence mapping item (`ParamMap`).
			tsIn := []byte("cases:\n  - name: rt\n    files:\n      a.proto: " + config.Spell(s) + "\n")
			tsOut, err := config.FormatTestSuiteSource(tsIn)
			if err != nil {
				rt.Fatalf("FormatTestSuiteSource(%q) failed: %v\nin:\n%s", s, err, tsIn)
			}
			tsParsed, err := config.ParseTestSuite(tsOut)
			if err != nil {
				rt.Fatalf("ParseTestSuite(%q) failed: %v\nout:\n%s", s, err, tsOut)
			}
			if gotTS := tsParsed.Cases[0].Files["a.proto"]; gotTS != s {
				rt.Fatalf("TestSuite block-literal round-trip mismatch for %q: got %q\nout:\n%s", s, gotTS, tsOut)
			}

			rfIn := []byte(
				"celEnv: 1\nrules:\n  - id: R\n    kind: lint\n    target: file\n    severity: error\n" +
					"    params:\n" +
					"      - name: p_str\n        type: string\n        default: " + config.Spell(s) + "\n" +
					"      - name: p_list\n        type: list(string)\n        default:\n          - " + config.Spell(s) + "\n" +
					"      - name: p_map\n        type: map(string, string)\n        default:\n          k: " + config.Spell(s) + "\n" +
					"    cel: 'true'\n    message: m\n",
			)
			rfOut, err := config.FormatRuleFileSource(rfIn)
			if err != nil {
				rt.Fatalf("FormatRuleFileSource(%q) failed: %v\nin:\n%s", s, err, rfIn)
			}
			rfParsed, err := config.ParseRuleFile(rfOut)
			if err != nil {
				rt.Fatalf("ParseRuleFile(%q) failed: %v\nout:\n%s", s, err, rfOut)
			}
			params := rfParsed.Rules[0].Params
			if params[0].Default.Str != s || params[1].Default.List[0].Str != s || params[2].Default.Map["k"].Str != s {
				rt.Fatalf("RuleFile block-literal round-trip mismatch for %q:\nstr=%q\nlist=%q\nmap=%q\nout:\n%s",
					s, params[0].Default.Str, params[1].Default.List[0].Str, params[2].Default.Map["k"].Str, rfOut)
			}
		})
	})

	t.Run("StrictYAMLAndSchemaHazardRejectionPermutations", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			modPath := pbtest.GenModulePath().Draw(rt, "mod")
			ver := pbtest.GenSemVer(false).Draw(rt, "ver")

			hazard := rapid.SampledFrom([]struct {
				kind string
				raw  []byte
			}{
				// Anchors & aliases forbidden across all YAML inputs
				{"manifest", []byte("module: &m " + modPath + "\n")},
				{"manifest", []byte("deps:\n  " + modPath + ": &v " + ver + "\nreplace:\n  github.com/other/x: *v\n")},
				{"work", []byte("use:\n  - &u apis\n  - *u\n")},
				// Merge keys forbidden
				{"manifest", []byte("<<: {module: " + modPath + "}\n")},
				// Duplicate mapping keys forbidden
				{"manifest", []byte("module: " + modPath + "\nmodule: " + modPath + "\n")},
				{"work", []byte("use:\n  - a\nuse:\n  - b\n")},
				{"lock", []byte("version: 1\nversion: 1\n")},
				{"rules", []byte("celEnv: 1\ncelEnv: 1\nrules: []\n")},
				// NUL byte injection forbidden
				{"manifest", append([]byte("module: "+modPath), 0, '\n')},
				// Unquoted YAML null/bool ambiguity where string scalar required
				{"manifest", []byte("module: null\n")},
				{"manifest", []byte("module: true\n")},
				// Consumer manifest (no module) setting root or plugin without inputs
				{"manifest", []byte("root: proto\n")},
				{"manifest", []byte("generate:\n  plugins:\n    - ref: ghcr.io/acme/gen:v1\n      out: gen\n")},
				// include_wkt without include_imports
				{"manifest", []byte("module: " + modPath + "\ngenerate:\n  plugins:\n    - ref: ghcr.io/acme/gen:v1\n      out: gen\n      include_wkt: true\n")},
				// Module self-replacement
				{"manifest", []byte("module: " + modPath + "\nreplace:\n  " + modPath + ": ../other\n")},
				// Path traversal in root / use / out
				{"manifest", []byte("module: " + modPath + "\nroot: ../escape\n")},
				{"work", []byte("use:\n  - ../escape\n")},
				// Conflicting digests between modules and rulesets in pb.lock
				{"lock", []byte("version: 1\nmodules:\n  - path: " + modPath + "\n    version: " + ver + "\n    digest: h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n    provenance:\n      type: none\nrulesets:\n  - path: " + modPath + "\n    version: " + ver + "\n    digest: h1:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=\n    provenance:\n      type: none\n")},
			}).Draw(rt, "hazard")

			var err error
			switch hazard.kind {
			case "manifest":
				_, err = config.ParseManifest(hazard.raw)
			case "work":
				_, err = config.ParseWork(hazard.raw)
			case "lock":
				_, err = config.ParseLock(hazard.raw)
			case "rules":
				_, err = config.ParseRuleFile(hazard.raw)
			}
			if err == nil {
				rt.Fatalf("expected strict rejection for %s input:\n%s", hazard.kind, hazard.raw)
			}
		})
	})

	t.Run("AtomicWritesPreservePermissionsRefuseSymlinksAndLeaveZeroTempResidue", func(t *testing.T) {
		sb := pbtest.NewSandbox(t)
		rapid.Check(t, func(rt *rapid.T) {
			sub := filepath.Join(sb.WorkDir, rapid.StringMatching(`dir_[a-z]{3}`).Draw(rt, "dir"))
			if err := os.MkdirAll(sub, 0o755); err != nil {
				rt.Fatal(err)
			}
			target := filepath.Join(sub, config.ManifestFileName)
			m := pbtest.GenManifest().Draw(rt, "manifest")
			raw, err := config.FormatManifest(m)
			if err != nil {
				rt.Fatal(err)
			}

			if err := config.WriteAtomicRegularFile(target, raw, 0o600); err != nil {
				rt.Fatalf("WriteAtomicRegularFile: %v", err)
			}
			if runtime.GOOS != "windows" {
				st, sErr := os.Lstat(target)
				if sErr != nil || st.Mode().Perm() != 0o600 {
					rt.Fatalf("perm = %v (err=%v), want 0600", st.Mode().Perm(), sErr)
				}
			}

			// Symlink destination must be refused without mutating link target!
			sentinel := filepath.Join(sub, "outside.yaml")
			if err := os.WriteFile(sentinel, []byte("untouched\n"), 0o644); err != nil {
				rt.Fatal(err)
			}
			symPath := filepath.Join(sub, "sym_pb.yaml")
			_ = os.Remove(symPath)
			if err := os.Symlink(sentinel, symPath); err == nil {
				if wErr := config.WriteAtomicRegularFile(symPath, raw, 0o644); !errors.Is(wErr, config.ErrSymlinkTarget) {
					rt.Fatalf("expected config.ErrSymlinkTarget, got %v", wErr)
				}
				gotSentinel, _ := os.ReadFile(sentinel)
				if string(gotSentinel) != "untouched\n" {
					rt.Fatalf("symlink target mutated: %q", string(gotSentinel))
				}
				_ = os.Remove(symPath)
			}

			pbtest.AssertNoTempResidue(rt, sub)
		})
	})
}

func nonEmptyOrNil[S ~[]E, E any](s S) S {
	if len(s) == 0 {
		return nil
	}
	return s
}
