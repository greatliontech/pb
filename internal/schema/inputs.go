package schema

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/greatliontech/protoc-go/compile"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/diag"
	"github.com/greatliontech/protoc-go/source"
	"github.com/greatliontech/protoc-go/syntax"
	"github.com/greatliontech/protoc-go/wkt"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/greatliontech/pb/internal/config"
	"github.com/greatliontech/pb/internal/mod"
)

// ExplicitPathInput holds `.proto` files loaded from an explicit `inputs[].path` entry
// (`REQ-codegen-inputs`, `REQ-rule-selection-and-inputs`).
type ExplicitPathInput struct {
	Protos        map[string][]byte
	Hosts         map[string]string
	Modules       map[string]string
	Candidates    []string
	ProtectedPath string
}

// LoadExplicitPathInput resolves a file or directory `inputs[].path` entry against `world`
// and `overlay`, reusing the owned module import path when `absPath` names an existing
// owned `.proto` file and preserving validated relative slash paths otherwise.
func LoadExplicitPathInput(
	absPath string,
	rawLabel string,
	world *World,
	baseProviders map[string]int,
	overlay *Overlay,
) (*ExplicitPathInput, error) {
	raw, exists, isSym, err := overlay.ReadRegularFile(absPath)
	if err != nil {
		return nil, err
	}
	if isSym {
		return nil, fmt.Errorf("%q must not be a symbolic link", rawLabel)
	}
	if exists {
		if !strings.HasSuffix(absPath, ".proto") {
			return nil, fmt.Errorf("%q is not a .proto file or directory", rawLabel)
		}
		cleanFile := filepath.Clean(absPath)
		if evalParent, eErr := config.EvalExistingPath(filepath.Dir(cleanFile)); eErr == nil {
			cleanFile = filepath.Join(evalParent, filepath.Base(cleanFile))
		}
		if world != nil {
			for imp, idx := range baseProviders {
				src := world.Sources[idx]
				if hp := src.ProtoHostPath[imp]; hp != "" && filepath.Clean(hp) == cleanFile {
					return &ExplicitPathInput{
						Protos:        map[string][]byte{imp: raw},
						Hosts:         map[string]string{imp: cleanFile},
						Modules:       map[string]string{imp: src.Module},
						Candidates:    []string{imp},
						ProtectedPath: cleanFile,
					}, nil
				}
			}
		}
		imp := filepath.ToSlash(filepath.Base(cleanFile))
		if !filepath.IsAbs(rawLabel) {
			slashRel := strings.TrimPrefix(filepath.ToSlash(rawLabel), "./")
			if mod.ValidatePaths([]string{slashRel}) == nil {
				imp = slashRel
			}
		}
		if IsWellKnownImport(imp) {
			return nil, fmt.Errorf("%q collides with an embedded google/protobuf well-known type", rawLabel)
		}
		return &ExplicitPathInput{
			Protos:        map[string][]byte{imp: raw},
			Hosts:         map[string]string{imp: cleanFile},
			Candidates:    []string{imp},
			ProtectedPath: cleanFile,
		}, nil
	}

	dirClean, dErr := config.EvalExistingPath(absPath)
	if dErr != nil {
		if overlay.HasOverlayFilesUnder(absPath) {
			dirClean = filepath.Clean(absPath)
		} else {
			return nil, dErr
		}
	}
	st, stErr := statDirOrOverlay(dirClean, overlay)
	if stErr != nil {
		return nil, stErr
	}
	if !st {
		return nil, fmt.Errorf("%q is not a directory", rawLabel)
	}

	walked, wErr := overlay.WalkRegularFiles(dirClean, func(_, relSlash string) (bool, error) {
		b := filepath.Base(filepath.FromSlash(relSlash))
		return b == ".git" || b == "@v", nil
	})
	if wErr != nil {
		return nil, wErr
	}
	protos := make(map[string][]byte)
	hosts := make(map[string]string)
	var names []string
	var validatePaths []string
	for relSlash, f := range walked {
		leaf := filepath.Base(filepath.FromSlash(relSlash))
		if strings.HasSuffix(leaf, ".proto") && len(leaf) > len(".proto") {
			if IsWellKnownImport(relSlash) {
				continue
			}
			validatePaths = append(validatePaths, relSlash)
			protos[relSlash] = f.Data
			hosts[relSlash] = f.HostPath
			names = append(names, relSlash)
		}
	}
	if len(validatePaths) > 0 {
		if err := mod.ValidatePaths(validatePaths); err != nil {
			return nil, err
		}
	}
	sort.Strings(names)
	return &ExplicitPathInput{
		Protos:        protos,
		Hosts:         hosts,
		Candidates:    names,
		ProtectedPath: dirClean,
	}, nil
}

