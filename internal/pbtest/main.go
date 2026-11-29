// Package pbtest provides pb's hermetic test-only fixture builders, in-memory
// protocol servers (HTTPS module proxy, SHA-1/SHA-256 Git upload-pack origin,
// and OCI plugin registry), isolated workspace sandboxes, and composable
// pgregory.net/rapid property and StateMachine generators.
//
// Production packages in pb MUST NEVER import internal/pbtest; this boundary is
// structurally enforced by TestPlatformPureGoAndForbiddenDependencies.
package pbtest

import (
	"context"
	"testing"

	"github.com/greatliontech/pb/internal/pbtest/testmain"
)

// T is the minimal test lifecycle interface satisfied directly by *testing.T,
// *testing.B, testing.TB, and *rapid.T, allowing every pbtest builder and server
// to be used seamlessly inside both standard unit tests and rapid.Check runs.
type T interface {
	Cleanup(func())
	Context() context.Context
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
}

func markHelper(tb T) {
	if h, ok := tb.(interface{ Helper() }); ok {
		h.Helper()
	}
}

// ConfigureFlagsAndEnv delegates to testmain.ConfigureFlagsAndEnv.
func ConfigureFlagsAndEnv() {
	testmain.ConfigureFlagsAndEnv()
}

// InitMain delegates to testmain.InitMain.
func InitMain(m *testing.M) {
	testmain.InitMain(m)
}
