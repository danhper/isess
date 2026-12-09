package claudesession

import (
	"bytes"
	"strings"
	"testing"

	"github.com/danhper/indexed-sessions/sessions/claudetranscript"
	"github.com/danhper/indexed-sessions/sessions/session"
)

func buildClaudeLines(t *testing.T, lines ...string) (*session.Graph, *Report) {
	t.Helper()
	decoded, torn, err := claudetranscript.Decode(bytes.NewBufferString(strings.Join(lines, "\n") + "\n"))
	if err != nil || torn {
		t.Fatalf("decode: torn=%v err=%v", torn, err)
	}
	tree, err := claudetranscript.SingleFileTree(&claudetranscript.File{
		Path:      "11111111-2222-4333-8444-555555555555.jsonl",
		SessionID: "11111111-2222-4333-8444-555555555555",
		Lines:     decoded,
	})
	if err != nil {
		t.Fatal(err)
	}
	graph, report, err := Build(tree)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Validate(graph); err != nil {
		t.Fatalf("validate: %v", err)
	}
	return graph, report
}
