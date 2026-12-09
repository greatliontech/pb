package pbtest

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/protoc-go/cst"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/token"
	"pgregory.net/rapid"

	"github.com/greatliontech/pb/internal/config"
)

// --- Coordinate & Config Generators ---

// GenModulePath generates valid canonical pb module paths, including mixed-case
// segments (requiring case-encoding on proxies/caches), nested subpaths, and
// optional `/v2`..`/v4` major-version suffixes.
func GenModulePath() *rapid.Generator[string] {
	return rapid.Custom(func(rt *rapid.T) string {
		host := rapid.SampledFrom([]string{"github.com", "example.com", "gitlab.acme.io"}).Draw(rt, "host")
		owner := rapid.SampledFrom([]string{"acme", "AcmeOrg", "proto-team", "CoreAPI"}).Draw(rt, "owner")
		repo := rapid.SampledFrom([]string{"common", "Billing", "orders", "events-sdk", "telemetry"}).Draw(rt, "repo")
		path := host + "/" + owner + "/" + repo
		if rapid.Bool().Draw(rt, "hasSubpath") {
			sub := rapid.SampledFrom([]string{"apis", "proto", "services/auth", "PlatformV1"}).Draw(rt, "sub")
			path += "/" + sub
		}
		if rapid.Bool().Draw(rt, "hasMajorSuffix") {
			maj := rapid.SampledFrom([]string{"v2", "v3", "v4"}).Draw(rt, "major")
			path += "/" + maj
		}
		return path
	})
}

// GenSemVer generates canonical SemVer strings (`v0.x.y` .. `v3.x.y`, with optional prereleases).
func GenSemVer(allowPrerelease bool) *rapid.Generator[string] {
	return rapid.Custom(func(rt *rapid.T) string {
		maj := rapid.IntRange(0, 3).Draw(rt, "major")
		minV := rapid.IntRange(0, 5).Draw(rt, "minor")
		pat := rapid.IntRange(0, 9).Draw(rt, "patch")
		v := fmt.Sprintf("v%d.%d.%d", maj, minV, pat)
		if allowPrerelease && rapid.IntRange(0, 3).Draw(rt, "preChance") == 0 {
			pre := rapid.SampledFrom([]string{"alpha.1", "beta.2", "rc.1"}).Draw(rt, "pre")
			v += "-" + pre
		}
		return v
	})
}

// GenPseudoVersion generates canonical 12-hex-prefix pb pseudo-versions.
func GenPseudoVersion() *rapid.Generator[string] {
	return rapid.Custom(func(rt *rapid.T) string {
		base := rapid.SampledFrom([]string{
			"v0.0.0-",
			"v1.2.4-0.",
			"v2.0.0-rc.1.0.",
		}).Draw(rt, "base")
		ts := fmt.Sprintf("20260%d%02d%02d%02d%02d",
			rapid.IntRange(1, 9).Draw(rt, "mon"),
			rapid.IntRange(1, 28).Draw(rt, "day"),
			rapid.IntRange(0, 23).Draw(rt, "hr"),
			rapid.IntRange(0, 59).Draw(rt, "min"),
			rapid.IntRange(0, 59).Draw(rt, "sec"),
		)
		var raw [6]byte
		for i := range raw {
			raw[i] = byte(rapid.IntRange(0, 255).Draw(rt, fmt.Sprintf("b%d", i)))
		}
		return base + ts + "-" + hex.EncodeToString(raw[:])
	})
}

// GenRootSubdir generates valid `pb.yaml` `root` subdirectories.
func GenRootSubdir() *rapid.Generator[string] {
	return rapid.SampledFrom([]string{".", "proto", "api/proto", "idl"})
}

// GenRulesetAlias generates valid ruleset aliases (`[A-Za-z][A-Za-z0-9_]*`).
func GenRulesetAlias() *rapid.Generator[string] {
	return rapid.SampledFrom([]string{"std", "org_style", "breakingRef", "api_v1", "lintCore"})
}

func genDigestH1(rt *rapid.T, label string) string {
	var b [32]byte
	for i := range b {
		b[i] = byte(rapid.IntRange(0, 255).Draw(rt, label+fmt.Sprintf("_%d", i)))
	}
	return "h1:" + base64.StdEncoding.EncodeToString(b[:])
}

func genSHA256Hex(rt *rapid.T, label string) string {
	var b [32]byte
	for i := range b {
		b[i] = byte(rapid.IntRange(0, 255).Draw(rt, label+fmt.Sprintf("_%d", i)))
	}
	return "sha256:" + hex.EncodeToString(b[:])
}

// GenTrustConfig generates valid `config.TrustConfig` structures for `pb.yaml` or `pb.work`.
func GenTrustConfig(forWork bool) *rapid.Generator[*config.TrustConfig] {
	return rapid.Custom(func(rt *rapid.T) *config.TrustConfig {
		tc := &config.TrustConfig{
			Posture: rapid.SampledFrom([]config.TrustPosture{
				config.PostureAllowUnsigned,
				config.PostureRequireProvenance,
			}).Draw(rt, "posture"),
			AllowLocal: !forWork && rapid.Bool().Draw(rt, "allowLocal"),
			MinTier:    rapid.SampledFrom([]string{"", "OS", "Strong"}).Draw(rt, "minTier"),
		}
		if rapid.Bool().Draw(rt, "hasModRules") {
			post := rapid.SampledFrom([]config.TrustPosture{config.PostureAllowUnsigned, config.PostureRequireProvenance}).Draw(rt, "modRulePosture")
			r := config.TrustRule{
				Prefix:  "github.com/acme",
				Posture: post,
			}
			if post == config.PostureRequireProvenance {
				if rapid.Bool().Draw(rt, "useOIDC") {
					r.Issuer = "https://token.actions.githubusercontent.com"
					r.SAN = "https://github.com/acme/*"
				} else {
					r.Keys = []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILM+rvN+ot98qgEN796jTiQfZfG1KaT0PtFDJ/XFSqti"}
				}
			}
			tc.Modules = []config.TrustRule{r}
		}
		return tc
	})
}

