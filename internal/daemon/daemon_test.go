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
	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/daemon"
	"github.com/danhper/isess/internal/store"
	isync "github.com/danhper/isess/internal/sync"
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

type testDaemon struct {
	logs  *lockedBuffer
	errCh chan error
}

// startDaemon runs daemon.Run in the background. If the test fails, the daemon
// logs are dumped so CI failures are diagnosable.
func startDaemon(t *testing.T, ctx context.Context, cfg config.Config) *testDaemon {
	t.Helper()
	d := &testDaemon{logs: &lockedBuffer{}, errCh: make(chan error, 1)}
	go func() {
		d.errCh <- daemon.Run(ctx, cfg, d.logs)
	}()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("daemon logs:\n%s", d.logs.String())
		}
	})
	return d
}

// wait polls cond, failing immediately if the daemon exits early.
func (d *testDaemon) wait(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	waitForCondition(t, timeout, desc, func() bool {
		select {
		case err := <-d.errCh:
			t.Fatalf("daemon exited prematurely while waiting for %s: %v", desc, err)
		default:
		}
		return cond()
	})
}

// Timeouts are generous because shared CI runners (notably macOS) can be slow;
// passing runs return as soon as the condition holds.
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
		{Agent: "claude", Name: "default", Paths: []string{claudeRoot}},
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

	d := startDaemon(t, ctx, cfg)

	// 1. Daemon must stay alive, log sync unavailability, and index local sessions immediately.
	d.wait(t, 20*time.Second, "sync unavailable log", func() bool {
		return strings.Contains(d.logs.String(), "sync engine unavailable")
	})

	d.wait(t, 20*time.Second, "initial local session indexed", func() bool {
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
	d.wait(t, 20*time.Second, "second local session indexed while sync unavailable", func() bool {
		st, err := store.Open(cfg.DBPath)
		if err != nil {
			return false
		}
		defer st.Close()
		hits, err := st.Search(context.Background(), store.SearchQuery{Query: "indexed offline"})
		return err == nil && len(hits) == 1
	})

	// Remote store should still have no synced objects while keys are locked.
	raw, err := isync.NewFolderStore(syncDir)
	if err != nil {
		t.Fatal(err)
	}
	inspLocked, err := isync.InspectStore(context.Background(), raw)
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

	var lastInsp isync.StoreInspection
	var lastInspErr error
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("last sync store inspection: %+v (err=%v)", lastInsp, lastInspErr)
		}
	})
	d.wait(t, 20*time.Second, "sync engine recovery and encrypted push", func() bool {
		lastInsp, lastInspErr = isync.InspectStore(context.Background(), raw)
		if lastInspErr != nil {
			return false
		}
		return lastInsp.HasFormat && lastInsp.Format.Encryption == "age" && len(lastInsp.EncryptedKeys) == 1 && len(lastInsp.PlaintextKeys) == 0
	})

	if !strings.Contains(d.logs.String(), "sync engine initialized; resuming sync") {
		t.Fatalf("expected recovery log line, got:\n%s", d.logs.String())
	}

	// 4. Clean shutdown on context cancellation.
	cancel()
	select {
	case err := <-d.errCh:
		if err != nil {
			t.Fatalf("daemon returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for daemon shutdown")
	}
}

