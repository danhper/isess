package sessions_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/sessions"
	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

func TestClaudeDiscoverAndParse(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "projects", "-repo-app")
	sid := "11111111-2222-3333-4444-555555555555"
	subDir := filepath.Join(projDir, sid, "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mainJSONL := strings.Join([]string{
		`{"type":"custom-title","customTitle":"Fix auth timeout"}`,
		`{"type":"user","uuid":"u1","sessionId":"` + sid + `","cwd":"/repo/app","gitBranch":"fix/auth","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"Why is auth timing out?"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"` + sid + `","timestamp":"2026-12-08T10:00:01Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5","usage":{"input_tokens":100,"output_tokens":5,"cache_read_input_tokens":20},"content":[{"type":"thinking","thinking":"Check auth.go"}]}}`,
		`{"type":"assistant","uuid":"a2","sessionId":"` + sid + `","timestamp":"2026-12-08T10:00:02Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5","usage":{"input_tokens":100,"output_tokens":40,"cache_read_input_tokens":20},"content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{"file_path":"/repo/app/auth.go"}}]}}`,
		`{"type":"user","uuid":"u2","sessionId":"` + sid + `","timestamp":"2026-12-08T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"package auth\nconst timeout = 1"}]}}`,
		`{"type":"assistant","uuid":"a3","sessionId":"` + sid + `","timestamp":"2026-12-08T10:00:04Z","message":{"id":"msg_2","role":"assistant","model":"claude-sonnet-4-5","usage":{"input_tokens":150,"output_tokens":30},"content":[{"type":"text","text":"The timeout was set to 1ms."}]}}`,
		`{"type":"assistant","truncated-partial-line`,
	}, "\n")
	if err := os.WriteFile(filepath.Join(projDir, sid+".jsonl"), []byte(mainJSONL), 0o644); err != nil {
		t.Fatal(err)
	}

	subJSONL := `{"type":"user","isSidechain":true,"agentId":"sub1","sessionId":"` + sid + `","timestamp":"2026-12-08T10:00:05Z","message":{"role":"user","content":"Check tests"}}` + "\n" +
		`{"type":"assistant","isSidechain":true,"agentId":"sub1","sessionId":"` + sid + `","timestamp":"2026-12-08T10:00:06Z","message":{"id":"msg_sub","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"Tests pass."}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(subDir, "agent-sub1.jsonl"), []byte(subJSONL), 0o644); err != nil {
		t.Fatal(err)
	}
	// Claude Code appends untimestamped metadata (last-prompt, cost-state) when a
	// session is exited or resumed, bumping the mtime long after the last message.
	bumped := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	for _, p := range []string{filepath.Join(projDir, sid+".jsonl"), filepath.Join(subDir, "agent-sub1.jsonl")} {
		if err := os.Chtimes(p, bumped, bumped); err != nil {
			t.Fatal(err)
		}
	}

	found, warns := sessions.DiscoverAll(sessions.DiscoverOptions{
		Agents:             []string{model.AgentClaudeCode},
		ClaudeProjectsDirs: []string{filepath.Join(tmp, "projects")},
	})
	if len(warns) != 0 || len(found) != 1 {
		t.Fatalf("DiscoverAll: found=%d warns=%v", len(found), warns)
	}
	if len(found[0].Files) != 2 {
		t.Fatalf("expected main + subagent file, got %d", len(found[0].Files))
	}

	b, err := sessions.Parse(found[0], model.FinalizeOptions{MachineID: "m1", MachineName: "box"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if b.Session.Title != "Fix auth timeout" || b.Session.GitBranch != "fix/auth" || b.Session.WorkspacePath != "/repo/app" {
		t.Fatalf("unexpected session metadata: %+v", b.Session)
	}
	if want := time.Date(2026, 12, 8, 10, 0, 6, 0, time.UTC).UnixMilli(); b.Session.UpdatedAt != want {
		t.Fatalf("UpdatedAt = %s, want last message %s (not the bumped mtime)",
			time.UnixMilli(b.Session.UpdatedAt).UTC(), time.UnixMilli(want).UTC())
	}
	// Streaming dedup on msg_1: 100+150=250 in, 40+30=70 out (NOT 100+100+150 / 5+40+30).
	if b.Session.InputTokens != 250 || b.Session.OutputTokens != 70 || b.Session.CacheReadTokens != 20 {
		t.Fatalf("unexpected tokens: in=%d out=%d cache=%d", b.Session.InputTokens, b.Session.OutputTokens, b.Session.CacheReadTokens)
	}
	if len(b.Session.FilesTouched) != 1 || b.Session.FilesTouched[0] != "/repo/app/auth.go" {
		t.Fatalf("FilesTouched = %v", b.Session.FilesTouched)
	}

	var sawTool, sawSubReply bool
	for _, m := range b.Messages {
		if m.Role == "tool" && m.ToolName == "Read" && strings.Contains(m.ToolSummary, "package auth") {
			sawTool = true
		}
		if m.Role == "assistant" && m.Content == "Tests pass." {
			sawSubReply = true
		}
	}
	if !sawTool || !sawSubReply {
		t.Fatalf("missing expected messages: sawTool=%v sawSubReply=%v msgs=%+v", sawTool, sawSubReply, b.Messages)
	}
}

func TestCodexDiscoverAndParseWithZstdAndSubagent(t *testing.T) {
	codexHome := t.TempDir()
	dayDir := filepath.Join(codexHome, "sessions", "2026", "12", "08")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rootLines := strings.Join([]string{
		`{"timestamp":"2026-12-08T10:00:00Z","type":"session_meta","payload":{"id":"thread-root","cwd":"/work/repo","git":{"branch":"main"}}}`,
		`{"timestamp":"2026-12-08T10:00:01Z","type":"turn_context","payload":{"model":"gpt-5.4","cwd":"/work/repo"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>...</environment_context>"}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Refactor config"}]}}`,
		`{"timestamp":"2026-12-08T10:00:02Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"Refactor config"}]}}}`,
		`{"timestamp":"2026-12-08T10:00:03Z","type":"event_msg","payload":{"type":"user_message","message":"Keep compatibility"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"Keep compatibility"}]}}}`,
		`{"type":"event_msg","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"Keep compatibility"}]}}}`,
		`{"timestamp":"2026-12-08T10:00:03Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"Inspecting config.go"}]}}`,
		`{"timestamp":"2026-12-08T10:00:04Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"*** Begin Patch\n*** Update File: /work/repo/config.go\n@@\n-old\n+new\n*** End Patch"}}`,
		`{"timestamp":"2026-12-08T10:00:05Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c1","output":"Success. Updated 1 file."}}`,
		`{"timestamp":"2026-12-08T10:00:06Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":80},"last_token_usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":80}}}}`,
		// Repeated total_token_usage must not double-count.
		`{"timestamp":"2026-12-08T10:00:07Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":80},"last_token_usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":80}}}}`,
		`{"timestamp":"2026-12-08T10:00:08Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Refactored config.go."}]}}`,
	}, "\n") + "\n"

	// Write root rollout compressed as .jsonl.zst to exercise zstd support.
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	zstData := enc.EncodeAll([]byte(rootLines), nil)
	enc.Close()
	if err := os.WriteFile(filepath.Join(dayDir, "rollout-2026-12-08T10-00-00-thread-root.jsonl.zst"), zstData, 0o644); err != nil {
		t.Fatal(err)
	}

	childLines := strings.Join([]string{
		`{"timestamp":"2026-12-08T10:00:09Z","type":"session_meta","payload":{"id":"thread-child","cwd":"/work/repo","source":{"subagent":{"thread_spawn":{"parent_thread_id":"thread-root","depth":1}}}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"Delegated task"}]}}}`,
		`{"timestamp":"2026-12-08T10:00:10Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Subagent verified build."}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dayDir, "rollout-2026-12-08T10-00-09-thread-child.jsonl"), []byte(childLines), 0o644); err != nil {
		t.Fatal(err)
	}

	found, warns := sessions.DiscoverAll(sessions.DiscoverOptions{
		Agents:        []string{model.AgentCodex},
		CodexHomeDirs: []string{codexHome},
	})
	if len(warns) != 0 || len(found) != 1 {
		t.Fatalf("DiscoverAll: found=%d warns=%v", len(found), warns)
	}
	if found[0].SessionID != "thread-root" || len(found[0].Files) != 2 {
		t.Fatalf("expected thread-root with 2 files, got %+v", found[0])
	}

	b, err := sessions.Parse(found[0], model.FinalizeOptions{MachineID: "m1"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if b.Session.Title != "Refactor config" || b.Session.Model != "gpt-5.4" || b.Session.GitBranch != "main" {
		t.Fatalf("unexpected session: %+v", b.Session)
	}
	if b.Session.InputTokens != 500 || b.Session.OutputTokens != 80 || b.Session.CacheReadTokens != 100 {
		t.Fatalf("unexpected tokens: in=%d out=%d cache=%d", b.Session.InputTokens, b.Session.OutputTokens, b.Session.CacheReadTokens)
	}
	if len(b.Session.FilesTouched) != 1 || b.Session.FilesTouched[0] != "/work/repo/config.go" {
		t.Fatalf("FilesTouched = %v", b.Session.FilesTouched)
	}
	var sawThinking, sawChild bool
	var prompts []string
	for _, m := range b.Messages {
		if m.Role == "user" {
			prompts = append(prompts, m.Content)
		}
		if m.Thinking == "Inspecting config.go" {
			sawThinking = true
		}
		if m.Content == "Subagent verified build." {
			sawChild = true
		}
	}
	if strings.Join(prompts, "|") != "Refactor config|Keep compatibility|Keep compatibility" {
		t.Fatalf("unexpected Codex prompts: %q", prompts)
	}
	if !sawThinking || !sawChild {
		t.Fatalf("sawThinking=%v sawChild=%v msgs=%+v", sawThinking, sawChild, b.Messages)
	}
}

func TestCursorIDEAndCLIDiscoverAndParse(t *testing.T) {
	tmp := t.TempDir()

	// 1. Cursor IDE SQLite store (inside a read-only dir to exercise temp-copy fallback).
	dbDir := filepath.Join(tmp, "cursor-ro")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	vscdb := filepath.Join(dbDir, "state.vscdb")
	db, err := sql.Open("sqlite", vscdb)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
CREATE TABLE composerHeaders (composerId TEXT PRIMARY KEY, createdAt INTEGER, lastUpdatedAt INTEGER, isSubagent INTEGER, value BLOB);
CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB);
`)
	if err != nil {
		t.Fatal(err)
	}

	nowMs := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).UnixMilli()
	headerVal, _ := json.Marshal(map[string]any{
		"name": "Cursor IDE Chat",
		"workspaceIdentifier": map[string]any{
			"uri": map[string]any{"fsPath": "/work/cursor-proj"},
		},
	})
	_, _ = db.Exec(`INSERT INTO composerHeaders VALUES ('comp-1', ?, ?, 0, ?)`, nowMs-5000, nowMs, headerVal)
	_, _ = db.Exec(`INSERT INTO composerHeaders VALUES ('comp-sub', ?, ?, 1, '{}')`, nowMs-4000, nowMs-1000)

	comp1, _ := json.Marshal(map[string]any{
		"composerId":          "comp-1",
		"createdAt":           nowMs - 5000,
		"lastUpdatedAt":       nowMs,
		"createdOnBranch":     "feat/cursor",
		"subagentComposerIds": []string{"comp-sub"},
		"modelConfig":         map[string]any{"modelName": "claude-4-sonnet"},
		"fullConversationHeadersOnly": []map[string]any{
			{"bubbleId": "b1", "type": 1},
			{"bubbleId": "b2", "type": 2},
		},
	})
	compSub, _ := json.Marshal(map[string]any{
		"composerId": "comp-sub",
		"fullConversationHeadersOnly": []map[string]any{
			{"bubbleId": "bs1", "type": 2},
		},
	})
	b1, _ := json.Marshal(map[string]any{"type": 1, "text": "Inspect main.go", "createdAt": "2026-12-08T11:59:55Z"})
	b2, _ := json.Marshal(map[string]any{
		"type":       2,
		"text":       "Looked at main.go.",
		"thinking":   map[string]any{"text": "Reading main.go first"},
		"tokenCount": map[string]any{"inputTokens": 200, "outputTokens": 50},
		"toolFormerData": map[string]any{
			"name":   "read_file",
			"status": "completed",
			"params": `{"relative_workspace_path":"main.go"}`,
			"result": `"package main"`,
		},
	})
	bs1, _ := json.Marshal(map[string]any{"type": 2, "text": "Subagent notes"})

	_, _ = db.Exec(`INSERT INTO cursorDiskKV VALUES ('composerData:comp-1', ?)`, comp1)
	_, _ = db.Exec(`INSERT INTO cursorDiskKV VALUES ('composerData:comp-sub', ?)`, compSub)
	_, _ = db.Exec(`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-1:b1', ?)`, b1)
	_, _ = db.Exec(`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-1:b2', ?)`, b2)
	_, _ = db.Exec(`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-sub:bs1', ?)`, bs1)
	db.Close()

	// Make DB directory read-only so WAL/SHM creation would fail without fallback.
	if err := os.Chmod(dbDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dbDir, 0o755) })

	// 2. Cursor Agent CLI JSONL transcript
	cliProj := filepath.Join(tmp, "cursor-projects")
	cliDir := filepath.Join(cliProj, "work-cli", "agent-transcripts", "cli-sess-1")
	if err := os.MkdirAll(cliDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cliJSONL := `{"role":"user","message":{"content":[{"type":"text","text":"Hello Cursor CLI"}]}}` + "\n" +
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Hi from CLI"},{"type":"tool_use","name":"bash","input":{"command":"ls"}}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(cliDir, "cli-sess-1.jsonl"), []byte(cliJSONL), 0o644); err != nil {
		t.Fatal(err)
	}

	found, warns := sessions.DiscoverAll(sessions.DiscoverOptions{
		Agents:             []string{model.AgentCursor},
		CursorStorePaths:   []string{vscdb},
		CursorProjectsDirs: []string{cliProj},
	})
	if len(warns) != 0 || len(found) != 2 {
		t.Fatalf("DiscoverAll: found=%d warns=%v", len(found), warns)
	}

	byID := map[string]*model.SessionBundle{}
	for _, d := range found {
		b, err := sessions.Parse(d, model.FinalizeOptions{MachineID: "m1"})
		if err != nil {
			t.Fatalf("Parse %s: %v", d.SessionID, err)
		}
		byID[d.SessionID] = b
	}

	ide := byID["comp-1"]
	if ide == nil || ide.Session.Title != "Cursor IDE Chat" || ide.Session.GitBranch != "feat/cursor" || ide.Session.InputTokens != 200 {
		t.Fatalf("unexpected IDE bundle: %+v", ide)
	}
	if len(ide.Session.FilesTouched) != 1 || ide.Session.FilesTouched[0] != "/work/cursor-proj/main.go" {
		t.Fatalf("IDE FilesTouched = %v", ide.Session.FilesTouched)
	}
	cliB := byID["cli-sess-1"]
	if cliB == nil || cliB.Session.Title != "Hello Cursor CLI" || cliB.Session.MessageCount != 3 {
		t.Fatalf("unexpected CLI bundle: %+v", cliB)
	}
}