// GenManifest generates valid canonical `config.Manifest` ASTs exercising all optional sections.
func GenManifest() *rapid.Generator[*config.Manifest] {
	return rapid.Custom(func(rt *rapid.T) *config.Manifest {
		m := &config.Manifest{Root: "."}
		if rapid.IntRange(0, 4).Draw(rt, "hasModule") > 0 {
			m.Module = GenModulePath().Draw(rt, "module")
			m.Root = GenRootSubdir().Draw(rt, "root")
		}
		depCount := rapid.IntRange(0, 3).Draw(rt, "depCount")
		if depCount > 0 {
			m.Deps = make(map[string]string, depCount)
			for i := range depCount {
				dp := GenModulePath().Draw(rt, fmt.Sprintf("depPath_%d", i))
				if dp == m.Module {
					continue
				}
				if rapid.Bool().Draw(rt, fmt.Sprintf("depPseudo_%d", i)) {
					m.Deps[dp] = GenPseudoVersion().Draw(rt, fmt.Sprintf("depVer_%d", i))
				} else {
					m.Deps[dp] = GenSemVer(true).Draw(rt, fmt.Sprintf("depVer_%d", i))
				}
			}
			if len(m.Deps) == 0 {
				m.Deps = nil
			}
		}
		if rapid.Bool().Draw(rt, "hasReplace") {
			repMod := GenModulePath().Draw(rt, "repMod")
			if repMod != m.Module {
				if rapid.Bool().Draw(rt, "repIsDir") {
					m.Replace = map[string]config.ReplaceTarget{
						repMod: {Dir: rapid.SampledFrom([]string{"../local_dep", "./vendor/dep"}).Draw(rt, "repDir")},
					}
				} else {
					altMod := GenModulePath().Draw(rt, "altMod")
					m.Replace = map[string]config.ReplaceTarget{
						repMod: {Module: altMod, Version: GenSemVer(false).Draw(rt, "altVer")},
					}
				}
			}
		}
		if rapid.Bool().Draw(rt, "hasRulesets") {
			rs := map[string]config.RulesetTarget{}
			if rapid.Bool().Draw(rt, "hasLocalRuleset") {
				rs["local"] = config.RulesetTarget{
					Path: rapid.SampledFrom([]string{"./rules", "./rules@v1", "../shared", "."}).Draw(rt, "localRSPath"),
				}
			}
			if rapid.Bool().Draw(rt, "hasExtRuleset") {
				rs["ext"] = config.RulesetTarget{
					Path:    "github.com/acme/rules",
					Version: rapid.SampledFrom([]string{"v1.0.0", "v0.1.0-rc.1", ""}).Draw(rt, "extRSVer"),
				}
			}
			if rapid.Bool().Draw(rt, "hasKeywordAliasRuleset") {
				kw := rapid.SampledFrom([]string{"no", "on", "true", "null"}).Draw(rt, "kwAlias")
				rs[kw] = config.RulesetTarget{Path: "./kw_rules"}
			}
			if len(rs) > 0 {
				m.Rulesets = rs
			}
		}
		if rapid.Bool().Draw(rt, "hasLint") {
			lc := &config.LintConfig{
				DisallowCommentIgnores: rapid.Bool().Draw(rt, "disallowCmt"),
			}
			if rapid.Bool().Draw(rt, "hasLintEnable") {
				lc.HasEnable = true
				lc.Enable = rapid.SampledFrom([][]string{nil, {"STYLE"}, {"CORE", "NAMING"}}).Draw(rt, "enable")
			}
			if rapid.Bool().Draw(rt, "hasLintExclude") {
				lc.Exclude = []string{"LEGACY_RULE"}
			}
			if rapid.Bool().Draw(rt, "hasLintSev") {
				lc.Severity = map[string]string{
					"STYLE": rapid.SampledFrom([]string{"error", "warning"}).Draw(rt, "sev"),
				}
			}
			if rapid.Bool().Draw(rt, "hasLintParams") {
				lc.Params = map[string]map[string]config.ParamValue{
					"MAX_FIELDS": {
						"limit": {Kind: config.ParamInt, Int: int64(rapid.IntRange(1, 64).Draw(rt, "limit"))},
						"label": {Kind: config.ParamString, Str: rapid.SampledFrom([]string{"strict", "relaxed"}).Draw(rt, "label")},
					},
				}
			}
			if rapid.Bool().Draw(rt, "hasLintIgnore") {
				lc.Ignore = []config.IgnoreEntry{
					{Paths: []string{"legacy/**"}, Rules: []string{"STYLE"}},
				}
			}
			m.Lint = lc
		}
		if rapid.Bool().Draw(rt, "hasBreaking") {
			m.Breaking = &config.BreakingConfig{
				Against: rapid.SampledFrom([]string{"", "pinned", "HEAD~1", "baseline.binpb"}).Draw(rt, "against"),
				Exclude: []string{"WIRE_JSON"},
			}
		}
		if rapid.Bool().Draw(rt, "hasGenerate") {
			var defaultInputs []config.InputSpec
			if m.Module == "" || rapid.Bool().Draw(rt, "hasGenInputs") {
				defaultInputs = []config.InputSpec{{Module: "github.com/acme/shared"}}
			}
			incImp := rapid.Bool().Draw(rt, "incImp")
			gc := &config.GenerateConfig{
				GenerateJob: config.GenerateJob{
					Clean:  rapid.Bool().Draw(rt, "genClean"),
					Inputs: defaultInputs,
					Plugins: []config.PluginSpec{
						{
							Ref:            "ghcr.io/acme/protoc-gen-go:v1.36.0",
							Out:            "gen/go",
							Opt:            []string{"paths=source_relative"},
							IncludeImports: incImp,
							IncludeWKT:     incImp && rapid.Bool().Draw(rt, "incWKT"),
						},
					},
					Overrides: []config.OverrideSpec{
						{
							Files:    []string{"**/*.proto"},
							Option:   "go_package",
							Value:    "github.com/acme/gen/v1",
							HasValue: true,
						},
					},
				},
			}
			if rapid.Bool().Draw(rt, "hasNamedJob") {
				var jobInputs []config.InputSpec
				if m.Module == "" || rapid.Bool().Draw(rt, "hasJobInputs") {
					jobInputs = []config.InputSpec{{Path: "proto"}}
				}
				gc.Jobs = map[string]config.GenerateJob{
					"docs": {
						Inputs: jobInputs,
						Plugins: []config.PluginSpec{
							{Local: []string{"protoc-gen-doc", "--markdown"}, Out: "gen/docs"},
						},
					},
				}
			}
			m.Generate = gc
		}
		if rapid.Bool().Draw(rt, "hasTrust") {
			m.Trust = GenTrustConfig(false).Draw(rt, "trust")
		}
		return m
	})
}

