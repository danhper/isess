package cli

import (
	"runtime/debug"
	"testing"
)

func TestModuleVersion(t *testing.T) {
	cases := map[string]string{
		"v0.1.0":  "v0.1.0",
		"(devel)": "dev",
		"":        "dev",
		"v0.0.0-20261210184633-a91a022e1b2c+dirty": "v0.0.0-20261210184633-a91a022e1b2c+dirty",
	}
	for in, want := range cases {
		info := &debug.BuildInfo{Main: debug.Module{Version: in}}
		if got := moduleVersion(info); got != want {
			t.Errorf("moduleVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVersionPrefersLdflags(t *testing.T) {
	old := Version
	t.Cleanup(func() { Version = old })
	Version = "v1.2.3"
	if got := version(); got != "v1.2.3" {
		t.Fatalf("version() = %q, want v1.2.3", got)
	}
}