func TestAntigravityOrcaContainerAndSummariesDB(t *testing.T) {
	tmp := t.TempDir()
	container := filepath.Join(tmp, "agy-sessions")
	root := filepath.Join(container, "hash-abc")
	logDir := filepath.Join(root, "brain", "conv-1", ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Write conversation_summaries.db
	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT, last_modified_time TEXT, workspace_uris TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO conversation_summaries VALUES ('conv-1', 'Summary Title', '2026-12-08T15:00:00Z', '["file:///work/agy-repo"]')`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	tx := `{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","created_at":"2026-12-08T14:59:00Z","content":"<USER_REQUEST>\nCheck status\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-08T14:59:05Z","model":"gemini-4","input_tokens":300,"output_tokens":45,"content":"All green."}` + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(tx), 0o644); err != nil {
		t.Fatal(err)
	}

	if !sessions.IsAntigravityContainer(container) {
		t.Fatalf("expected %s to be recognized as container", container)
	}
	expanded := sessions.ExpandAntigravityRoots([]string{container})
	if len(expanded) != 1 || expanded[0] != root {
		t.Fatalf("ExpandAntigravityRoots = %v, want [%s]", expanded, root)
	}

	found, warns := sessions.DiscoverAll(sessions.DiscoverOptions{
		Agents:           []string{model.AgentAntigravity},
		AntigravityRoots: []string{container},
	})
	if len(warns) != 0 || len(found) != 1 {
		t.Fatalf("DiscoverAll: found=%d warns=%v", len(found), warns)
	}

	b, err := sessions.Parse(found[0], model.FinalizeOptions{MachineID: "m1"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if b.Session.Title != "Summary Title" || b.Session.WorkspacePath != "/work/agy-repo" || b.Session.Model != "gemini-4" {
		t.Fatalf("unexpected Antigravity session: %+v", b.Session)
	}
	if b.Session.MessageCount != 2 || b.Messages[0].Content != "Check status" || b.Messages[1].Content != "All green." {
		t.Fatalf("unexpected messages: %+v", b.Messages)
	}
}

func TestAntigravityPrefersFullTranscript(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "antigravity-cli")
	logDir := filepath.Join(root, "brain", "conv-full", ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}

	compact := `{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","created_at":"2026-12-09T10:00:00Z","content":"<USER_REQUEST>\nShow full output\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T10:00:01Z","model":"gemini-4","content":"truncated <truncated 5000 bytes>","truncated_fields":["content"]}` + "\n"
	full := `{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","created_at":"2026-12-09T10:00:00Z","content":"<USER_REQUEST>\nShow full output\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T10:00:01Z","model":"gemini-4","content":"complete untruncated reply","tool_calls":[{"name":"edit_file","args":{"Path":"/work/config.json","Target":"\"old\"","Replacement":"\"new\""}}]}` + "\n" +
		`{"step_index":2,"type":"GENERIC","status":"DONE","created_at":"2026-12-09T10:00:02Z","content":"Created At: 2026-12-09T10:00:02Z\nCompleted At: 2026-12-09T10:00:02Z\nfull tool output"}` + "\n"

	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(compact), 0o644); err != nil {
		t.Fatal(err)
	}
	fullPath := filepath.Join(logDir, "transcript_full.jsonl")
	if err := os.WriteFile(fullPath, []byte(full), 0o644); err != nil {
		t.Fatal(err)
	}

	found, warns := sessions.DiscoverAll(sessions.DiscoverOptions{
		Agents:           []string{model.AgentAntigravity},
		AntigravityRoots: []string{root},
	})
	if len(warns) != 0 || len(found) != 1 {
		t.Fatalf("DiscoverAll: found=%d warns=%v", len(found), warns)
	}
	if found[0].Path != fullPath {
		t.Fatalf("discovered Path = %q, want %q", found[0].Path, fullPath)
	}

	b, err := sessions.Parse(found[0], model.FinalizeOptions{
		MachineID:      "m1",
		KeepToolInput:  true,
		KeepToolOutput: true,
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if b.Session.SourcePath != fullPath {
		t.Fatalf("SourcePath = %q, want %q", b.Session.SourcePath, fullPath)
	}
	if b.Session.MessageCount != 3 {
		t.Fatalf("MessageCount = %d, want 3", b.Session.MessageCount)
	}
	if b.Messages[1].Content != "complete untruncated reply" {
		t.Fatalf("assistant content = %q, want untruncated reply", b.Messages[1].Content)
	}
	// Native quoted JSON string args in transcript_full.jsonl must not be stripped.
	if !strings.Contains(b.Messages[2].ToolInput, `"old"`) || !strings.Contains(b.Messages[2].ToolInput, `"new"`) {
		t.Fatalf("ToolInput lost literal quotes: %q", b.Messages[2].ToolInput)
	}
	if b.Messages[2].ToolOutput != "full tool output" {
		t.Fatalf("ToolOutput = %q, want %q", b.Messages[2].ToolOutput, "full tool output")
	}
}
