package pbtest

import (
	"github.com/greatliontech/pb/internal/pbtest/ocitest"
)

// OCIRegistry hosts an in-memory OCI Distribution v2 + OCI 1.1 referrers registry
// paired with direct, host-bound, and host-rewriting RoundTrippers so arbitrary
// OCI plugin references and Sigstore/cosign provenance carriers resolve
// hermetically without network I/O.
type OCIRegistry = ocitest.Registry

// NewOCIRegistry starts an in-memory OCI v2 + referrers registry pre-populated
// with multi-arch plugin index manifests for each ref in initialRefs.
func NewOCIRegistry(tb T, initialRefs ...string) *OCIRegistry {
	markHelper(tb)
	return ocitest.NewRegistry(tb, initialRefs...)
}
