package sync_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/danhper/indexed-sessions/internal/model"
	"github.com/danhper/indexed-sessions/internal/store"
	isync "github.com/danhper/indexed-sessions/internal/sync"
	"github.com/danhper/indexed-sessions/internal/sync/folder"
)

func makeBundle(id, agent, nativeID, machineID, title, text string, updatedAt int64) *model.SessionBundle {
	b := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: id,
		Session: &model.Session{
			ID:            id,
			Agent:         agent,
			NativeID:      nativeID,
			MachineID:     machineID,
			MachineName:   machineID,
			Title:         title,
			WorkspacePath: "/repo",
			RepoName:      "org/repo",
			StartedAt:     updatedAt - 1000,
			UpdatedAt:     updatedAt,
			MessageCount:  1,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: text, Timestamp: updatedAt},
		},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	return b
}

func TestMultiMachineSyncAndCompaction(t *testing.T) {
	ctx := context.Background()
	sharedDir := filepath.Join(t.TempDir(), "sync-folder")
	remote, err := folder.New(sharedDir)
	if err != nil {
		t.Fatalf("folder.New: %v", err)
	}

	storeA, err := store.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storeA.Close()

	storeB, err := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storeB.Close()

	// CompactThreshold=2 so we exercise compaction right away.
	engA, err := isync.NewEngine(storeA, remote, isync.EngineConfig{MachineID: "mach-a", CompactThreshold: 2})
	if err != nil {
		t.Fatal(err)
	}
	engB, err := isync.NewEngine(storeB, remote, isync.EngineConfig{MachineID: "mach-b", CompactThreshold: 10})
	if err != nil {
		t.Fatal(err)
	}

	t1 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC).UnixMilli()
	bA1 := makeBundle("claude_code:a1", "claude_code", "a1", "mach-a", "A session 1", "unique-alpha-token", t1)
	if _, err := storeA.UpsertSession(ctx, bA1, true, false); err != nil {
		t.Fatal(err)
	}

	bB1 := makeBundle("codex:b1", "codex", "b1", "mach-b", "B session 1", "unique-beta-token", t1+5000)
	if _, err := storeB.UpsertSession(ctx, bB1, true, false); err != nil {
		t.Fatal(err)
	}

	// Push both A and B concurrently without conflicts.
	if rep, err := engA.Push(ctx); err != nil || rep.SessionsPushed != 1 {
		t.Fatalf("A push 1: rep=%+v err=%v", rep, err)
	}
	if rep, err := engB.Push(ctx); err != nil || rep.SessionsPushed != 1 {
		t.Fatalf("B push 1: rep=%+v err=%v", rep, err)
	}

	// Second push on A updates a1 and triggers compaction (threshold=2).
	bA1v2 := makeBundle("claude_code:a1", "claude_code", "a1", "mach-a", "A session 1 updated", "unique-alpha-v2", t1+10000)
	if _, err := storeA.UpsertSession(ctx, bA1v2, true, false); err != nil {
		t.Fatal(err)
	}
	repA2, err := engA.Push(ctx)
	if err != nil {
		t.Fatalf("A push 2: %v", err)
	}
	if !repA2.Compacted {
		t.Fatalf("expected compaction on A's 2nd delta, got %+v", repA2)
	}

	// Verify deltas/ under mach-a were cleaned up and compacted/ exists.
	objs, err := remote.List(ctx, "v1/machines/mach-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 {
		t.Fatalf("expected 1 compacted object for mach-a, got %d: %+v", len(objs), objs)
	}

	// B pulls A's updated session, and A pulls B's session.
	if rep, err := engB.Pull(ctx); err != nil || rep.SessionsUpdated != 1 {
		t.Fatalf("B pull: rep=%+v err=%v", rep, err)
	}
	if rep, err := engA.Pull(ctx); err != nil || rep.SessionsUpdated != 1 {
		t.Fatalf("A pull: rep=%+v err=%v", rep, err)
	}

	// Search on B should find A's v2 content!
	hits, err := storeB.Search(ctx, store.SearchQuery{Query: "unique-alpha-v2"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("B search A's v2: hits=%+v err=%v", hits, err)
	}
	// Search on A should find B's content!
	hits, err = storeA.Search(ctx, store.SearchQuery{Query: "unique-beta-token"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("A search B's content: hits=%+v err=%v", hits, err)
	}

	// Brand-new cold-boot machine C pulls both A and B from scratch.
	storeC, err := store.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storeC.Close()
	engC, err := isync.NewEngine(storeC, remote, isync.EngineConfig{MachineID: "mach-c"})
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := engC.Pull(ctx); err != nil || rep.SessionsUpdated != 2 {
		t.Fatalf("C cold-boot pull: rep=%+v err=%v", rep, err)
	}
	// Re-pull on C should be a total no-op (0 objects read).
	if rep, err := engC.Pull(ctx); err != nil || rep.ObjectsRead != 0 {
		t.Fatalf("C idempotent re-pull: rep=%+v err=%v", rep, err)
	}
}

func TestSyncPreservesAccountAndSkipsNoSync(t *testing.T) {
	ctx := context.Background()
	sharedDir := filepath.Join(t.TempDir(), "sync-folder")
	remote, err := folder.New(sharedDir)
	if err != nil {
		t.Fatal(err)
	}

	storeA, err := store.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storeA.Close()
	storeB, err := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storeB.Close()

	engA, err := isync.NewEngine(storeA, remote, isync.EngineConfig{MachineID: "mach-a"})
	if err != nil {
		t.Fatal(err)
	}
	engB, err := isync.NewEngine(storeB, remote, isync.EngineConfig{MachineID: "mach-b"})
	if err != nil {
		t.Fatal(err)
	}

	t1 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC).UnixMilli()
	personal := makeBundle("claude_code:pers-1", "claude_code", "pers-1", "mach-a", "Personal chat", "hobby-token", t1)
	personal.Session.Account = "personal"
	personal.Session.ContentHash = model.ComputeHash(personal)

	workLocalOnly := makeBundle("claude_code:work-1", "claude_code", "work-1", "mach-a", "Secret work chat", "work-secret-token", t1+1000)
	workLocalOnly.Session.Account = "work"
	workLocalOnly.Session.NoSync = true
	workLocalOnly.Session.ContentHash = model.ComputeHash(workLocalOnly)

	if _, err := storeA.UpsertSession(ctx, personal, true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := storeA.UpsertSession(ctx, workLocalOnly, true, false); err != nil {
		t.Fatal(err)
	}

	if rep, err := engA.Push(ctx); err != nil || rep.SessionsPushed != 1 {
		t.Fatalf("expected only 1 synced session pushed, got rep=%+v err=%v", rep, err)
	}
	if rep, err := engB.Pull(ctx); err != nil || rep.SessionsUpdated != 1 {
		t.Fatalf("expected 1 pulled session on B, got rep=%+v err=%v", rep, err)
	}

	got, err := storeB.GetSessionBundle(ctx, "pers-1")
	if err != nil {
		t.Fatalf("B GetSessionBundle(pers-1): %v", err)
	}
	if got.Session.Account != "personal" {
		t.Fatalf("expected synced account=personal, got %q", got.Session.Account)
	}
	if _, err := storeB.GetSessionBundle(ctx, "work-1"); err == nil {
		t.Fatalf("expected local-only work-1 not to be synced to B")
	}
}
