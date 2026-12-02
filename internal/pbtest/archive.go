package pbtest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/fetch"
	"github.com/greatliontech/pb/internal/mod"
	"github.com/greatliontech/pb/internal/pbtest/gittest"
)

// DefaultCommitTime is the canonical deterministic UTC commit timestamp used across test fixtures.
var DefaultCommitTime = gittest.DefaultCommitTime

// ModuleSpec declaratively specifies an external module version for canonical
// ZIP packaging, local cache seeding, or hermetic proxy publication.
type ModuleSpec struct {
	Path         string
	Version      string
	Root         string            // defaults to "."
	Deps         map[string]string // used when formatting pb.yaml unless Files["pb.yaml"] or Synthesized is set
	Synthesized  bool              // when true, omits pb.yaml from archive and leaves ModfileHash empty
	Files        map[string]string // archive-relative slash path -> text content
	ExtraArchive []mod.ArchiveFile // optional binary/exec/symlink/gitlink entries
	CommitTime   time.Time
	Provenance   config.ProvenanceRecord
	ProvBytes    []byte // optional canonical `@v/<esc-ver>.prov` JSON envelope
}

// BuiltModule holds the canonical wire artifacts and lockfile pin produced from a ModuleSpec.
type BuiltModule struct {
	Spec        ModuleSpec
	ParsedVer   mod.Version
	ZipBytes    []byte
	ModBytes    []byte
	InfoBytes   []byte
	ProvBytes   []byte
	Digest      string
	ModfileHash string
	HasModfile  bool
	Artifact    *fetch.FetchedArtifact
	Pin         config.ModulePin
}

// BuildModule materializes a deterministic canonical module ZIP archive, .mod
// projection, .info JSON, FetchedArtifact, and config.ModulePin from spec.
func BuildModule(tb T, spec ModuleSpec) *BuiltModule {
	markHelper(tb)
	ver, err := mod.ParseVersion(spec.Version)
	if err != nil {
		tb.Fatalf("pbtest.BuildModule: ParseVersion(%q): %v", spec.Version, err)
	}
	normRoot := spec.Root
	if normRoot == "" {
		normRoot = "."
	}
	commitTime := spec.CommitTime
	if commitTime.IsZero() {
		commitTime = DefaultCommitTime
	}
	prov := spec.Provenance
	if prov.Type == "" {
		prov.Type = config.ProvNone
	}

	var archFiles []mod.ArchiveFile
	var modBytes []byte
	var modHash string
	hasModfile := false
	effectiveDeps := maps.Clone(spec.Deps)

	if rawManifest, hasExplicit := spec.Files[config.ManifestFileName]; hasExplicit && !spec.Synthesized {
		hasModfile = true
		modBytes = []byte(rawManifest)
		sum := sha256.Sum256(modBytes)
		modHash = "sha256:" + hex.EncodeToString(sum[:])
		if extM, pErr := config.ParseExternalManifest(modBytes); pErr == nil {
			if extM.Root != "" {
				normRoot = extM.Root
			}
			effectiveDeps = maps.Clone(extM.Deps)
		}
	} else if !spec.Synthesized {
		hasModfile = true
		mf := &config.Manifest{
			Module: spec.Path,
			Root:   normRoot,
			Deps:   effectiveDeps,
		}
		mb, fErr := config.FormatManifest(mf)
		if fErr != nil {
			tb.Fatalf("pbtest.BuildModule(%s@%s): FormatManifest: %v", spec.Path, spec.Version, fErr)
		}
		modBytes = mb
		sum := sha256.Sum256(modBytes)
		modHash = "sha256:" + hex.EncodeToString(sum[:])
		archFiles = append(archFiles, mod.ArchiveFile{
			Path: config.ManifestFileName,
			Kind: mod.KindFile,
			Data: modBytes,
		})
	} else {
		modBytes = []byte("module: " + spec.Path + "\n")
	}

	for _, p := range slices.Sorted(maps.Keys(spec.Files)) {
		if p == config.ManifestFileName && spec.Synthesized {
			continue
		}
		archFiles = append(archFiles, mod.ArchiveFile{
			Path: p,
			Kind: mod.KindFile,
			Data: []byte(spec.Files[p]),
		})
	}
	archFiles = append(archFiles, spec.ExtraArchive...)

	var zipBuf bytes.Buffer
	digest, err := mod.WriteZip(&zipBuf, archFiles, normRoot)
	if err != nil {
		tb.Fatalf("pbtest.BuildModule(%s@%s): WriteZip: %v", spec.Path, spec.Version, err)
	}
	infoBytes, err := fetch.FormatVersionInfoJSON(ver, commitTime)
	if err != nil {
		tb.Fatalf("pbtest.BuildModule(%s@%s): FormatVersionInfoJSON: %v", spec.Path, spec.Version, err)
	}

	zipRaw := zipBuf.Bytes()
	provBytes := slices.Clone(spec.ProvBytes)
	art := &fetch.FetchedArtifact{
		ModulePath:  spec.Path,
		Version:     ver,
		CommitTime:  commitTime,
		ZipBytes:    zipRaw,
		Digest:      digest,
		ModBytes:    modBytes,
		ModfileHash: modHash,
		HasModfile:  hasModfile,
		Root:        normRoot,
		Deps:        effectiveDeps,
		ProvBytes:   provBytes,
		Provenance:  prov,
	}
	pin := config.ModulePin{
		Path:       spec.Path,
		Version:    ver.String(),
		Digest:     digest,
		Modfile:    modHash,
		Provenance: prov,
	}
	return &BuiltModule{
		Spec:        spec,
		ParsedVer:   ver,
		ZipBytes:    zipRaw,
		ModBytes:    modBytes,
		InfoBytes:   infoBytes,
		ProvBytes:   provBytes,
		Digest:      digest,
		ModfileHash: modHash,
		HasModfile:  hasModfile,
		Artifact:    art,
		Pin:         pin,
	}
}