// GenWorkFile generates valid canonical `config.WorkFile` structures.
func GenWorkFile() *rapid.Generator[*config.WorkFile] {
	return rapid.Custom(func(rt *rapid.T) *config.WorkFile {
		dirs := rapid.SampledFrom([][]string{
			{"apis"},
			{"core", "edge"},
			{"proto/common", "services/billing", "services/orders"},
		}).Draw(rt, "use")
		wf := &config.WorkFile{
			Use: slices.Clone(dirs),
		}
		if rapid.Bool().Draw(rt, "hasReplace") {
			wf.Replace = map[string]config.ReplaceTarget{
				"github.com/acme/shared": {Dir: "../shared"},
			}
		}
		if rapid.Bool().Draw(rt, "hasTrust") {
			wf.Trust = GenTrustConfig(true).Draw(rt, "trust")
		}
		return wf
	})
}

// GenLockFile generates valid canonical `config.LockFile` structures across provenance types.
func GenLockFile() *rapid.Generator[*config.LockFile] {
	return rapid.Custom(func(rt *rapid.T) *config.LockFile {
		lf := &config.LockFile{Version: 1}
		nMods := rapid.IntRange(0, 4).Draw(rt, "nMods")
		byPair := make(map[string]config.ModulePin)
		for i := range nMods {
			mp := GenModulePath().Draw(rt, fmt.Sprintf("mp_%d", i))
			ver := GenSemVer(false).Draw(rt, fmt.Sprintf("mv_%d", i))
			pairKey := mp + "@" + ver
			if _, dup := byPair[pairKey]; dup {
				continue
			}
			modHash := ""
			if rapid.Bool().Draw(rt, fmt.Sprintf("hasMod_%d", i)) {
				modHash = genSHA256Hex(rt, fmt.Sprintf("mh_%d", i))
			}
			prov := config.ProvenanceRecord{Type: config.ProvNone}
			switch rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("provKind_%d", i)) {
			case 1:
				prov = config.ProvenanceRecord{
					Type:         config.ProvGitSignedTag,
					ObjectFormat: "sha1",
					Object:       "0123456789abcdef0123456789abcdef01234567",
					Repo:         "https://github.com/acme/common",
					Identity: &config.OIDCIdentity{
						Issuer: "https://accounts.google.com",
						SAN:    "release@acme.io",
					},
				}
			case 2:
				prov = config.ProvenanceRecord{
					Type:         config.ProvGitPinnedKey,
					ObjectFormat: "sha256",
					Object:       "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
					Repo:         "https://github.com/acme/common",
					Key: &config.KeyRecord{
						Kind:        "ssh",
						Fingerprint: "SHA256:uNiVztksCsDhcc0u9e8BujQXVUpKZIDTMczCvj3tD2s",
					},
				}
			}
			pin := config.ModulePin{
				Path:       mp,
				Version:    ver,
				Digest:     genDigestH1(rt, fmt.Sprintf("md_%d", i)),
				Modfile:    modHash,
				Provenance: prov,
			}
			byPair[pairKey] = pin
			lf.Modules = append(lf.Modules, pin)
		}
		config.SortModulePins(lf.Modules)

		if rapid.Bool().Draw(rt, "hasRulesets") {
			nRules := rapid.IntRange(1, 2).Draw(rt, "nRulePins")
			seenRS := make(map[string]bool)
			for i := range nRules {
				rp := GenModulePath().Draw(rt, fmt.Sprintf("rp_%d", i))
				rv := GenSemVer(false).Draw(rt, fmt.Sprintf("rv_%d", i))
				rk := rp + "@" + rv
				if seenRS[rk] {
					continue
				}
				seenRS[rk] = true
				if existing, shared := byPair[rk]; shared {
					lf.Rulesets = append(lf.Rulesets, existing)
					continue
				}
				lf.Rulesets = append(lf.Rulesets, config.ModulePin{
					Path:       rp,
					Version:    rv,
					Digest:     genDigestH1(rt, fmt.Sprintf("rd_%d", i)),
					Modfile:    genSHA256Hex(rt, fmt.Sprintf("rmh_%d", i)),
					Provenance: config.ProvenanceRecord{Type: config.ProvNone},
				})
			}
			config.SortModulePins(lf.Rulesets)
		}

		if rapid.Bool().Draw(rt, "hasPlugin") {
			lf.Plugins = []config.PluginPin{
				{
					Ref:        "ghcr.io/acme/protoc-gen-go:v1.36.0",
					Scheme:     "oci",
					Digest:     genSHA256Hex(rt, "plugDigest"),
					Provenance: config.ProvenanceRecord{Type: config.ProvNone},
				},
			}
		}
		return lf
	})
}

