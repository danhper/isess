package agysession

import (
	"bytes"
	"testing"
	"time"

	"github.com/danhper/indexed-sessions/sessions/agytranscript"
	"github.com/danhper/indexed-sessions/sessions/session"
)

func TestBuildAntigravityTranscript(t *testing.T) {
	input := `{"step_index":0,"type":"USER_INPUT","content":"Refactor auth handler","created_at":"2026-12-08T10:00:00Z"}
{"step_index":1,"type":"PLANNER_RESPONSE","content":"Let me inspect auth.go.","thinking":"Need to read auth.go first.","model":"gemini-3-pro","input_tokens":1200,"output_tokens":80,"cache_read_tokens":400,"tool_calls":[{"name":"read_file","args":{"Path":"/repo/auth.go"}}],"created_at":"2026-12-08T10:00:02Z"}
{"step_index":2,"type":"GENERIC","status":"CORTEX_STEP_STATUS_DONE","content":"package auth\nfunc Login() {}","created_at":"2026-12-08T10:00:03Z"}
{"step_index":3,"type":"PLANNER_RESPONSE","content":"Done!","model":"gemini-3-pro","input_tokens":1500,"output_tokens":40,"created_at":"2026-12-08T10:00:05Z"}
`
	steps, torn, err := agytranscript.Decode(bytes.NewBufferString(input))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if torn {
		t.Fatalf("unexpected torn final line")
	}

	g, rep, err := Build(&agytranscript.Transcript{
		ConversationID: "conv-123",
		Path:           "/tmp/brain/conv-123/.system_generated/logs/transcript.jsonl",
		Summary: &agytranscript.Summary{
			ConversationID:   "conv-123",
			Title:            "Refactor auth",
			WorkingDir:       "/repo",
			LastModifiedTime: time.Date(2026, 12, 8, 10, 0, 5, 0, time.UTC),
		},
		Steps: steps,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if rep.Mapped != 4 {
		t.Fatalf("Mapped = %d, want 4", rep.Mapped)
	}
	root := g.Root()
	if root == nil || root.Title == nil || *root.Title != "Refactor auth" {
		t.Fatalf("unexpected root session: %+v", root)
	}
	if root.WorkingDir == nil || *root.WorkingDir != "/repo" {
		t.Fatalf("unexpected working dir: %+v", root.WorkingDir)
	}
	if len(g.UserInputs) != 1 || g.UserInputs[0].Text != "Refactor auth handler" {
		t.Fatalf("unexpected user inputs: %+v", g.UserInputs)
	}
	if len(g.AssistantMessages) != 2 {
		t.Fatalf("len(AssistantMessages) = %d, want 2", len(g.AssistantMessages))
	}
	if len(g.ToolUses) != 1 || g.ToolUses[0].Verb != session.VerbRead || g.ToolUses[0].Status != session.StatusOK {
		t.Fatalf("unexpected tool uses: %+v", g.ToolUses)
	}
	if len(g.ToolResults) != 1 || g.ToolResults[0].OutputText == nil {
		t.Fatalf("unexpected tool results: %+v", g.ToolResults)
	}
	if len(g.FileTouches) != 1 || g.FileTouches[0].Path != "/repo/auth.go" {
		t.Fatalf("unexpected file touches: %+v", g.FileTouches)
	}
}

func TestDecodeToleratesTornFinalLine(t *testing.T) {
	input := `{"step_index":0,"type":"USER_INPUT","content":"hello","created_at":"2026-12-08T10:00:00Z"}
{"step_index":1,"type":"PLANNER_RESPO`
	steps, torn, err := agytranscript.Decode(bytes.NewBufferString(input))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !torn || len(steps) != 1 {
		t.Fatalf("got torn=%v len=%d, want torn=true len=1", torn, len(steps))
	}
}
