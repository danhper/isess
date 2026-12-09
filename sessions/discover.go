// Package sessions provides unified discovery and transcript mapping across
// Claude Code, Codex, Cursor (IDE + Agent CLI), and Antigravity into the
// vendor-agnostic session.Graph model.
//
// This package tree is intentionally self-contained (zero imports from
// internal/) so it can be extracted into a standalone shared Go module later.
package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/danhper/indexed-sessions/sessions/agysession"
	"github.com/danhper/indexed-sessions/sessions/agytranscript"
	"github.com/danhper/indexed-sessions/sessions/claudesession"
	"github.com/danhper/indexed-sessions/sessions/claudetranscript"
	"github.com/danhper/indexed-sessions/sessions/codexsession"
	"github.com/danhper/indexed-sessions/sessions/codextranscript"
	"github.com/danhper/indexed-sessions/sessions/collector/claudecode"
	collectcodex "github.com/danhper/indexed-sessions/sessions/collector/codex"
	collectcursor "github.com/danhper/indexed-sessions/sessions/collector/cursor"
	"github.com/danhper/indexed-sessions/sessions/collector/model"
	"github.com/danhper/indexed-sessions/sessions/cursorcli"
	"github.com/danhper/indexed-sessions/sessions/cursorsession"
	"github.com/danhper/indexed-sessions/sessions/cursortranscript"
	"github.com/danhper/indexed-sessions/sessions/session"
	"github.com/danhper/indexed-sessions/sessions/vendors"
)

// KindCursorCLITranscript tags a Cursor Agent CLI JSONL transcript file inside
// model.SessionFile.Kind so Map dispatches it to cursorcli.
const KindCursorCLITranscript model.FileKind = "cursor_cli_transcript"

// KindAgySummary tags an encoded agytranscript.Summary JSON blob attached to an
// Antigravity model.Session.
const KindAgySummary model.FileKind = "agy_summary"

// ErrUnbalanced reports that a mapper could not account for every input line
// or record.
var ErrUnbalanced = errors.New("unbalanced transcript accounting")

// AllSources lists every agent supported by DiscoverAll.
var AllSources = []vendors.Slug{
	vendors.ClaudeCode,
	vendors.Codex,
	vendors.Cursor,
	vendors.Antigravity,
}

// DiscoverOptions controls machine-wide session discovery across agents.
type DiscoverOptions struct {
	Sources            []vendors.Slug // empty means AllSources
	Since              time.Time      // zero means all history
	ClaudeProjectsDir  string         // override ~/.claude/projects (single)
	ClaudeProjectsDirs []string       // override ~/.claude/projects (multiple)
	CodexHomeDir       string         // override ~/.codex (single)
	CodexHomeDirs      []string       // override ~/.codex (multiple)
	CursorStorePaths   []string       // override Cursor state.vscdb paths
	CursorProjectsDir  string         // override ~/.cursor/projects (single)
	CursorProjectsDirs []string       // override ~/.cursor/projects (multiple)
	AntigravityRoots   []string       // override Antigravity app-data roots
	IncludeAgentRuns   bool           // include temporary baum-agent-run-* sessions
	NoDefaults         bool           // when true, empty dir fields do not fall back to env/OS defaults
}

func (o DiscoverOptions) wants(s vendors.Slug) bool {
	return len(o.Sources) == 0 || slices.Contains(o.Sources, s)
}