// GenRuleFile generates valid `config.RuleFile` ASTs (`celEnv: 1`).
func GenRuleFile() *rapid.Generator[*config.RuleFile] {
	return rapid.Custom(func(rt *rapid.T) *config.RuleFile {
		rf := &config.RuleFile{CELEnv: 1}
		if rapid.Bool().Draw(rt, "hasFunc") {
			rf.Functions = []config.FunctionSpec{
				{
					Name:    "nonEmpty",
					Params:  []config.FuncParam{{Name: "s", Type: "string"}},
					Returns: "bool",
					CEL:     "size(s) > 0",
				},
			}
		}
		nRules := rapid.IntRange(1, 3).Draw(rt, "nRules")
		for i := range nRules {
			kind := rapid.SampledFrom([]string{"lint", "breaking"}).Draw(rt, fmt.Sprintf("rKind_%d", i))
			target := rapid.SampledFrom([]string{"file", "message", "field", "enum", "service"}).Draw(rt, fmt.Sprintf("rTarget_%d", i))
			sev := rapid.SampledFrom([]string{"error", "warning"}).Draw(rt, fmt.Sprintf("rSev_%d", i))
			rs := config.RuleSpec{
				ID:       fmt.Sprintf("CUSTOM_RULE_%d", i+1),
				Kind:     kind,
				Target:   target,
				Severity: sev,
				Tags:     []string{"STYLE"},
				CEL:      "true",
				Message:  config.RuleMessage{Text: fmt.Sprintf("rule %d triggered", i+1)},
			}
			if kind == "lint" && rapid.Bool().Draw(rt, fmt.Sprintf("hasParam_%d", i)) {
				rs.Params = []config.RuleParamSpec{
					{
						Name:    "max_len",
						Type:    "int",
						Default: config.ParamValue{Kind: config.ParamInt, Int: 32},
					},
				}
			}
			if kind == "lint" && target == "field" && rapid.Bool().Draw(rt, fmt.Sprintf("hasFix_%d", i)) {
				rs.Fix = &config.RuleFixSpec{ReplacementCEL: `"fixed_field"`}
			}
			rf.Rules = append(rf.Rules, rs)
		}
		return rf
	})
}

// --- Multi-Syntax .proto Closure & Whitespace Generators ---

// ProtoSyntax enumerates the Protobuf language modes exercised by property generators.
type ProtoSyntax string

// Supported ProtoSyntax generator modes.
const (
	SyntaxProto2      ProtoSyntax = "proto2"
	SyntaxProto3      ProtoSyntax = "proto3"
	SyntaxEdition2023 ProtoSyntax = "edition2023"
	SyntaxEdition2024 ProtoSyntax = "edition2024"
)

// GeneratedProtoFile describes one generated valid `.proto` file in a closure.
type GeneratedProtoFile struct {
	Path          string
	Syntax        ProtoSyntax
	Package       string
	PrimaryMsg    string
	PrimaryEnum   string
	ExtOptionName string
	Source        string
}

// GeneratedProtoClosure holds a topologically ordered, compilable multi-file `.proto` DAG.
type GeneratedProtoClosure struct {
	Files []GeneratedProtoFile // topological order: Files[i] only imports Files[0..i-1]
}

// ByPath returns the closure's files as a `path -> source` map.
func (c *GeneratedProtoClosure) ByPath() map[string]string {
	out := make(map[string]string, len(c.Files))
	for _, f := range c.Files {
		out[f.Path] = f.Source
	}
	return out
}

