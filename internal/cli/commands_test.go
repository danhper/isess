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

	"github.com/danhper/indexed-sessions/internal/model"
	"github.com/danhper/indexed-sessions/internal/skill"
	"github.com/danhper/indexed-sessions/internal/store"
	"github.com/spf13/cobra"
)

func TestShowFilteringSlicingAndBlankTurnRemoval(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC).UnixMilli()
	b := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "antigravity:sess-abc",
		Session: &model.Session{
			ID:           "antigravity:sess-abc",
			Agent:        "antigravity",
			NativeID:     "sess-abc",
			MachineID:    "m1",
			MachineName:  "yona",
			Title:        "Test slicing",
			RepoName:     "danhper/isess",
			StartedAt:    now - 10000,
			UpdatedAt:    now,
			MessageCount: 6,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "first user prompt", Timestamp: now - 5000},
			{Seq: 2, Role: "assistant", Content: "", Thinking: "silent thinking before tool call", Timestamp: now - 4000},
			{Seq: 3, Role: "tool", ToolName: "read_file", ToolSummary: "read_file(foo.go) -> ok", Timestamp: now - 3000},
			{Seq: 4, Role: "assistant", Content: "first reply", Timestamp: now - 2000},
			{Seq: 5, Role: "user", Content: "second user prompt", Timestamp: now - 1000},
			{Seq: 6, Role: "assistant", Content: "final reply", Timestamp: now},
		},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatal(err)
	}
	st.Close()

	runCmd := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		fullArgs := append([]string{"--db", dbPath}, args...)
		cmd.SetArgs(fullArgs)
		err := cmd.Execute()
		return buf.String(), err
	}

	// Default markdown should skip tool (#3) and thinking-only blank assistant (#2).
	out, err := runCmd("show", "sess-abc", "--markdown")
	if err != nil {
		t.Fatalf("show --markdown: %v", err)
	}
	if strings.Contains(out, "### ASSISTANT (#2)") {
		t.Fatalf("expected thinking-only empty assistant turn (#2) to be omitted, got:\n%s", out)
	}
	if strings.Contains(out, "### TOOL (#3)") {
		t.Fatalf("expected tool turn (#3) to be omitted without --tools, got:\n%s", out)
	}
	for _, want := range []string{"### USER (#1)", "### ASSISTANT (#4)", "### USER (#5)", "### ASSISTANT (#6)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in output:\n%s", want, out)
		}
	}

	// With --thinking, #2 should appear.
	out, err = runCmd("show", "sess-abc", "--markdown", "--thinking")
	if err != nil {
		t.Fatalf("show --thinking: %v", err)
	}
	if !strings.Contains(out, "### ASSISTANT (#2)") || !strings.Contains(out, "silent thinking before tool call") {
		t.Fatalf("expected #2 thinking block when --thinking set:\n%s", out)
	}

	// --tail 2 should keep only #5 and #6.
	out, err = runCmd("show", "sess-abc", "--markdown", "--tail", "2")
	if err != nil {
		t.Fatalf("show --tail 2: %v", err)
	}
	if strings.Contains(out, "first user prompt") || strings.Contains(out, "first reply") {
		t.Fatalf("unexpected earlier messages in --tail 2:\n%s", out)
	}
	if !strings.Contains(out, "second user prompt") || !strings.Contains(out, "final reply") {
		t.Fatalf("expected last 2 messages in --tail 2:\n%s", out)
	}

	// --role tool should automatically show tools without needing --tools.
	out, err = runCmd("show", "sess-abc", "--role", "tool")
	if err != nil {
		t.Fatalf("show --role tool: %v", err)
	}
	if !strings.Contains(out, "[#3 TOOL") || !strings.Contains(out, "read_file(foo.go)") {
		t.Fatalf("expected tool turn with --role tool:\n%s", out)
	}

	// --from 4 --to 5 --json should slice messages cleanly.
	out, err = runCmd("show", "sess-abc", "--from", "4", "--to", "5", "--json")
	if err != nil {
		t.Fatalf("show --from 4 --to 5 --json: %v", err)
	}
	var gotBundle model.SessionBundle
	if err := json.Unmarshal([]byte(out), &gotBundle); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, out)
	}
	if len(gotBundle.Messages) != 2 || gotBundle.Messages[0].Seq != 4 || gotBundle.Messages[1].Seq != 5 {
		t.Fatalf("unexpected sliced json messages: %+v", gotBundle.Messages)
	}

	// Invalid flag combos return errors.
	if _, err := runCmd("show", "sess-abc", "--head", "1", "--tail", "1"); err == nil {
		t.Fatalf("expected error combining --head and --tail")
	}
	if _, err := runCmd("show", "sess-abc", "--from", "5", "--to", "2"); err == nil {
		t.Fatalf("expected error when --from > --to")
	}
}

