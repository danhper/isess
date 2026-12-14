package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadIncludeMergesAndOverrides(t *testing.T) {
	dir := t.TempDir()
	shared := filepath.Join(dir, "shared", "isess.toml")
	writeFile(t, shared, `include = ["base.toml"]

[index]
index_tool_input = true
max_age_days = 30
exclude_matching = ['(^|/)agent-run-']

[[index.sources]]
agent = "claude"
paths = ["/shared/claude"]

[daemon]
sync_interval_sec = 60
`)
	// Nested include, relative to shared/isess.toml.
	writeFile(t, filepath.Join(dir, "shared", "base.toml"), `[index]
index_thinking = true
max_age_days = 7
`)
	local := filepath.Join(dir, "config.toml")
	writeFile(t, local, `include = ["shared/isess.toml"]
machine_id = "m-local"
machine_name = "local"

[index]
max_age_days = 90

[[index.sources]]
agent = "codex"
paths = ["/local/codex"]
`)

	cfg, err := Load(local)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MachineID != "m-local" || cfg.MachineName != "local" {
		t.Fatalf("machine = %q/%q", cfg.MachineID, cfg.MachineName)
	}
	if !cfg.Index.IndexThinking || !cfg.Index.IndexToolInput {
		t.Fatalf("expected values from nested and direct includes, got %+v", cfg.Index)
	}
	if cfg.Index.MaxAgeDays != 90 {
		t.Fatalf("local max_age_days should win, got %d", cfg.Index.MaxAgeDays)
	}
	if len(cfg.Index.ExcludeMatching) != 1 || cfg.Index.ExcludeMatching[0] != `(^|/)agent-run-` {
		t.Fatalf("exclude_matching = %q", cfg.Index.ExcludeMatching)
	}
	// Arrays (including arrays of tables) are replaced, not appended.
	if len(cfg.Index.Sources) != 1 || cfg.Index.Sources[0].Agent != "codex" {
		t.Fatalf("sources = %+v", cfg.Index.Sources)
	}
	if cfg.Daemon.SyncIntervalSec != 60 || cfg.Daemon.DebounceSeconds != 5 {
		t.Fatalf("daemon = %+v (want included interval and default debounce)", cfg.Daemon)
	}
	want := []string{filepath.Join(dir, "shared", "base.toml"), shared}
	if !reflect.DeepEqual(cfg.IncludedFiles(), want) {
		t.Fatalf("IncludedFiles() = %v, want %v", cfg.IncludedFiles(), want)
	}
	if !reflect.DeepEqual(cfg.Include, []string{"shared/isess.toml"}) {
		t.Fatalf("Include = %v", cfg.Include)
	}
}

func TestLoadIncludeErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"missing": {
			files: map[string]string{"config.toml": `include = ["nope.toml"]`},
			want:  "reading included config",
		},
		"cycle": {
			files: map[string]string{
				"config.toml": `include = ["a.toml"]`,
				"a.toml":      `include = ["config.toml"]`,
			},
			want: "include cycle",
		},
		"not an array": {
			files: map[string]string{"config.toml": `include = "a.toml"`},
			want:  "config.Config.Include",
		},
		"invalid merged value": {
			files: map[string]string{
				"config.toml": `include = ["a.toml"]`,
				"a.toml":      "[index]\nexclude_matching = ['(']\n",
			},
			want: "index.exclude_matching[0]",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for f, body := range tc.files {
				writeFile(t, filepath.Join(dir, f), body)
			}
			_, err := Load(filepath.Join(dir, "config.toml"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestSaveWithIncludeWritesOnlyLocalDifferences(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "shared.toml"), `[index]
index_tool_input = true
exclude_matching = ['(^|/)agent-run-']

[sync]
backend = "folder"
folder_path = "/sync/isess"
`)
	local := filepath.Join(dir, "config.toml")
	writeFile(t, local, `include = ["shared.toml"]
machine_id = "m-local"
machine_name = "local"
`)
	cfg, err := Load(local)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Index.IndexThinking = true // a local change, as `isess setup` would make
	if err := Save(local, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	raw, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	var written map[string]any
	if err := toml.Unmarshal(raw, &written); err != nil {
		t.Fatalf("saved file does not parse: %v\n%s", err, raw)
	}
	want := map[string]any{
		"include":      []any{"shared.toml"},
		"machine_id":   "m-local",
		"machine_name": "local",
		"index":        map[string]any{"index_thinking": true},
	}
	if !reflect.DeepEqual(written, want) {
		t.Fatalf("saved file =\n%s\nwant only include, machine identity and index_thinking", raw)
	}

	reloaded, err := Load(local)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Index.IndexThinking || !reloaded.Index.IndexToolInput || reloaded.Sync.FolderPath != "/sync/isess" {
		t.Fatalf("reloaded config lost values: %+v", reloaded)
	}
}
