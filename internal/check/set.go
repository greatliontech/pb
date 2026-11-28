package check

import (
	"fmt"
	"slices"
	"sort"
	"strconv"

	"cel.dev/cel-go/cel"
	"github.com/bufbuild/protocompile/linker"
	"github.com/greatliontech/protoc-go/descriptor"
	"github.com/greatliontech/protoc-go/wkt"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/apipb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/sourcecontextpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/typepb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/greatliontech/pb/internal/schema"
)

const (
	featureSetFullName protoreflect.FullName = "google.protobuf.FeatureSet"
	syntheticNewPfx                          = "pb\x00/new/"
	syntheticOldPfx                          = "pb\x00/old/"
	syntheticWKTPfx                          = "pb\x00/wkt/"
)

var (
	fileCELType = cel.ObjectType("google.protobuf.FileDescriptorProto")
	filesCELTyp = cel.ListType(fileCELType)
	msgCELType  = cel.ObjectType("google.protobuf.DescriptorProto")
	featCELType = cel.ObjectType("google.protobuf.FeatureSet")

	descriptorCELTypes = []*cel.Type{
		fileCELType,
		msgCELType,
		cel.ObjectType("google.protobuf.FieldDescriptorProto"),
		cel.ObjectType("google.protobuf.OneofDescriptorProto"),
		cel.ObjectType("google.protobuf.EnumDescriptorProto"),
		cel.ObjectType("google.protobuf.EnumValueDescriptorProto"),
		cel.ObjectType("google.protobuf.ServiceDescriptorProto"),
		cel.ObjectType("google.protobuf.MethodDescriptorProto"),
	}
)

func entityCELType(t Target) *cel.Type {
	switch t {
	case TargetFile:
		return fileCELType
	case TargetMessage:
		return msgCELType
	case TargetField, TargetExtension:
		return cel.ObjectType("google.protobuf.FieldDescriptorProto")
	case TargetOneof:
		return cel.ObjectType("google.protobuf.OneofDescriptorProto")
	case TargetEnum:
		return cel.ObjectType("google.protobuf.EnumDescriptorProto")
	case TargetEnumValue:
		return cel.ObjectType("google.protobuf.EnumValueDescriptorProto")
	case TargetService:
		return cel.ObjectType("google.protobuf.ServiceDescriptorProto")
	case TargetMethod:
		return cel.ObjectType("google.protobuf.MethodDescriptorProto")
	default:
		return nil
	}
}

// rawSchemaFile holds an immutable linked FileDescriptor and its unmutated FileDescriptorProto.
type rawSchemaFile struct {
	fd       protoreflect.FileDescriptor
	rawProto *descriptorpb.FileDescriptorProto
}

// Set is an immutable compiled schema snapshot ready to be bound as `new` or `old`
// in `NewEnv` (`REQ-rule-env1-vocabulary`, `REQ-schema-registry-isolation`).
type Set struct {
	files       []rawSchemaFile
	byPath      map[string]int
	featureExts map[protoreflect.FullName]protoreflect.ExtensionType
	totalDecls  int
}

// NewSet constructs an immutable `Set` from linked `protocompile` files and their transitive imports.
func NewSet(files linker.Files) *Set {
	s := &Set{
		byPath:      make(map[string]int),
		featureExts: make(map[protoreflect.FullName]protoreflect.ExtensionType),
	}
	for _, f := range files {
		s.addLinkedFile(f)
	}
	s.collectFeatureExtensions()
	return s
}

// NewSetFromResult constructs an immutable `Set` from a compiled `*schema.Result`.
func NewSetFromResult(res *schema.Result) *Set {
	if res == nil || res.Set == nil {
		return NewSet(nil)
	}
	topo := res.Topological()
	order := make([]string, 0, len(topo))
	protos := make(map[string]*descriptorpb.FileDescriptorProto, len(topo))
	for _, fd := range topo {
		order = append(order, fd.Path())
		protos[fd.Path()] = res.SourceProto(fd.Path())
	}
	s, err := NewSetFromFilesRegistry(order, res.Set.ProtoRegistry(), protos)
	if err != nil {
		return NewSet(nil)
	}
	return s
}

// NewSetFromFilesRegistry constructs an immutable `Set` directly from an already-linked
// `*protoregistry.Files` and ordered `FileDescriptorProto` map without re-linking via `protodesc`
// (preserving `protocompile` MessageSet descriptors while remaining isolated from GlobalFiles/GlobalTypes).
func NewSetFromFilesRegistry(
	order []string,
	filesReg *protoregistry.Files,
	protos map[string]*descriptorpb.FileDescriptorProto,
) (*Set, error) {
	if filesReg == nil {
		fds := &descriptorpb.FileDescriptorSet{
			File: make([]*descriptorpb.FileDescriptorProto, 0, len(order)),
		}
		for _, p := range order {
			if fp := protos[p]; fp != nil {
				fds.File = append(fds.File, fp)
			}
		}
		return NewSetFromDescriptorSet(fds)
	}
	s := &Set{
		byPath:      make(map[string]int, len(order)),
		featureExts: make(map[protoreflect.FullName]protoreflect.ExtensionType),
	}
	var addFD func(fd protoreflect.FileDescriptor)
	addFD = func(fd protoreflect.FileDescriptor) {
		if fd == nil || fd.IsPlaceholder() {
			return
		}
		if _, ok := s.byPath[fd.Path()]; ok {
			return
		}
		imps := fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			addFD(imps.Get(i).FileDescriptor)
		}
		if hasOpt, ok := fd.(interface {
			OptionImports() protoreflect.FileImports
		}); ok {
			oimps := hasOpt.OptionImports()
			for i := 0; i < oimps.Len(); i++ {
				odep := oimps.Get(i).FileDescriptor
				if odep != nil && odep.IsPlaceholder() {
					if resolved, err := filesReg.FindFileByPath(odep.Path()); err == nil {
						odep = resolved
					}
				}
				addFD(odep)
			}
		}
		var fp *descriptorpb.FileDescriptorProto
		if raw := protos[fd.Path()]; raw != nil {
			fp = proto.Clone(raw).(*descriptorpb.FileDescriptorProto)
		} else if res, ok := fd.(linker.Result); ok {
			fp = proto.Clone(res.FileDescriptorProto()).(*descriptorpb.FileDescriptorProto)
		} else {
			fp = descriptor.ToFileDescriptorProto(fd)
		}
		s.byPath[fd.Path()] = len(s.files)
		s.files = append(s.files, rawSchemaFile{fd: fd, rawProto: fp})
		s.totalDecls += countFileDecls(fd)
	}
	for _, p := range order {
		fd, err := filesReg.FindFileByPath(p)
		if err != nil {
			return nil, fmt.Errorf("file %q missing from compiled files registry: %w", p, err)
		}
		addFD(fd)
	}
	s.collectFeatureExtensions()
	return s, nil
}

// unmarshalIsolatedDescriptorSet decodes serialized `FileDescriptorSet` bytes using an empty
// `protoregistry.Types` resolver so `protoregistry.GlobalTypes` is never consulted (`REQ-schema-registry-isolation`).
func unmarshalIsolatedDescriptorSet(raw []byte) (*descriptorpb.FileDescriptorSet, error) {
	var fds descriptorpb.FileDescriptorSet
	opts := proto.UnmarshalOptions{Resolver: new(protoregistry.Types)}
	if err := opts.Unmarshal(raw, &fds); err != nil {
		return nil, err
	}
	return &fds, nil
}

