package config

import (
	"path/filepath"
	"testing"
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
		wantKey := filepath.Join(home, ".config", "isess", "age.key")
		if got := DefaultAgeKeyPath(); got != wantKey {
			t.Fatalf("DefaultAgeKeyPath() = %q, want %q", got, wantKey)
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