// DiscoverAll scans local agent stores across the machine (not limited to one
// git repository) and returns discovered sessions ordered by ModifiedAt.
func DiscoverAll(opts DiscoverOptions) ([]model.Session, model.ScanReport, error) {
	var out []model.Session
	var report model.ScanReport

	if opts.wants(vendors.ClaudeCode) {
		claudeDirs := combineDirs(opts.ClaudeProjectsDir, opts.ClaudeProjectsDirs)
		cs, rep, err := discoverClaude(claudeDirs, opts.Since, opts.IncludeAgentRuns, opts.NoDefaults)
		if err != nil {
			report.Add("claude", fmt.Sprintf("claude discovery: %v", err))
		} else {
			out = append(out, cs...)
			report.Merge(rep)
		}
	}

	if opts.wants(vendors.Codex) {
		codexDirs := combineDirs(opts.CodexHomeDir, opts.CodexHomeDirs)
		cs, rep, err := discoverCodex(codexDirs, opts.Since, opts.IncludeAgentRuns, opts.NoDefaults)
		if err != nil {
			report.Add("codex", fmt.Sprintf("codex discovery: %v", err))
		} else {
			out = append(out, cs...)
			report.Merge(rep)
		}
	}

	if opts.wants(vendors.Cursor) {
		cursorProjDirs := combineDirs(opts.CursorProjectsDir, opts.CursorProjectsDirs)
		cs, rep, err := discoverCursor(opts.CursorStorePaths, cursorProjDirs, opts.Since, opts.NoDefaults)
		if err != nil {
			report.Add("cursor", fmt.Sprintf("cursor discovery: %v", err))
		} else {
			out = append(out, cs...)
			report.Merge(rep)
		}
	}

	if opts.wants(vendors.Antigravity) {
		cs, rep, err := discoverAntigravity(opts.AntigravityRoots, opts.Since, opts.NoDefaults)
		if err != nil {
			report.Add("antigravity", fmt.Sprintf("antigravity discovery: %v", err))
		} else {
			out = append(out, cs...)
			report.Merge(rep)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModifiedAt.Equal(out[j].ModifiedAt) {
			return out[i].ModifiedAt.Before(out[j].ModifiedAt)
		}
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out, report, nil
}

// Map decodes and maps one discovered session into a validated session.Graph.
func Map(s model.Session) (*session.Graph, []string, error) {
	switch s.Source {
	case vendors.ClaudeCode:
		tree, err := claudetranscript.DecodeLocalFiles(model.Files(s.Files))
		if err != nil {
			return nil, nil, fmt.Errorf("reading Claude Code transcripts: %w", err)
		}
		graph, report, err := claudesession.BuildWith(tree, claudesession.BuildOptions{Survey: false})
		if err != nil {
			return nil, nil, fmt.Errorf("mapping Claude Code session: %w", err)
		}
		if !report.Lines.Balanced() {
			return nil, nil, fmt.Errorf("%w: %d of %d Claude transcript lines", ErrUnbalanced, report.Lines.Accounted(), report.Lines.Total)
		}
		return graph, slices.Concat(s.Warnings, report.Notes), nil

	case vendors.Codex:
		tree, err := codextranscript.DecodeLocalFiles(model.Files(s.Files))
		if err != nil {
			return nil, nil, fmt.Errorf("reading Codex rollouts: %w", err)
		}
		graph, report, err := codexsession.Build(tree)
		if err != nil {
			return nil, nil, fmt.Errorf("mapping Codex session: %w", err)
		}
		if !report.Records.Balanced() {
			return nil, nil, fmt.Errorf("%w: %d of %d Codex rollout records", ErrUnbalanced, report.Records.Accounted(), report.Records.Total)
		}
		if report.UnsupportedTurns > 0 {
			return nil, nil, fmt.Errorf("%w: %d unsupported Codex turns", ErrUnbalanced, report.UnsupportedTurns)
		}
		return graph, slices.Concat(s.Warnings, report.Notes), nil

	case vendors.Cursor:
		if len(s.Files) == 0 {
			return nil, nil, errors.New("cursor session has no files")
		}
		if s.Files[0].Kind == KindCursorCLITranscript {
			graph, err := cursorcli.BuildFile(s.Files[0].Path, s.SessionID, s.WorkingDir, s.ModifiedAt)
			if err != nil {
				return nil, nil, fmt.Errorf("mapping Cursor CLI transcript: %w", err)
			}
			return graph, s.Warnings, nil
		}
		if s.Files[0].Data == nil {
			return nil, nil, errors.New("cursor session carries no composer tree payload")
		}
		tree, err := cursortranscript.DecodeTreePayload(s.Files[0].Data)
		if err != nil {
			return nil, nil, fmt.Errorf("reading Cursor tree: %w", err)
		}
		graph, report, err := cursorsession.Build(tree)
		if err != nil {
			return nil, nil, fmt.Errorf("mapping Cursor session: %w", err)
		}
		if !report.Bubbles.Balanced() {
			return nil, nil, fmt.Errorf("%w: %d of %d Cursor bubbles", ErrUnbalanced, report.Bubbles.Accounted(), report.Bubbles.Total)
		}
		return graph, slices.Concat(s.Warnings, report.Notes), nil

	case vendors.Antigravity:
		var txPath string
		var summary *agytranscript.Summary
		for _, f := range s.Files {
			switch f.Kind {
			case model.KindTranscript:
				txPath = f.Path
			case KindAgySummary:
				var sum agytranscript.Summary
				if json.Unmarshal(f.Data, &sum) == nil {
					summary = &sum
				}
			}
		}
		if txPath == "" {
			return nil, nil, errors.New("antigravity session has no transcript file")
		}
		steps, torn, err := agytranscript.DecodeFile(txPath)
		if err != nil {
			return nil, nil, fmt.Errorf("reading Antigravity transcript: %w", err)
		}
		graph, report, err := agysession.Build(&agytranscript.Transcript{
			ConversationID: s.SessionID,
			Path:           txPath,
			Summary:        summary,
			Steps:          steps,
			TornFinalLine:  torn,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("mapping Antigravity session: %w", err)
		}
		return graph, slices.Concat(s.Warnings, report.Notes), nil

	default:
		return nil, nil, fmt.Errorf("unsupported session source %q", s.Source)
	}
}

func combineDirs(single string, many []string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		c := filepath.Clean(p)
		if seen[c] {
			return
		}
		seen[c] = true
		out = append(out, c)
	}
	add(single)
	for _, p := range many {
		add(p)
	}
	return out
}

func discoverClaude(projectsDirs []string, since time.Time, includeAgentRuns, noDefaults bool) ([]model.Session, model.ScanReport, error) {
	var rep model.ScanReport
	if len(projectsDirs) == 0 && !noDefaults {
		if env := os.Getenv("CLAUDE_CONFIG_DIR"); env != "" {
			projectsDirs = []string{filepath.Join(env, "projects")}
		} else if home, err := os.UserHomeDir(); err == nil {
			projectsDirs = []string{filepath.Join(home, ".claude", "projects")}
		}
	}
	var out []model.Session
	seenIDs := map[string]bool{}
	for _, projectsDir := range projectsDirs {
		if projectsDir == "" {
			continue
		}
		info, err := os.Stat(projectsDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			rep.Add(projectsDir, err.Error())
			continue
		}
		if !info.IsDir() {
			continue
		}
		entries, err := os.ReadDir(projectsDir)
		if err != nil {
			rep.Add(projectsDir, err.Error())
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if !includeAgentRuns && strings.Contains(entry.Name(), model.AgentRunDirPrefix) {
				continue
			}
			dirPath := filepath.Join(projectsDir, entry.Name())
			files, err := os.ReadDir(dirPath)
			if err != nil {
				rep.Add(dirPath, err.Error())
				continue
			}
			for _, f := range files {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
					continue
				}
				sid := strings.TrimSuffix(f.Name(), ".jsonl")
				if seenIDs[sid] {
					continue
				}
				mainPath := filepath.Join(dirPath, f.Name())
				finfo, err := f.Info()
				if err != nil {
					continue
				}
				mod := finfo.ModTime().UTC()
				if !since.IsZero() && mod.Before(since) {
					continue
				}
				sessionFiles := claudecode.SessionFiles(mainPath)
				for _, sf := range sessionFiles {
					if sf.Path != "" {
						if sinfo, err := os.Stat(sf.Path); err == nil && sinfo.ModTime().UTC().After(mod) {
							mod = sinfo.ModTime().UTC()
						}
					}
				}
				seenIDs[sid] = true
				out = append(out, model.Session{
					Source:     vendors.ClaudeCode,
					Path:       mainPath,
					SessionID:  sid,
					ModifiedAt: mod,
					Files:      sessionFiles,
				})
			}
		}
	}
	return out, rep, nil
}

func discoverCodex(codexHomes []string, since time.Time, includeAgentRuns, noDefaults bool) ([]model.Session, model.ScanReport, error) {
	var rep model.ScanReport
	if len(codexHomes) == 0 && !noDefaults {
		if env := os.Getenv("CODEX_HOME"); env != "" {
			codexHomes = []string{env}
		} else if home, err := os.UserHomeDir(); err == nil {
			codexHomes = []string{filepath.Join(home, ".codex")}
		}
	}
	var out []model.Session
	seenIDs := map[string]bool{}
	for _, codexHome := range codexHomes {
		if codexHome == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(codexHome, "sessions")); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			rep.Add(codexHome, err.Error())
			continue
		}
		entries, scanRep, err := collectcodex.ScanStoreBestEffort(codexHome)
		for _, p := range scanRep.SkippedPaths {
			rep.Add(p, "codex rollout skipped")
		}
		if err != nil {
			rep.Add(codexHome, err.Error())
			continue
		}
		tree := collectcodex.NewTree(entries)
		for _, entry := range entries {
			if entry.Meta == nil || entry.Class != codextranscript.ThreadRoot {
				continue
			}
			if seenIDs[entry.Meta.ID] {
				continue
			}
			if !includeAgentRuns && model.IsAgentRun(entry.Meta.CWD) {
				continue
			}
			info, err := os.Stat(entry.Path)
			if err != nil {
				continue
			}
			mod := info.ModTime().UTC()
			if !since.IsZero() && mod.Before(since) {
				continue
			}
			files, err := tree.Find(entry)
			var warnings []string
			if err != nil {
				files = collectcodex.RootFile(entry.Path)
				warnings = append(warnings, fmt.Sprintf("finding child rollouts: %v", err))
			}
			for _, sf := range files {
				if sf.Path != "" {
					if sinfo, err := os.Stat(sf.Path); err == nil && sinfo.ModTime().UTC().After(mod) {
						mod = sinfo.ModTime().UTC()
					}
				}
			}
			seenIDs[entry.Meta.ID] = true
			out = append(out, model.Session{
				Source:     vendors.Codex,
				Path:       entry.Path,
				SessionID:  entry.Meta.ID,
				WorkingDir: entry.Meta.CWD,
				ModifiedAt: mod,
				Files:      files,
				Warnings:   warnings,
			})
		}
	}
	return out, rep, nil
}

