package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptionConfigValidationAndSaveLoad(t *testing.T) {
	tmp := t.TempDir()
	syncDir := filepath.Join(tmp, "dropbox-sync")
	if err := os.MkdirAll(syncDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Valid config saves and loads cleanly.
	cfgPath := filepath.Join(tmp, "config.toml")
	cfg := Default()
	cfg.DBPath = filepath.Join(tmp, "index.db")
	cfg.Sync.Backend = "folder"
	cfg.Sync.FolderPath = syncDir
	cfg.Sync.Encryption = EncryptionConfig{
		Method:       "age",
		IdentityFile: filepath.Join(tmp, "age.key"),
		Recipients:   []string{"  age1example  "},
	}
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save valid config: %v", err)
	}
	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load valid config: %v", err)
	}
	if !loaded.Sync.Encryption.Enabled() || loaded.Sync.Encryption.Method != "age" {
		t.Fatalf("expected enabled age encryption, got %+v", loaded.Sync.Encryption)
	}
	if len(loaded.Sync.Encryption.Recipients) != 1 || loaded.Sync.Encryption.Recipients[0] != "age1example" {
		t.Fatalf("expected trimmed recipient, got %+v", loaded.Sync.Encryption.Recipients)
	}

	// Unsupported method is rejected.
	badMethod := cfg
	badMethod.Sync.Encryption.Method = "gpg"
	if err := Save(filepath.Join(tmp, "bad-method.toml"), badMethod); err == nil || !strings.Contains(err.Error(), "unsupported method") {
		t.Fatalf("expected unsupported method error, got: %v", err)
	}

	// identity_file inside sync.folder_path is rejected.
	badPath := cfg
	badPath.Sync.Encryption.IdentityFile = filepath.Join(syncDir, "keys", "age.key")
	if err := Save(filepath.Join(tmp, "bad-path.toml"), badPath); err == nil || !strings.Contains(err.Error(), "must not be inside") {
		t.Fatalf("expected key-inside-sync-folder error, got: %v", err)
	}
}
