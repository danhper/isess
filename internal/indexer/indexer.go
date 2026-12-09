// Package indexer discovers local agent sessions, skips unchanged ones via
// ingest_cursors, maps changed sessions, and upserts them into the SQLite store.
package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/internal/model"
	"github.com/danhper/indexed-sessions/internal/store"
	"github.com/danhper/indexed-sessions/sessions"
	cmodel "github.com/danhper/indexed-sessions/sessions/collector/model"
	"github.com/danhper/indexed-sessions/sessions/vendors"
)

// Options controls a single indexing pass.
type Options struct {
	Agents []string // optional override filter (e.g. ["claude", "agy"])
	Full   bool     // ignore ingest_cursors and re-index all discovered sessions
	Since  time.Time
}

// Report summarizes an indexing run.
type Report struct {
	Discovered int            `json:"discovered"`
	Indexed    int            `json:"indexed"`
	Skipped    int            `json:"skipped"`
	ByAgent    map[string]int `json:"by_agent"`
	Errors     []string       `json:"errors,omitempty"`
	DurationMs int64          `json:"duration_ms"`
}

// Run executes an incremental (or full) local indexing pass.
func Run(ctx context.Context, cfg config.Config, st *store.Store, opts Options) (Report, error) {
	start := time.Now()
	rep := Report{ByAgent: make(map[string]int)}

	var sources []vendors.Slug
	agentList := opts.Agents
	if len(agentList) == 0 {
		agentList = cfg.Index.Agents
	}
	for _, a := range agentList {
		slug, ok := parseVendorSlug(a)
		if !ok {
			return rep, fmt.Errorf("unknown agent %q (use claude, codex, cursor, antigravity)", a)
		}
		sources = append(sources, slug)
	}

	if opts.Full {
		if len(sources) == 0 {
			_ = st.ClearCursors(ctx, "")
		} else {
			for _, src := range sources {
				_ = st.ClearCursors(ctx, string(src))
			}
		}
	}

	discOpts := sessions.DiscoverOptions{
		Sources:           sources,
		Since:             opts.Since,
		ClaudeProjectsDir: cfg.Index.ClaudeProjectsDir,
		CodexHomeDir:      cfg.Index.CodexHomeDir,
		CursorStorePaths:  cfg.Index.CursorStorePaths,
		CursorProjectsDir: cfg.Index.CursorProjectsDir,
		AntigravityRoots:  cfg.Index.AntigravityRoots,
		IncludeAgentRuns:  cfg.Index.IncludeAgentRuns,
	}

	found, scanRep, err := sessions.DiscoverAll(discOpts)
	if err != nil {
		return rep, err
	}
	for _, sk := range scanRep.Skipped {
		rep.Errors = append(rep.Errors, fmt.Sprintf("discover %s: %s", sk.Path, sk.Reason))
	}
	rep.Discovered = len(found)

	flatOpts := model.FlattenOptions{
		MachineID:       cfg.MachineID,
		MachineName:     cfg.MachineName,
		MaxMessageBytes: cfg.Index.MaxMessageBytes,
	}

	for _, ds := range found {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		if isExcluded(ds.WorkingDir, cfg.Index.ExcludePaths) {
			rep.Skipped++
			continue
		}

		collectorKey := string(ds.Source)
		sourceKey := ds.SessionID
		if sourceKey == "" {
			sourceKey = ds.Path
		}
		fp := sessionFingerprint(ds)

		if !opts.Full && fp != "" {
			if prev, ok, cerr := st.GetCursor(ctx, collectorKey, sourceKey); cerr == nil && ok && prev == fp {
				rep.Skipped++
				continue
			}
		}

		graph, _, merr := sessions.Map(ds)
		if merr != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%s %s: %v", ds.Source, sourceKey, merr))
			continue
		}
		bundle := model.FromGraph(ds, graph, flatOpts)
		if isExcluded(bundle.Session.WorkspacePath, cfg.Index.ExcludePaths) {
			rep.Skipped++
			continue
		}

		changed, uerr := st.UpsertSession(ctx, bundle, true, cfg.Index.IndexThinking)
		if uerr != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("store %s: %v", bundle.Session.ID, uerr))
			continue
		}
		if fp != "" {
			_ = st.SetCursor(ctx, collectorKey, sourceKey, fp)
		}
		if changed {
			rep.Indexed++
			rep.ByAgent[collectorKey]++
		} else {
			rep.Skipped++
		}
	}

	rep.DurationMs = time.Since(start).Milliseconds()
	return rep, nil
}

func sessionFingerprint(ds cmodel.Session) string {
	h := sha256.New()
	now := time.Now()
	// Avoid caching a fingerprint for files modified within the last 2 seconds
	// (classic racy-mtime window).
	for _, f := range ds.Files {
		if len(f.Data) > 0 {
			fmt.Fprintf(h, "data:%s:%d:", f.Name, len(f.Data))
			sum := sha256.Sum256(f.Data)
			h.Write(sum[:])
			continue
		}
		if f.Path == "" {
			continue
		}
		info, err := os.Stat(f.Path)
		if err != nil {
			return ""
		}
		if info.ModTime().After(now.Add(-2 * time.Second)) {
			return ""
		}
		fmt.Fprintf(h, "file:%s:%d:%d;", f.Path, info.Size(), info.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isExcluded(path string, excludes []string) bool {
	if path == "" || len(excludes) == 0 {
		return false
	}
	lp := strings.ToLower(path)
	for _, ex := range excludes {
		ex = strings.TrimSpace(ex)
		if ex == "" {
			continue
		}
		if strings.Contains(lp, strings.ToLower(ex)) {
			return true
		}
	}
	return false
}

func parseVendorSlug(raw string) (vendors.Slug, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code", "claude_code":
		return vendors.ClaudeCode, true
	case "codex":
		return vendors.Codex, true
	case "cursor":
		return vendors.Cursor, true
	case "agy", "antigravity":
		return vendors.Antigravity, true
	default:
		return "", false
	}
}