// GenProtoClosure generates a valid, compilable 1..4 file `.proto` DAG exercising
// proto2 (groups, extensions, defaults, required/optional, reserved), proto3
// (maps, oneofs, optional, WKT Timestamp/Duration, services/RPCs), edition 2023,
// and edition 2024 (features, import public, import option + RETENTION_SOURCE),
// with optional ASCII and multibyte UTF-8 comments.
func GenProtoClosure(allowMultibyteComments bool) *rapid.Generator[*GeneratedProtoClosure] {
	return rapid.Custom(func(rt *rapid.T) *GeneratedProtoClosure {
		fileCount := rapid.IntRange(1, 4).Draw(rt, "fileCount")
		var files []GeneratedProtoFile

		commentSample := []string{
			"Leading documentation for generated declaration.",
			" Wire-safe contract invariant.",
		}
		if allowMultibyteComments {
			commentSample = append(commentSample,
				"Unicode UTF-8/UTF-16 check: αβγ — 日本語 — 🚀!",
			)
		}

		for idx := range fileCount {
			syn := rapid.SampledFrom([]ProtoSyntax{
				SyntaxProto2,
				SyntaxProto3,
				SyntaxEdition2023,
				SyntaxEdition2024,
			}).Draw(rt, fmt.Sprintf("syn_%d", idx))

			alpha := string('A' + rune(idx))
			lowerAlpha := string('a' + rune(idx))
			pkg := fmt.Sprintf("gen.pkg%s.v1", lowerAlpha)
			path := fmt.Sprintf("gen/pkg%s/v1/schema_%s.proto", lowerAlpha, lowerAlpha)
			msgName := fmt.Sprintf("Record%s", alpha)
			enumName := fmt.Sprintf("State%s", alpha)
			enumZero := fmt.Sprintf("STATE_%s_UNSPECIFIED", alpha)
			enumReady := fmt.Sprintf("STATE_%s_READY", alpha)

			var b strings.Builder
			if rapid.Bool().Draw(rt, fmt.Sprintf("hdrCmt_%d", idx)) {
				fmt.Fprintf(&b, "// %s\n\n", rapid.SampledFrom(commentSample).Draw(rt, fmt.Sprintf("hc_%d", idx)))
			}
			switch syn {
			case SyntaxProto2:
				b.WriteString("syntax = \"proto2\";\n\n")
			case SyntaxProto3:
				b.WriteString("syntax = \"proto3\";\n\n")
			case SyntaxEdition2023:
				b.WriteString("edition = \"2023\";\n\n")
			case SyntaxEdition2024:
				b.WriteString("edition = \"2024\";\n\n")
			}
			fmt.Fprintf(&b, "package %s;\n\n", pkg)

			useTimestamp := rapid.Bool().Draw(rt, fmt.Sprintf("useTS_%d", idx))
			needDescProto := rapid.Bool().Draw(rt, fmt.Sprintf("extOpt_%d", idx))
			extOptName := ""
			if needDescProto {
				extOptName = fmt.Sprintf("tag_note_%s", lowerAlpha)
			}
			var importedPrev *GeneratedProtoFile
			if idx > 0 && rapid.Bool().Draw(rt, fmt.Sprintf("impPrev_%d", idx)) {
				prevIdx := rapid.IntRange(0, idx-1).Draw(rt, fmt.Sprintf("prevIdx_%d", idx))
				importedPrev = &files[prevIdx]
			}
			useOptionImport := syn == SyntaxEdition2024 && importedPrev != nil && importedPrev.ExtOptionName != "" &&
				rapid.Bool().Draw(rt, fmt.Sprintf("optImp_%d", idx))

			var imports []string
			if needDescProto {
				imports = append(imports, `import "google/protobuf/descriptor.proto";`)
			}
			if useTimestamp {
				imports = append(imports, `import "google/protobuf/timestamp.proto";`)
			}
			if importedPrev != nil {
				switch {
				case useOptionImport:
					imports = append(imports, fmt.Sprintf("import option %q;", importedPrev.Path))
				case (syn == SyntaxEdition2023 || syn == SyntaxEdition2024) && rapid.IntRange(0, 3).Draw(rt, fmt.Sprintf("pubImp_%d", idx)) == 0:
					imports = append(imports, fmt.Sprintf("import public %q;", importedPrev.Path))
				default:
					imports = append(imports, fmt.Sprintf("import %q;", importedPrev.Path))
				}
			}
			if len(imports) > 0 {
				for _, imp := range imports {
					b.WriteString(imp + "\n")
				}
				b.WriteByte('\n')
			}

			if syn == SyntaxEdition2023 || syn == SyntaxEdition2024 {
				fp := rapid.SampledFrom([]string{"EXPLICIT", "IMPLICIT"}).Draw(rt, fmt.Sprintf("fp_%d", idx))
				fmt.Fprintf(&b, "option features.field_presence = %s;\n\n", fp)
			}

			if needDescProto {
				extLabel := "optional "
				if syn == SyntaxEdition2023 || syn == SyntaxEdition2024 {
					extLabel = ""
				}
				fmt.Fprintf(&b, "extend google.protobuf.MessageOptions {\n  %sstring %s = %d [retention = RETENTION_SOURCE];\n}\n\n",
					extLabel, extOptName, 50100+idx)
			}

			// Enum declaration
			fmt.Fprintf(&b, "// %s\n", rapid.SampledFrom(commentSample).Draw(rt, fmt.Sprintf("ec_%d", idx)))
			fmt.Fprintf(&b, "enum %s {\n  %s = 0;\n  %s = 1;\n}\n\n", enumName, enumZero, enumReady)

			// Message declaration
			fmt.Fprintf(&b, "// %s\n", rapid.SampledFrom(commentSample).Draw(rt, fmt.Sprintf("mc_%d", idx)))
			if syn == SyntaxEdition2024 && rapid.Bool().Draw(rt, fmt.Sprintf("exportMsg_%d", idx)) {
				fmt.Fprintf(&b, "export message %s {\n", msgName)
			} else {
				fmt.Fprintf(&b, "message %s {\n", msgName)
			}
			if needDescProto {
				fmt.Fprintf(&b, "  option (%s) = \"v%d\";\n", extOptName, idx+1)
			}
			if useOptionImport {
				fmt.Fprintf(&b, "  option (%s.%s) = \"opt_%d\";\n", importedPrev.Package, importedPrev.ExtOptionName, idx+1)
			}
			if rapid.Bool().Draw(rt, fmt.Sprintf("hasReserved_%d", idx)) {
				if syn == SyntaxEdition2023 || syn == SyntaxEdition2024 {
					b.WriteString("  reserved 90 to 95;\n  reserved obsolete_field;\n")
				} else {
					b.WriteString("  reserved 90 to 95;\n  reserved \"obsolete_field\";\n")
				}
			}

			scalar := rapid.SampledFrom([]string{"string", "int32", "int64", "uint32", "bool", "bytes"}).Draw(rt, fmt.Sprintf("sc_%d", idx))
			switch syn {
			case SyntaxProto2:
				fmt.Fprintf(&b, "  optional %s primary_id = 1; // field doc\n", scalar)
				fmt.Fprintf(&b, "  optional %s state = 2 [default = %s];\n", enumName, enumReady)
				fmt.Fprintf(&b, "  repeated string labels = 3;\n")
				if rapid.Bool().Draw(rt, fmt.Sprintf("hasGroup_%d", idx)) {
					fmt.Fprintf(&b, "  optional group SubGroup%s = 4 {\n    optional int32 count = 1 [default = 7];\n  }\n", alpha)
				}
				if rapid.Bool().Draw(rt, fmt.Sprintf("hasExtRange_%d", idx)) {
					b.WriteString("  extensions 100 to 150;\n")
				}
			case SyntaxProto3:
				fmt.Fprintf(&b, "  %s primary_id = 1;\n", scalar)
				fmt.Fprintf(&b, "  optional %s state = 2;\n", enumName)
				mapKey := rapid.SampledFrom([]string{"string", "int32", "int64", "uint64", "bool"}).Draw(rt, fmt.Sprintf("mk_%d", idx))
				fmt.Fprintf(&b, "  map<%s, string> attrs = 3;\n", mapKey)
			default: // Editions 2023 / 2024
				fmt.Fprintf(&b, "  %s primary_id = 1;\n", scalar)
				fmt.Fprintf(&b, "  %s state = 2;\n", enumName)
				fmt.Fprintf(&b, "  repeated int64 metrics = 3;\n")
			}

			optPref := ""
			if syn == SyntaxProto2 {
				optPref = "optional "
			}
			if useTimestamp {
				fmt.Fprintf(&b, "  %sgoogle.protobuf.Timestamp created_at = 5;\n", optPref)
			}
			if importedPrev != nil && !useOptionImport {
				fmt.Fprintf(&b, "  %s%s.%s upstream = 6;\n", optPref, importedPrev.Package, importedPrev.PrimaryMsg)
			}
			if rapid.Bool().Draw(rt, fmt.Sprintf("hasOneof_%d", idx)) {
				b.WriteString("  oneof payload {\n    string text_val = 7;\n    int64 num_val = 8;\n  }\n")
			}
			if rapid.Bool().Draw(rt, fmt.Sprintf("hasNested_%d", idx)) {
				fmt.Fprintf(&b, "  message NestedMeta {\n    %sstring key = 1;\n  }\n  %sNestedMeta meta = 9;\n", optPref, optPref)
			}
			b.WriteString("}\n")

			if rapid.Bool().Draw(rt, fmt.Sprintf("hasSvc_%d", idx)) {
				streamIn := ""
				if rapid.Bool().Draw(rt, fmt.Sprintf("sIn_%d", idx)) {
					streamIn = "stream "
				}
				streamOut := ""
				if rapid.Bool().Draw(rt, fmt.Sprintf("sOut_%d", idx)) {
					streamOut = "stream "
				}
				fmt.Fprintf(&b, "\nservice %sService {\n  rpc Handle(%s%s) returns (%s%s);\n}\n",
					msgName, streamIn, msgName, streamOut, msgName)
			}

			files = append(files, GeneratedProtoFile{
				Path:          path,
				Syntax:        syn,
				Package:       pkg,
				PrimaryMsg:    msgName,
				PrimaryEnum:   enumName,
				ExtOptionName: extOptName,
				Source:        b.String(),
			})
		}

		return &GeneratedProtoClosure{Files: files}
	})
}

