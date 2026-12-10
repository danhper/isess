package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandPathWithEnv(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "alice")
	envMap := map[string]string{
		"XDG_CONFIG_HOME": "/custom/xdg/config",
		"XDG_DATA_HOME":   "~/custom-data",
	}
	getenv := func(k string) string { return envMap[k] }
	noEnv := func(string) string { return "" }

	tests := []struct {
		name   string
		input  string
		getenv func(string) string
		want   string
	}{
		{name: "empty", input: "", getenv: noEnv, want: ""},
		{name: "tilde only", input: "~", getenv: noEnv, want: home},
		{name: "tilde slash", input: "~/.claude/projects", getenv: noEnv, want: filepath.Join(home, ".claude", "projects")},
		{name: "tilde backslash", input: `~\.claude`, getenv: noEnv, want: filepath.Join(home, ".claude")},
		{name: "other user tilde unchanged", input: "~bob/.claude", getenv: noEnv, want: "~bob/.claude"},
		{name: "HOME only", input: "$HOME", getenv: noEnv, want: home},
		{name: "HOME subpath", input: "$HOME/.claude", getenv: noEnv, want: filepath.Join(home, ".claude")},
		{name: "braced HOME only", input: "${HOME}", getenv: noEnv, want: home},
		{name: "braced HOME subpath", input: "${HOME}/.config/isess/age.key", getenv: noEnv, want: filepath.Join(home, ".config", "isess", "age.key")},
		{name: "HOME prefix var unchanged", input: "$HOME_DIR/foo", getenv: noEnv, want: "$HOME_DIR/foo"},
		{name: "HOME digit var unchanged", input: "$HOME2/foo", getenv: noEnv, want: "$HOME2/foo"},
		{name: "unknown var unchanged", input: "/tmp/$OTHER/dir", getenv: noEnv, want: "/tmp/$OTHER/dir"},
		{name: "unknown braced var unchanged", input: "/tmp/${OTHER}/dir", getenv: noEnv, want: "/tmp/${OTHER}/dir"},
		{name: "HOME plus unknown var preserves unknown", input: "$HOME/work/$TEAM", getenv: noEnv, want: filepath.Join(home, "work", "$TEAM")},
		{name: "XDG_CONFIG_HOME fallback", input: "$XDG_CONFIG_HOME/isess/age.key", getenv: noEnv, want: filepath.Join(home, ".config", "isess", "age.key")},
		{name: "XDG_CONFIG_HOME from env", input: "${XDG_CONFIG_HOME}/isess/age.key", getenv: getenv, want: filepath.Join("/custom/xdg/config", "isess", "age.key")},
		{name: "XDG_DATA_HOME fallback", input: "$XDG_DATA_HOME/isess/index.db", getenv: noEnv, want: filepath.Join(home, ".local", "share", "isess", "index.db")},
		{name: "XDG_DATA_HOME from env with tilde", input: "$XDG_DATA_HOME/isess/index.db", getenv: getenv, want: filepath.Join(home, "custom-data", "isess", "index.db")},
		{name: "relative path unchanged", input: "secret-repo", getenv: noEnv, want: "secret-repo"},
		{name: "absolute path unchanged", input: "/var/data/isess", getenv: noEnv, want: "/var/data/isess"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := expandPathWithEnv(tc.input, home, tc.getenv); got != tc.want {
				t.Fatalf("expandPathWithEnv(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestContractHomeWith(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "alice")

	tests := []struct {
		name  string
		input string
		home  string
		want  string
	}{
		{name: "empty", input: "", home: home, want: ""},
		{name: "exact home", input: home, home: home, want: "~"},
		{name: "subpath", input: filepath.Join(home, ".claude"), home: home, want: "~/.claude"},
		{name: "nested subpath", input: filepath.Join(home, "Dropbox", "misc", "isess"), home: home, want: "~/Dropbox/misc/isess"},
		{name: "sibling prefix unchanged", input: filepath.Join(string(filepath.Separator), "home", "alice2", ".claude"), home: home, want: filepath.Join(string(filepath.Separator), "home", "alice2", ".claude")},
		{name: "outside home unchanged", input: "/Volumes/Drive/isess", home: home, want: "/Volumes/Drive/isess"},
		{name: "relative substring unchanged", input: "secret-repo", home: home, want: "secret-repo"},
		{name: "already tilde", input: "~/.claude", home: home, want: "~/.claude"},
		{name: "dollar HOME contracted to tilde", input: "$HOME/.claude", home: home, want: "~/.claude"},
		{name: "root home not contracted", input: "/etc/isess", home: string(filepath.Separator), want: "/etc/isess"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ContractHomeWith(tc.input, tc.home); got != tc.want {
				t.Fatalf("ContractHomeWith(%q, %q) = %q, want %q", tc.input, tc.home, got, tc.want)
			}
		})
	}
}

func TestSaveContractsHomePathsAndOmitsDefaultDBPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ISESS_CONFIG", "")
	t.Setenv("ISESS_DATA_DIR", "")

	cfgPath := filepath.Join(home, ".config", "isess", "config.toml")
	cfg := Default()
	cfg.MachineID = "machine-1"
	cfg.MachineName = "laptop"
	// DBPath is unchanged from DefaultDBPath().
	cfg.Index.ExcludePaths = []string{
		filepath.Join(home, "private", "repos"),
		"secret-substring",
	}
	cfg.Index.Sources = []SourceConfig{
		{
			Agent: "claude",
			Name:  "work",
			Paths: []string{filepath.Join(home, ".claude"), "/opt/shared/claude"},
		},
	}
	cfg.Sync.Backend = "folder"
	cfg.Sync.FolderPath = filepath.Join(home, "Dropbox", "isess")
	cfg.Sync.Encryption = EncryptionConfig{
		Method:         "age",
		IdentityFile:   filepath.Join(home, ".config", "isess", "age.key"),
		RecipientsFile: filepath.Join(home, ".config", "isess", "recipients.txt"),
	}

	origSourcePath := cfg.Index.Sources[0].Paths[0]
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Save must not mutate caller slices.
	if cfg.Index.Sources[0].Paths[0] != origSourcePath {
		t.Fatalf("Save mutated caller source path: got %q, want %q", cfg.Index.Sources[0].Paths[0], origSourcePath)
	}

	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	raw := string(rawBytes)

	if strings.Contains(raw, home) {
		t.Fatalf("saved config.toml should not contain full home path %q:\n%s", home, raw)
	}
	if strings.Contains(raw, "db_path") {
		t.Fatalf("saved config.toml should omit default db_path:\n%s", raw)
	}
	for _, want := range []string{
		"~/Dropbox/isess",
		"~/.config/isess/age.key",
		"~/.config/isess/recipients.txt",
		"~/.claude",
		"/opt/shared/claude",
		"~/private/repos",
		"secret-substring",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("saved config.toml missing %q:\n%s", want, raw)
		}
	}

	// Reload expands all contracted paths and restores DefaultDBPath().
	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.DBPath != DefaultDBPath() {
		t.Fatalf("loaded.DBPath = %q, want %q", loaded.DBPath, DefaultDBPath())
	}
	if loaded.Sync.FolderPath != filepath.Join(home, "Dropbox", "isess") {
		t.Fatalf("loaded.Sync.FolderPath = %q", loaded.Sync.FolderPath)
	}
	if loaded.Sync.Encryption.IdentityFile != filepath.Join(home, ".config", "isess", "age.key") {
		t.Fatalf("loaded.Sync.Encryption.IdentityFile = %q", loaded.Sync.Encryption.IdentityFile)
	}
	if loaded.Sync.Encryption.RecipientsFile != filepath.Join(home, ".config", "isess", "recipients.txt") {
		t.Fatalf("loaded.Sync.Encryption.RecipientsFile = %q", loaded.Sync.Encryption.RecipientsFile)
	}
	if len(loaded.Index.Sources) != 1 || loaded.Index.Sources[0].Paths[0] != filepath.Join(home, ".claude") || loaded.Index.Sources[0].Paths[1] != "/opt/shared/claude" {
		t.Fatalf("unexpected loaded sources: %+v", loaded.Index.Sources)
	}
	if len(loaded.Index.ExcludePaths) != 2 || loaded.Index.ExcludePaths[0] != filepath.Join(home, "private", "repos") || loaded.Index.ExcludePaths[1] != "secret-substring" {
		t.Fatalf("unexpected loaded exclude_paths: %+v", loaded.Index.ExcludePaths)
	}
}

