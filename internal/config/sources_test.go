package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/danhper/indexed-sessions/sessions/vendors"
)

func boolPtr(b bool) *bool { return &b }

func TestResolveSourcesOnlyUsesConfiguredSources(t *testing.T) {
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
		{Agent: "claude", Name: "work", Paths: []string{workDir}, Sync: boolPtr(false)},
		{Agent: "claude", Name: "personal", Paths: []string{personalDir}},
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

	// Only configured [[index.sources]] entries should be returned (not unconfigured agents).
	if len(sources) != 2 {
		t.Fatalf("expected 2 resolved sources, got %d: %+v", len(sources), sources)
	}
	if sources[0].Agent != vendors.ClaudeCode || sources[0].Account != "work" || sources[0].SyncEnabled {
		t.Fatalf("unexpected source[0]: %+v", sources[0])
	}
	if want := filepath.Join(workDir, "projects"); len(sources[0].ClaudeProjectsDirs) != 1 || sources[0].ClaudeProjectsDirs[0] != want {
		t.Fatalf("source[0].ClaudeProjectsDirs=%v want [%q]", sources[0].ClaudeProjectsDirs, want)
	}
	if sources[1].Agent != vendors.ClaudeCode || sources[1].Account != "personal" || !sources[1].SyncEnabled {
		t.Fatalf("unexpected source[1]: %+v", sources[1])
	}
	if want := filepath.Join(personalDir, "projects"); len(sources[1].ClaudeProjectsDirs) != 1 || sources[1].ClaudeProjectsDirs[0] != want {
		t.Fatalf("source[1].ClaudeProjectsDirs=%v want [%q]", sources[1].ClaudeProjectsDirs, want)
	}

	// When [[index.sources]] is empty, all 4 default agents should still be resolved.
	emptyCfg := Default()
	defaults, err := resolveSourcesWith(
		emptyCfg,
		home,
		func(string) string { return "" },
		func() string { return "" },
		func() []string { return nil },
	)
	if err != nil {
		t.Fatalf("resolveSourcesWith(empty): %v", err)
	}
	if len(defaults) != 4 || defaults[0].Agent != vendors.ClaudeCode || defaults[1].Agent != vendors.Codex || defaults[2].Agent != vendors.Cursor || defaults[3].Agent != vendors.Antigravity {
		t.Fatalf("expected 4 default agents when sources empty, got %+v", defaults)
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
paths = ["~/.claude"]
sync = false

[[index.sources]]
agent = "claude"
name = "personal"
path = "~/.claude.personal/projects"

[[index.sources]]
agent = "antigravity"
name = "work"
paths = ["~/.gemini/antigravity", "~/.gemini/antigravity-cli"]
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Index.Sources) != 3 {
		t.Fatalf("expected 3 sources, got %d", len(cfg.Index.Sources))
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
	// Passing .../projects directly (via legacy path shorthand) should keep ProjectsDir intact and derive RootDir as parent.
	if len(resolved[1].ClaudeProjectsDirs) != 1 || filepath.Base(resolved[1].ClaudeProjectsDirs[0]) != "projects" ||
		len(resolved[1].RootDirs) != 1 || filepath.Base(resolved[1].RootDirs[0]) != ".claude.personal" {
		t.Fatalf("unexpected projects path normalization: %+v", resolved[1])
	}
	// Multi-path antigravity source combines both roots under one account.
	agy := resolved[len(resolved)-1]
	if agy.Agent != vendors.Antigravity || agy.Account != "work" || len(agy.AntigravityRoots) != 2 {
		t.Fatalf("expected antigravity source with 2 roots, got %+v", agy)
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

func TestAntigravityWatchDirsExpandOrcaContainer(t *testing.T) {
	container := filepath.Join(t.TempDir(), "orca", "agy-sessions")
	brain := filepath.Join(container, "abc", "brain")
	if err := os.MkdirAll(brain, 0o755); err != nil {
		t.Fatal(err)
	}
	rs := ResolvedSource{Agent: vendors.Antigravity, AntigravityRoots: []string{container}}
	got := map[string]bool{}
	for _, d := range rs.WatchDirs() {
		got[d] = true
	}
	for _, want := range []string{container, filepath.Join(container, "abc"), brain} {
		if !got[want] {
			t.Fatalf("WatchDirs missing %s: %v", want, rs.WatchDirs())
		}
	}
}