func discoverCursor(storePaths []string, projectsDirs []string, since time.Time, noDefaults bool) ([]model.Session, model.ScanReport, error) {
	var rep model.ScanReport
	var out []model.Session
	seenIDs := map[string]bool{}

	// 1. Cursor IDE global/workspace state.vscdb stores
	if len(storePaths) == 0 && !noDefaults {
		if def := cursortranscript.DefaultStorePath(); def != "" {
			if _, err := os.Stat(def); err == nil {
				storePaths = []string{def}
			}
		}
	}
	files := collectcursor.ListFiles(storePaths)
	for _, f := range files {
		if !since.IsZero() && f.ModifiedAt.Before(since) {
			continue
		}
		st, err := cursortranscript.Open(f.Path)
		if err != nil {
			rep.Add(f.Path, err.Error())
			continue
		}
		disc, err := st.Discover()
		if err != nil {
			st.Close()
			rep.Add(f.Path, err.Error())
			continue
		}
		for _, root := range disc.Roots() {
			if !root.HasData || seenIDs[root.ComposerID] {
				continue
			}
			var mod time.Time
			if root.LastUpdatedAt > 0 {
				mod = time.UnixMilli(root.LastUpdatedAt).UTC()
			} else if root.CreatedAt > 0 {
				mod = time.UnixMilli(root.CreatedAt).UTC()
			} else {
				mod = f.ModifiedAt.UTC()
			}
			if !since.IsZero() && mod.Before(since) {
				continue
			}
			tree, err := st.Tree(root.ComposerID)
			if err != nil {
				rep.Add(f.Path+"#"+root.ComposerID, err.Error())
				continue
			}
			body, err := cursortranscript.EncodeTreePayload(tree)
			if err != nil {
				rep.Add(f.Path+"#"+root.ComposerID, err.Error())
				continue
			}
			seenIDs[root.ComposerID] = true
			out = append(out, model.Session{
				Source:     vendors.Cursor,
				Path:       f.Path + "#" + root.ComposerID,
				SessionID:  root.ComposerID,
				ModifiedAt: mod,
				Files: []model.SessionFile{{
					Data: body,
					Name: "composer.json",
					Kind: model.KindTranscript,
				}},
			})
		}
		st.Close()
	}

	// 2. Cursor Agent CLI JSONL transcripts (~/.cursor/projects/*/agent-transcripts)
	if len(projectsDirs) == 0 && !noDefaults {
		projectsDirs = []string{""}
	}
	for _, projectsDir := range projectsDirs {
		cliFiles, err := cursorcli.Discover(projectsDir, since)
		if err != nil {
			rep.Add(projectsDir, err.Error())
			continue
		}
		for _, cf := range cliFiles {
			if seenIDs[cf.SessionID] {
				continue
			}
			seenIDs[cf.SessionID] = true
			out = append(out, model.Session{
				Source:     vendors.Cursor,
				Path:       cf.Path,
				SessionID:  cf.SessionID,
				WorkingDir: cf.WorkingDir,
				ModifiedAt: cf.ModifiedAt,
				Files: []model.SessionFile{{
					Path: cf.Path,
					Name: filepath.Base(cf.Path),
					Kind: KindCursorCLITranscript,
				}},
			})
		}
	}

	return out, rep, nil
}

func discoverAntigravity(roots []string, since time.Time, noDefaults bool) ([]model.Session, model.ScanReport, error) {
	var rep model.ScanReport
	if len(roots) == 0 && noDefaults {
		return nil, rep, nil
	}
	found, err := agytranscript.Discover(roots, since)
	if err != nil {
		return nil, rep, err
	}
	var out []model.Session
	for _, conv := range found {
		sFiles := []model.SessionFile{{
			Path: conv.TranscriptPath,
			Name: filepath.Base(conv.TranscriptPath),
			Kind: model.KindTranscript,
		}}
		var wd string
		if conv.Summary != nil {
			wd = conv.Summary.WorkingDir
			if data, err := json.Marshal(conv.Summary); err == nil {
				sFiles = append(sFiles, model.SessionFile{
					Data: data,
					Name: "summary.json",
					Kind: KindAgySummary,
				})
			}
		}
		out = append(out, model.Session{
			Source:     vendors.Antigravity,
			Path:       conv.TranscriptPath,
			SessionID:  conv.ConversationID,
			WorkingDir: wd,
			ModifiedAt: conv.ModifiedAt,
			Files:      sFiles,
		})
	}
	return out, rep, nil
}
