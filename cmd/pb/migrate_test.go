package main

import (
	"errors"
	"testing"

	"github.com/greatliontech/pb/internal/migrate"
)

func TestMigrateCommand(t *testing.T) {
	root := rootCmdWithEnv(nil)
	cmd, _, err := root.Find([]string{"migrate"})
	if err != nil || cmd.Name() != "migrate" {
		t.Fatalf("migrate: %v", err)
	}
	for _, flag := range []string{"dir", "module", "dep", "plugin", "no-rewrite-comments", "remove-buf"} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("no --%s flag", flag)
		}
	}
	if cmd.Flags().Lookup("config") != nil {
		t.Errorf("unexpected --config flag on pb migrate (want --dir)")
	}
	if err := cmd.Flags().Parse([]string{
		"--dir", "proto",
		"--dep", "a=b",
		"--dep", "c=d",
		"--plugin", "p=q",
		"--module", "m",
		"--no-rewrite-comments",
		"--remove-buf",
	}); err != nil {
		t.Fatal(err)
	}
	if deps, _ := cmd.Flags().GetStringArray("dep"); len(deps) != 2 {
		t.Errorf("--dep not repeatable: %v", deps)
	}
	if got := failure(migrate.ErrUnmapped); got != "" {
		t.Errorf("an unmapped status said %q", got)
	}
	if got := failure(errors.New("x")); got != "pb: x" {
		t.Errorf("a failure said %q", got)
	}
}
