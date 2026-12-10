// Package agysession maps decoded Antigravity transcripts into the
// vendor-agnostic session.Graph model.
package agysession

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/danhper/isess/sessions/agytranscript"
	"github.com/danhper/isess/sessions/session"
	"github.com/danhper/isess/sessions/traceprocessing"
)

const vendorName = "antigravity"

// Report summarizes how Antigravity transcript steps were mapped.
type Report struct {
	TotalSteps int
	Mapped     int
	Notes      []string
}

// Build maps a decoded Antigravity transcript into a validated session.Graph.
func Build(tx *agytranscript.Transcript) (*session.Graph, *Report, error) {
	if tx == nil {
		return nil, nil, fmt.Errorf("nil antigravity transcript")
	}
	convID := tx.ConversationID
	if convID == "" && tx.Summary != nil {
		convID = tx.Summary.ConversationID
	}
	if convID == "" {
		convID = filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(tx.Path))))
	}
	if convID == "" || convID == "." {
		convID = "unknown"
	}

	ns := traceprocessing.NewIDNamespace(vendorName, convID)
	sessionID := ns.Mint("session")

	var startedAt, endedAt *time.Time
	updateBounds := func(ts *time.Time) {
		if ts == nil {
			return
		}
		if startedAt == nil || ts.Before(*startedAt) {
			t := *ts
			startedAt = &t
		}
		if endedAt == nil || ts.After(*endedAt) {
			t := *ts
			endedAt = &t
		}
	}

	sess := session.Session{
		ID:      sessionID,
		Outcome: session.OutcomeUnknown,
	}
	if tx.Summary != nil {
		if tx.Summary.Title != "" {
			title := tx.Summary.Title
			sess.Title = &title
		}
		if tx.Summary.WorkingDir != "" {
			wd := tx.Summary.WorkingDir
			sess.WorkingDir = &wd
		}
		if !tx.Summary.LastModifiedTime.IsZero() {
			t := tx.Summary.LastModifiedTime.UTC()
			endedAt = &t
		}
	}

	g := &session.Graph{}
	report := &Report{TotalSteps: len(tx.Steps)}

	if tx.TornFinalLine {
		report.Notes = append(report.Notes, "transcript had a torn final line")
	}

	var curInputID string
	inputOrd := 0
	var pendingToolUseIDs []string
	toolIndexByID := make(map[string]int)

	ensureInput := func(ts *time.Time, origin session.InputOrigin, text string) string {
		if curInputID != "" {
			return curInputID
		}
		inputOrd++
		id := ns.Mint("user_input", fmt.Sprintf("synthetic-%d", inputOrd))
		g.UserInputs = append(g.UserInputs, session.UserInput{
			ID:          id,
			SessionID:   sessionID,
			Ordinal:     inputOrd,
			Text:        text,
			TriggeredAt: ts,
			Kind:        session.KindOther,
			Origin:      origin,
			Metadata:    json.RawMessage(`{}`),
		})
		curInputID = id
		return id
	}

	for idx, step := range tx.Steps {
		var ts *time.Time
		if t, ok := step.ParsedTime(); ok {
			ts = &t
			updateBounds(ts)
		}
		stepKey := fmt.Sprintf("step-%d-%d", step.StepIndex, idx)

		switch step.Type {
		case "USER_INPUT":
			pendingToolUseIDs = nil
			inputOrd++
			uid := ns.Mint("user_input", stepKey)
			origin := session.OriginHuman
			kind := session.KindPrompt
			if strings.EqualFold(step.Source, "system") {
				origin = session.OriginSystem
				kind = session.KindOther
			}
			text, hadWrapper := cleanUserInput(step.Content)
			if hadWrapper && text == "" {
				origin = session.OriginSystem
				kind = session.KindOther
			}
			g.UserInputs = append(g.UserInputs, session.UserInput{
				ID:          uid,
				SessionID:   sessionID,
				Ordinal:     inputOrd,
				Text:        text,
				TriggeredAt: ts,
				Kind:        kind,
				Origin:      origin,
				Metadata:    json.RawMessage(`{}`),
			})
			curInputID = uid
			report.Mapped++

		case "SYSTEM_MESSAGE":
			if strings.TrimSpace(step.Content) == "" {
				continue
			}
			inputOrd++
			uid := ns.Mint("user_input", stepKey)
			g.UserInputs = append(g.UserInputs, session.UserInput{
				ID:          uid,
				SessionID:   sessionID,
				Ordinal:     inputOrd,
				Text:        step.Content,
				TriggeredAt: ts,
				Kind:        session.KindOther,
				Origin:      session.OriginSystem,
				Metadata:    json.RawMessage(`{}`),
			})
			curInputID = uid
			report.Mapped++

		case "PLANNER_RESPONSE":
			pendingToolUseIDs = nil
			uid := ensureInput(ts, session.OriginSystem, "")

			invID := ns.Mint("model_invocation", stepKey)
			var modelPtr *string
			if step.Model != "" {
				m := step.Model
				modelPtr = &m
			}
			total := step.InputTokens + step.OutputTokens + step.CacheReadTokens
			basis := session.TokenBasisUnknown
			if step.InputTokens > 0 || step.OutputTokens > 0 || step.CacheReadTokens > 0 {
				basis = session.TokenBasisReported
			}
			g.ModelInvocations = append(g.ModelInvocations, session.ModelInvocation{
				ID:              invID,
				SessionID:       sessionID,
				UserInputID:     uid,
				Model:           modelPtr,
				InputTokens:     max(0, step.InputTokens),
				OutputTokens:    max(0, step.OutputTokens),
				CacheReadTokens: max(0, step.CacheReadTokens),
				TotalTokens:     max(0, total),
				TokenBasis:      basis,
				StartedAt:       ts,
			})

			hasText := strings.TrimSpace(step.Content) != ""
			hasThinking := strings.TrimSpace(step.Thinking) != ""
			if hasText || hasThinking {
				msgID := ns.Mint("assistant_message", stepKey)
				am := session.AssistantMessage{
					ID:                msgID,
					SessionID:         sessionID,
					UserInputID:       uid,
					ModelInvocationID: invID,
					Timestamp:         ts,
				}
				if hasText {
					text := step.Content
					am.Text = &text
				}
				if hasThinking {
					if raw, err := json.Marshal(map[string]string{"thinking": step.Thinking}); err == nil {
						am.Content = raw
					}
				}
				g.AssistantMessages = append(g.AssistantMessages, am)
			}

			for tcIdx, tc := range step.ToolCalls {
				tuID := ns.Mint("tool_use", fmt.Sprintf("%s-tc-%d", stepKey, tcIdx))
				name := strings.TrimSpace(tc.Name)
				if name == "" {
					name = "unknown"
				}
				verb := classifyToolVerb(name)
				rawArgs := normalizeToolArgs(tc.Args)
				tu := session.ToolUse{
					ID:                tuID,
					SessionID:         sessionID,
					UserInputID:       uid,
					ModelInvocationID: invID,
					Name:              name,
					Verb:              verb,
					Input:             rawArgs,
					Status:            session.StatusNoResult,
					Metadata:          json.RawMessage(`{}`),
					Timestamp:         ts,
				}
				toolIndexByID[tuID] = len(g.ToolUses)
				g.ToolUses = append(g.ToolUses, tu)
				pendingToolUseIDs = append(pendingToolUseIDs, tuID)

				if verb.FileVerb() {
					if path := extractFilePath(rawArgs); path != "" {
						kind := session.TouchRead
						if verb == session.VerbEdit {
							kind = session.TouchEdit
						}
						tuIDCopy := tuID
						g.FileTouches = append(g.FileTouches, session.FileTouch{
							ID:          ns.Mint("file_touch", fmt.Sprintf("%s-tc-%d", stepKey, tcIdx)),
							ToolUseID:   &tuIDCopy,
							UserInputID: uid,
							SessionID:   sessionID,
							Path:        path,
							Kind:        kind,
						})
					}
				}
			}
			report.Mapped++

		case "GENERIC":
			if len(pendingToolUseIDs) == 0 {
				continue
			}
			tuID := pendingToolUseIDs[0]
			pendingToolUseIDs = pendingToolUseIDs[1:]
			status := session.StatusOK
			if strings.Contains(strings.ToUpper(step.Status), "ERROR") || strings.Contains(strings.ToUpper(step.Status), "FAILED") {
				status = session.StatusError
			}
			if pos, ok := toolIndexByID[tuID]; ok {
				g.ToolUses[pos].Status = status
			}
			uid := g.ToolUses[toolIndexByID[tuID]].UserInputID
			tr := session.ToolResult{
				ID:          ns.Mint("tool_result", stepKey),
				ToolUseID:   tuID,
				SessionID:   sessionID,
				UserInputID: uid,
				Status:      status,
				Timestamp:   ts,
			}
			if content := cleanToolOutput(step.Content); content != "" {
				if status == session.StatusError {
					errText := content
					tr.ErrorText = &errText
				} else {
					outText := content
					tr.OutputText = &outText
				}
			}
			g.ToolResults = append(g.ToolResults, tr)
			report.Mapped++
		}
	}

	sess.StartedAt = startedAt
	sess.EndedAt = endedAt
	g.Sessions = []session.Session{sess}

	var srcRef *string
	if tx.Path != "" {
		p := tx.Path
		srcRef = &p
	}
	g.VendorIDs = traceprocessing.AppendVendorID(
		g.VendorIDs, vendorName, sessionID, sessionID,
		session.EntitySession, "conversation_id", convID, srcRef,
	)

	if err := session.Validate(g); err != nil {
		return nil, report, fmt.Errorf("validating antigravity graph: %w", err)
	}
	return g, report, nil
}