func statDirOrOverlay(dir string, overlay *Overlay) (bool, error) {
	if overlay.HasOverlayFilesUnder(dir) {
		return true, nil
	}
	st, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	return st.IsDir(), nil
}

// UnmarshalIsolatedDescriptorSet decodes serialized `FileDescriptorSet` bytes using an empty
// `protoregistry.Types` resolver so `protoregistry.GlobalTypes` is never consulted (`REQ-schema-registry-isolation`).
func UnmarshalIsolatedDescriptorSet(raw []byte) (*descriptorpb.FileDescriptorSet, error) {
	var fds descriptorpb.FileDescriptorSet
	opts := proto.UnmarshalOptions{
		Resolver: new(protoregistry.Types),
	}
	if err := opts.Unmarshal(raw, &fds); err != nil {
		return nil, err
	}
	return &fds, nil
}

// CombinedLinkResult holds the topologically ordered closure and isolated registries
// produced by `LinkCombinedInputs`.
type CombinedLinkResult struct {
	Order     []string
	RawByPath map[string]*descriptorpb.FileDescriptorProto
	FilesReg  *protoregistry.Files
	TypesReg  TypeResolver
}

// LinkCombinedInputs compiles and links mixed `.proto` source and `.binpb` `FileDescriptorSet`
// inputs in topological dependency-before-importer order (`REQ-codegen-inputs`, `REQ-rule-selection-and-inputs`),
// keeping embedded standard WKTs authoritative (`REQ-schema-wkt-authority`) and rejecting conflicting
// descriptor or source-vs-descriptor schema definitions with `configErr` when non-nil.
func LinkCombinedInputs(
	ctx context.Context,
	sourceBytes map[string][]byte,
	protoTargets []string,
	descSets []*descriptorpb.FileDescriptorSet,
	allTargets []string,
	configErr error,
) (*CombinedLinkResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	descByPath := make(map[string]*descriptorpb.FileDescriptorProto)
	for _, ds := range descSets {
		for _, fp := range ds.GetFile() {
			p := fp.GetName()
			if p == "" {
				return nil, wrapCombinedConfigErr(configErr, "descriptor set contains file with empty name")
			}
			// Embedded standard WKTs are authoritative and unshadowable (`REQ-schema-wkt-authority`).
			if IsWellKnownImport(p) {
				continue
			}
			if prev, exists := descByPath[p]; exists {
				if !proto.Equal(prev, fp) {
					return nil, wrapCombinedConfigErr(configErr, "conflicting descriptor definitions for %q across inputs", p)
				}
				continue
			}
			descByPath[p] = proto.Clone(fp).(*descriptorpb.FileDescriptorProto)
		}
	}

	if len(protoTargets) > 0 && len(descSets) == 0 {
		mapRes, err := source.NewMap(sourceBytes)
		if err != nil {
			return nil, err
		}
		compRes, err := compile.Compile(protoTargets, compile.Options{
			Resolver:               mapRes,
			IncludeStandardImports: true,
			IncludeImports:         true,
			IncludeSourceInfo:      true,
			RetainSourceOptions:    true,
		})
		if err != nil {
			return nil, err
		}
		files := compRes.Files()
		order := make([]string, 0, len(files))
		rawByPath := make(map[string]*descriptorpb.FileDescriptorProto, len(files))
		for _, cf := range files {
			order = append(order, cf.Path())
			rawByPath[cf.Path()] = cf.SourceProto()
		}
		set := compRes.Set()
		return &CombinedLinkResult{
			Order:     order,
			RawByPath: rawByPath,
			FilesReg:  set.ProtoRegistry(),
			TypesReg:  set.Types(),
		}, nil
	}

	wktMap, err := CompileEmbeddedWellKnownFiles()
	if err != nil {
		return nil, err
	}

	// Compute the exact topological dependency-before-importer order across all
	// reachable `.proto` sources, `.binpb` descriptors, and embedded WKTs first,
	// so every path materializes into a single unified `*descriptor.Set`.
	reachableOrder, err := collectMixedTopologicalOrder(allTargets, sourceBytes, descByPath, configErr)
	if err != nil {
		return nil, err
	}

	protoReg := new(protoregistry.Files)
	builtList := make([]*descriptor.File, 0, len(reachableOrder))
	builtSet := make(map[string]bool, len(reachableOrder))
	rawByPath := make(map[string]*descriptorpb.FileDescriptorProto, len(reachableOrder))

	registerBuilt := func(df *descriptor.File) error {
		if df == nil || builtSet[df.Path()] {
			return nil
		}
		if err := protoReg.RegisterFile(df); err != nil {
			return wrapCombinedConfigErr(configErr, "registering %q: %v", df.Path(), err)
		}
		builtSet[df.Path()] = true
		builtList = append(builtList, df)
		return nil
	}

	for i := 0; i < len(reachableOrder); {
		p := reachableOrder[i]
		if IsWellKnownImport(p) {
			fd, ok := wktMap[p]
			if !ok {
				return nil, wrapCombinedConfigErr(configErr, "missing embedded WKT %q", p)
			}
			df, ok := fd.(*descriptor.File)
			if !ok {
				return nil, wrapCombinedConfigErr(configErr, "unexpected embedded WKT descriptor type for %q", p)
			}
			if err := registerBuilt(df); err != nil {
				return nil, err
			}
			rawByPath[p] = df.ToSourceProto()
			i++
			continue
		}

		if _, inSrc := sourceBytes[p]; inSrc {
			// Batch contiguous `.proto` entries in topological order into one `protoc-go/compile` invocation.
			var batch []string
			batchMap := make(map[string][]byte)
			for i < len(reachableOrder) {
				cand := reachableOrder[i]
				if IsWellKnownImport(cand) {
					break
				}
				raw, ok := sourceBytes[cand]
				if !ok {
					break
				}
				batch = append(batch, cand)
				batchMap[cand] = raw
				i++
			}
			batchRes, mErr := source.NewMap(batchMap)
			if mErr != nil {
				return nil, mErr
			}
			var prebuiltSet *descriptor.Set
			if len(builtList) > 0 {
				var sErr error
				prebuiltSet, sErr = descriptor.NewSet(builtList...)
				if sErr != nil {
					return nil, sErr
				}
			}
			compRes, cErr := compile.Compile(batch, compile.Options{
				Resolver:               batchRes,
				Descriptors:            prebuiltSet,
				IncludeStandardImports: true,
				IncludeImports:         true,
				IncludeSourceInfo:      true,
				RetainSourceOptions:    true,
			})
			if cErr != nil {
				return nil, cErr
			}
			for _, fp := range batch {
				cf, ok := compRes.FileByPath(fp)
				if !ok || cf.Descriptor() == nil {
					return nil, wrapCombinedConfigErr(configErr, "missing compiled descriptor for %q", fp)
				}
				compiledFDP := cf.SourceProto()
				if existingDesc, hasDesc := descByPath[fp]; hasDesc {
					if !equalDescriptorSchema(compiledFDP, existingDesc) {
						return nil, wrapCombinedConfigErr(configErr, "conflicting schema definitions for %q between .proto source and descriptor_set input", fp)
					}
				}
				if err := registerBuilt(cf.Descriptor()); err != nil {
					return nil, err
				}
				rawByPath[fp] = compiledFDP
			}
			continue
		}

		// `.binpb`-only descriptor: all its dependencies precede `p` in `reachableOrder` and are already in `protoReg`.
		fdp, ok := descByPath[p]
		if !ok {
			return nil, wrapCombinedConfigErr(configErr, "missing dependency %q", p)
		}
		for _, widx := range fdp.GetWeakDependency() {
			if widx < 0 || int(widx) >= len(fdp.GetDependency()) {
				return nil, wrapCombinedConfigErr(configErr, "descriptor %q has invalid weak_dependency index %d", p, widx)
			}
		}
		df, nErr := descriptor.BuildFile(proto.Clone(fdp).(*descriptorpb.FileDescriptorProto), protoReg, descriptor.BuildOptions{
			Fallback: wkt.FallbackResolver(),
		}, nil)
		if nErr != nil {
			return nil, wrapCombinedConfigErr(configErr, "linking descriptor %q: %v", p, nErr)
		}
		if err := registerBuilt(df); err != nil {
			return nil, err
		}
		rawByPath[p] = fdp
		i++
	}

	finalSet, err := descriptor.NewSet(builtList...)
	if err != nil {
		return nil, wrapCombinedConfigErr(configErr, "building combined descriptor set: %v", err)
	}
	return &CombinedLinkResult{
		Order:     reachableOrder,
		RawByPath: rawByPath,
		FilesReg:  finalSet.ProtoRegistry(),
		TypesReg:  finalSet.Types(),
	}, nil
}