// NewSetFromDescriptorSet constructs an immutable `Set` from a serialized `FileDescriptorSet`
// using an isolated `protoregistry.Files` and redecoding custom options strictly against the
// descriptor set's own extensions (`REQ-schema-registry-isolation`).
func NewSetFromDescriptorSet(fds *descriptorpb.FileDescriptorSet) (*Set, error) {
	initialFiles, initialTypes, err := schema.IsolatedRegistryFromDescriptorSet(fds)
	if err != nil {
		return nil, err
	}
	fallbackExts := new(protoregistry.Types)
	initialFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		registerExtensionsInto(fallbackExts, fd, nil)
		return true
	})
	byFileExts := make(map[string]*protoregistry.Types)
	initialFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		fe := new(protoregistry.Types)
		registerClosureExtensions(fe, fd, initialFiles, make(map[string]bool), nil)
		byFileExts[fd.Path()] = fe
		return true
	})
	localResolver := &isolatedFamilyResolver{
		exts:   fallbackExts,
		byFile: byFileExts,
		types:  []protoregistry.MessageTypeResolver{initialTypes},
	}

	redecodedFDS := &descriptorpb.FileDescriptorSet{
		File: make([]*descriptorpb.FileDescriptorProto, 0, len(fds.GetFile())),
	}
	rawByPath := make(map[string]*descriptorpb.FileDescriptorProto, len(fds.GetFile()))
	seenOrder := make(map[string]bool, len(fds.GetFile()))
	order := make([]string, 0, len(fds.GetFile()))
	for _, fp := range fds.GetFile() {
		p := fp.GetName()
		if seenOrder[p] {
			continue
		}
		seenOrder[p] = true
		order = append(order, p)
		cp := proto.Clone(fp).(*descriptorpb.FileDescriptorProto)
		if !schema.IsWellKnownImport(p) {
			redecodeConcreteOptionsTree(cp.ProtoReflect(), localResolver.forFile(p))
			rawByPath[p] = cp
		}
		redecodedFDS.File = append(redecodedFDS.File, cp)
	}
	filesReg, _, err := schema.IsolatedRegistryFromDescriptorSet(redecodedFDS)
	if err != nil {
		return nil, err
	}
	s := &Set{
		byPath:      make(map[string]int),
		featureExts: make(map[protoreflect.FullName]protoreflect.ExtensionType),
	}
	var addFD func(fd protoreflect.FileDescriptor)
	addFD = func(fd protoreflect.FileDescriptor) {
		if fd == nil || fd.IsPlaceholder() {
			return
		}
		if _, ok := s.byPath[fd.Path()]; ok {
			return
		}
		imps := fd.Imports()
		for i := 0; i < imps.Len(); i++ {
			addFD(imps.Get(i).FileDescriptor)
		}
		if hasOpt, ok := fd.(interface {
			OptionImports() protoreflect.FileImports
		}); ok {
			oimps := hasOpt.OptionImports()
			for i := 0; i < oimps.Len(); i++ {
				odep := oimps.Get(i).FileDescriptor
				if odep != nil && odep.IsPlaceholder() {
					if resolved, err := filesReg.FindFileByPath(odep.Path()); err == nil {
						odep = resolved
					}
				}
				addFD(odep)
			}
		}
		fp := rawByPath[fd.Path()]
		if fp == nil {
			fp = descriptor.ToFileDescriptorProto(fd)
		} else {
			fp = proto.Clone(fp).(*descriptorpb.FileDescriptorProto)
		}
		s.byPath[fd.Path()] = len(s.files)
		s.files = append(s.files, rawSchemaFile{fd: fd, rawProto: fp})
		s.totalDecls += countFileDecls(fd)
	}
	for _, p := range order {
		if fd, err := filesReg.FindFileByPath(p); err == nil {
			addFD(fd)
		}
	}
	s.collectFeatureExtensions()
	return s, nil
}

func (s *Set) addLinkedFile(fd protoreflect.FileDescriptor) {
	if _, exists := s.byPath[fd.Path()]; exists {
		return
	}
	imps := fd.Imports()
	for i := 0; i < imps.Len(); i++ {
		s.addLinkedFile(imps.Get(i).FileDescriptor)
	}
	var fp *descriptorpb.FileDescriptorProto
	if res, ok := fd.(linker.Result); ok {
		fp = proto.Clone(res.FileDescriptorProto()).(*descriptorpb.FileDescriptorProto)
	} else {
		fp = protodesc.ToFileDescriptorProto(fd)
	}
	s.byPath[fd.Path()] = len(s.files)
	s.files = append(s.files, rawSchemaFile{fd: fd, rawProto: fp})
	s.totalDecls += countFileDecls(fd)
}

func countFileDecls(fd protoreflect.FileDescriptor) int {
	n := 1 + fd.Enums().Len() + fd.Extensions().Len() + fd.Services().Len()
	for i := 0; i < fd.Enums().Len(); i++ {
		n += fd.Enums().Get(i).Values().Len()
	}
	for i := 0; i < fd.Services().Len(); i++ {
		n += fd.Services().Get(i).Methods().Len()
	}
	var countMsgs func(ms protoreflect.MessageDescriptors)
	countMsgs = func(ms protoreflect.MessageDescriptors) {
		for i := 0; i < ms.Len(); i++ {
			md := ms.Get(i)
			n += 1 + md.Fields().Len() + md.Oneofs().Len() + md.Enums().Len() + md.Extensions().Len()
			for j := 0; j < md.Enums().Len(); j++ {
				n += md.Enums().Get(j).Values().Len()
			}
			countMsgs(md.Messages())
		}
	}
	countMsgs(fd.Messages())
	return n
}

func (s *Set) collectFeatureExtensions() {
	for _, rf := range s.files {
		for _, xd := range allExtensionsInFile(rf.fd) {
			if xd.ContainingMessage().FullName() == featureSetFullName {
				s.featureExts[xd.FullName()] = extensionTypeOf(xd)
			}
		}
	}
}

func extensionTypeOf(xd protoreflect.ExtensionDescriptor) protoreflect.ExtensionType {
	if xt, ok := xd.(protoreflect.ExtensionTypeDescriptor); ok {
		return xt.Type()
	}
	return dynamicpb.NewExtensionType(xd)
}

func allExtensionsInFile(fd protoreflect.FileDescriptor) []protoreflect.ExtensionDescriptor {
	var out []protoreflect.ExtensionDescriptor
	collect := func(exts protoreflect.ExtensionDescriptors) {
		for i := 0; i < exts.Len(); i++ {
			out = append(out, exts.Get(i))
		}
	}
	var walk func(ms protoreflect.MessageDescriptors)
	walk = func(ms protoreflect.MessageDescriptors) {
		for i := 0; i < ms.Len(); i++ {
			collect(ms.Get(i).Extensions())
			walk(ms.Get(i).Messages())
		}
	}
	collect(fd.Extensions())
	walk(fd.Messages())
	return out
}

// Size returns the total number of indexed declarations (including files) in `s`.
func (s *Set) Size() int {
	if s == nil {
		return 0
	}
	return s.totalDecls
}

// HasFile reports whether `s` contains `path`.
func (s *Set) HasFile(path string) bool {
	if s == nil {
		return false
	}
	_, ok := s.byPath[path]
	return ok
}

// FileDescriptor returns the linked `protoreflect.FileDescriptor` for `path`, or nil.
func (s *Set) FileDescriptor(path string) protoreflect.FileDescriptor {
	if s == nil {
		return nil
	}
	idx, ok := s.byPath[path]
	if !ok {
		return nil
	}
	return s.files[idx].fd
}

// builtInRuntimeWKT returns the compile-time `google.golang.org/protobuf` descriptor for the
// 12 Go-runtime standard WKTs without consulting `protoregistry.GlobalFiles` (`REQ-schema-registry-isolation`).
func builtInRuntimeWKT(path string) (protoreflect.FileDescriptor, bool) {
	switch path {
	case "google/protobuf/descriptor.proto":
		return descriptorpb.File_google_protobuf_descriptor_proto, true
	case "google/protobuf/any.proto":
		return anypb.File_google_protobuf_any_proto, true
	case "google/protobuf/api.proto":
		return apipb.File_google_protobuf_api_proto, true
	case "google/protobuf/duration.proto":
		return durationpb.File_google_protobuf_duration_proto, true
	case "google/protobuf/empty.proto":
		return emptypb.File_google_protobuf_empty_proto, true
	case "google/protobuf/field_mask.proto":
		return fieldmaskpb.File_google_protobuf_field_mask_proto, true
	case "google/protobuf/source_context.proto":
		return sourcecontextpb.File_google_protobuf_source_context_proto, true
	case "google/protobuf/struct.proto":
		return structpb.File_google_protobuf_struct_proto, true
	case "google/protobuf/timestamp.proto":
		return timestamppb.File_google_protobuf_timestamp_proto, true
	case "google/protobuf/type.proto":
		return typepb.File_google_protobuf_type_proto, true
	case "google/protobuf/wrappers.proto":
		return wrapperspb.File_google_protobuf_wrappers_proto, true
	case "google/protobuf/compiler/plugin.proto":
		return pluginpb.File_google_protobuf_compiler_plugin_proto, true
	default:
		return nil, false
	}
}

