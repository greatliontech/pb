package localtree

import "testing"

func TestRelativeRootsAndBoundaries(t *testing.T) {
	for _, c := range []struct {
		dir, name, want string
		ok              bool
	}{
		{"/", "/common.proto", "common.proto", true},
		{"Z:/", "Z:/common.proto", "common.proto", true},
		{"Z:/", "Y:/common.proto", "", false},
		{"../common", "../common/types.proto", "types.proto", true},
		{".", "../common/types.proto", "", false},
		{"common", "common-other/types.proto", "", false},
		{"/common", "/common/types.proto", "types.proto", true},
	} {
		got, ok := Relative(c.dir, c.name)
		if ok != c.ok || ok && got != c.want {
			t.Errorf("Relative(%q,%q) = %q,%v; want %q,%v", c.dir, c.name, got, ok, c.want, c.ok)
		}
	}
}
