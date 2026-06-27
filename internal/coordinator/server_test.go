package coordinator

import "testing"

// TestCleanFilePath guards the gate's key-divergence protection: differently
// formed paths to the same file must canonicalize to one lease key, or two
// agents could bypass the gate and clobber each other.
func TestCleanFilePath(t *testing.T) {
	cases := map[string]string{
		"src/foo.ts":        "src/foo.ts",
		"./src/foo.ts":      "src/foo.ts",
		"src//foo.ts":       "src/foo.ts",
		"src/bar/../foo.ts": "src/foo.ts",
		"a/b/../../c.ts":    "c.ts",
		"src/./x.ts":        "src/x.ts",
	}
	for in, want := range cases {
		got, ok := cleanFilePath(in)
		if !ok {
			t.Fatalf("%q: returned not-ok", in)
		}
		if got != want {
			t.Fatalf("cleanFilePath(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"", "   ", "\t"} {
		if _, ok := cleanFilePath(bad); ok {
			t.Fatalf("cleanFilePath(%q) should be not-ok", bad)
		}
	}
}