func classifyToolVerb(name string) session.ToolVerb {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "read_file"), strings.Contains(n, "view_file"), strings.Contains(n, "list_dir"):
		return session.VerbRead
	case strings.Contains(n, "edit_file"), strings.Contains(n, "write_file"), strings.Contains(n, "replace_file"), strings.Contains(n, "write_to_file"):
		return session.VerbEdit
	case strings.Contains(n, "grep"), strings.Contains(n, "search"), strings.Contains(n, "find_by_name"), strings.Contains(n, "glob"):
		return session.VerbSearch
	case strings.Contains(n, "run_command"), strings.Contains(n, "bash"), strings.Contains(n, "exec"), strings.Contains(n, "terminal"):
		return session.VerbExecute
	case strings.Contains(n, "subagent"), strings.Contains(n, "swarm"):
		return session.VerbSpawnSubagent
	default:
		return session.VerbOther
	}
}

func extractFilePath(raw json.RawMessage) string {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, key := range []string{"Path", "path", "TargetFile", "AbsolutePath", "file_path", "FilePath"} {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// agyMetadataTags are XML blocks Antigravity appends/prepends around
// <USER_REQUEST> in USER_INPUT transcript steps.
var agyMetadataTags = []string{
	"ADDITIONAL_METADATA",
	"USER_SETTINGS_CHANGE",
}

// cleanUserInput unwraps Antigravity's <USER_REQUEST> envelope and strips
// outer metadata/settings XML blocks while leaving plain prompts intact.
func cleanUserInput(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return raw, false
	}

	hadWrapper := false
	// Repeatedly strip outer metadata blocks from the start or end so tags
	// inside the user's actual request text are never touched.
	for {
		stripped := false
		for _, tag := range agyMetadataTags {
			openTag := "<" + tag + ">"
			closeTag := "</" + tag + ">"
			if strings.HasPrefix(s, openTag) {
				if end := strings.Index(s, closeTag); end >= 0 {
					s = strings.TrimSpace(s[end+len(closeTag):])
					hadWrapper = true
					stripped = true
					continue
				}
			}
			if strings.HasSuffix(s, closeTag) {
				if start := strings.LastIndex(s, openTag); start >= 0 {
					s = strings.TrimSpace(s[:start])
					hadWrapper = true
					stripped = true
					continue
				}
			}
		}
		if !stripped {
			break
		}
	}

	const reqOpen = "<USER_REQUEST>"
	const reqClose = "</USER_REQUEST>"
	if strings.HasPrefix(s, reqOpen) && strings.HasSuffix(s, reqClose) {
		s = strings.TrimSpace(s[len(reqOpen) : len(s)-len(reqClose)])
		hadWrapper = true
	}

	if !hadWrapper {
		return raw, false
	}
	return s, true
}

// normalizeToolArgs unwraps Antigravity's double-encoded tool call arguments.
// In agy transcript.jsonl, args is a JSON object whose values are JSON-encoded
// strings (e.g. {"Path":"\"/repo/a.go\"","WaitMsBeforeAsync":"5000"}). Plain
// JSON objects are returned unchanged.
func normalizeToolArgs(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return json.RawMessage(`{}`)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) == 0 {
		return trimmed
	}

	decoded := make(map[string]json.RawMessage, len(obj))
	allJSONStrings := true
	anyChanged := false
	for k, v := range obj {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			allJSONStrings = false
			continue
		}
		inner := bytes.TrimSpace([]byte(s))
		if len(inner) > 0 && json.Valid(inner) {
			decoded[k] = inner
		} else {
			allJSONStrings = false
		}
	}

	out := make(map[string]json.RawMessage, len(obj))
	for k, v := range obj {
		if inner, ok := decoded[k]; ok && (allJSONStrings || (len(inner) >= 2 && inner[0] == '"' && inner[len(inner)-1] == '"')) {
			out[k] = inner
			anyChanged = true
		} else {
			out[k] = v
		}
	}
	if !anyChanged {
		return trimmed
	}
	marshaled, err := json.Marshal(out)
	if err != nil {
		return trimmed
	}
	return marshaled
}

// cleanToolOutput removes Antigravity's leading "Created At:" / "Completed At:"
// timestamp lines from GENERIC tool result content.
func cleanToolOutput(raw string) string {
	s := raw
	for {
		line, rest, hasNL := strings.Cut(s, "\n")
		trimmed := strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(trimmed, "Created At: ") || strings.HasPrefix(trimmed, "Completed At: ") {
			if !hasNL {
				return ""
			}
			s = rest
			continue
		}
		break
	}
	return s
}
