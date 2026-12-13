// Package indexer discovers local agent sessions, skips unchanged ones via
// ingest_cursors, parses changed sessions, and upserts them into the SQLite store.
package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/sessions"
	"github.com/danhper/isess/internal/store"
)

// Options controls a single indexing pass.
type Options struct {
	Agents   []string  // optional override filter (e.g. ["claude", "agy"])
	Accounts []string  // optional account filter (e.g. ["personal"])
	Full     bool      // ignore ingest_cursors and re-index all discovered sessions
	Since    time.Time // optional override for cfg.Index.MaxAgeDays
}

// Report summarizes an indexing run.
type Report struct {
	Discovered int            `json:"discovered"`
	Indexed    int            `json:"indexed"`
	Skipped    int            `json:"skipped"`
	ByAgent    map[string]int `json:"by_agent"`
	ByAccount  map[string]int `json:"by_account,omitempty"`
	Errors     []string       `json:"errors,omitempty"`
	DurationMs int64          `json:"duration_ms"`
}

// Run executes an incremental (or full) local indexing pass.
func Run(ctx context.Context, cfg config.Config, st *store.Store, opts Options) (Report, error) {
	start := time.Now()
	rep := Report{ByAgent: make(map[string]int)}

	var wantAgents map[string]bool
	var agentSlugs []string
	agentList := opts.Agents
	if len(agentList) == 0 {
		agentList = cfg.Index.Agents
	}
	if len(agentList) > 0 {
		wantAgents = make(map[string]bool, len(agentList))
		for _, a := range agentList {
			slug, ok := model.ParseAgent(a)
			if !ok {
				return rep, fmt.Errorf("unknown agent %q (use claude, codex, cursor, antigravity)", a)
			}
			if !wantAgents[slug] {
				wantAgents[slug] = true
				agentSlugs = append(agentSlugs, slug)
			}
		}
	}

	var wantAccounts map[string]bool
	if len(opts.Accounts) > 0 {
		wantAccounts = make(map[string]bool, len(opts.Accounts))
		for _, a := range opts.Accounts {
			if k := strings.ToLower(strings.TrimSpace(a)); k != "" {
				wantAccounts[k] = true
			}
		}
	}

	resolved, err := config.ResolveSources(cfg)
	if err != nil {
		return rep, err
	}

	var activeSources []config.ResolvedSource
	for _, src := range resolved {
		if len(wantAgents) > 0 && !wantAgents[src.Agent] {
			continue
		}
		if len(wantAccounts) > 0 && !wantAccounts[strings.ToLower(src.Account)] {
			continue
		}
		activeSources = append(activeSources, src)
	}

	if opts.Full && len(wantAccounts) == 0 {
		if len(agentSlugs) == 0 {
			_ = st.ClearCursors(ctx, "")
		} else {
			for _, slug := range agentSlugs {
				_ = st.ClearCursors(ctx, slug)
			}
		}
	}

	since := opts.Since
	if since.IsZero() {
		since = cfg.Index.Since(start)
	}

	seenSessions := make(map[string]bool)

	for _, src := range activeSources {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}

		discOpts := sessions.DiscoverOptions{
			Agents:             []string{src.Agent},
			Since:              since,
			ClaudeProjectsDirs: src.ClaudeProjectsDirs,
			CodexHomeDirs:      src.CodexHomeDirs,
			CursorStorePaths:   src.CursorStorePaths,
			CursorProjectsDirs: src.CursorProjectsDirs,
			AntigravityRoots:   src.AntigravityRoots,
			IncludeAgentRuns:   cfg.Index.IncludeAgentRuns,
		}

		found, warnings := sessions.DiscoverAll(discOpts)
		rep.Errors = append(rep.Errors, warnings...)
		rep.Discovered += len(found)

		finOpts := model.FinalizeOptions{
			MachineID:          cfg.MachineID,
			MachineName:        cfg.MachineName,
			Account:            src.Account,
			NoSync:             !src.SyncEnabled,
			MaxMessageBytes:    cfg.Index.MaxMessageBytes,
			KeepToolInput:      cfg.Index.IndexToolInput,
			KeepToolOutput:     cfg.Index.IndexToolOutput,
			MaxToolOutputBytes: cfg.Index.MaxToolOutputBytes,
		}

		for _, ds := range found {
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}

			collectorKey := ds.Agent
			sourceKey := ds.SessionID
			if sourceKey == "" {
				sourceKey = ds.Path
			}
			dedupeKey := collectorKey + ":" + sourceKey
			if seenSessions[dedupeKey] {
				rep.Skipped++
				continue
			}
			seenSessions[dedupeKey] = true

			if isExcluded(ds.WorkingDir, cfg.Index.ExcludePaths) {
				rep.Skipped++
				continue
			}

			fp := sessionFingerprint(ds, src.Account, src.SyncEnabled)
			if !opts.Full && fp != "" {
				if prev, ok, cerr := st.GetCursor(ctx, collectorKey, sourceKey); cerr == nil && ok && prev == fp {
					rep.Skipped++
					continue
				}
			}

			bundle, perr := sessions.Parse(ds, finOpts)
			if perr != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s %s: %v", src.DisplayLabel(), sourceKey, perr))
				continue
			}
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
				if src.Account != "" {
					if rep.ByAccount == nil {
						rep.ByAccount = make(map[string]int)
					}
					rep.ByAccount[src.Account]++
				}
			} else {
				rep.Skipped++
			}
		}
	}

	rep.DurationMs = time.Since(start).Milliseconds()
	return rep, nil
}

func sessionFingerprint(ds sessions.Discovered, account string, syncEnabled bool) string {
	h := sha256.New()
	if ds.Agent == model.AgentCodex {
		// Reparse unchanged rollouts that previously skipped UserMessage items.
		h.Write([]byte("codex:v2;"))
	}
	// Reparse every session once so updated_at is recomputed from message
	// timestamps instead of the (possibly bumped) source mtime.
	h.Write([]byte("updated-at:v1;"))
	fmt.Fprintf(h, "meta:%s:%t;", account, syncEnabled)
	now := time.Now()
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
		if err != nil || info.ModTime().After(now.Add(-2*time.Second)) {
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
		if ex = strings.TrimSpace(ex); ex != "" && strings.Contains(lp, strings.ToLower(ex)) {
			return true
		}
	}
	return false
}
