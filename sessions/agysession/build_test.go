package agysession

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/danhper/isess/sessions/agytranscript"
	"github.com/danhper/isess/sessions/session"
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

func TestBuildUnwrapsAgyEnvelopeAndDoubleEncodedArgs(t *testing.T) {
	input := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T13:35:52Z","content":"<USER_REQUEST>\nFix <USER_REQUEST> stripping\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-10T13:35:52Z.\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>\nModel Selection changed\n</USER_SETTINGS_CHANGE>"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-10T13:35:53Z","model":"gemini-4","input_tokens":100,"output_tokens":20,"cache_read_tokens":300,"tool_calls":[{"name":"read_file","args":{"Path":"\"/repo/auth.go\""}},{"name":"run_command","args":{"CommandLine":"\"rg -n \\\"foo\\\" .\"","WaitMsBeforeAsync":"5000"}},{"name":"","args":{"steps":"[{\"status\":\"done\"}]"}}]}
{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-10T13:35:54Z","content":"Created At: 2026-12-10T13:35:54Z\nCompleted At: 2026-12-10T13:35:55Z\nShowing lines 1-10\npackage auth"}
{"step_index":3,"source":"MODEL","type":"GENERIC","status":"ERROR","created_at":"2026-12-10T13:35:55Z","content":"Created At: 2026-12-10T13:35:55Z\nCompleted At: 2026-12-10T13:35:55Z\nexit status 1"}
{"step_index":4,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T13:36:00Z","content":"<USER_SETTINGS_CHANGE>\nOnly settings changed\n</USER_SETTINGS_CHANGE>"}
`
	steps, torn, err := agytranscript.Decode(bytes.NewBufferString(input))
	if err != nil || torn {
		t.Fatalf("Decode: err=%v torn=%v", err, torn)
	}
	g, _, err := Build(&agytranscript.Transcript{
		ConversationID: "conv-real",
		Path:           "/tmp/brain/conv-real/.system_generated/logs/transcript.jsonl",
		Steps:          steps,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if len(g.UserInputs) != 2 {
		t.Fatalf("len(UserInputs) = %d, want 2", len(g.UserInputs))
	}
	if g.UserInputs[0].Text != "Fix <USER_REQUEST> stripping" || g.UserInputs[0].Origin != session.OriginHuman {
		t.Fatalf("unexpected UserInputs[0]: %+v", g.UserInputs[0])
	}
	if g.UserInputs[1].Text != "" || g.UserInputs[1].Origin != session.OriginSystem {
		t.Fatalf("expected settings-only USER_INPUT to be empty system input, got %+v", g.UserInputs[1])
	}

	if len(g.ModelInvocations) != 1 || g.ModelInvocations[0].TotalTokens != 420 {
		t.Fatalf("unexpected ModelInvocations: %+v", g.ModelInvocations)
	}

	if len(g.FileTouches) != 1 || g.FileTouches[0].Path != "/repo/auth.go" {
		t.Fatalf("unexpected FileTouches: %+v", g.FileTouches)
	}

	var cmdArgs map[string]any
	if err := json.Unmarshal(g.ToolUses[1].Input, &cmdArgs); err != nil {
		t.Fatalf("unmarshal ToolUses[1].Input: %v", err)
	}
	if cmdArgs["CommandLine"] != `rg -n "foo" .` {
		t.Fatalf("CommandLine = %#v, want %#v", cmdArgs["CommandLine"], `rg -n "foo" .`)
	}
	if num, ok := cmdArgs["WaitMsBeforeAsync"].(float64); !ok || num != 5000 {
		t.Fatalf("WaitMsBeforeAsync = %#v, want 5000", cmdArgs["WaitMsBeforeAsync"])
	}
	if g.ToolUses[2].Name != "unknown" {
		t.Fatalf("empty tool name = %q, want unknown", g.ToolUses[2].Name)
	}

	if len(g.ToolResults) != 2 {
		t.Fatalf("len(ToolResults) = %d, want 2", len(g.ToolResults))
	}
	if g.ToolResults[0].OutputText == nil || *g.ToolResults[0].OutputText != "Showing lines 1-10\npackage auth" {
		t.Fatalf("unexpected ToolResults[0].OutputText: %v", g.ToolResults[0].OutputText)
	}
	if g.ToolResults[1].ErrorText == nil || *g.ToolResults[1].ErrorText != "exit status 1" {
		t.Fatalf("unexpected ToolResults[1].ErrorText: %v", g.ToolResults[1].ErrorText)
	}
}
