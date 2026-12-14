package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfigPath(t *testing.T) {
	t.Run("defaults to ~/.config/isess/config.toml", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("ISESS_CONFIG", "")

		wantCfg := filepath.Join(home, ".config", "isess", "config.toml")
		if got := DefaultConfigPath(); got != wantCfg {
			t.Fatalf("DefaultConfigPath() = %q, want %q", got, wantCfg)
		}
	})

	t.Run("respects XDG_CONFIG_HOME", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("ISESS_CONFIG", "")

		wantCfg := filepath.Join(xdg, "isess", "config.toml")
		if got := DefaultConfigPath(); got != wantCfg {
			t.Fatalf("DefaultConfigPath() = %q, want %q", got, wantCfg)
		}
	})

	t.Run("ISESS_CONFIG overrides default path", func(t *testing.T) {
		xdg := t.TempDir()
		custom := filepath.Join(t.TempDir(), "custom.toml")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("ISESS_CONFIG", custom)

		if got := DefaultConfigPath(); got != custom {
			t.Fatalf("DefaultConfigPath() = %q, want %q", got, custom)
		}
	})
}

func TestDefaultDataDir(t *testing.T) {
	t.Run("defaults to ~/.local/share/isess", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("ISESS_DATA_DIR", "")

		wantDir := filepath.Join(home, ".local", "share", "isess")
		if got := DefaultDataDir(); got != wantDir {
			t.Fatalf("DefaultDataDir() = %q, want %q", got, wantDir)
		}
		wantDB := filepath.Join(wantDir, "index.db")
		if got := DefaultDBPath(); got != wantDB {
			t.Fatalf("DefaultDBPath() = %q, want %q", got, wantDB)
		}
	})

	t.Run("respects XDG_DATA_HOME", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_DATA_HOME", xdg)
		t.Setenv("ISESS_DATA_DIR", "")

		wantDir := filepath.Join(xdg, "isess")
		if got := DefaultDataDir(); got != wantDir {
			t.Fatalf("DefaultDataDir() = %q, want %q", got, wantDir)
		}
	})

	t.Run("ISESS_DATA_DIR overrides default path", func(t *testing.T) {
		xdg := t.TempDir()
		custom := filepath.Join(t.TempDir(), "custom-data")
		t.Setenv("XDG_DATA_HOME", xdg)
		t.Setenv("ISESS_DATA_DIR", custom)

		if got := DefaultDataDir(); got != custom {
			t.Fatalf("DefaultDataDir() = %q, want %q", got, custom)
		}
	})
}

func TestLoadByteCaps(t *testing.T) {
	for _, tc := range []struct {
		toml             string
		wantMsg, wantOut int
	}{
		{"", 64 * 1024, DefaultMaxToolOutputBytes},
		{"max_message_bytes = 0\nmax_tool_output_bytes = 0", 64 * 1024, DefaultMaxToolOutputBytes},
		{"max_message_bytes = -1\nmax_tool_output_bytes = -1", -1, -1},
		{"max_message_bytes = -5\nmax_tool_output_bytes = 100", -1, 100},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("[index]\n"+tc.toml+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load(%q): %v", tc.toml, err)
		}
		if cfg.Index.MaxMessageBytes != tc.wantMsg || cfg.Index.MaxToolOutputBytes != tc.wantOut {
			t.Errorf("Load(%q): max_message_bytes=%d max_tool_output_bytes=%d, want %d and %d",
				tc.toml, cfg.Index.MaxMessageBytes, cfg.Index.MaxToolOutputBytes, tc.wantMsg, tc.wantOut)
		}
	}
}

func TestLoadMaxAgeDays(t *testing.T) {
	if got := Default().Index.MaxAgeDays; got != DefaultMaxAgeDays {
		t.Fatalf("Default().Index.MaxAgeDays = %d, want %d", got, DefaultMaxAgeDays)
	}

	now := time.Date(2026, 12, 12, 15, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		toml      string
		wantDays  int
		wantSince time.Time
	}{
		{"", DefaultMaxAgeDays, now.AddDate(0, 0, -DefaultMaxAgeDays)},
		{"max_age_days = 0", DefaultMaxAgeDays, now.AddDate(0, 0, -DefaultMaxAgeDays)},
		{"max_age_days = 30", 30, now.AddDate(0, 0, -30)},
		{"max_age_days = -1", -1, time.Time{}},
		{"max_age_days = -10", -1, time.Time{}},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("[index]\n"+tc.toml+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load(%q): %v", tc.toml, err)
		}
		if cfg.Index.MaxAgeDays != tc.wantDays {
			t.Errorf("Load(%q): max_age_days=%d, want %d", tc.toml, cfg.Index.MaxAgeDays, tc.wantDays)
		}
		if got := cfg.Index.Since(now); !got.Equal(tc.wantSince) {
			t.Errorf("Load(%q): Index.Since()=%v, want %v", tc.toml, got, tc.wantSince)
		}

		// Save + Load round-trip preserves normalized max_age_days.
		savedPath := filepath.Join(t.TempDir(), "saved.toml")
		if err := Save(savedPath, cfg); err != nil {
			t.Fatalf("Save(%q): %v", tc.toml, err)
		}
		reloaded, err := Load(savedPath)
		if err != nil {
			t.Fatalf("reload(%q): %v", tc.toml, err)
		}
		if reloaded.Index.MaxAgeDays != tc.wantDays {
			t.Errorf("Save/Load(%q): max_age_days=%d, want %d", tc.toml, reloaded.Index.MaxAgeDays, tc.wantDays)
		}
	}

	// Zero-value IndexConfig falls back to DefaultMaxAgeDays.
	if got, want := (IndexConfig{}).Since(now), now.AddDate(0, 0, -DefaultMaxAgeDays); !got.Equal(want) {
		t.Errorf("zero IndexConfig.Since()=%v, want %v", got, want)
	}
}

func TestLoadExcludeMatching(t *testing.T) {
	load := func(t *testing.T, body string) (Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("[index]\n"+body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}

	cfg, err := load(t, `exclude_matching = ['^/tmp/agent-run-\d+', 'scratch']`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	res, err := cfg.Index.ExcludeMatchers()
	if err != nil || len(res) != 2 {
		t.Fatalf("ExcludeMatchers() = %v, %v", res, err)
	}
	if !res[0].MatchString("/tmp/agent-run-42/repo") || res[0].MatchString("/home/agent-run-42") {
		t.Fatalf("pattern %q matched unexpectedly", res[0])
	}

	// Save + Load round-trip keeps the patterns verbatim.
	savedPath := filepath.Join(t.TempDir(), "saved.toml")
	if err := Save(savedPath, cfg); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Index.ExcludeMatching; len(got) != 2 || got[0] != `^/tmp/agent-run-\d+` || got[1] != "scratch" {
		t.Fatalf("round-trip exclude_matching = %q", got)
	}

	for _, bad := range []string{`exclude_matching = ['(unclosed']`, `exclude_matching = ['']`, `exclude_matching = ['  ']`} {
		if _, err := load(t, bad); err == nil || !strings.Contains(err.Error(), "index.exclude_matching[0]") {
			t.Errorf("Load(%s) error = %v, want index.exclude_matching[0] error", bad, err)
		}
	}
}
