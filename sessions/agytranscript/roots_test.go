package agytranscript

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeAgyConversation creates <root>/brain/<id>/.system_generated/logs/transcript.jsonl.
func writeAgyConversation(t *testing.T, root, id string) {
	t.Helper()
	logs := filepath.Join(root, "brain", id, ".system_generated", "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-09T13:22:20Z","content":"hi"}` + "\n"
	if err := os.WriteFile(filepath.Join(logs, "transcript.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExpandRootsOrcaContainer(t *testing.T) {
	dir := t.TempDir()
	container := filepath.Join(dir, "orca", OrcaContainerName)
	gemini := filepath.Join(dir, ".gemini", "antigravity")
	writeAgyConversation(t, filepath.Join(container, "aaa"), "conv-a")
	writeAgyConversation(t, gemini, "conv-g")
	// A non-root child (no brain/, no summaries DB) must be ignored.
	if err := os.MkdirAll(filepath.Join(container, "junk"), 0o755); err != nil {
		t.Fatal(err)
	}

	if !IsContainer(container) {
		t.Fatalf("expected %s to be a container", container)
	}
	if IsContainer(gemini) {
		t.Fatalf("data root %s must not be treated as a container", gemini)
	}

	got := ExpandRoots([]string{gemini, container})
	want := []string{gemini, filepath.Join(container, "aaa")}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("ExpandRoots = %v, want %v", got, want)
	}

	// An empty agy-sessions dir is still a container (so a fresh Orca install
	// configured before any session yields no bogus root).
	empty := filepath.Join(dir, "empty", OrcaContainerName)
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ExpandRoots([]string{empty}); len(got) != 0 {
		t.Fatalf("ExpandRoots(empty container) = %v, want none", got)
	}
}

func TestDiscoverPicksUpNewContainerSessions(t *testing.T) {
	container := filepath.Join(t.TempDir(), OrcaContainerName)
	writeAgyConversation(t, filepath.Join(container, "first"), "conv-1")

	found, err := Discover([]string{container}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ConversationID != "conv-1" {
		t.Fatalf("expected conv-1, got %+v", found)
	}

	// Orca launches another session later, creating a new per-session root.
	writeAgyConversation(t, filepath.Join(container, "second"), "conv-2")
	found, err = Discover([]string{container}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, c := range found {
		ids[c.ConversationID] = c.Root
	}
	if len(ids) != 2 || ids["conv-2"] != filepath.Join(container, "second") {
		t.Fatalf("expected conv-1 and conv-2 (from second/), got %+v", ids)
	}
}

func TestOrcaContainerDirs(t *testing.T) {
	home := "/h"
	if got := OrcaContainerDirs(home, "darwin", nil); len(got) != 1 || got[0] != "/h/Library/Application Support/orca/agy-sessions" {
		t.Fatalf("darwin: %v", got)
	}
	env := func(k string) string {
		switch k {
		case "XDG_DATA_HOME":
			return "/xdg-data"
		case "XDG_CONFIG_HOME":
			return "/xdg-cfg"
		default:
			return ""
		}
	}
	got := OrcaContainerDirs(home, "linux", env)
	want := []string{
		"/xdg-data/orca/agy-sessions",
		"/xdg-cfg/orca/agy-sessions",
		"/h/.local/share/orca/agy-sessions",
		"/h/.config/orca/agy-sessions",
	}
	if len(got) != len(want) {
		t.Fatalf("linux: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("linux: %v, want %v", got, want)
		}
	}
}
