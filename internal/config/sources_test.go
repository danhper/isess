package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/danhper/indexed-sessions/sessions/vendors"
)

func boolPtr(b bool) *bool { return &b }

func TestResolveSourcesReplacesDefaultPerAgent(t *testing.T) {
	home := t.TempDir()
	workDir := filepath.Join(home, ".claude")
	personalDir := filepath.Join(home, ".claude.personal")
	if err := os.MkdirAll(filepath.Join(workDir, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(personalDir, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := Default()
	cfg.Index.Sources = []SourceConfig{
		{Agent: "claude", Name: "work", Path: workDir, Sync: boolPtr(false)},
		{Agent: "claude", Name: "personal", Path: personalDir},
	}

	sources, err := resolveSourcesWith(
		cfg,
		home,
		func(k string) string {
			if k == "CLAUDE_CONFIG_DIR" {
				return filepath.Join(home, ".claude.ignored-env")
			}
			return ""
		},
		func() string { return "" },
		func() []string { return nil },
	)
	if err != nil {
		t.Fatalf("resolveSourcesWith: %v", err)
	}

	// Expect 2 claude sources (replacing default) + 3 defaults (codex, cursor, antigravity).
	if len(sources) != 5 {
		t.Fatalf("expected 5 resolved sources, got %d: %+v", len(sources), sources)
	}
	if sources[0].Agent != vendors.ClaudeCode || sources[0].Account != "work" || sources[0].SyncEnabled {
		t.Fatalf("unexpected source[0]: %+v", sources[0])
	}
	if want := filepath.Join(workDir, "projects"); sources[0].ClaudeProjectsDir != want {
		t.Fatalf("source[0].ClaudeProjectsDir=%q want %q", sources[0].ClaudeProjectsDir, want)
	}
	if sources[1].Agent != vendors.ClaudeCode || sources[1].Account != "personal" || !sources[1].SyncEnabled {
		t.Fatalf("unexpected source[1]: %+v", sources[1])
	}
	if want := filepath.Join(personalDir, "projects"); sources[1].ClaudeProjectsDir != want {
		t.Fatalf("source[1].ClaudeProjectsDir=%q want %q", sources[1].ClaudeProjectsDir, want)
	}
	// Other agents retain their defaults.
	if sources[2].Agent != vendors.Codex || sources[2].Account != "" || sources[2].CodexHomeDir != filepath.Join(home, ".codex") {
		t.Fatalf("unexpected codex default source: %+v", sources[2])
	}
	if sources[3].Agent != vendors.Cursor || sources[3].Account != "" {
		t.Fatalf("unexpected cursor default source: %+v", sources[3])
	}
	if sources[4].Agent != vendors.Antigravity || sources[4].Account != "" {
		t.Fatalf("unexpected antigravity default source: %+v", sources[4])
	}
}

func TestLoadTOMLSourcesAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	raw := `
machine_id = "m-1"
machine_name = "laptop"

[[index.sources]]
agent = "claude"
name = "work"
path = "~/.claude"
sync = false

[[index.sources]]
agent = "claude"
name = "personal"
path = "~/.claude.personal/projects"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Index.Sources) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(cfg.Index.Sources))
	}
	if cfg.Index.Sources[0].SyncEnabled() {
		t.Fatalf("expected work source sync=false")
	}
	if !cfg.Index.Sources[1].SyncEnabled() {
		t.Fatalf("expected personal source sync=true by default")
	}

	resolved, err := ResolveSources(cfg)
	if err != nil {
		t.Fatalf("ResolveSources: %v", err)
	}
	// Passing .../projects directly should keep ProjectsDir intact and derive RootDir as parent.
	if filepath.Base(resolved[1].ClaudeProjectsDir) != "projects" || filepath.Base(resolved[1].RootDir) != ".claude.personal" {
		t.Fatalf("unexpected projects path normalization: %+v", resolved[1])
	}

	// Invalid agent should fail validation.
	badPath := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(badPath, []byte("[[index.sources]]\nagent = \"bogus\"\npath = \"/tmp\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badPath); err == nil {
		t.Fatalf("expected validation error for unknown agent")
	}
}
