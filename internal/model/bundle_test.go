package model_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/sessions/agysession"
	"github.com/danhper/isess/sessions/agytranscript"
	cmodel "github.com/danhper/isess/sessions/collector/model"
	"github.com/danhper/isess/sessions/vendors"
)

func TestFromGraphAntigravityUnwrapsPromptToolArgsAndInfersWorkspace(t *testing.T) {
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

	steps, torn, err := agytranscript.Decode(bytes.NewBufferString(input))
	if err != nil || torn {
		t.Fatalf("Decode: err=%v torn=%v", err, torn)
	}
	g, _, err := agysession.Build(&agytranscript.Transcript{
		ConversationID: "conv-live",
		Path:           "/home/daniel/.gemini/antigravity-cli/brain/conv-live/.system_generated/logs/transcript.jsonl",
		Steps:          steps,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	bundle := model.FromGraph(cmodel.Session{
		Source:    vendors.Antigravity,
		SessionID: "conv-live",
	}, g, model.FlattenOptions{MachineID: "m1", MachineName: "test"})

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
