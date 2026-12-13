package model_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/sessions"
)

func TestAntigravityUnwrapsPromptToolArgsAndInfersWorkspace(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitCfg := "[remote \"origin\"]\n\turl = git@github.com:danhper/isess.git\n"
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte(gitCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(repoDir, "auth.go")
	if err := os.WriteFile(authPath, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	input := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T13:35:52Z","content":"<USER_REQUEST>\nDoes agy support look correct?\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-10T13:35:52Z.\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>\nThe user changed setting Model Selection.\n</USER_SETTINGS_CHANGE>"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T13:35:53Z","model":"gemini-4-neon-high","input_tokens":1000,"cache_read_tokens":500,"output_tokens":50,"tool_calls":[{"name":"read_file","args":{"Path":"\"/home/daniel/.gemini/antigravity-cli/builtin/skills/foo/SKILL.md\""}},{"name":"read_file","args":{"Path":"\"` + authPath + `\""}},{"name":"run_command","args":{"CommandLine":"\"git status\"","WaitMsBeforeAsync":"5000"}}]}
{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-10T13:35:54Z","content":"Created At: 2026-12-10T13:35:54Z\nCompleted At: 2026-12-10T13:35:54Z\n# Skill"}
{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-10T13:35:55Z","content":"Created At: 2026-12-10T13:35:55Z\nCompleted At: 2026-12-10T13:35:55Z\npackage main"}
{"step_index":4,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-10T13:35:56Z","content":"Created At: 2026-12-10T13:35:56Z\nCompleted At: 2026-12-10T13:35:56Z\nCommand exited with code 0.\nOn branch main"}
`

	bundle, err := sessions.ParseAntigravityReader(
		bytes.NewBufferString(input),
		"conv-live",
		"/home/daniel/.gemini/antigravity-cli/brain/conv-live/.system_generated/logs/transcript.jsonl",
		"",
		time.Time{},
		nil,
		model.FinalizeOptions{MachineID: "m1", MachineName: "test"},
	)
	if err != nil {
		t.Fatalf("ParseAntigravityReader: %v", err)
	}

	if bundle.Session.Title != "Does agy support look correct?" {
		t.Fatalf("Title = %q, want %q", bundle.Session.Title, "Does agy support look correct?")
	}
	if bundle.Session.WorkspacePath != repoDir {
		t.Fatalf("WorkspacePath = %q, want %q", bundle.Session.WorkspacePath, repoDir)
	}
	if bundle.Session.RepoName != "danhper/isess" {
		t.Fatalf("RepoName = %q, want %q", bundle.Session.RepoName, "danhper/isess")
	}
	for _, f := range bundle.Session.FilesTouched {
		if strings.HasPrefix(f, `"`) || strings.HasSuffix(f, `"`) {
			t.Fatalf("FilesTouched contains quoted path: %q", f)
		}
	}
	var sawCmdSummary bool
	for _, m := range bundle.Messages {
		if m.Role == "user" && m.Content != "Does agy support look correct?" {
			t.Fatalf("unexpected user content: %q", m.Content)
		}
		if m.Role == "tool" && m.ToolName == "run_command" {
			sawCmdSummary = true
			if strings.Contains(m.ToolSummary, `run_command("git status")`) {
				t.Fatalf("tool summary still double-quoted: %q", m.ToolSummary)
			}
			if strings.Contains(m.ToolSummary, "Created At:") {
				t.Fatalf("tool summary still contains timestamp header: %q", m.ToolSummary)
			}
			if !strings.HasPrefix(m.ToolSummary, "run_command(git status) -> Command exited with code 0.") {
				t.Fatalf("unexpected run_command tool summary: %q", m.ToolSummary)
			}
		}
	}
	if !sawCmdSummary {
		t.Fatalf("expected run_command tool message")
	}
}

func TestToolInputText(t *testing.T) {
	in := []byte(`{"old_string":"a@b","file_path":"/x/cfg","edits":[{"new_string":"Daniel"}],"n":3,"replace_all":true}`)
	got := model.ToolInputText(in)
	want := "Daniel\n/x/cfg\na@b"
	if got != want {
		t.Fatalf("ToolInputText = %q, want %q", got, want)
	}
	if model.ToolInputText(nil) != "" || model.ToolInputText([]byte("not json")) != "" {
		t.Fatal("expected empty text for empty or invalid input")
	}
}

func TestFinalizeBundleKeepToolText(t *testing.T) {
	raw := []model.Message{{Role: "tool", ToolName: "Bash", ToolSummary: "Bash(ls)", ToolInput: "ls -la", ToolOutput: "a.txt"}}
	sess := &model.Session{Agent: "claude", NativeID: "s"}
	if got := model.FinalizeBundle(sess, raw, model.FinalizeOptions{}).Messages[0].ToolInput; got != "" {
		t.Fatalf("tool input kept without KeepToolInput: %q", got)
	}
	if got := model.FinalizeBundle(sess, raw, model.FinalizeOptions{KeepToolInput: true}).Messages[0].ToolInput; got != "ls -la" {
		t.Fatalf("tool input dropped with KeepToolInput: %q", got)
	}
	if got := model.FinalizeBundle(sess, raw, model.FinalizeOptions{KeepToolInput: true}).Messages[0].ToolOutput; got != "" {
		t.Fatalf("tool output kept without KeepToolOutput: %q", got)
	}
	if got := model.FinalizeBundle(sess, raw, model.FinalizeOptions{KeepToolOutput: true}).Messages[0].ToolOutput; got != "a.txt" {
		t.Fatalf("tool output dropped with KeepToolOutput: %q", got)
	}
}

func TestFinalizeBundleMaxToolOutputBytes(t *testing.T) {
	raw := []model.Message{{Role: "tool", ToolName: "Bash", ToolOutput: strings.Repeat("x", 5000)}}
	sess := &model.Session{Agent: "claude", NativeID: "s"}
	out := model.FinalizeBundle(sess, raw, model.FinalizeOptions{KeepToolOutput: true, MaxToolOutputBytes: 1000}).Messages[0].ToolOutput
	if !strings.HasPrefix(out, strings.Repeat("x", 1000)+"\n") || strings.Count(out, "x") != 1000 {
		t.Fatalf("output not capped at 1000 bytes: len=%d", len(out))
	}
	// max_message_bytes still bounds a larger tool output cap.
	out = model.FinalizeBundle(sess, raw, model.FinalizeOptions{KeepToolOutput: true, MaxToolOutputBytes: 4000, MaxMessageBytes: 2000}).Messages[0].ToolOutput
	if strings.Count(out, "x") != 2000 {
		t.Fatalf("output not capped by max_message_bytes: %d", strings.Count(out, "x"))
	}
}

func TestFinalizeBundleNoLimit(t *testing.T) {
	big := strings.Repeat("x", 100*1024)
	raw := []model.Message{{Role: "tool", ToolName: "Bash", Content: big, ToolSummary: big, ToolOutput: big}}
	sess := &model.Session{Agent: "claude", NativeID: "s"}
	count := func(opts model.FinalizeOptions) (content, summary, output int) {
		m := model.FinalizeBundle(sess, raw, opts).Messages[0]
		return strings.Count(m.Content, "x"), strings.Count(m.ToolSummary, "x"), strings.Count(m.ToolOutput, "x")
	}
	for _, tc := range []struct {
		name                     string
		opts                     model.FinalizeOptions
		content, summary, output int
	}{
		{"defaults", model.FinalizeOptions{KeepToolOutput: true}, 64 * 1024, 4096, 64 * 1024},
		{"no message cap", model.FinalizeOptions{KeepToolOutput: true, MaxMessageBytes: model.NoLimit}, len(big), 4096, len(big)},
		{"no message cap, output capped", model.FinalizeOptions{KeepToolOutput: true, MaxMessageBytes: model.NoLimit, MaxToolOutputBytes: 1000}, len(big), 4096, 1000},
		{"no output cap", model.FinalizeOptions{KeepToolOutput: true, MaxToolOutputBytes: model.NoLimit}, 64 * 1024, 4096, 64 * 1024},
	} {
		c, s, o := count(tc.opts)
		if c != tc.content || s != tc.summary || o != tc.output {
			t.Errorf("%s: content=%d summary=%d output=%d, want %d %d %d", tc.name, c, s, o, tc.content, tc.summary, tc.output)
		}
	}
}

func TestFinalizeBundleUpdatedAtIsLastMessage(t *testing.T) {
	first := time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC).UnixMilli()
	last := first + 60_000
	// The collector seeds UpdatedAt with the source mtime, which a metadata
	// record appended weeks later bumped past the last message.
	mtime := time.Date(2026, 9, 28, 8, 0, 0, 0, time.UTC).UnixMilli()
	raw := []model.Message{
		{Role: "user", Content: "hi", Timestamp: first},
		{Role: "assistant", Content: "hello", Timestamp: last},
	}
	b := model.FinalizeBundle(&model.Session{Agent: "claude_code", NativeID: "s", UpdatedAt: mtime}, raw, model.FinalizeOptions{})
	if b.Session.UpdatedAt != last || b.Session.StartedAt != first {
		t.Fatalf("UpdatedAt=%d StartedAt=%d, want %d %d", b.Session.UpdatedAt, b.Session.StartedAt, last, first)
	}

	// A seed older than the last message is raised to it.
	b = model.FinalizeBundle(&model.Session{Agent: "claude_code", NativeID: "s", UpdatedAt: first - 1}, raw, model.FinalizeOptions{})
	if b.Session.UpdatedAt != last {
		t.Fatalf("UpdatedAt=%d, want %d", b.Session.UpdatedAt, last)
	}

	// Without message timestamps the seed is the only signal and is kept.
	untimed := []model.Message{{Role: "user", Content: "hi"}}
	b = model.FinalizeBundle(&model.Session{Agent: "cursor", NativeID: "s", UpdatedAt: mtime}, untimed, model.FinalizeOptions{})
	if b.Session.UpdatedAt != mtime || b.Session.StartedAt != mtime {
		t.Fatalf("untimed: UpdatedAt=%d StartedAt=%d, want %d", b.Session.UpdatedAt, b.Session.StartedAt, mtime)
	}
}

func TestSessionVersionNewerThan(t *testing.T) {
	const day = int64(24 * time.Hour / time.Millisecond)
	last := time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC).UnixMilli()
	for _, tc := range []struct {
		name  string
		newer model.SessionVersion
		older model.SessionVersion
	}{
		{
			name:  "later last message wins",
			newer: model.SessionVersion{LastMessageAt: last + 1, UpdatedAt: last + 1, MessageCount: 5, ContentHash: "a"},
			older: model.SessionVersion{LastMessageAt: last, UpdatedAt: last, MessageCount: 5, ContentHash: "b"},
		},
		{
			// An mtime-inflated copy from an older isess must not beat a corrected
			// copy that has more messages but a lower UpdatedAt.
			name:  "corrected copy with new messages beats mtime-inflated copy",
			newer: model.SessionVersion{LastMessageAt: last + 1000, UpdatedAt: last + 1000, MessageCount: 6, ContentHash: "a"},
			older: model.SessionVersion{LastMessageAt: last, UpdatedAt: last + 20*day, MessageCount: 5, ContentHash: "b"},
		},
		{
			name:  "same activity: more messages wins",
			newer: model.SessionVersion{LastMessageAt: last, UpdatedAt: last, MessageCount: 6, ContentHash: "a"},
			older: model.SessionVersion{LastMessageAt: last, UpdatedAt: last, MessageCount: 5, ContentHash: "b"},
		},
		{
			name:  "same messages: corrected UpdatedAt replaces inflated one",
			newer: model.SessionVersion{LastMessageAt: last, UpdatedAt: last, MessageCount: 5, ContentHash: "a"},
			older: model.SessionVersion{LastMessageAt: last, UpdatedAt: last + 20*day, MessageCount: 5, ContentHash: "b"},
		},
		{
			name:  "untimed messages fall back to UpdatedAt",
			newer: model.SessionVersion{UpdatedAt: last + 1, MessageCount: 4, ContentHash: "a"},
			older: model.SessionVersion{UpdatedAt: last, MessageCount: 5, ContentHash: "b"},
		},
		{
			name:  "full tie is broken by hash",
			newer: model.SessionVersion{LastMessageAt: last, UpdatedAt: last, MessageCount: 5, ContentHash: "b"},
			older: model.SessionVersion{LastMessageAt: last, UpdatedAt: last, MessageCount: 5, ContentHash: "a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both directions must agree so machines converge whatever the
			// order in which copies are applied.
			if !tc.newer.NewerThan(tc.older) {
				t.Fatalf("newer.NewerThan(older) = false")
			}
			if tc.older.NewerThan(tc.newer) {
				t.Fatalf("older.NewerThan(newer) = true")
			}
		})
	}
}
