package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/store"
	isync "github.com/danhper/isess/internal/sync"
	"github.com/spf13/cobra"
)

func TestEncryptionCLIEndToEndWorkflow(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	isolateSetupEnv(t, tmp)
	cfgPath := filepath.Join(tmp, "config.toml")
	dbPath := filepath.Join(tmp, "index.db")
	syncDir := filepath.Join(tmp, "sync")

	run := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetIn(strings.NewReader(""))
		full := append([]string{"--config", cfgPath, "--db", dbPath}, args...)
		cmd.SetArgs(full)
		err := cmd.Execute()
		return buf.String(), err
	}

	// 1. Initialize unencrypted sync folder and push 1 session.
	if _, err := run("setup", "--yes", "--skip-skill", "--skip-index", "--skip-service", "--sync-folder", syncDir, "--machine-name", "mach-1"); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).UnixMilli()
	b := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "claude_code:enc-test-1",
		Session: &model.Session{
			ID:           "claude_code:enc-test-1",
			Agent:        "claude_code",
			NativeID:     "enc-test-1",
			MachineID:    cfg.MachineID,
			MachineName:  "mach-1",
			Title:        "Confidential work",
			RepoName:     "danhper/isess",
			StartedAt:    now - 1000,
			UpdatedAt:    now,
			MessageCount: 1,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "super-secret-phrase", Timestamp: now},
		},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatal(err)
	}
	st.Close()

	if _, err := run("sync", "--push-only"); err != nil {
		t.Fatalf("plaintext push: %v", err)
	}

	// 2. Enable encryption with `isess encryption init`.
	out, err := run("encryption", "init")
	if err != nil {
		t.Fatalf("encryption init: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Configured age sync encryption") || !strings.Contains(out, "isess encryption migrate") {
		t.Fatalf("unexpected encryption init output:\n%s", out)
	}

	// 3. `isess encryption pubkey` prints an age1... key.
	pubOut, err := run("encryption", "pubkey")
	if err != nil {
		t.Fatalf("encryption pubkey: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(pubOut), "age1") {
		t.Fatalf("expected age1... pubkey, got %q", pubOut)
	}

	// 4. `isess encryption status` warns about existing plaintext object.
	stOut, err := run("encryption", "status")
	if err != nil {
		t.Fatalf("encryption status: %v", err)
	}
	if !strings.Contains(stOut, "plaintext=1") || !strings.Contains(stOut, "isess encryption migrate") {
		t.Fatalf("expected plaintext warning in encryption status:\n%s", stOut)
	}

	// 5. `isess sync` refuses until migrated.
	if _, err := run("sync"); err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Fatalf("expected sync before migrate to fail with migrate hint, got: %v", err)
	}

	// 6. `isess encryption migrate --dry-run` followed by real migrate.
	dryOut, err := run("encryption", "migrate", "--dry-run")
	if err != nil || !strings.Contains(dryOut, "[dry-run] Would migrate 1") {
		t.Fatalf("dry-run migrate failed: err=%v out=%s", err, dryOut)
	}
	migOut, err := run("encryption", "migrate")
	if err != nil || !strings.Contains(migOut, "Migrated 1 plaintext object(s)") {
		t.Fatalf("migrate failed: err=%v out=%s", err, migOut)
	}

	// 7. `isess status` shows [encrypted: age] and `isess encryption status --json` reports clean state.
	statusOut, err := run("status")
	if err != nil || !strings.Contains(statusOut, "[encrypted: age]") {
		t.Fatalf("expected [encrypted: age] in status:\n%s (err=%v)", statusOut, err)
	}
	encJSON, err := run("encryption", "status", "--json")
	if err != nil {
		t.Fatalf("encryption status --json: %v", err)
	}
	var parsed encryptionStatusPayload
	if err := json.Unmarshal([]byte(encJSON), &parsed); err != nil {
		t.Fatalf("unmarshal encryption status json: %v\n%s", err, encJSON)
	}
	if !parsed.KeyOK || parsed.RemoteFormat != "age" || parsed.RemoteEncryptedObjs != 1 || parsed.RemotePlaintextObjs != 0 {
		t.Fatalf("unexpected encryption status payload: %+v", parsed)
	}

	// 8. Key rotation via `isess encryption init` (new key) + `isess encryption reencrypt --old-identity-file`.
	oldKeyPath := filepath.Join(tmp, "age.key")
	newKeyPath := filepath.Join(tmp, "age-v2.key")
	if _, err := run("encryption", "init", "--identity-file", newKeyPath, "--generate"); err != nil {
		t.Fatalf("encryption init v2: %v", err)
	}
	rotOut, err := run("encryption", "reencrypt", "--old-identity-file", oldKeyPath)
	if err != nil || !strings.Contains(rotOut, "Re-encrypted 1 object(s)") {
		t.Fatalf("reencrypt failed: err=%v out=%s", err, rotOut)
	}

	// 9. Verify identity_command works end-to-end with `isess encryption init --identity-command` and `isess sync`.
	cmdScript := filepath.Join(tmp, "print-key.sh")
	keyBytes, err := os.ReadFile(newKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cmdScript, []byte("#!/bin/sh\ncat '"+newKeyPath+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = keyBytes
	if out, err := run("encryption", "init", "--identity-command", cmdScript); err != nil {
		t.Fatalf("encryption init --identity-command: %v\n%s", err, out)
	}
	if out, err := run("sync"); err != nil {
		t.Fatalf("sync with identity_command: %v\n%s", err, out)
	}

	// 10. `isess encryption export` works from identity_command (keychain) and pipes cleanly into --import-stdin.
	exported, err := run("encryption", "export")
	if err != nil {
		t.Fatalf("encryption export: %v", err)
	}
	if !strings.Contains(exported, "AGE-SECRET-KEY-1") {
		t.Fatalf("expected AGE-SECRET-KEY-1 in exported output, got %q", exported)
	}

	// Export to file (-o) enforces 0600, blocks overwrite without --force, and blocks writing inside sync folder.
	if _, err := run("encryption", "export", "-o", filepath.Join(syncDir, "leaked.key")); err == nil || !strings.Contains(err.Error(), "must not be inside") {
		t.Fatalf("expected export inside sync folder to fail, got: %v", err)
	}
	exportFile := filepath.Join(tmp, "exported.key")
	if out, err := run("encryption", "export", "-o", exportFile); err != nil || !strings.Contains(out, "0600") {
		t.Fatalf("export -o failed: err=%v out=%s", err, out)
	}
	if info, err := os.Stat(exportFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 exported file, got err=%v perm=%v", err, info.Mode().Perm())
	}
	if _, err := run("encryption", "export", "-o", exportFile); err == nil {
		t.Fatalf("expected overwrite without --force to fail")
	}
	if _, err := run("encryption", "export", "-o", exportFile, "--force"); err != nil {
		t.Fatalf("export -o --force failed: %v", err)
	}

	// Pipe exported key into a second machine's `isess encryption init --import-stdin` and verify identical pubkey.
	cfgPath2 := filepath.Join(tmp, "config-machine2.toml")
	importedKeyPath := filepath.Join(tmp, "imported.key")
	cmdImport := NewRootCmd()
	var importOut bytes.Buffer
	cmdImport.SetOut(&importOut)
	cmdImport.SetErr(&importOut)
	cmdImport.SetIn(strings.NewReader(exported))
	cmdImport.SetArgs([]string{"--config", cfgPath2, "encryption", "init", "--identity-file", importedKeyPath, "--import-stdin"})
	if err := cmdImport.Execute(); err != nil {
		t.Fatalf("import-stdin from export failed: %v\n%s", err, importOut.String())
	}

	pub1, err := run("encryption", "pubkey")
	if err != nil {
		t.Fatal(err)
	}
	cmdPub2 := NewRootCmd()
	var pub2Out bytes.Buffer
	cmdPub2.SetOut(&pub2Out)
	cmdPub2.SetErr(&pub2Out)
	cmdPub2.SetArgs([]string{"--config", cfgPath2, "encryption", "pubkey"})
	if err := cmdPub2.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(pub1) != strings.TrimSpace(pub2Out.String()) {
		t.Fatalf("exported->imported pubkey mismatch: %q vs %q", pub1, pub2Out.String())
	}
}

func TestSetupWizardWithEncryption(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")

	syncDir := filepath.Join(home, "dropbox-sync")
	if err := os.MkdirAll(syncDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, "config.toml")
	dbPath := filepath.Join(home, "index.db")

	answers := strings.Join([]string{
		"enc-laptop", // 1. Machine name
		syncDir,      // 2. Sync folder
		"y",          // 2b. Encrypt synced sessions with age? -> y
		"",           //     Key file path (default ~/config.toml's dir/age.key -> generates new key)
		"n",          // 3. Add an agent source directory? -> n
		"n",          // 4. Install skill? -> n
		"y",          // 5. Index now? -> y
		"y",          // 6. Sync now? -> y
		"n",          // 7. Install background service? -> n
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(answers))

	deps := setupDeps{
		homeDir:      home,
		getenv:       func(string) string { return "" },
		goos:         "linux",
		skipTTYCheck: true,
	}
	flags := &appFlags{configPath: cfgPath, dbPath: dbPath}
	if err := runSetup(context.Background(), cmd, flags, &setupOptions{}, deps); err != nil {
		t.Fatalf("runSetup(encrypted): %v\n%s", err, out.String())
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Sync.Encryption.Enabled() || cfg.Sync.Encryption.Method != "age" {
		t.Fatalf("expected encryption enabled in saved config, got %+v", cfg.Sync.Encryption)
	}
	if _, err := os.Stat(cfg.Sync.Encryption.IdentityFile); err != nil {
		t.Fatalf("expected generated age key at %s: %v", cfg.Sync.Encryption.IdentityFile, err)
	}

	// Second machine joining an already-encrypted sync folder auto-detects age encryption!
	raw, err := isync.NewFolderStore(syncDir)
	if err != nil {
		t.Fatal(err)
	}
	ks, err := isync.LoadKeySet(context.Background(), cfg.Sync.Encryption)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := isync.Migrate(context.Background(), raw, ks, isync.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}

	cfgPath2 := filepath.Join(home, "config2.toml")
	dbPath2 := filepath.Join(home, "index2.db")
	answers2 := strings.Join([]string{
		"enc-desktop",                    // 1. Machine name
		syncDir,                          // 2. Sync folder (auto-detects age!)
		cfg.Sync.Encryption.IdentityFile, // 2b. Existing key path (no yes/no prompt since remote requires age)
		"n",                              // 3. Add an agent source directory? -> n
		"n",                              // 4. Install skill? -> n
		"n",                              // 5. Index now? -> n
		"n",                              // 6. Install background service? -> n
	}, "\n") + "\n"

	var out2 bytes.Buffer
	cmd2 := &cobra.Command{}
	cmd2.SetOut(&out2)
	cmd2.SetIn(strings.NewReader(answers2))
	if err := runSetup(context.Background(), cmd2, &appFlags{configPath: cfgPath2, dbPath: dbPath2}, &setupOptions{}, deps); err != nil {
		t.Fatalf("runSetup(join encrypted): %v\n%s", err, out2.String())
	}
	if !strings.Contains(out2.String(), "Remote sync folder requires age encryption") {
		t.Fatalf("expected auto-detection message for encrypted sync folder:\n%s", out2.String())
	}
	cfg2, err := config.Load(cfgPath2)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Sync.Encryption.Method != "age" || cfg2.Sync.Encryption.IdentityFile != cfg.Sync.Encryption.IdentityFile {
		t.Fatalf("unexpected second machine encryption config: %+v", cfg2.Sync.Encryption)
	}
}

func TestEncryptionCLIRefusesUnverifiedRecipientsByDefault(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	isolateSetupEnv(t, tmp)
	cfgPath := filepath.Join(tmp, "config.toml")
	dbPath := filepath.Join(tmp, "index.db")
	syncDir := filepath.Join(tmp, "sync")

	run := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetIn(strings.NewReader(""))
		full := append([]string{"--config", cfgPath, "--db", dbPath}, args...)
		cmd.SetArgs(full)
		err := cmd.Execute()
		return buf.String(), err
	}

	if _, err := run("setup", "--yes", "--skip-skill", "--skip-index", "--skip-service", "--sync-folder", syncDir, "--machine-name", "mach-1"); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC).UnixMilli()
	b := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "claude_code:guard-1",
		Session: &model.Session{
			ID:           "claude_code:guard-1",
			Agent:        "claude_code",
			NativeID:     "guard-1",
			MachineID:    cfg.MachineID,
			MachineName:  "mach-1",
			Title:        "Do not lock out",
			StartedAt:    now - 1000,
			UpdatedAt:    now,
			MessageCount: 1,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "keep me readable", Timestamp: now},
		},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatal(err)
	}
	st.Close()

	if _, err := run("sync", "--push-only"); err != nil {
		t.Fatalf("plaintext push: %v", err)
	}

	// Configure encryption with a recipient that does NOT match the local key.
	otherID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run("encryption", "init", "--recipient", otherID.Recipient().String()); err != nil {
		t.Fatalf("encryption init: %v", err)
	}

	// `isess encryption migrate` must refuse by default and preserve plaintext.
	if _, err := run("encryption", "migrate"); err == nil || !strings.Contains(err.Error(), "allow-unverified-recipients") {
		t.Fatalf("expected migrate to refuse unverified recipients, got: %v", err)
	}
	raw, err := isync.NewFolderStore(syncDir)
	if err != nil {
		t.Fatal(err)
	}
	insp, err := isync.InspectStore(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(insp.PlaintextKeys) != 1 || len(insp.EncryptedKeys) != 0 {
		t.Fatalf("expected plaintext preserved after refused migrate, got %+v", insp)
	}

	// Re-init without explicit --recipient (derives local pubkey), migrate cleanly.
	if _, err := run("encryption", "init"); err != nil {
		t.Fatalf("encryption init self: %v", err)
	}
	if _, err := run("encryption", "migrate"); err != nil {
		t.Fatalf("migrate with self recipient: %v", err)
	}

	// Switch to wrong recipient list again -> `isess encryption reencrypt` must refuse by default.
	if _, err := run("encryption", "init", "--recipient", otherID.Recipient().String()); err != nil {
		t.Fatalf("encryption init wrong recipient: %v", err)
	}
	if _, err := run("encryption", "reencrypt"); err == nil || !strings.Contains(err.Error(), "allow-unverified-recipients") {
		t.Fatalf("expected reencrypt to refuse unverified recipients, got: %v", err)
	}

	// Explicit --allow-unverified-recipients overrides the safety guard.
	if out, err := run("encryption", "reencrypt", "--allow-unverified-recipients"); err != nil || !strings.Contains(out, "Re-encrypted 1 object(s)") {
		t.Fatalf("expected reencrypt --allow-unverified-recipients to succeed, err=%v out=%s", err, out)
	}
}