func TestDaemonWatchesNewlyCreatedOrcaAgySessionLogs(t *testing.T) {
	tmp := t.TempDir()
	container := filepath.Join(tmp, "orca", "agy-sessions")
	if err := os.MkdirAll(container, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.MachineID = "mach-agy-watch"
	cfg.MachineName = "agy-watch"
	cfg.DBPath = filepath.Join(tmp, "data", "index.db")
	cfg.Index.Agents = []string{"antigravity"}
	cfg.Index.Sources = []config.SourceConfig{
		{Agent: "antigravity", Name: "default", Paths: []string{container}},
	}
	// Long sweep interval so indexing MUST be triggered by fsnotify, not the periodic sweep.
	cfg.Daemon = config.DaemonConfig{
		DebounceSeconds:  1,
		SweepIntervalSec: 3600,
		SyncIntervalSec:  3600,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := startDaemon(t, ctx, cfg)

	d.wait(t, 20*time.Second, "daemon started", func() bool {
		return strings.Contains(d.logs.String(), "daemon started")
	})

	// Simulate Orca creating a brand-new per-session root with nested brain/<id>/.system_generated/logs
	// already in place before fsnotify delivers the <hash> create event.
	logsDir := filepath.Join(container, "newhash", "brain", "conv-orca-live", ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	txPath := filepath.Join(logsDir, "transcript_full.jsonl")
	turn1 := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T10:00:00Z","content":"<USER_REQUEST>\norca live turn one\n</USER_REQUEST>"}` + "\n"
	if err := os.WriteFile(txPath, []byte(turn1), 0o644); err != nil {
		t.Fatal(err)
	}

	d.wait(t, 20*time.Second, "initial Orca session indexed via fsnotify", func() bool {
		st, err := store.Open(cfg.DBPath)
		if err != nil {
			return false
		}
		defer st.Close()
		hits, err := st.Search(context.Background(), store.SearchQuery{Query: "orca live turn one"})
		return err == nil && len(hits) == 1
	})

	// Appending a second turn directly inside logs/transcript_full.jsonl must also trigger fsnotify
	// (proving logs/ at depth 4 under <hash> was actually added to the watcher).
	turn2 := turn1 + `{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T10:01:00Z","content":"<USER_REQUEST>\norca live turn two\n</USER_REQUEST>"}` + "\n"
	if err := os.WriteFile(txPath, []byte(turn2), 0o644); err != nil {
		t.Fatal(err)
	}

	d.wait(t, 20*time.Second, "follow-up Orca turn indexed via fsnotify", func() bool {
		st, err := store.Open(cfg.DBPath)
		if err != nil {
			return false
		}
		defer st.Close()
		hits, err := st.Search(context.Background(), store.SearchQuery{Query: "orca live turn two"})
		return err == nil && len(hits) == 1
	})

	cancel()
	select {
	case err := <-d.errCh:
		if err != nil {
			t.Fatalf("daemon returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for daemon shutdown")
	}
}

func TestDaemonLogsPullErrorDetailsAndDeduplicates(t *testing.T) {
	tmp := t.TempDir()
	syncDir := filepath.Join(tmp, "sync")
	peerDeltas := filepath.Join(syncDir, "v1", "machines", "peer-machine", "deltas")
	if err := os.MkdirAll(peerDeltas, 0o755); err != nil {
		t.Fatal(err)
	}
	// Write 6 corrupt gzip deltas to exercise both detail logging and the 5-error cap.
	for i := 1; i <= 6; i++ {
		name := filepath.Join(peerDeltas, "20261211T0"+string(rune('0'+i))+"0000Z-deadbeef.jsonl.gz")
		if err := os.WriteFile(name, []byte("not-a-valid-gzip-stream"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	cfg.MachineID = "mach-pull-err-test"
	cfg.MachineName = "pull-err-test"
	cfg.DBPath = filepath.Join(tmp, "data", "index.db")
	cfg.Index.Agents = []string{"claude"}
	cfg.Index.Sources = []config.SourceConfig{
		{Agent: "claude", Name: "default", Paths: []string{filepath.Join(tmp, "empty-claude")}},
	}
	cfg.Sync = config.SyncConfig{
		Backend:          "folder",
		FolderPath:       syncDir,
		CompactThreshold: 25,
	}
	cfg.Daemon = config.DaemonConfig{
		DebounceSeconds:  1,
		SweepIntervalSec: 3600,
		SyncIntervalSec:  1,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := startDaemon(t, ctx, cfg)

	// Wait for at least two sync passes to confirm errors are logged once, not spammed.
	d.wait(t, 20*time.Second, "two sync passes with pull errors", func() bool {
		return strings.Count(d.logs.String(), "errors=6") >= 2
	})

	cancel()
	select {
	case err := <-d.errCh:
		if err != nil {
			t.Fatalf("daemon returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for daemon shutdown")
	}

	logs := d.logs.String()
	if got := strings.Count(logs, "sync pull error: decode v1/machines/peer-machine/deltas/"); got != 5 {
		t.Fatalf("expected 5 deduplicated pull error detail lines, got %d:\n%s", got, logs)
	}
	if got := strings.Count(logs, "sync pull error: ... and 1 more"); got != 1 {
		t.Fatalf("expected 1 truncation summary line, got %d:\n%s", got, logs)
	}
}
