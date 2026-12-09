package cursorcli

import (
	"bytes"
	"testing"
	"time"
)

func TestBuildCursorCLITranscript(t *testing.T) {
	input := `{"role":"user","message":{"content":[{"type":"text","text":"Explain this repo"}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"Let me check files."},{"type":"tool_use","name":"read_file","input":{"path":"README.md"}}]}}
{"type":"turn_ended","status":"completed"}
`
	mod := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	g, err := Build(bytes.NewBufferString(input), "/tmp/abc.jsonl", "abc", "/repo", mod)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(g.UserInputs) != 1 || g.UserInputs[0].Text != "Explain this repo" {
		t.Fatalf("unexpected user inputs: %+v", g.UserInputs)
	}
	if len(g.AssistantMessages) != 1 || g.AssistantMessages[0].Text == nil || *g.AssistantMessages[0].Text != "Let me check files." {
		t.Fatalf("unexpected assistant messages: %+v", g.AssistantMessages)
	}
	if len(g.ToolUses) != 1 || g.ToolUses[0].Name != "read_file" {
		t.Fatalf("unexpected tool uses: %+v", g.ToolUses)
	}
}