func celDescriptorPath(origPath, sidePfx string) string {
	if _, ok := builtInRuntimeWKT(origPath); ok {
		return origPath
	}
	if schema.IsWellKnownImport(origPath) {
		return syntheticWKTPfx + origPath
	}
	return sidePfx + origPath
}

// compileEmbeddedLanguageFeatures builds all non-runtime embedded WKTs (`cpp_features.proto`,
// `java_features.proto`, `go_features.proto`, `c_sharp_features.proto`, etc.) over
// `descriptorpb.File_google_protobuf_descriptor_proto` with synthetic paths so `cel-go`
// never probes `protoregistry.GlobalFiles` (`REQ-schema-wkt-authority`, `REQ-schema-registry-isolation`).
func compileEmbeddedLanguageFeatures() (map[string]protoreflect.FileDescriptor, []protoreflect.FileDescriptor, error) {
	reg := new(protoregistry.Files)
	if err := reg.RegisterFile(descriptorpb.File_google_protobuf_descriptor_proto); err != nil {
		return nil, nil, err
	}
	wktFiles := wkt.DescriptorSet().Files()
	byOrig := make(map[string]protoreflect.FileDescriptor, len(wktFiles))
	out := make([]protoreflect.FileDescriptor, 0, len(wktFiles))
	for _, f := range wktFiles {
		origPath := f.Path()
		if _, isRuntime := builtInRuntimeWKT(origPath); isRuntime {
			continue
		}
		fdp := descriptor.ToFileDescriptorProto(f)
		fdp.Name = proto.String(celDescriptorPath(origPath, syntheticWKTPfx))
		for i, dep := range fdp.Dependency {
			fdp.Dependency[i] = celDescriptorPath(dep, syntheticWKTPfx)
		}
		for i, odep := range fdp.OptionDependency {
			fdp.OptionDependency[i] = celDescriptorPath(odep, syntheticWKTPfx)
		}
		rebuilt, err := descriptor.BuildFile(fdp, reg, descriptor.DefaultBuildOptions(), nil)
		if err != nil {
			return nil, nil, fmt.Errorf("building embedded WKT %s: %w", origPath, err)
		}
		if err := reg.RegisterFile(rebuilt); err != nil {
			return nil, nil, err
		}
		byOrig[origPath] = rebuilt
		out = append(out, rebuilt)
	}
	return byOrig, out, nil
}

// isolatedFamilyResolver resolves custom extensions and Any messages strictly within the
// compiled schema's own rebuilt descriptor family (`REQ-schema-registry-isolation`).
type isolatedFamilyResolver struct {
	exts       *protoregistry.Types
	byFile     map[string]*protoregistry.Types
	types      []protoregistry.MessageTypeResolver
	adaptToNew map[protoreflect.FieldDescriptor]protoreflect.ExtensionType
}

func (r *isolatedFamilyResolver) forFile(origPath string) *isolatedFamilyResolver {
	if r == nil {
		return nil
	}
	if fe, ok := r.byFile[origPath]; ok && fe != nil {
		return &isolatedFamilyResolver{exts: fe, types: r.types, adaptToNew: r.adaptToNew}
	}
	return r
}

func (r *isolatedFamilyResolver) FindExtensionByName(field protoreflect.FullName) (protoreflect.ExtensionType, error) {
	if r == nil || r.exts == nil {
		return nil, protoregistry.NotFound
	}
	return r.exts.FindExtensionByName(field)
}

func (r *isolatedFamilyResolver) FindExtensionByNumber(message protoreflect.FullName, field protoreflect.FieldNumber) (protoreflect.ExtensionType, error) {
	if r == nil || r.exts == nil {
		return nil, protoregistry.NotFound
	}
	return r.exts.FindExtensionByNumber(message, field)
}

func (r *isolatedFamilyResolver) FindMessageByName(message protoreflect.FullName) (protoreflect.MessageType, error) {
	if r == nil {
		return nil, protoregistry.NotFound
	}
	for _, t := range r.types {
		if mt, err := t.FindMessageByName(message); err == nil {
			return mt, nil
		}
	}
	return nil, protoregistry.NotFound
}

func (r *isolatedFamilyResolver) FindMessageByURL(url string) (protoreflect.MessageType, error) {
	if r == nil {
		return nil, protoregistry.NotFound
	}
	for _, t := range r.types {
		if mt, err := t.FindMessageByURL(url); err == nil {
			return mt, nil
		}
	}
	return nil, protoregistry.NotFound
}

func registerExtensionsInto(
	dst *protoregistry.Types,
	fd protoreflect.FileDescriptor,
	choose func(protoreflect.ExtensionDescriptor) protoreflect.ExtensionType,
) {
	for _, xd := range allExtensionsInFile(fd) {
		xt := extensionTypeOf(xd)
		if choose != nil {
			xt = choose(xd)
		}
		txd := xt.TypeDescriptor()
		extendee := txd.ContainingMessage().FullName()
		if _, e1 := dst.FindExtensionByName(txd.FullName()); e1 == nil {
			continue
		}
		if _, e2 := dst.FindExtensionByNumber(extendee, txd.Number()); e2 == nil {
			continue
		}
		_ = dst.RegisterExtension(xt)
	}
}

func registerClosureExtensions(
	dst *protoregistry.Types,
	fd protoreflect.FileDescriptor,
	reg *protoregistry.Files,
	seen map[string]bool,
	choose func(protoreflect.ExtensionDescriptor) protoreflect.ExtensionType,
) {
	if fd == nil || fd.IsPlaceholder() || seen[fd.Path()] {
		return
	}
	seen[fd.Path()] = true
	registerExtensionsInto(dst, fd, choose)
	imps := fd.Imports()
	for i := 0; i < imps.Len(); i++ {
		registerClosureExtensions(dst, imps.Get(i).FileDescriptor, reg, seen, choose)
	}
	if hasOpt, ok := fd.(interface {
		OptionImports() protoreflect.FileImports
	}); ok {
		oimps := hasOpt.OptionImports()
		for i := 0; i < oimps.Len(); i++ {
			odep := oimps.Get(i).FileDescriptor
			if odep != nil && odep.IsPlaceholder() && reg != nil {
				if resolved, err := reg.FindFileByPath(odep.Path()); err == nil {
					odep = resolved
				}
			}
			registerClosureExtensions(dst, odep, reg, seen, choose)
		}
	}
}