// StoreCachedModule builds spec, stores it into cache, and returns its config.ModulePin.
func StoreCachedModule(tb T, cache *fetch.Cache, spec ModuleSpec) config.ModulePin {
	markHelper(tb)
	built := BuildModule(tb, spec)
	if _, err := cache.Store(built.Artifact); err != nil {
		tb.Fatalf("pbtest.StoreCachedModule(%s@%s): %v", spec.Path, spec.Version, err)
	}
	return built.Pin
}

// WriteLockFile formats and atomically writes a canonical pb.lock containing pins.
func WriteLockFile(tb T, lockPath string, pins ...config.ModulePin) {
	markHelper(tb)
	WriteFullLockFile(tb, lockPath, pins, nil)
}

// WriteFullLockFile formats and atomically writes a canonical pb.lock containing modules and plugins.
func WriteFullLockFile(tb T, lockPath string, modules []config.ModulePin, plugins []config.PluginPin) {
	markHelper(tb)
	sortedMods := slices.Clone(modules)
	slices.SortFunc(sortedMods, func(a, b config.ModulePin) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Version, b.Version)
	})
	sortedPlugs := slices.Clone(plugins)
	slices.SortFunc(sortedPlugs, func(a, b config.PluginPin) int {
		return strings.Compare(a.Ref, b.Ref)
	})
	data, err := config.FormatLock(&config.LockFile{
		Version: 1,
		Modules: sortedMods,
		Plugins: sortedPlugs,
	})
	if err != nil {
		tb.Fatalf("pbtest.WriteFullLockFile: FormatLock: %v", err)
	}
	if err := config.WriteAtomicRegularFileMkdir(lockPath, data, 0o644); err != nil {
		tb.Fatalf("pbtest.WriteFullLockFile(%s): %v", lockPath, err)
	}
}