// MessUpProtoWhitespace scrambles horizontal and vertical whitespace trivia
// between tokens of valid `.proto` source src without altering token order,
// string literals, or comment text, producing an ugly-but-equivalent input
// for formatter idempotence and semantic-preservation property tests.
func MessUpProtoWhitespace(rt *rapid.T, src []byte) []byte {
	tr := syntax.Parse(src, syntax.Options{File: "messy.proto"})
	var out bytes.Buffer
	nlRun := 0
	flushNewlines := func() {
		if nlRun == 0 {
			return
		}
		n := 1
		if nlRun >= 2 {
			n = rapid.IntRange(2, 4).Draw(rt, "nlCount")
		}
		nlRun = 0
		for range n {
			if rapid.IntRange(0, 3).Draw(rt, "crlf") == 0 {
				out.WriteString("\r\n")
			} else {
				out.WriteByte('\n')
			}
		}
		out.WriteString(rapid.SampledFrom([]string{"", " ", "   ", "\t", " \t "}).Draw(rt, "indent"))
	}
	writeTrivia := func(tv cst.Trivia, leading bool) {
		txt := tv.Text()
		switch tv.Kind() {
		case token.TriviaNewline:
			nlRun++
		case token.TriviaWhitespace:
			if nlRun > 0 {
				// Ignore horizontal whitespace inside a multi-newline blank-line run so consecutive newlines stay grouped!
				return
			}
			out.WriteString(rapid.SampledFrom([]string{" ", "  ", "    ", "\t"}).Draw(rt, "hspace"))
		case token.TriviaLineComment:
			flushNewlines()
			out.WriteString(txt)
		case token.TriviaBlockComment:
			flushNewlines()
			out.WriteString(txt)
			if !leading {
				out.WriteByte(' ')
			}
		default:
			flushNewlines()
			out.WriteString(txt)
		}
	}

	prevNeedSpace := false
	isWordByte := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '.'
	}

	for tok := range tr.Root().Tokens() {
		if tok.Kind() == token.KindEOF {
			for tv := range tok.Leading() {
				writeTrivia(tv, true)
			}
			flushNewlines()
			break
		}
		hasLeading := false
		for tv := range tok.Leading() {
			hasLeading = true
			writeTrivia(tv, true)
		}
		flushNewlines()
		txt := tok.Text()
		if !hasLeading && len(txt) > 0 {
			if prevNeedSpace && isWordByte(txt[0]) {
				out.WriteString(rapid.SampledFrom([]string{" ", "   ", "\t"}).Draw(rt, "sepSpace"))
			} else if rapid.IntRange(0, 2).Draw(rt, "extraGap") == 0 {
				out.WriteString(rapid.SampledFrom([]string{" ", "  ", "\t"}).Draw(rt, "gap"))
			}
		}
		out.WriteString(txt)
		prevNeedSpace = len(txt) > 0 && isWordByte(txt[len(txt)-1])
		for tv := range tok.Trailing() {
			prevNeedSpace = false
			writeTrivia(tv, false)
		}
	}
	flushNewlines()
	return out.Bytes()
}