func wrapCombinedConfigErr(configErr error, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if configErr != nil {
		return fmt.Errorf("%w: %s", configErr, msg)
	}
	return fmt.Errorf("%s", msg)
}

func collectMixedTopologicalOrder(
	roots []string,
	sourceBytes map[string][]byte,
	descByPath map[string]*descriptorpb.FileDescriptorProto,
	configErr error,
) ([]string, error) {
	var order []string
	seen := make(map[string]bool)
	active := make(map[string]bool)
	parsedImports := make(map[string][]string)

	var visit func(p string) error
	visit = func(p string) error {
		if seen[p] {
			return nil
		}
		if active[p] {
			return wrapCombinedConfigErr(configErr, "import cycle involving %q", p)
		}
		active[p] = true

		switch {
		case IsWellKnownImport(p):
			rawWKT, ok := WellKnownBytes(p)
			if !ok {
				return wrapCombinedConfigErr(configErr, "missing embedded WKT %q", p)
			}
			imps, ok := parsedImports[p]
			if !ok {
				var err error
				imps, err = parseDeclaredProtoImports(p, rawWKT, configErr)
				if err != nil {
					return err
				}
				parsedImports[p] = imps
			}
			for _, dep := range imps {
				if err := visit(dep); err != nil {
					return err
				}
			}

		default:
			if _, inSrc := sourceBytes[p]; inSrc {
				imps, ok := parsedImports[p]
				if !ok {
					var err error
					imps, err = parseDeclaredProtoImports(p, sourceBytes[p], configErr)
					if err != nil {
						return err
					}
					parsedImports[p] = imps
				}
				for _, dep := range imps {
					if err := visit(dep); err != nil {
						return err
					}
				}
				break
			}
			fdp, ok := descByPath[p]
			if !ok {
				return wrapCombinedConfigErr(configErr, "missing dependency %q in descriptor inputs", p)
			}
			for _, dep := range fdp.GetDependency() {
				if err := visit(dep); err != nil {
					return err
				}
			}
			for _, odep := range fdp.GetOptionDependency() {
				_, odepInSrc := sourceBytes[odep]
				if IsWellKnownImport(odep) || odepInSrc || descByPath[odep] != nil {
					if err := visit(odep); err != nil {
						return err
					}
				}
			}
		}

		delete(active, p)
		seen[p] = true
		order = append(order, p)
		return nil
	}

	for _, r := range roots {
		if err := visit(r); err != nil {
			return nil, err
		}
	}
	return order, nil
}

