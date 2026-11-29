// Package testmain standardizes TestMain flag parsing, deterministic rapid
// defaults, and GOCACHE preservation with zero internal package dependencies,
// so white-box tests in foundational packages (such as internal/fetch) can share
// the exact same entrypoint without import cycles.
package testmain

import (
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// ConfigureFlagsAndEnv parses flags, pins reproducible rapid defaults
// (-rapid.seed=1 when unset and -rapid.nofailfile=true), and resolves GOCACHE
// before individual tests isolate XDG_CACHE_HOME.
func ConfigureFlagsAndEnv() {
	flag.Parse()
	if f := flag.Lookup("rapid.seed"); f != nil && f.Value.String() == "0" {
		_ = flag.Set("rapid.seed", "1")
	}
	if flag.Lookup("rapid.nofailfile") != nil {
		_ = flag.Set("rapid.nofailfile", "true")
	}
	if os.Getenv("GOCACHE") == "" {
		if out, err := exec.Command("go", "env", "GOCACHE").Output(); err == nil {
			if gc := strings.TrimSpace(string(out)); gc != "" {
				_ = os.Setenv("GOCACHE", gc)
			}
		}
	}
}

// InitMain calls ConfigureFlagsAndEnv and exits with m.Run().
func InitMain(m *testing.M) {
	ConfigureFlagsAndEnv()
	os.Exit(m.Run())
}
