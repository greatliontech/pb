// Package descriptorgraph traverses linked schemas and explicit descriptor pools
// independently of their source compiler. Callers must establish a coherent
// provider context before traversal; path deduplication does not validate
// competing providers.
package descriptorgraph

import "google.golang.org/protobuf/reflect/protoreflect"

// Topological returns the roots and their complete import closure, each path
// once, dependencies before importers. Roots are visited in supplied order and
// imports in declaration order. Descriptors must be fully linked within one
// validated schema context. The input descriptors are not modified.
func Topological[F protoreflect.FileDescriptor](roots []F) []protoreflect.FileDescriptor {
	var order []protoreflect.FileDescriptor
	seen := map[string]bool{}
	var visit func(protoreflect.FileDescriptor)
	visit = func(fd protoreflect.FileDescriptor) {
		if seen[fd.Path()] {
			return
		}
		seen[fd.Path()] = true
		imports := fd.Imports()
		for i := 0; i < imports.Len(); i++ {
			visit(imports.Get(i).FileDescriptor)
		}
		order = append(order, fd)
	}
	for _, root := range roots {
		visit(root)
	}
	return order
}
