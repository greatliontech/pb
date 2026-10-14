package descriptorgraph

import (
	"fmt"

	"google.golang.org/protobuf/types/descriptorpb"
)

// ProtoClosure resolves explicit descriptor roots into dependency-first order.
// Ordinary imports are visited in declaration order, followed by option imports
// in their declaration order. Both kinds participate transitively, including
// cycle detection. Weak imports are ordinary imports indexed by WeakDependency;
// their indices must be valid and their declarations must be present.
//
// Unlike Topological's already-linked input, raw descriptors require missing-edge
// and cycle checks before linking. Provider collisions must already have been
// rejected by the caller; this function only deduplicates paths in that pool.
// The returned descriptors alias the pool and must not be mutated.
func ProtoClosure(roots []string, pool map[string]*descriptorpb.FileDescriptorProto) ([]*descriptorpb.FileDescriptorProto, error) {
	var order []*descriptorpb.FileDescriptorProto
	active, done := map[string]bool{}, map[string]bool{}
	var visit func(string) error
	visit = func(path string) error {
		if active[path] {
			return fmt.Errorf("descriptor import cycle at %q", path)
		}
		if done[path] {
			return nil
		}
		file, ok := pool[path]
		if !ok {
			return fmt.Errorf("missing descriptor %q in explicit pool", path)
		}
		for _, index := range file.GetWeakDependency() {
			if index < 0 || int64(index) >= int64(len(file.GetDependency())) {
				return fmt.Errorf("descriptor %q: invalid weak import index %d", path, index)
			}
		}
		active[path] = true
		for _, edges := range [][]string{file.GetDependency(), file.GetOptionDependency()} {
			for _, dependency := range edges {
				if err := visit(dependency); err != nil {
					return err
				}
			}
		}
		delete(active, path)
		done[path] = true
		order = append(order, file)
		return nil
	}
	for _, root := range roots {
		if err := visit(root); err != nil {
			return nil, err
		}
	}
	return order, nil
}