// buildIsolatedCELFamily rebuilds `newSet` (and optional `oldSet`) over `descriptorpb.File_google_protobuf_descriptor_proto`
// using synthetic prefixes (`"pb\x00/new/"`, `"pb\x00/old/"`, `"pb\x00/wkt/"`) on all non-runtime-WKT files so
// `cel-go`'s `pb.Db.RegisterDescriptor` (`protoregistry.GlobalFiles.FindFileByPath`) can never substitute an
// ambient Go library descriptor, while preserving `oldSet`-only deleted extensions and feature types.
func buildIsolatedCELFamily(
	newSet, oldSet *Set,
	stdByOrig map[string]protoreflect.FileDescriptor,
	stdList []protoreflect.FileDescriptor,
) (
	[]protoreflect.FileDescriptor,
	*isolatedFamilyResolver,
	*isolatedFamilyResolver,
	map[protoreflect.FullName]protoreflect.ExtensionType,
	map[protoreflect.FullName]protoreflect.ExtensionType,
	error,
) {
	newSideReg := func() (*protoregistry.Files, error) {
		reg := new(protoregistry.Files)
		for _, p := range schema.WellKnownPaths() {
			if wktFD, ok := builtInRuntimeWKT(p); ok {
				if _, err := reg.FindFileByPath(p); err != nil {
					if err := reg.RegisterFile(wktFD); err != nil {
						return nil, err
					}
				}
			}
		}
		for _, sf := range stdList {
			if _, err := reg.FindFileByPath(sf.Path()); err != nil {
				if err := reg.RegisterFile(sf); err != nil {
					return nil, err
				}
			}
		}
		return reg, nil
	}

	rebuildSide := func(s *Set, sidePfx string) ([]protoreflect.FileDescriptor, map[string]protoreflect.FileDescriptor, *protoregistry.Files, error) {
		reg, err := newSideReg()
		if err != nil {
			return nil, nil, nil, err
		}
		if s == nil {
			return nil, nil, reg, nil
		}
		var sideOut []protoreflect.FileDescriptor
		byOrig := make(map[string]protoreflect.FileDescriptor, len(s.files))
		for _, rf := range s.files {
			origPath := rf.fd.Path()
			if wktFD, ok := builtInRuntimeWKT(origPath); ok {
				sideOut = append(sideOut, wktFD)
				byOrig[origPath] = wktFD
				continue
			}
			if sf, ok := stdByOrig[origPath]; ok {
				sideOut = append(sideOut, sf)
				byOrig[origPath] = sf
				continue
			}
			fdpCopy := proto.Clone(rf.rawProto).(*descriptorpb.FileDescriptorProto)
			synName := celDescriptorPath(origPath, sidePfx)
			fdpCopy.Name = proto.String(synName)
			for i, dep := range fdpCopy.Dependency {
				fdpCopy.Dependency[i] = celDescriptorPath(dep, sidePfx)
			}
			for i, odep := range fdpCopy.OptionDependency {
				fdpCopy.OptionDependency[i] = celDescriptorPath(odep, sidePfx)
			}
			sanitizeForProtodesc(fdpCopy)
			newFD, err := protodesc.NewFile(fdpCopy, reg)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s: %w", origPath, err)
			}
			if _, err := reg.FindFileByPath(synName); err != nil {
				if err := reg.RegisterFile(newFD); err != nil {
					return nil, nil, nil, fmt.Errorf("%s: %w", origPath, err)
				}
			}
			sideOut = append(sideOut, newFD)
			byOrig[origPath] = newFD
		}
		return sideOut, byOrig, reg, nil
	}

	var oldRebuilt []protoreflect.FileDescriptor
	var oldByOrig map[string]protoreflect.FileDescriptor
	var oldReg *protoregistry.Files
	if oldSet != nil {
		var oErr error
		oldRebuilt, oldByOrig, oldReg, oErr = rebuildSide(oldSet, syntheticOldPfx)
		if oErr != nil {
			return nil, nil, nil, nil, nil, oErr
		}
	}
	newRebuilt, newByOrig, newReg, err := rebuildSide(newSet, syntheticNewPfx)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}

	// Register `oldRebuilt` before `newRebuilt` in `celFiles` so `new` definitions win on shared
	// full names in `cel-go`'s `pb.Db` while `old`-only types/extensions remain bound.
	var celFiles []protoreflect.FileDescriptor
	seenCEL := make(map[protoreflect.FileDescriptor]bool)
	appendUnique := func(fds []protoreflect.FileDescriptor) {
		for _, fd := range fds {
			if !seenCEL[fd] {
				seenCEL[fd] = true
				celFiles = append(celFiles, fd)
			}
		}
	}
	appendUnique(oldRebuilt)
	appendUnique(newRebuilt)
	appendUnique(stdList)

	newExts := new(protoregistry.Types)
	newExtByName := make(map[protoreflect.FullName]protoreflect.ExtensionType)
	newFeatureExts := make(map[protoreflect.FullName]protoreflect.ExtensionType)
	newFeatByNum := make(map[protoreflect.FieldNumber]bool)
	registerInto := func(dst *protoregistry.Types, xt protoreflect.ExtensionType) {
		xd := xt.TypeDescriptor()
		extendee := xd.ContainingMessage().FullName()
		if _, err := dst.FindExtensionByName(xd.FullName()); err == nil {
			return
		}
		if _, err := dst.FindExtensionByNumber(extendee, xd.Number()); err == nil {
			return
		}
		_ = dst.RegisterExtension(xt)
	}

	for _, fds := range [][]protoreflect.FileDescriptor{newRebuilt, stdList} {
		for _, fd := range fds {
			for _, xd := range allExtensionsInFile(fd) {
				xt := extensionTypeOf(xd)
				if xd.ContainingMessage().FullName() == featureSetFullName {
					if _, exists := newFeatureExts[xd.FullName()]; !exists && !newFeatByNum[xd.Number()] {
						newFeatureExts[xd.FullName()] = xt
						newFeatByNum[xd.Number()] = true
					}
				}
				if _, exists := newExtByName[xd.FullName()]; !exists {
					newExtByName[xd.FullName()] = xt
				}
				registerInto(newExts, xt)
			}
		}
	}

	var newTypes *dynamicpb.Types
	if newReg != nil {
		newTypes = dynamicpb.NewTypes(newReg)
	}
	var newTypeList []protoregistry.MessageTypeResolver
	if newTypes != nil {
		newTypeList = append(newTypeList, newTypes)
	}
	newByFile := make(map[string]*protoregistry.Types, len(newByOrig))
	for origPath, fd := range newByOrig {
		fe := new(protoregistry.Types)
		registerClosureExtensions(fe, fd, newReg, make(map[string]bool), nil)
		for _, sfd := range stdList {
			registerExtensionsInto(fe, sfd, nil)
		}
		newByFile[origPath] = fe
	}
	newFamily := &isolatedFamilyResolver{
		exts:   newExts,
		byFile: newByFile,
		types:  newTypeList,
	}

	var oldFamily *isolatedFamilyResolver
	var oldFeatureExts map[protoreflect.FullName]protoreflect.ExtensionType
	if oldSet != nil {
		oldExts := new(protoregistry.Types)
		oldFeatureExts = make(map[protoreflect.FullName]protoreflect.ExtensionType)
		oldFeatByNum := make(map[protoreflect.FieldNumber]bool)
		adaptToNew := make(map[protoreflect.FieldDescriptor]protoreflect.ExtensionType)
		chooseOldExt := func(oldXD protoreflect.ExtensionDescriptor) protoreflect.ExtensionType {
			chosenXT := extensionTypeOf(oldXD)
			if candNewXT, ok := newExtByName[oldXD.FullName()]; ok {
				candXD := candNewXT.TypeDescriptor()
				if compatibleExtensionDescriptors(oldXD, candXD) {
					chosenXT = candNewXT
				} else if oldXD.ContainingMessage().FullName() == featureSetFullName &&
					candXD.ContainingMessage().FullName() == featureSetFullName &&
					oldXD.Number() == candXD.Number() &&
					oldXD.Cardinality() == candXD.Cardinality() &&
					candXD.Kind() == protoreflect.MessageKind {
					// In `cel-go`'s `pb.Db`, `newRebuilt` owns this `FeatureSet` extension's FQN, so
					// `features(old)` must populate `candNewXT`'s `ExtensionDescriptor` while adapting compatible subfields.
					chosenXT = candNewXT
				} else if oldXD.ContainingMessage().FullName() == candXD.ContainingMessage().FullName() &&
					oldXD.Number() == candXD.Number() &&
					oldXD.Cardinality() == candXD.Cardinality() &&
					(oldXD.Kind() == protoreflect.MessageKind || oldXD.Kind() == protoreflect.GroupKind) &&
					oldXD.Kind() == candXD.Kind() &&
					oldXD.Message().FullName() == candXD.Message().FullName() {
					// Decode wire bytes against `oldXD`'s exact message layout first, then adapt compatible
					// subfields onto `candNewXT` so `proto.hasExt`/`proto.getExt` work on `old.options`.
					adaptToNew[chosenXT.TypeDescriptor()] = candNewXT
				}
			}
			return chosenXT
		}
		for _, fd := range oldRebuilt {
			for _, oldXD := range allExtensionsInFile(fd) {
				chosenXT := chooseOldExt(oldXD)
				if oldXD.ContainingMessage().FullName() == featureSetFullName {
					if _, exists := oldFeatureExts[oldXD.FullName()]; !exists && !oldFeatByNum[oldXD.Number()] {
						oldFeatureExts[oldXD.FullName()] = chosenXT
						oldFeatByNum[oldXD.Number()] = true
					}
				}
				registerInto(oldExts, chosenXT)
			}
		}
		// Include embedded language features (`pb.cpp`, `pb.java`) and non-colliding `new` `FeatureSet` extensions.
		for _, fd := range stdList {
			for _, xd := range allExtensionsInFile(fd) {
				xt := extensionTypeOf(xd)
				if xd.ContainingMessage().FullName() == featureSetFullName {
					if _, exists := oldFeatureExts[xd.FullName()]; !exists && !oldFeatByNum[xd.Number()] {
						oldFeatureExts[xd.FullName()] = xt
						oldFeatByNum[xd.Number()] = true
					}
				}
				registerInto(oldExts, xt)
			}
		}
		for name, xt := range newFeatureExts {
			num := xt.TypeDescriptor().Number()
			if _, exists := oldFeatureExts[name]; !exists && !oldFeatByNum[num] {
				oldFeatureExts[name] = xt
				oldFeatByNum[num] = true
			}
		}
		for name, xt := range oldFeatureExts {
			num := xt.TypeDescriptor().Number()
			if _, exists := newFeatureExts[name]; !exists && !newFeatByNum[num] {
				newFeatureExts[name] = xt
				newFeatByNum[num] = true
			}
		}
		oldByFile := make(map[string]*protoregistry.Types, len(oldByOrig))
		for origPath, fd := range oldByOrig {
			fe := new(protoregistry.Types)
			registerClosureExtensions(fe, fd, oldReg, make(map[string]bool), chooseOldExt)
			for _, sfd := range stdList {
				registerExtensionsInto(fe, sfd, nil)
			}
			oldByFile[origPath] = fe
		}
		var oldTypeList []protoregistry.MessageTypeResolver
		if oldReg != nil {
			oldTypeList = append(oldTypeList, dynamicpb.NewTypes(oldReg))
		}
		if newTypes != nil {
			oldTypeList = append(oldTypeList, newTypes)
		}
		oldFamily = &isolatedFamilyResolver{
			exts:       oldExts,
			byFile:     oldByFile,
			types:      oldTypeList,
			adaptToNew: adaptToNew,
		}
	}

	return celFiles, newFamily, oldFamily, newFeatureExts, oldFeatureExts, nil
}

