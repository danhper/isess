package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDetectRecordsOrcaAgyContainerNotSubdirs(t *testing.T) {
	home := t.TempDir()
	container := filepath.Join(home, ".config", "orca", "agy-sessions")
	for _, d := range []string{
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(container, "hash1", "brain"),
		filepath.Join(container, "hash2", "brain"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var agy []string
	for _, c := range detectAllAgentCandidates(home, func(string) string { return "" }, "linux") {
		if c.Agent == "antigravity" {
			agy = append(agy, c.Paths...)
		}
	}
	want := []string{container, filepath.Join(home, ".gemini", "antigravity")}
	if len(agy) != len(want) || agy[0] != want[0] || agy[1] != want[1] {
		t.Fatalf("antigravity paths = %v, want %v", agy, want)
	}
}