func TestListSkipsEmptyByDefault(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().UnixMilli()
	nonEmpty := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "codex:non-empty",
		Session: &model.Session{
			ID:           "codex:non-empty",
			Agent:        "codex",
			NativeID:     "non-empty",
			MachineID:    "m1",
			Title:        "Real session",
			RepoName:     "danhper/isess",
			UpdatedAt:    now - 1000,
			MessageCount: 1,
		},
		Messages: []model.Message{{Seq: 1, Role: "user", Content: "hello"}},
	}
	empty := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "cursor:empty-tab",
		Session: &model.Session{
			ID:           "cursor:empty-tab",
			Agent:        "cursor",
			NativeID:     "empty-tab",
			MachineID:    "m1",
			Title:        "Empty tab",
			RepoName:     "danhper/isess",
			UpdatedAt:    now,
			MessageCount: 0,
		},
	}
	if _, err := st.UpsertSession(ctx, nonEmpty, true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertSession(ctx, empty, true, false); err != nil {
		t.Fatal(err)
	}
	st.Close()

	runCmd := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(append([]string{"--db", dbPath}, args...))
		err := cmd.Execute()
		return buf.String(), err
	}

	out, err := runCmd("list")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out, "Real session") || strings.Contains(out, "Empty tab") {
		t.Fatalf("expected empty session hidden by default:\n%s", out)
	}

	out, err = runCmd("list", "--include-empty")
	if err != nil {
		t.Fatalf("list --include-empty: %v", err)
	}
	if !strings.Contains(out, "Real session") || !strings.Contains(out, "Empty tab") {
		t.Fatalf("expected empty session shown with --include-empty:\n%s", out)
	}
}

func TestSkillInteractivePromptAndCLIHelpers(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := &skill.Manager{
		HomeDir: home,
		Getenv:  func(string) string { return "" },
		GOOS:    "linux",
		Content: []byte("# embedded skill\n"),
	}

	// Test interactive selection prompt helper directly with simulated stdin.
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("1, cursor\n"))

	targets := mgr.Targets()
	statuses := mgr.Status()
	picked, canceled, err := promptSkillSelection(cmd, mgr, targets, statuses, []int{0, 2}, "Pick:", "detected")
	if err != nil || canceled {
		t.Fatalf("promptSkillSelection: canceled=%v err=%v", canceled, err)
	}
	if len(picked) != 2 || picked[0].ID != "claude" || picked[1].ID != "cursor" {
		t.Fatalf("unexpected picked: %+v", picked)
	}

	// Test non-interactive install + status + uninstall via runSkill* helpers.
	out.Reset()
	if err := runSkillInstall(cmd, mgr, []string{"claude", "agy"}, false, false); err != nil {
		t.Fatalf("runSkillInstall: %v", err)
	}
	if !strings.Contains(out.String(), "installed") || !strings.Contains(out.String(), "antigravity") {
		t.Fatalf("unexpected install output:\n%s", out.String())
	}

	out.Reset()
	if err := runSkillStatus(cmd, mgr, false); err != nil {
		t.Fatalf("runSkillStatus: %v", err)
	}
	if !strings.Contains(out.String(), "claude") || !strings.Contains(out.String(), "installed") {
		t.Fatalf("unexpected status output:\n%s", out.String())
	}

	out.Reset()
	if err := runSkillUninstall(cmd, mgr, []string{"claude"}, false, false); err != nil {
		t.Fatalf("runSkillUninstall: %v", err)
	}
	if !strings.Contains(out.String(), "removed") {
		t.Fatalf("unexpected uninstall output:\n%s", out.String())
	}
}