// --- Acyclic Multi-Module MVS & Reachability Universe Generator ---

// UniverseModVer describes one version of an external module in a generated MVS Universe.
type UniverseModVer struct {
	Spec      ModuleSpec
	ProtoPath string
	PkgName   string
	MsgName   string
	HasRules  bool
	RuleID    string
}

// UniverseMod describes all published versions of one external module in topological order.
type UniverseMod struct {
	Path     string
	Versions []UniverseModVer // sorted ascending by SemVer
}

// Universe describes a complete self-contained multi-module dependency ecosystem
// (external proxy catalog + local replaced directories + standalone or `pb.work` root layout)
// for differential MVS and stateful dependency-management testing.
type Universe struct {
	Mods            []UniverseMod          // topological order: Mods[i] only depends on Mods[j] with j > i
	WorkspaceMode   bool                   // false = standalone pb.yaml; true = 2-member pb.work
	RootSubdir      string                 // "." or "proto" for primary owned module
	DirectImports   []int                  // indices into Mods imported by primary owned module
	SecondaryImps   []int                  // indices into Mods imported by second pb.work member
	CrossMemberImp  bool                   // true when member A imports member B in pb.work mode
	LocalReplaced   map[int]UniverseModVer // Mod index -> local directory replacement module
	VersionReplaced map[int]ModuleSpec     // Mod index -> forked <altPath>@<ver> replacement module
	RulesetImport   int                    // Mod index used in rulesets (-1 if none)
	StaleExtraDeps  map[string]string      // unimported/stale initial deps in pb.yaml to verify pruning
	NestedBoundary  bool                   // true when a nested non-member sub-module with its own pb.yaml exists
}