func compatibleExtensionDescriptors(a, b protoreflect.ExtensionDescriptor) bool {
	if a.FullName() != b.FullName() ||
		a.ContainingMessage().FullName() != b.ContainingMessage().FullName() ||
		a.Number() != b.Number() ||
		a.IsList() != b.IsList() ||
		a.Kind() != b.Kind() {
		return false
	}
	switch a.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return a.Message().FullName() == b.Message().FullName() &&
			compatibleMessageLayouts(a.Message(), b.Message(), make(map[[2]protoreflect.MessageDescriptor]bool))
	case protoreflect.EnumKind:
		return a.Enum().FullName() == b.Enum().FullName()
	default:
		return true
	}
}

func compatibleMessageLayouts(
	am, bm protoreflect.MessageDescriptor,
	visited map[[2]protoreflect.MessageDescriptor]bool,
) bool {
	if am == bm {
		return true
	}
	if am == nil || bm == nil || am.FullName() != bm.FullName() {
		return false
	}
	pair := [2]protoreflect.MessageDescriptor{am, bm}
	if visited[pair] {
		return true
	}
	visited[pair] = true

	// Check wire-decoding compatibility across shared field numbers only so added/removed optional
	// fields unmarshal directly into `new`'s message descriptor while incompatible field-number
	// retypes (`int64` -> `string`, `int32` -> `sint32`, etc.) take the subfield-adaptation path.
	for i := 0; i < am.Fields().Len(); i++ {
		af := am.Fields().Get(i)
		if bf := bm.Fields().ByNumber(af.Number()); bf != nil && !compatibleFieldLayouts(af, bf, visited) {
			return false
		}
	}
	return true
}

func compatibleFieldLayouts(
	af, bf protoreflect.FieldDescriptor,
	visited map[[2]protoreflect.MessageDescriptor]bool,
) bool {
	if af.Number() != bf.Number() ||
		af.IsList() != bf.IsList() ||
		af.IsMap() != bf.IsMap() ||
		af.Kind() != bf.Kind() {
		return false
	}
	if af.IsMap() {
		return compatibleFieldLayouts(af.MapKey(), bf.MapKey(), visited) &&
			compatibleFieldLayouts(af.MapValue(), bf.MapValue(), visited)
	}
	switch af.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return compatibleMessageLayouts(af.Message(), bf.Message(), visited)
	case protoreflect.EnumKind:
		return af.Enum().FullName() == bf.Enum().FullName()
	default:
		return true
	}
}

// sanitizeForProtodesc strips `message_set_wire_format = true`, drops/clamps extension ranges above
// `536870912`, and omits 31-bit MessageSet extensions (`number >= 536870912`) ONLY on the synthetic
// `cel.TypeDescs` copy so `protodesc.NewFile` links legacy MessageSet schemas without `-tags=protolegacy`
// while leaving `indexedSide`'s `rawProto` and `protocompile` descriptors untouched.
func sanitizeForProtodesc(fdp *descriptorpb.FileDescriptorProto) {
	const maxNormalExtEnd int32 = 536870912
	filterExts := func(exts []*descriptorpb.FieldDescriptorProto) []*descriptorpb.FieldDescriptorProto {
		if len(exts) == 0 {
			return exts
		}
		out := exts[:0]
		for _, ext := range exts {
			if ext.GetNumber() < maxNormalExtEnd {
				out = append(out, ext)
			}
		}
		return out
	}
	fdp.Extension = filterExts(fdp.Extension)
	var walkMsgs func(ms []*descriptorpb.DescriptorProto)
	walkMsgs = func(ms []*descriptorpb.DescriptorProto) {
		for _, m := range ms {
			m.Extension = filterExts(m.Extension)
			if m.Options != nil && m.Options.GetMessageSetWireFormat() {
				m.Options.MessageSetWireFormat = nil
				keptRanges := m.ExtensionRange[:0]
				for _, er := range m.ExtensionRange {
					if er.GetStart() >= maxNormalExtEnd {
						continue
					}
					if er.GetEnd() > maxNormalExtEnd {
						er.End = proto.Int32(maxNormalExtEnd)
					}
					keptRanges = append(keptRanges, er)
				}
				m.ExtensionRange = keptRanges
			}
			walkMsgs(m.NestedType)
		}
	}
	walkMsgs(fdp.MessageType)
}

func redecodeConcreteOptionsTree(m protoreflect.Message, resolver protoregistry.ExtensionTypeResolver) {
	if m == nil || !m.IsValid() || resolver == nil {
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsMap() {
			return true
		}
		if fd.Message().ExtensionRanges().Len() > 0 && !fd.IsList() {
			sub := v.Message()
			if raw, mErr := (proto.MarshalOptions{AllowPartial: true}).Marshal(sub.Interface()); mErr == nil {
				fresh := sub.New()
				if uErr := (proto.UnmarshalOptions{AllowPartial: true, Resolver: resolver}).Unmarshal(raw, fresh.Interface()); uErr == nil {
					redecodeConcreteOptionsTree(fresh, resolver)
					m.Set(fd, protoreflect.ValueOfMessage(fresh))
				}
			}
			return true
		}
		if fd.IsList() {
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				redecodeConcreteOptionsTree(l.Get(i).Message(), resolver)
			}
			return true
		}
		redecodeConcreteOptionsTree(v.Message(), resolver)
		return true
	})
}