func TestSaveWritesCustomDBPathContracted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ISESS_DATA_DIR", "")

	cfgPath := filepath.Join(home, ".config", "isess", "config.toml")
	cfg := Default()
	cfg.DBPath = filepath.Join(home, "custom", "my.db")
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(rawBytes)
	if strings.Contains(raw, home) {
		t.Fatalf("expected contracted db_path, got:\n%s", raw)
	}
	if !strings.Contains(raw, "~/custom/my.db") {
		t.Fatalf("expected ~/custom/my.db in config.toml:\n%s", raw)
	}

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.DBPath != filepath.Join(home, "custom", "my.db") {
		t.Fatalf("loaded.DBPath = %q, want %q", loaded.DBPath, filepath.Join(home, "custom", "my.db"))
	}
}

func TestLoadExpandsDollarHomeAndXDGVars(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ISESS_CONFIG", "")
	t.Setenv("ISESS_DATA_DIR", "")

	cfgPath := filepath.Join(home, ".config", "isess", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	tomlContent := `
machine_id = "m-1"
machine_name = "devbox"
db_path = "$XDG_DATA_HOME/isess/custom.db"

[index]
exclude_paths = ["$HOME/secret", "${HOME}/also-secret", "plain-substr"]

[[index.sources]]
agent = "claude"
name = "work"
paths = ["$HOME/.claude", "${HOME}/.claude.alt"]

[sync]
backend = "folder"
folder_path = "${HOME}/Syncthing/isess"

[sync.encryption]
method = "age"
identity_file = "$XDG_CONFIG_HOME/isess/age.key"
recipients_file = "$HOME/.config/isess/recipients.txt"
`
	if err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load("~/.config/isess/config.toml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(home, ".local", "share", "isess", "custom.db"); cfg.DBPath != want {
		t.Fatalf("DBPath = %q, want %q", cfg.DBPath, want)
	}
	if want := filepath.Join(home, "Syncthing", "isess"); cfg.Sync.FolderPath != want {
		t.Fatalf("Sync.FolderPath = %q, want %q", cfg.Sync.FolderPath, want)
	}
	if want := filepath.Join(home, ".config", "isess", "age.key"); cfg.Sync.Encryption.IdentityFile != want {
		t.Fatalf("IdentityFile = %q, want %q", cfg.Sync.Encryption.IdentityFile, want)
	}
	if want := filepath.Join(home, ".config", "isess", "recipients.txt"); cfg.Sync.Encryption.RecipientsFile != want {
		t.Fatalf("RecipientsFile = %q, want %q", cfg.Sync.Encryption.RecipientsFile, want)
	}
	if got := cfg.Index.Sources[0].Paths; len(got) != 2 || got[0] != filepath.Join(home, ".claude") || got[1] != filepath.Join(home, ".claude.alt") {
		t.Fatalf("Sources[0].Paths = %v", got)
	}
	if got := cfg.Index.ExcludePaths; len(got) != 3 || got[0] != filepath.Join(home, "secret") || got[1] != filepath.Join(home, "also-secret") || got[2] != "plain-substr" {
		t.Fatalf("ExcludePaths = %v", got)
	}

	// Re-saving contracts everything to ~/... with no full home path leaked.
	if err := Save("$HOME/.config/isess/config.toml", cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	resaved, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(resaved), home) {
		t.Fatalf("re-saved config.toml leaked full home path %q:\n%s", home, string(resaved))
	}
}
