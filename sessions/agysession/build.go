// Package agysession maps decoded Antigravity transcripts into the
// vendor-agnostic session.Graph model.
package agysession

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/danhper/indexed-sessions/sessions/agytranscript"
	"github.com/danhper/indexed-sessions/sessions/session"
	"github.com/danhper/indexed-sessions/sessions/traceprocessing"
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
			if strings.EqualFold(step.Source, "system") {
				origin = session.OriginSystem
			}
			g.UserInputs = append(g.UserInputs, session.UserInput{
				ID:          uid,
				SessionID:   sessionID,
				Ordinal:     inputOrd,
				Text:        step.Content,
				TriggeredAt: ts,
				Kind:        session.KindPrompt,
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
			total := step.InputTokens + step.OutputTokens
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
				verb := classifyToolVerb(tc.Name)
				rawArgs := tc.Args
				if len(rawArgs) == 0 {
					rawArgs = json.RawMessage(`{}`)
				}
				tu := session.ToolUse{
					ID:                tuID,
					SessionID:         sessionID,
					UserInputID:       uid,
					ModelInvocationID: invID,
					Name:              tc.Name,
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
			if step.Content != "" {
				if status == session.StatusError {
					errText := step.Content
					tr.ErrorText = &errText
				} else {
					outText := step.Content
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