func decodeDynamicFileDescriptorProto(origPath string, src *descriptorpb.FileDescriptorProto, family *isolatedFamilyResolver) *dynamicpb.Message {
	fdpDesc := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName("FileDescriptorProto")
	dyn := dynamicpb.NewMessage(fdpDesc)
	if src == nil {
		return dyn
	}
	raw, err := (proto.MarshalOptions{AllowPartial: true}).Marshal(src)
	if err != nil {
		return dyn
	}
	// Phase 1: Unmarshal with an empty extension resolver so standard `FileDescriptorProto` declarations
	// always populate 100% 1:1 with `rf.fd` regardless of custom option wire layouts.
	_ = (proto.UnmarshalOptions{AllowPartial: true, Resolver: new(protoregistry.Types)}).Unmarshal(raw, dyn)
	// Phase 2: Re-unmarshal individual extensible option sub-messages using the file's scoped resolver,
	// retaining the Phase-1 option message on any wire mismatch.
	if family != nil {
		redecodeDynamicOptionsTree(dyn, family.forFile(origPath))
	}
	return dyn
}

func redecodeDynamicOptionsTree(m protoreflect.Message, resolver *isolatedFamilyResolver) {
	if m == nil || !m.IsValid() || resolver == nil {
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.IsMap() {
			return true
		}
		if fd.Message().ExtensionRanges().Len() > 0 && !fd.IsList() {
			sub := v.Message()
			if raw, mErr := (proto.MarshalOptions{AllowPartial: true}).Marshal(sub.Interface()); mErr == nil {
				fresh := dynamicpb.NewMessage(sub.Descriptor())
				if uErr := (proto.UnmarshalOptions{AllowPartial: true, Resolver: resolver}).Unmarshal(raw, fresh); uErr == nil {
					redecodeDynamicOptionsTree(fresh, resolver)
					adaptDynamicOptionExtensions(fresh, resolver.adaptToNew)
					m.Set(fd, protoreflect.ValueOfMessage(fresh))
				}
			}
			return true
		}
		if fd.IsList() {
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				elem := l.Get(i).Message()
				if elem.Descriptor().ExtensionRanges().Len() > 0 {
					if raw, mErr := (proto.MarshalOptions{AllowPartial: true}).Marshal(elem.Interface()); mErr == nil {
						fresh := dynamicpb.NewMessage(elem.Descriptor())
						if uErr := (proto.UnmarshalOptions{AllowPartial: true, Resolver: resolver}).Unmarshal(raw, fresh); uErr == nil {
							redecodeDynamicOptionsTree(fresh, resolver)
							adaptDynamicOptionExtensions(fresh, resolver.adaptToNew)
							l.Set(i, protoreflect.ValueOfMessage(fresh))
						}
					}
					continue
				}
				redecodeDynamicOptionsTree(elem, resolver)
			}
			return true
		}
		redecodeDynamicOptionsTree(v.Message(), resolver)
		return true
	})
}

func adaptDynamicOptionExtensions(m *dynamicpb.Message, adaptToNew map[protoreflect.FieldDescriptor]protoreflect.ExtensionType) {
	if m == nil || len(adaptToNew) == 0 {
		return
	}
	type pending struct {
		oldFD protoreflect.FieldDescriptor
		newXT protoreflect.ExtensionType
		val   protoreflect.Value
	}
	var updates []pending
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if newXT, ok := adaptToNew[fd]; ok {
			updates = append(updates, pending{oldFD: fd, newXT: newXT, val: v})
		}
		return true
	})
	for _, u := range updates {
		newXD := u.newXT.TypeDescriptor()
		m.Clear(u.oldFD)
		if newXD.IsList() {
			srcList := u.val.List()
			dstList := m.NewField(newXD).List()
			for i := 0; i < srcList.Len(); i++ {
				dstElem := adaptDynamicCompositeMsg(srcList.Get(i).Message(), newXD.Message())
				dstList.Append(protoreflect.ValueOfMessage(dstElem))
			}
			m.Set(newXD, protoreflect.ValueOfList(dstList))
		} else {
			dstMsg := adaptDynamicCompositeMsg(u.val.Message(), newXD.Message())
			m.Set(newXD, protoreflect.ValueOfMessage(dstMsg))
		}
	}
}

func adaptDynamicCompositeMsg(src protoreflect.Message, dstDesc protoreflect.MessageDescriptor) *dynamicpb.Message {
	dst := dynamicpb.NewMessage(dstDesc)
	if src == nil || !src.IsValid() {
		return dst
	}
	dstFields := dstDesc.Fields()
	src.Range(func(sf protoreflect.FieldDescriptor, sv protoreflect.Value) bool {
		if sf.IsExtension() {
			return true
		}
		df := dstFields.ByNumber(sf.Number())
		if df == nil || sf.IsList() != df.IsList() || sf.IsMap() != df.IsMap() || sf.Kind() != df.Kind() {
			return true
		}
		if df.IsMap() {
			sk, svDesc := sf.MapKey(), sf.MapValue()
			dk, dvDesc := df.MapKey(), df.MapValue()
			if sk.Kind() != dk.Kind() || svDesc.Kind() != dvDesc.Kind() {
				return true
			}
			dstMap := dst.NewField(df).Map()
			sv.Map().Range(func(k protoreflect.MapKey, item protoreflect.Value) bool {
				if adapted, ok := adaptDynamicCompositeElem(svDesc, dvDesc, item); ok {
					dstMap.Set(k, adapted)
				}
				return true
			})
			dst.Set(df, protoreflect.ValueOfMap(dstMap))
			return true
		}
		if df.IsList() {
			srcList := sv.List()
			dstList := dst.NewField(df).List()
			for i := 0; i < srcList.Len(); i++ {
				if adapted, ok := adaptDynamicCompositeElem(sf, df, srcList.Get(i)); ok {
					dstList.Append(adapted)
				}
			}
			dst.Set(df, protoreflect.ValueOfList(dstList))
			return true
		}
		if adapted, ok := adaptDynamicCompositeElem(sf, df, sv); ok {
			dst.Set(df, adapted)
		}
		return true
	})
	return dst
}

func adaptDynamicCompositeElem(sf, df protoreflect.FieldDescriptor, v protoreflect.Value) (protoreflect.Value, bool) {
	switch df.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if sf.Message().FullName() != df.Message().FullName() {
			return protoreflect.Value{}, false
		}
		return protoreflect.ValueOfMessage(adaptDynamicCompositeMsg(v.Message(), df.Message())), true
	case protoreflect.EnumKind:
		if sf.Enum().FullName() != df.Enum().FullName() {
			return protoreflect.Value{}, false
		}
		return protoreflect.ValueOfEnum(v.Enum()), true
	default:
		return v, true
	}
}

// indexedSide is one per-Env cloned & option-redecoded schema side (`new` or `old`).
type indexedSide struct {
	files          []*fileEntry
	byPath         map[string]*fileEntry
	byName         map[protoreflect.FullName]*declEntry
	byMsg          map[proto.Message]*declEntry
	featureExts    map[protoreflect.FullName]protoreflect.ExtensionType
	celFeatureExts map[protoreflect.FullName]protoreflect.ExtensionType
	size           int
}

type declEntry struct {
	desc  protoreflect.Descriptor
	msg   proto.Message
	file  *fileEntry
	side  *indexedSide
	decls int
}

func (en *declEntry) isFile() bool { return en == &en.file.declEntry }

type fileEntry struct {
	declEntry
	fd    protoreflect.FileDescriptor
	proto *descriptorpb.FileDescriptorProto
	decls int
}

func (s *indexedSide) entryOf(d protoreflect.Descriptor) *declEntry {
	if fd, ok := d.(protoreflect.FileDescriptor); ok {
		return &s.byPath[fd.Path()].declEntry
	}
	return s.byName[d.FullName()]
}

