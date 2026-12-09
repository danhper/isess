// Package cursorcli discovers and maps Cursor Agent CLI JSONL transcripts
// stored under ~/.cursor/projects/*/agent-transcripts/*/*.jsonl.
package cursorcli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/danhper/indexed-sessions/sessions/session"
	"github.com/danhper/indexed-sessions/sessions/traceprocessing"
)

const vendorName = "cursor"

type lineRecord struct {
	Role    string `json:"role,omitempty"`
	Type    string `json:"type,omitempty"`
	Status  string `json:"status,omitempty"`
	Error   string `json:"error,omitempty"`
	Message *struct {
		Content []contentBlock `json:"content"`
	} `json:"message,omitempty"`
}

type contentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

// DiscoveredFile represents one Cursor Agent CLI transcript JSONL file.
type DiscoveredFile struct {
	SessionID  string
	Path       string
	WorkingDir string
	ModifiedAt time.Time
}

// DefaultProjectsDir returns ~/.cursor/projects if it exists.
func DefaultProjectsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	p := filepath.Join(home, ".cursor", "projects")
	if info, err := os.Stat(p); err == nil && info.IsDir() {
		return p
	}
	return ""
}

// Discover finds Cursor Agent CLI transcript JSONL files under projectsDir
// modified at or after since.
func Discover(projectsDir string, since time.Time) ([]DiscoveredFile, error) {
	if projectsDir == "" {
		projectsDir = DefaultProjectsDir()
	}
	if projectsDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []DiscoveredFile
	for _, proj := range entries {
		if !proj.IsDir() {
			continue
		}
		txRoot := filepath.Join(projectsDir, proj.Name(), "agent-transcripts")
		txDirs, err := os.ReadDir(txRoot)
		if err != nil {
			continue
		}
		wd := decodeProjectSlug(proj.Name())
		for _, td := range txDirs {
			if !td.IsDir() {
				continue
			}
			sessionID := td.Name()
			jsonlPath := filepath.Join(txRoot, sessionID, sessionID+".jsonl")
			info, err := os.Stat(jsonlPath)
			if err != nil || info.IsDir() {
				continue
			}
			mod := info.ModTime().UTC()
			if !since.IsZero() && mod.Before(since) {
				continue
			}
			out = append(out, DiscoveredFile{
				SessionID:  sessionID,
				Path:       jsonlPath,
				WorkingDir: wd,
				ModifiedAt: mod,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModifiedAt.Equal(out[j].ModifiedAt) {
			return out[i].ModifiedAt.Before(out[j].ModifiedAt)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out, nil
}

// BuildFile reads and maps a Cursor Agent CLI JSONL transcript into a session.Graph.
func BuildFile(path, sessionID, workingDir string, modifiedAt time.Time) (*session.Graph, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	return Build(f, path, sessionID, workingDir, modifiedAt)
}

// Build decodes a Cursor Agent CLI JSONL stream into a validated session.Graph.
func Build(r io.Reader, path, nativeID, workingDir string, modifiedAt time.Time) (*session.Graph, error) {
	if nativeID == "" {
		nativeID = "unknown"
	}
	ns := traceprocessing.NewIDNamespace(vendorName, "cli-"+nativeID)
	sessionID := ns.Mint("session")

	br := bufio.NewReaderSize(r, 64*1024)
	g := &session.Graph{}
	var curInputID string
	inputOrd := 0
	lineIdx := 0

	var tsPtr *time.Time
	if !modifiedAt.IsZero() {
		t := modifiedAt.UTC()
		tsPtr = &t
	}

	for {
		line, err := br.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		eof := errors.Is(err, io.EOF)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			lineIdx++
			var rec lineRecord
			if uerr := json.Unmarshal(trimmed, &rec); uerr != nil {
				if eof {
					break
				}
				return nil, fmt.Errorf("line %d: %w", lineIdx, uerr)
			}
			key := fmt.Sprintf("line-%d", lineIdx)
			switch rec.Role {
			case "user":
				text := extractTextBlocks(rec)
				inputOrd++
				uid := ns.Mint("user_input", key)
				g.UserInputs = append(g.UserInputs, session.UserInput{
					ID:          uid,
					SessionID:   sessionID,
					Ordinal:     inputOrd,
					Text:        text,
					TriggeredAt: tsPtr,
					Kind:        session.KindPrompt,
					Origin:      session.OriginHuman,
					Metadata:    json.RawMessage(`{}`),
				})
				curInputID = uid
			case "assistant":
				if curInputID == "" {
					inputOrd++
					uid := ns.Mint("user_input", "synthetic-"+key)
					g.UserInputs = append(g.UserInputs, session.UserInput{
						ID:        uid,
						SessionID: sessionID,
						Ordinal:   inputOrd,
						Kind:      session.KindOther,
						Origin:    session.OriginSystem,
						Metadata:  json.RawMessage(`{}`),
					})
					curInputID = uid
				}
				invID := ns.Mint("model_invocation", key)
				g.ModelInvocations = append(g.ModelInvocations, session.ModelInvocation{
					ID:          invID,
					SessionID:   sessionID,
					UserInputID: curInputID,
					TokenBasis:  session.TokenBasisUnknown,
					StartedAt:   tsPtr,
				})
				if text := extractTextBlocks(rec); strings.TrimSpace(text) != "" {
					tCopy := text
					g.AssistantMessages = append(g.AssistantMessages, session.AssistantMessage{
						ID:                ns.Mint("assistant_message", key),
						SessionID:         sessionID,
						UserInputID:       curInputID,
						ModelInvocationID: invID,
						Text:              &tCopy,
						Timestamp:         tsPtr,
					})
				}
				if rec.Message != nil {
					for bi, b := range rec.Message.Content {
						if b.Type != "tool_use" || b.Name == "" {
							continue
						}
						raw := b.Input
						if len(raw) == 0 {
							raw = json.RawMessage(`{}`)
						}
						g.ToolUses = append(g.ToolUses, session.ToolUse{
							ID:                ns.Mint("tool_use", fmt.Sprintf("%s-%d", key, bi)),
							SessionID:         sessionID,
							UserInputID:       curInputID,
							ModelInvocationID: invID,
							Name:              b.Name,
							Verb:              session.VerbOther,
							Input:             raw,
							Status:            session.StatusNoResult,
							Metadata:          json.RawMessage(`{}`),
							Timestamp:         tsPtr,
						})
					}
				}
			}
		}
		if eof {
			break
		}
	}

	sess := session.Session{
		ID:        sessionID,
		StartedAt: tsPtr,
		EndedAt:   tsPtr,
		Outcome:   session.OutcomeUnknown,
	}
	if workingDir != "" {
		wd := workingDir
		sess.WorkingDir = &wd
	}
	g.Sessions = []session.Session{sess}

	var srcRef *string
	if path != "" {
		p := path
		srcRef = &p
	}
	g.VendorIDs = traceprocessing.AppendVendorID(
		g.VendorIDs, vendorName, sessionID, sessionID,
		session.EntitySession, "cli_transcript_id", nativeID, srcRef,
	)

	if err := session.Validate(g); err != nil {
		return nil, fmt.Errorf("validating cursor cli graph: %w", err)
	}
	return g, nil
}

func extractTextBlocks(rec lineRecord) string {
	if rec.Message == nil {
		return ""
	}
	var parts []string
	for _, b := range rec.Message.Content {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// decodeProjectSlug best-effort reconstructs a path from Cursor's project dir
// slug (e.g. "Users-daniel-workspace-foo" -> "/Users/daniel/workspace/foo").
func decodeProjectSlug(slug string) string {
	if slug == "" {
		return ""
	}
	candidate := "/" + strings.ReplaceAll(slug, "-", "/")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return "/" + slug
}