func parseDeclaredProtoImports(filename string, src []byte, configErr error) ([]string, error) {
	tree := syntax.Parse(src, syntax.Options{File: filename})
	if tree.HasProtoErrors() {
		for _, d := range tree.Diagnostics() {
			if d.Severity == diag.SeverityError && !syntax.IsAggregateCode(d.Code) {
				return nil, wrapCombinedConfigErr(configErr, "parsing %s: %s", filename, d.Format(tree.LineIndex()))
			}
		}
		return nil, wrapCombinedConfigErr(configErr, "parsing %s: syntax error", filename)
	}
	var out []string
	for impDecl := range tree.View().Imports() {
		if p, ok := impDecl.UnquotedPath(); ok {
			out = append(out, p)
		}
	}
	return out, nil
}

func equalDescriptorSchema(a, b *descriptorpb.FileDescriptorProto) bool {
	return proto.Equal(stripNonSchemaMetadata(a), stripNonSchemaMetadata(b))
}

func stripNonSchemaMetadata(src *descriptorpb.FileDescriptorProto) *descriptorpb.FileDescriptorProto {
	c := proto.Clone(src).(*descriptorpb.FileDescriptorProto)
	c.SourceCodeInfo = nil
	c.OptionDependency = nil
	c.Options = nil

	var stripEnum func(e *descriptorpb.EnumDescriptorProto)
	stripEnum = func(e *descriptorpb.EnumDescriptorProto) {
		e.Options = nil
		for _, v := range e.Value {
			v.Options = nil
		}
	}
	var stripMsg func(m *descriptorpb.DescriptorProto)
	stripMsg = func(m *descriptorpb.DescriptorProto) {
		m.Options = nil
		for _, f := range m.Field {
			f.Options = nil
		}
		for _, ext := range m.Extension {
			ext.Options = nil
		}
		for _, o := range m.OneofDecl {
			o.Options = nil
		}
		for _, er := range m.ExtensionRange {
			er.Options = nil
		}
		for _, ne := range m.EnumType {
			stripEnum(ne)
		}
		for _, nm := range m.NestedType {
			stripMsg(nm)
		}
	}

	for _, m := range c.MessageType {
		stripMsg(m)
	}
	for _, e := range c.EnumType {
		stripEnum(e)
	}
	for _, s := range c.Service {
		s.Options = nil
		for _, m := range s.Method {
			m.Options = nil
		}
	}
	for _, ext := range c.Extension {
		ext.Options = nil
	}
	return c
}