func newIndexedSide(src *Set, family *isolatedFamilyResolver, sideCELFeatures map[protoreflect.FullName]protoreflect.ExtensionType) *indexedSide {
	if src == nil {
		return nil
	}
	side := &indexedSide{
		byPath:         make(map[string]*fileEntry, len(src.files)),
		byName:         make(map[protoreflect.FullName]*declEntry),
		byMsg:          make(map[proto.Message]*declEntry),
		featureExts:    src.featureExts,
		celFeatureExts: sideCELFeatures,
		size:           src.totalDecls,
	}
	fdpDesc := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName("FileDescriptorProto")
	fdMsgType := fdpDesc.Fields().ByName("message_type")
	fdEnumType := fdpDesc.Fields().ByName("enum_type")
	fdExtType := fdpDesc.Fields().ByName("extension")
	fdSvcType := fdpDesc.Fields().ByName("service")

	msgDesc := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName("DescriptorProto")
	mdField := msgDesc.Fields().ByName("field")
	mdOneof := msgDesc.Fields().ByName("oneof_decl")
	mdEnum := msgDesc.Fields().ByName("enum_type")
	mdExt := msgDesc.Fields().ByName("extension")
	mdNested := msgDesc.Fields().ByName("nested_type")

	enumDesc := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName("EnumDescriptorProto")
	edValue := enumDesc.Fields().ByName("value")

	svcDesc := descriptorpb.File_google_protobuf_descriptor_proto.Messages().ByName("ServiceDescriptorProto")
	sdMethod := svcDesc.Fields().ByName("method")

	for _, rf := range src.files {
		dynFP := decodeDynamicFileDescriptorProto(rf.fd.Path(), rf.rawProto, family)
		fe := &fileEntry{fd: rf.fd, proto: rf.rawProto}
		fe.declEntry = declEntry{desc: rf.fd, msg: dynFP, file: fe, side: side}
		side.files = append(side.files, fe)
		side.byPath[rf.fd.Path()] = fe
		side.byMsg[dynFP] = &fe.declEntry

		indexDecl := func(d protoreflect.Descriptor, m protoreflect.Message) *declEntry {
			pm := m.Interface()
			en := &declEntry{desc: d, msg: pm, file: fe, side: side}
			side.byName[d.FullName()] = en
			side.byMsg[pm] = en
			fe.decls++
			return en
		}
		indexEnums := func(eds protoreflect.EnumDescriptors, eps protoreflect.List) {
			for i := 0; i < eds.Len(); i++ {
				ed, ep := eds.Get(i), eps.Get(i).Message()
				indexDecl(ed, ep)
				vals := ep.Get(edValue).List()
				for j := 0; j < ed.Values().Len(); j++ {
					indexDecl(ed.Values().Get(j), vals.Get(j).Message())
				}
			}
		}
		indexExts := func(xds protoreflect.ExtensionDescriptors, xps protoreflect.List) {
			for i := 0; i < xds.Len(); i++ {
				indexDecl(xds.Get(i), xps.Get(i).Message())
			}
		}
		var indexMsgs func(mds protoreflect.MessageDescriptors, mps protoreflect.List)
		indexMsgs = func(mds protoreflect.MessageDescriptors, mps protoreflect.List) {
			for i := 0; i < mds.Len(); i++ {
				md, mp := mds.Get(i), mps.Get(i).Message()
				before := fe.decls
				en := indexDecl(md, mp)
				fields := mp.Get(mdField).List()
				for j := 0; j < md.Fields().Len(); j++ {
					indexDecl(md.Fields().Get(j), fields.Get(j).Message())
				}
				oneofs := mp.Get(mdOneof).List()
				for j := 0; j < md.Oneofs().Len(); j++ {
					indexDecl(md.Oneofs().Get(j), oneofs.Get(j).Message())
				}
				indexEnums(md.Enums(), mp.Get(mdEnum).List())
				indexExts(md.Extensions(), mp.Get(mdExt).List())
				indexMsgs(md.Messages(), mp.Get(mdNested).List())
				en.decls = fe.decls - before
			}
		}

		fe.decls = 1
		indexMsgs(rf.fd.Messages(), dynFP.Get(fdMsgType).List())
		indexEnums(rf.fd.Enums(), dynFP.Get(fdEnumType).List())
		indexExts(rf.fd.Extensions(), dynFP.Get(fdExtType).List())
		svcs := dynFP.Get(fdSvcType).List()
		for i := 0; i < rf.fd.Services().Len(); i++ {
			sd, sp := rf.fd.Services().Get(i), svcs.Get(i).Message()
			indexDecl(sd, sp)
			methods := sp.Get(sdMethod).List()
			for j := 0; j < sd.Methods().Len(); j++ {
				indexDecl(sd.Methods().Get(j), methods.Get(j).Message())
			}
		}
		fe.declEntry.decls = fe.decls
	}
	return side
}

// EntityActivation holds the bound CEL variables and location metadata for one target entity or pair.
type EntityActivation struct {
	Vars  map[string]any
	Path  string
	Paths []string // all checked file paths in a multi-file `TargetPackage` activation
	Old   protoreflect.Descriptor
	New   protoreflect.Descriptor
	Base  bool
}

// Located returns the primary descriptor for diagnostic location (`New` if present, else `Old`).
func (b EntityActivation) Located() protoreflect.Descriptor {
	if b.New != nil {
		return b.New
	}
	return b.Old
}

func (s *indexedSide) population(t Target, checked []string) ([]EntityActivation, error) {
	checked = slices.Compact(slices.Sorted(slices.Values(checked)))
	files := make([]*fileEntry, len(checked))
	for i, p := range checked {
		f := s.byPath[p]
		if f == nil {
			return nil, fmt.Errorf("%s is not in the compiled schema", p)
		}
		files[i] = f
	}

	protoSlice := func(fs []*fileEntry) []proto.Message {
		out := make([]proto.Message, len(fs))
		for i, f := range fs {
			out[i] = f.msg
		}
		return out
	}

	switch t {
	case TargetSet:
		return []EntityActivation{{Vars: map[string]any{BindFiles: protoSlice(files)}}}, nil
	case TargetPackage:
		byPkg := make(map[string][]*fileEntry)
		var order []string
		for _, f := range files {
			pkg := string(f.fd.Package())
			if pkg == "" {
				continue
			}
			if _, seen := byPkg[pkg]; !seen {
				order = append(order, pkg)
			}
			byPkg[pkg] = append(byPkg[pkg], f)
		}
		out := make([]EntityActivation, len(order))
		for i, pkg := range order {
			fs := byPkg[pkg]
			paths := make([]string, len(fs))
			for j, f := range fs {
				paths[j] = f.fd.Path()
			}
			out[i] = EntityActivation{
				Vars:  map[string]any{BindPackage: pkg, BindFiles: protoSlice(fs)},
				Path:  fs[0].fd.Path(),
				Paths: paths,
			}
		}
		return out, nil
	case TargetFile:
		out := make([]EntityActivation, len(files))
		for i, f := range files {
			out[i] = EntityActivation{
				Vars: map[string]any{BindFile: f.msg},
				Path: f.fd.Path(),
				New:  f.fd,
			}
		}
		return out, nil
	}

	bindVar := EntityBinding(t)
	var out []EntityActivation
	for _, f := range files {
		emit := func(d protoreflect.Descriptor) {
			out = append(out, EntityActivation{
				Vars: map[string]any{bindVar: s.entryOf(d).msg, BindFile: f.msg},
				Path: f.fd.Path(),
				New:  d,
			})
		}
		var boundMessages []protoreflect.MessageDescriptor
		var walkMsgs func(ms protoreflect.MessageDescriptors)
		walkMsgs = func(ms protoreflect.MessageDescriptors) {
			for i := 0; i < ms.Len(); i++ {
				md := ms.Get(i)
				if md.IsMapEntry() {
					continue // `REQ-rule-env1-vocabulary`: exclude compiler-synthesized map-entry messages
				}
				boundMessages = append(boundMessages, md)
				walkMsgs(md.Messages())
			}
		}
		walkMsgs(f.fd.Messages())

		switch t {
		case TargetMessage:
			for _, md := range boundMessages {
				emit(md)
			}
		case TargetField:
			for _, md := range boundMessages {
				for i := 0; i < md.Fields().Len(); i++ {
					emit(md.Fields().Get(i))
				}
			}
		case TargetOneof:
			for _, md := range boundMessages {
				for i := 0; i < md.Oneofs().Len(); i++ {
					od := md.Oneofs().Get(i)
					if !od.IsSynthetic() { // `REQ-rule-env1-vocabulary`: exclude proto3-optional synthetic oneofs
						emit(od)
					}
				}
			}
		case TargetEnum:
			for i := 0; i < f.fd.Enums().Len(); i++ {
				emit(f.fd.Enums().Get(i))
			}
			for _, md := range boundMessages {
				for i := 0; i < md.Enums().Len(); i++ {
					emit(md.Enums().Get(i))
				}
			}
		case TargetEnumValue:
			emitEnumVals := func(ed protoreflect.EnumDescriptor) {
				for i := 0; i < ed.Values().Len(); i++ {
					emit(ed.Values().Get(i))
				}
			}
			for i := 0; i < f.fd.Enums().Len(); i++ {
				emitEnumVals(f.fd.Enums().Get(i))
			}
			for _, md := range boundMessages {
				for i := 0; i < md.Enums().Len(); i++ {
					emitEnumVals(md.Enums().Get(i))
				}
			}
		case TargetService:
			for i := 0; i < f.fd.Services().Len(); i++ {
				emit(f.fd.Services().Get(i))
			}
		case TargetMethod:
			for i := 0; i < f.fd.Services().Len(); i++ {
				sd := f.fd.Services().Get(i)
				for j := 0; j < sd.Methods().Len(); j++ {
					emit(sd.Methods().Get(j))
				}
			}
		case TargetExtension:
			for i := 0; i < f.fd.Extensions().Len(); i++ {
				emit(f.fd.Extensions().Get(i))
			}
			for _, md := range boundMessages {
				for i := 0; i < md.Extensions().Len(); i++ {
					emit(md.Extensions().Get(i))
				}
			}
		default:
			return nil, fmt.Errorf("unknown target %q", t)
		}
	}
	return out, nil
}