// AllProxySpecs returns every ModuleSpec to publish to a ProxyServer for u.
func (u *Universe) AllProxySpecs() []ModuleSpec {
	var out []ModuleSpec
	for _, m := range u.Mods {
		for _, v := range m.Versions {
			out = append(out, v.Spec)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(u.VersionReplaced)) {
		out = append(out, u.VersionReplaced[k])
	}
	return out
}

// GenUniverse generates random acyclic diamond MVS universes covering SemVer
// upgrades, declared vs synthesized external modules, non-dot `root` subtrees,
// ruleset dependencies, local-dir and `<mod>@<ver>` replacements, nested
// `pb.yaml` boundaries, and standalone vs `pb.work` workspace layouts.
func GenUniverse() *rapid.Generator[*Universe] {
	return rapid.Custom(func(rt *rapid.T) *Universe {
		numMods := rapid.IntRange(4, 6).Draw(rt, "numMods")
		mods := make([]UniverseMod, numMods)

		// Build from sink (numMods-1) backwards to 0 so dependencies strictly point to higher indices!
		for i := numMods - 1; i >= 0; i-- {
			modPath := fmt.Sprintf("example.com/univ/mod%d", i)
			numVers := rapid.IntRange(1, 3).Draw(rt, fmt.Sprintf("numVers_%d", i))
			hasRules := rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("rules_%d", i)) == 0
			ruleID := fmt.Sprintf("MOD%d_CHECK", i)
			vers := make([]UniverseModVer, 0, numVers)

			for vIdx := range numVers {
				verStr := fmt.Sprintf("v1.%d.0", vIdx)
				rootDir := "."
				if rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("root_%d_%d", i, vIdx)) == 0 {
					rootDir = "proto"
				}

				deps := make(map[string]string)
				var impLines []string
				var fieldLines []string
				fieldTag := 2
				for j := i + 1; j < numMods; j++ {
					if rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("edge_%d_%d_to_%d", i, vIdx, j)) == 0 {
						targetMod := mods[j]
						pickV := rapid.IntRange(0, len(targetMod.Versions)-1).Draw(rt, fmt.Sprintf("verPick_%d_%d_%d", i, vIdx, j))
						tv := targetMod.Versions[pickV]
						deps[targetMod.Path] = tv.Spec.Version
						impLines = append(impLines, fmt.Sprintf("import %q;", tv.ProtoPath))
						fieldLines = append(fieldLines, fmt.Sprintf("  %s.%s dep_%d = %d;", tv.PkgName, tv.MsgName, j, fieldTag))
						fieldTag++
					}
				}

				synthesized := len(deps) == 0 && rootDir == "." && rapid.Bool().Draw(rt, fmt.Sprintf("synth_%d_%d", i, vIdx))
				protoRel := fmt.Sprintf("m%d/v1/item.proto", i)
				archProtoPath := protoRel
				if rootDir != "." {
					archProtoPath = rootDir + "/" + protoRel
				}
				pkgName := fmt.Sprintf("univ.m%d.v1", i)
				msgName := fmt.Sprintf("Mod%dItem", i)

				var pb strings.Builder
				pb.WriteString("syntax = \"proto3\";\n")
				fmt.Fprintf(&pb, "package %s;\n\n", pkgName)
				for _, l := range impLines {
					pb.WriteString(l + "\n")
				}
				if len(impLines) > 0 {
					pb.WriteByte('\n')
				}
				fmt.Fprintf(&pb, "message %s {\n  string id = 1;\n", msgName)
				for _, fl := range fieldLines {
					pb.WriteString(fl + "\n")
				}
				pb.WriteString("}\n")

				files := map[string]string{
					archProtoPath: pb.String(),
				}
				if hasRules {
					archRulePath := "rules/lint.rules.yaml"
					if rootDir != "." {
						archRulePath = rootDir + "/" + archRulePath
					}
					files[archRulePath] = fmt.Sprintf(
						"celEnv: 1\nrules:\n  - id: %s\n    kind: lint\n    target: file\n    severity: warning\n    cel: \"true\"\n    message: ok\n",
						ruleID,
					)
				}

				if len(deps) == 0 {
					deps = nil
				}
				vers = append(vers, UniverseModVer{
					Spec: ModuleSpec{
						Path:        modPath,
						Version:     verStr,
						Root:        rootDir,
						Deps:        deps,
						Synthesized: synthesized,
						Files:       files,
					},
					ProtoPath: protoRel,
					PkgName:   pkgName,
					MsgName:   msgName,
					HasRules:  hasRules,
					RuleID:    ruleID,
				})
			}
			mods[i] = UniverseMod{Path: modPath, Versions: vers}
		}

		wsMode := rapid.Bool().Draw(rt, "wsMode")
		rootSub := "."
		if rapid.Bool().Draw(rt, "ownedRootSub") {
			rootSub = "proto"
		}

		var directImps []int
		var secImps []int
		for i := range numMods {
			if rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("dirImp_%d", i)) == 0 {
				directImps = append(directImps, i)
			}
			if wsMode && rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("secImp_%d", i)) == 0 {
				secImps = append(secImps, i)
			}
		}

		localRep := make(map[int]UniverseModVer)
		verRep := make(map[int]ModuleSpec)
		for i := range numMods {
			switch rapid.IntRange(0, 5).Draw(rt, fmt.Sprintf("repMode_%d", i)) {
			case 0:
				// Local directory replacement using highest version's files & deps!
				top := mods[i].Versions[len(mods[i].Versions)-1]
				localRep[i] = top
			case 1:
				// `<altMod>@<ver>` fork replacement!
				top := mods[i].Versions[len(mods[i].Versions)-1]
				forkSpec := top.Spec
				forkSpec.Path = fmt.Sprintf("example.com/fork/mod%d", i)
				forkSpec.Version = "v0.9.0"
				forkSpec.Synthesized = false
				verRep[i] = forkSpec
			}
		}

		rsIdx := -1
		for i := range numMods {
			if mods[i].Versions[0].HasRules && rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("pickRS_%d", i)) == 0 {
				rsIdx = i
				break
			}
		}

		stale := make(map[string]string)
		for i := range numMods {
			if !slices.Contains(directImps, i) && i != rsIdx && rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("stale_%d", i)) == 0 {
				stale[mods[i].Path] = mods[i].Versions[0].Spec.Version
			}
		}
		if len(stale) == 0 {
			stale = nil
		}

		return &Universe{
			Mods:            mods,
			WorkspaceMode:   wsMode,
			RootSubdir:      rootSub,
			DirectImports:   directImps,
			SecondaryImps:   secImps,
			CrossMemberImp:  wsMode && rapid.Bool().Draw(rt, "crossMemberImp"),
			LocalReplaced:   localRep,
			VersionReplaced: verRep,
			RulesetImport:   rsIdx,
			StaleExtraDeps:  stale,
			NestedBoundary:  rapid.Bool().Draw(rt, "nestedBoundary"),
		}
	})
}
