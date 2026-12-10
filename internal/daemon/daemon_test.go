package daemon_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/internal/daemon"
	"github.com/danhper/indexed-sessions/internal/store"
	"github.com/danhper/indexed-sessions/internal/sync/agecrypt"
	"github.com/danhper/indexed-sessions/internal/sync/folder"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeMinimalClaudeTranscript(t *testing.T, claudeRoot, sessionID, prompt string) {
	t.Helper()
	projDir := filepath.Join(claudeRoot, "projects", "-tmp-repo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(projDir, sessionID+".jsonl")
	content := `{"type":"user","uuid":"u1","sessionId":"` + sessionID + `","cwd":"/tmp/repo","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"` + prompt + `"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"` + sessionID + `","cwd":"/tmp/repo","timestamp":"2026-12-08T10:00:05Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"done"}]}}` + "\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestDaemonContinuesLocalIndexingWhenSyncKeysFailAndRecovers(t *testing.T) {
	tmp := t.TempDir()
	claudeRoot := filepath.Join(tmp, "claude")
	syncDir := filepath.Join(tmp, "sync")
	if err := os.MkdirAll(syncDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMinimalClaudeTranscript(t, claudeRoot, "11111111-1111-1111-1111-111111111111", "indexed while keychain locked")

	// Simulate an OS keychain identity_command that fails while locked at login
	// and succeeds once unlocked (represented by keyGateFile appearing).
	keyGateFile := filepath.Join(tmp, "unlocked.key")
	scriptPath := filepath.Join(tmp, "keychain-sim.sh")
	script := "#!/bin/sh\n" +
		"if [ ! -f '" + keyGateFile + "' ]; then\n" +
		"  echo 'keychain is locked' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"cat '" + keyGateFile + "'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.MachineID = "mach-daemon-test"
	cfg.MachineName = "daemon-test"
	cfg.DBPath = filepath.Join(tmp, "data", "index.db")
	cfg.Index.Agents = []string{"claude"}
	cfg.Index.Sources = []config.SourceConfig{
		{Agent: "claude", Name: "default", Path: claudeRoot},
	}
	cfg.Sync = config.SyncConfig{
		Backend:          "folder",
		FolderPath:       syncDir,
		CompactThreshold: 25,
		Encryption: config.EncryptionConfig{
			Method:          "age",
			IdentityCommand: []string{scriptPath},
		},
	}
	cfg.Daemon = config.DaemonConfig{
		DebounceSeconds:  1,
		SweepIntervalSec: 1,
		SyncIntervalSec:  1,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logs lockedBuffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- daemon.Run(ctx, cfg, &logs)
	}()

	// 1. Daemon must stay alive, log sync unavailability, and index local sessions immediately.
	waitForCondition(t, 5*time.Second, "sync unavailable log", func() bool {
		select {
		case err := <-errCh:
			t.Fatalf("daemon exited prematurely when sync keys failed to load: %v\nlogs:\n%s", err, logs.String())
		default:
		}
		return strings.Contains(logs.String(), "sync engine unavailable")
	})

	waitForCondition(t, 5*time.Second, "initial local session indexed", func() bool {
		st, err := store.Open(cfg.DBPath)
		if err != nil {
			return false
		}
		defer st.Close()
		hits, err := st.Search(context.Background(), store.SearchQuery{Query: "keychain locked"})
		return err == nil && len(hits) == 1
	})

	// 2. While keys remain unavailable, new local sessions must still be indexed by the daemon.
	writeMinimalClaudeTranscript(t, claudeRoot, "22222222-2222-2222-2222-222222222222", "second session indexed offline")
	waitForCondition(t, 5*time.Second, "second local session indexed while sync unavailable", func() bool {
		st, err := store.Open(cfg.DBPath)
		if err != nil {
			return false
		}
		defer st.Close()
		hits, err := st.Search(context.Background(), store.SearchQuery{Query: "indexed offline"})
		return err == nil && len(hits) == 1
	})

	// Remote store should still have no synced objects while keys are locked.
	raw, err := folder.New(syncDir)
	if err != nil {
		t.Fatal(err)
	}
	inspLocked, err := agecrypt.InspectStore(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(inspLocked.EncryptedKeys) != 0 || len(inspLocked.PlaintextKeys) != 0 {
		t.Fatalf("expected no synced objects while keychain locked, got %+v", inspLocked)
	}

	// 3. Unlock the keychain -> daemon must automatically initialize sync and push encrypted sessions.
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyGateFile, []byte(id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	waitForCondition(t, 5*time.Second, "sync engine recovery and encrypted push", func() bool {
		insp, err := agecrypt.InspectStore(context.Background(), raw)
		if err != nil {
			return false
		}
		return insp.HasFormat && insp.Format.Encryption == "age" && len(insp.EncryptedKeys) == 1 && len(insp.PlaintextKeys) == 0
	})

	if !strings.Contains(logs.String(), "sync engine initialized; resuming sync") {
		t.Fatalf("expected recovery log line, got:\n%s", logs.String())
	}

	// 4. Clean shutdown on context cancellation.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("daemon returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for daemon shutdown")
	}
}