// alignPairs semantically aligns `old` and `new` populations (`REQ-rule-breaking-alignment`):
// files by import path; packages, messages, enums, services, methods, and extensions by FQN;
// fields and enum values by tag number within their paired parent (disambiguating enum aliases by name);
// oneofs by name within their paired message; `set` once across both sides.
func alignPairs(t Target, oldSide, newSide *indexedSide, oldChecked, newChecked []string) ([]EntityActivation, error) {
	if t == TargetSet {
		oldPop, err := oldSide.population(TargetSet, oldChecked)
		if err != nil {
			return nil, err
		}
		newPop, err := newSide.population(TargetSet, newChecked)
		if err != nil {
			return nil, err
		}
		return []EntityActivation{{
			Vars: map[string]any{
				BindOldFiles: oldPop[0].Vars[BindFiles],
				BindNewFiles: newPop[0].Vars[BindFiles],
			},
		}}, nil
	}

	oldPop, err := oldSide.population(t, oldChecked)
	if err != nil {
		return nil, err
	}
	newPop, err := newSide.population(t, newChecked)
	if err != nil {
		return nil, err
	}

	checkedFilesMap := func(side *indexedSide, checked []string) map[string]proto.Message {
		m := make(map[string]proto.Message, len(checked))
		for _, p := range checked {
			if fe := side.byPath[p]; fe != nil {
				m[p] = fe.msg
			}
		}
		return m
	}
	oldFileProtos := checkedFilesMap(oldSide, oldChecked)
	newFileProtos := checkedFilesMap(newSide, newChecked)

	oldKeys, newKeys := computeAlignmentKeys(t, oldPop, newPop)
	type slot struct {
		old *EntityActivation
		new *EntityActivation
	}
	slotsByKey := make(map[string]*slot, len(newPop))
	var orderedSlots []*slot
	for i := range newPop {
		sl := &slot{new: &newPop[i]}
		slotsByKey[newKeys[i]] = sl
		orderedSlots = append(orderedSlots, sl)
	}
	var deletedSlots []*slot
	for i := range oldPop {
		if sl := slotsByKey[oldKeys[i]]; sl != nil && sl.old == nil {
			sl.old = &oldPop[i]
		} else {
			deletedSlots = append(deletedSlots, &slot{old: &oldPop[i]})
		}
	}
	orderedSlots = append(orderedSlots, deletedSlots...)

	bindVar := EntityBinding(t)
	fromVar := func(b *EntityActivation, name string) any {
		if b == nil {
			return nil
		}
		return b.Vars[name]
	}

	out := make([]EntityActivation, len(orderedSlots))
	for i, sl := range orderedSlots {
		var vars map[string]any
		switch t {
		case TargetPackage:
			vars = map[string]any{
				BindOldPkg:   fromVar(sl.old, BindPackage),
				BindNewPkg:   fromVar(sl.new, BindPackage),
				BindOldFiles: fromVar(sl.old, BindFiles),
				BindNewFiles: fromVar(sl.new, BindFiles),
			}
		case TargetFile:
			vars = map[string]any{
				BindOld: fromVar(sl.old, BindFile),
				BindNew: fromVar(sl.new, BindFile),
			}
		default:
			oldF := fromVar(sl.old, BindFile)
			if oldF == nil && sl.new != nil {
				if fp := oldFileProtos[sl.new.Path]; fp != nil {
					oldF = fp
				}
			}
			newF := fromVar(sl.new, BindFile)
			if newF == nil && sl.old != nil {
				if fp := newFileProtos[sl.old.Path]; fp != nil {
					newF = fp
				}
			}
			vars = map[string]any{
				BindOld:     fromVar(sl.old, bindVar),
				BindNew:     fromVar(sl.new, bindVar),
				BindOldFile: oldF,
				BindNewFile: newF,
			}
		}
		if sl.new != nil {
			var oldDesc protoreflect.Descriptor
			if sl.old != nil {
				oldDesc = sl.old.New
			}
			out[i] = EntityActivation{Vars: vars, Path: sl.new.Path, Paths: sl.new.Paths, Old: oldDesc, New: sl.new.New}
		} else {
			out[i] = EntityActivation{Vars: vars, Path: sl.old.Path, Paths: sl.old.Paths, Old: sl.old.New, Base: true}
		}
	}
	return out, nil
}

func computeAlignmentKeys(t Target, oldPop, newPop []EntityActivation) ([]string, []string) {
	baseKey := func(b EntityActivation) string {
		switch t {
		case TargetFile:
			return b.Path
		case TargetPackage:
			return b.Vars[BindPackage].(string)
		case TargetField:
			fd := b.New.(protoreflect.FieldDescriptor)
			return string(fd.ContainingMessage().FullName()) + "#" + strconv.Itoa(int(fd.Number()))
		case TargetOneof:
			return string(b.New.Parent().FullName()) + "/" + string(b.New.Name())
		case TargetEnumValue:
			ev := b.New.(protoreflect.EnumValueDescriptor)
			return string(ev.Parent().FullName()) + "#" + strconv.Itoa(int(ev.Number()))
		default:
			return string(b.New.FullName())
		}
	}
	makeKeys := func(pop []EntityActivation) []string {
		ks := make([]string, len(pop))
		for i, b := range pop {
			ks[i] = baseKey(b)
		}
		return ks
	}
	oldKeys, newKeys := makeKeys(oldPop), makeKeys(newPop)
	if t == TargetEnumValue {
		aliased := make(map[string]bool)
		markAliases := func(ks []string) {
			seen := make(map[string]bool, len(ks))
			for _, k := range ks {
				if seen[k] {
					aliased[k] = true
				}
				seen[k] = true
			}
		}
		markAliases(oldKeys)
		markAliases(newKeys)
		disambiguate := func(ks []string, pop []EntityActivation) {
			for i, k := range ks {
				if aliased[k] {
					ks[i] = k + "/" + string(pop[i].New.Name())
				}
			}
		}
		disambiguate(oldKeys, oldPop)
		disambiguate(newKeys, newPop)
	}
	return oldKeys, newKeys
}

func sortedPathsFromSet(s *Set) []string {
	if s == nil {
		return nil
	}
	out := make([]string, 0, len(s.byPath))
	for p := range s.byPath {
		if !schema.IsWellKnownImport(p) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
