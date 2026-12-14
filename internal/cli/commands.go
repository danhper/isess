package cli

import (
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/daemon"
	"github.com/danhper/isess/internal/indexer"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/skill"
	"github.com/danhper/isess/internal/store"
	isync "github.com/danhper/isess/internal/sync"
	"github.com/spf13/cobra"
)

func newIndexCmd(flags *appFlags) *cobra.Command {
	var agents, accounts []string
	var full, asJSON bool
	var sinceStr string

	cmd := &cobra.Command{
		Use:   "index",
		Short: "Incrementally index local agent sessions into SQLite",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			since, err := parseTimeFilter(sinceStr)
			if err != nil {
				return err
			}
			lk, err := acquireWriteLock(cfg)
			if err != nil {
				return err
			}
			defer lk.Release()

			st, err := store.Open(cfg.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			rep, err := indexer.Run(cmd.Context(), cfg, st, indexer.Options{
				Agents:   agents,
				Accounts: accounts,
				Full:     full,
				Since:    since,
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, rep)
			}
			fmt.Fprintf(out, "Indexed %d sessions (discovered=%d skipped=%d errors=%d) in %dms\n",
				rep.Indexed, rep.Discovered, rep.Skipped, len(rep.Errors), rep.DurationMs)
			printCountSection(out, "", 12, rep.ByAgent)
			printCountSection(out, "By account:", 12, rep.ByAccount)
			for i, e := range rep.Errors {
				if i >= 10 {
					fmt.Fprintf(out, "  ... and %d more errors (use --json to inspect all)\n", len(rep.Errors)-10)
					break
				}
				fmt.Fprintf(out, "  warn: %s\n", e)
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&agents, "agent", nil, "limit to specific agents (claude, codex, cursor, antigravity)")
	cmd.Flags().StringSliceVar(&accounts, "account", nil, "limit to specific named accounts (e.g. work, personal)")
	cmd.Flags().BoolVar(&full, "full", false, "ignore ingest cursors and re-index all sessions")
	cmd.Flags().StringVar(&sinceStr, "since", "", "only index sessions modified since (e.g. 7d, 24h, 2026-12-01; overrides index.max_age_days)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON report")
	return cmd
}

func newSyncCmd(flags *appFlags) *cobra.Command {
	var pushOnly, pullOnly, compact, asJSON bool

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync indexed sessions with other computers via the configured SyncStore",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			lk, err := acquireWriteLock(cfg)
			if err != nil {
				return err
			}
			defer lk.Release()

			st, err := store.Open(cfg.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			eng, err := isync.NewEngineFromConfig(cmd.Context(), cfg, st)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if compact {
				if err := eng.Compact(cmd.Context()); err != nil {
					return err
				}
				fmt.Fprintln(out, "Compaction complete.")
				return nil
			}
			if pushOnly && !pullOnly {
				rep, err := eng.Push(cmd.Context())
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(out, rep)
				}
				fmt.Fprintf(out, "Pushed %d sessions (%s, compacted=%v)\n", rep.SessionsPushed, formatBytes(int64(rep.BytesWritten)), rep.Compacted)
				return nil
			}
			if pullOnly && !pushOnly {
				rep, err := eng.Pull(cmd.Context())
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(out, rep)
				}
				fmt.Fprintf(out, "Pulled %d updated from %d objects (errors=%d)\n",
					rep.SessionsUpdated, rep.ObjectsRead, len(rep.Errors))
				for _, e := range rep.Errors {
					fmt.Fprintf(out, "  warn: %s\n", e)
				}
				return nil
			}

			rep, err := eng.Sync(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(out, rep)
			}
			fmt.Fprintf(out, "Synced in %dms: pulled=%d (objects=%d) pushed=%d (%s, compacted=%v)\n",
				rep.DurationMs, rep.Pull.SessionsUpdated, rep.Pull.ObjectsRead,
				rep.Push.SessionsPushed, formatBytes(int64(rep.Push.BytesWritten)), rep.Push.Compacted)
			for _, e := range rep.Pull.Errors {
				fmt.Fprintf(out, "  warn: %s\n", e)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&pushOnly, "push-only", false, "only push local changes")
	cmd.Flags().BoolVar(&pullOnly, "pull-only", false, "only pull remote changes")
	cmd.Flags().BoolVar(&compact, "compact", false, "force compaction of this machine's delta segments")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON report")
	return cmd
}

type sessionFilterFlags struct {
	agent, account, repo, workspace, machine, file, branch, sinceStr, untilStr string
	limit                                                                      int
	here, asJSON, asFZF                                                        bool
}

func (f *sessionFilterFlags) bind(cmd *cobra.Command, defaultLimit int, limitDesc string) {
	cmd.Flags().StringVar(&f.agent, "agent", "", "filter by agent (claude, codex, cursor, agy)")
	cmd.Flags().StringVar(&f.account, "account", "", "filter by named account (e.g. work, personal)")
	cmd.Flags().BoolVar(&f.here, "here", false, "filter to the current working directory's git repository")
	cmd.Flags().StringVar(&f.repo, "repo", "", "filter by repository name substring")
	cmd.Flags().StringVar(&f.workspace, "workspace", "", "filter by workspace path substring")
	cmd.Flags().StringVar(&f.machine, "machine", "", "filter by machine name or id")
	cmd.Flags().StringVar(&f.file, "file", "", "filter by touched file path substring")
	cmd.Flags().StringVar(&f.branch, "branch", "", "filter by git branch substring")
	cmd.Flags().StringVar(&f.sinceStr, "since", "", "sessions updated since (e.g. 7d, 24h, 2026-12-01)")
	cmd.Flags().StringVar(&f.untilStr, "until", "", "sessions updated before")
	cmd.Flags().IntVarP(&f.limit, "limit", "n", defaultLimit, limitDesc)
	cmd.Flags().BoolVar(&f.asJSON, "json", false, "output JSON")
	cmd.Flags().BoolVar(&f.asFZF, "fzf", false, "tab-delimited output for fzf")
}

func (f *sessionFilterFlags) resolve() (repo string, since, until time.Time, err error) {
	if repo, err = resolveRepoFilter(f.repo, f.here); err != nil {
		return
	}
	if since, err = parseTimeFilter(f.sinceStr); err != nil {
		return
	}
	until, err = parseTimeFilter(f.untilStr)
	return
}

func newSearchCmd(flags *appFlags) *cobra.Command {
	var f sessionFilterFlags
	var roles []string
	var sessionID, sortOrder string
	var refresh bool
	var contextN int

	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Full-text search across indexed sessions",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			resolvedRepo, since, until, err := f.resolve()
			if err != nil {
				return err
			}
			st, err := store.Open(cfg.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			if refresh {
				if lk, lerr := acquireWriteLock(cfg); lerr == nil {
					_, _ = indexer.Run(cmd.Context(), cfg, st, indexer.Options{})
					lk.Release()
				}
			}

			query := strings.Join(args, " ")
			hits, err := st.Search(cmd.Context(), store.SearchQuery{
				Query:     query,
				Agent:     f.agent,
				Account:   f.account,
				Repo:      resolvedRepo,
				Workspace: f.workspace,
				Machine:   f.machine,
				File:      f.file,
				Branch:    f.branch,
				Session:   sessionID,
				Roles:     roles,
				Sort:      sortOrder,
				Since:     since,
				Until:     until,
				Limit:     f.limit,
			})
			if err != nil {
				return err
			}
			if contextN < 0 {
				return fmt.Errorf("--context must be non-negative")
			}
			if contextN > 0 {
				for i := range hits {
					h := &hits[i]
					msgs, err := st.GetMessageRange(cmd.Context(), h.Session.ID, h.MatchSeq-contextN, h.MatchSeq+contextN)
					if err != nil {
						return err
					}
					h.Context = msgs
				}
			}

			out := cmd.OutOrStdout()
			if f.asJSON {
				return writeJSON(out, hits)
			}
			if f.asFZF {
				for _, h := range hits {
					fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\n",
						h.Session.ID,
						formatAgentLabel(h.Session.Agent, h.Session.Account),
						formatTimestamp(h.Session.UpdatedAt),
						sanitizeFZF(h.Session.RepoName),
						sanitizeFZF(h.Session.Title),
						sanitizeFZF(h.Snippet),
					)
				}
				return nil
			}
			if len(hits) == 0 {
				if strings.TrimSpace(sessionID) != "" {
					fmt.Fprintln(out, "No matching messages.")
				} else {
					fmt.Fprintln(out, "No matching sessions.")
				}
				hints, err := st.FilterHints(cmd.Context(), resolvedRepo, f.machine)
				if err != nil {
					return err
				}
				for _, h := range hints {
					fmt.Fprintln(out, h)
				}
				if len(hints) == 0 {
					fmt.Fprintln(out, "Try fewer or different terms, a prefix such as deploy*, or widen the filters.")
				}
				return nil
			}
			if hits[0].MatchMode == store.MatchAnyTerm {
				fmt.Fprintln(out, "Note: nothing contains every term; showing matches for any term (prefix match).")
			}
			printed := map[string]bool{}
			if strings.TrimSpace(sessionID) != "" {
				s := hits[0].Session
				title := nonEmpty(s.Title, "(untitled)")
				repoLabel := nonEmpty(s.RepoName, s.WorkspacePath)
				fmt.Fprintf(out, "[%s] %s  %s  (%s)  %s  [%d hits]\n",
					formatAgentLabel(s.Agent, s.Account),
					shortID(s.ID),
					formatTimestamp(s.UpdatedAt),
					repoLabel,
					title,
					hits[0].HitCount,
				)
				for _, h := range hits {
					snip := sanitizeFZF(h.Snippet)
					fmt.Fprintf(out, "    #%d %s: %s\n", h.MatchSeq, h.MatchRole, snip)
					printSearchContext(out, h, printed)
				}
				return nil
			}
			for _, h := range hits {
				title := nonEmpty(h.Session.Title, "(untitled)")
				repoLabel := nonEmpty(h.Session.RepoName, h.Session.WorkspacePath)
				hitsLabel := fmt.Sprintf("%d hits", h.HitCount)
				if h.MatchMode == store.MatchSession {
					hitsLabel += ", terms spread across messages"
				}
				fmt.Fprintf(out, "[%s] %s  %s  (%s)  %s  [%s]\n",
					formatAgentLabel(h.Session.Agent, h.Session.Account),
					shortID(h.Session.ID),
					formatTimestamp(h.Session.UpdatedAt),
					repoLabel,
					title,
					hitsLabel,
				)
				if snip := sanitizeFZF(h.Snippet); snip != "" {
					fmt.Fprintf(out, "    #%d %s: %s\n", h.MatchSeq, h.MatchRole, snip)
				}
				printSearchContext(out, h, printed)
			}
			return nil
		},
	}
	f.bind(cmd, 25, "maximum results to return")
	cmd.Flags().StringSliceVar(&roles, "role", nil, "filter matching message roles (user, assistant, tool, system)")
	cmd.Flags().StringVar(&sessionID, "session", "", "search within one session (ID or unique prefix) and list all matching messages")
	cmd.Flags().StringVar(&sortOrder, "sort", store.SortRelevance, "sort order: relevance (BM25), recent, or seq (chronological, with --session)")
	cmd.Flags().IntVarP(&contextN, "context", "C", 0, "also print N messages before and after each match (tool calls included)")
	cmd.Flags().BoolVar(&refresh, "refresh", false, "run a quick incremental index before searching")
	return cmd
}

func newListCmd(flags *appFlags) *cobra.Command {
	var f sessionFilterFlags
	var includeEmpty bool

	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List recent indexed sessions",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			resolvedRepo, since, until, err := f.resolve()
			if err != nil {
				return err
			}
			st, err := store.Open(cfg.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			minMsgs := 1
			if includeEmpty {
				minMsgs = 0
			}
			sessions, err := st.ListSessions(cmd.Context(), store.ListQuery{
				Agent:       f.agent,
				Account:     f.account,
				Repo:        resolvedRepo,
				Workspace:   f.workspace,
				Machine:     f.machine,
				File:        f.file,
				Branch:      f.branch,
				Since:       since,
				Until:       until,
				MinMessages: minMsgs,
				Limit:       f.limit,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if f.asJSON {
				return writeJSON(out, sessions)
			}
			if f.asFZF {
				for _, s := range sessions {
					fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n",
						s.ID,
						formatAgentLabel(s.Agent, s.Account),
						formatTimestamp(s.UpdatedAt),
						sanitizeFZF(s.RepoName),
						sanitizeFZF(s.Title),
					)
				}
				return nil
			}
			if len(sessions) == 0 {
				if f.agent != "" || f.account != "" || resolvedRepo != "" || f.workspace != "" || f.machine != "" || f.file != "" || f.branch != "" || !since.IsZero() || !until.IsZero() {
					fmt.Fprintln(out, "No matching sessions.")
					hints, err := st.FilterHints(cmd.Context(), resolvedRepo, f.machine)
					if err != nil {
						return err
					}
					for _, h := range hints {
						fmt.Fprintln(out, h)
					}
				} else {
					fmt.Fprintln(out, "No sessions indexed yet. Run `isess index`.")
				}
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tAGENT\tUPDATED\tREPO\tMSGS\tTITLE")
			for _, s := range sessions {
				title := nonEmpty(s.Title, "(untitled)")
				if len(title) > 72 {
					title = title[:69] + "..."
				}
				repoLabel := s.RepoName
				if len(repoLabel) > 28 {
					repoLabel = repoLabel[:25] + "..."
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
					shortID(s.ID), formatAgentLabel(s.Agent, s.Account), formatTimestamp(s.UpdatedAt),
					repoLabel, s.MessageCount, title)
			}
			return tw.Flush()
		},
	}
	f.bind(cmd, 30, "maximum sessions to show")
	cmd.Flags().BoolVar(&includeEmpty, "include-empty", false, "include sessions with 0 messages")
	return cmd
}

func newShowCmd(flags *appFlags) *cobra.Command {
	var includeTools, includeThinking, asJSON, asMarkdown, summary bool
	var roles []string
	var fromSeq, toSeq, head, tail int

	cmd := &cobra.Command{
		Use:   "show <session-id>",
		Short: "Display a session transcript by ID or unique prefix",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if summary && (fromSeq > 0 || toSeq > 0 || head > 0 || tail > 0 || len(roles) > 0) {
				return fmt.Errorf("--summary cannot be combined with --from, --to, --head, --tail or --role")
			}
			// A narrow range is usually a jump to a search match, where the
			// tool calls are often the point: include them unless --tools is
			// set explicitly.
			if !cmd.Flags().Changed("tools") && fromSeq > 0 && toSeq > 0 && toSeq-fromSeq < showAutoToolsMaxRange {
				includeTools = true
			}
			opts, err := buildShowFilterOpts(roles, includeTools, includeThinking, asJSON, fromSeq, toSeq, head, tail)
			if err != nil {
				return err
			}

			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			st, err := store.Open(cfg.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			b, err := st.GetSessionBundle(cmd.Context(), args[0])
			if err != nil {
				return err
			}

			shown, totalEligible := filterShowMessages(b.Messages, opts)
			if summary {
				shown = summaryMessages(b.Messages)
				totalEligible = len(shown)
			}
			out := cmd.OutOrStdout()
			if asJSON {
				copyBundle := *b
				copyBundle.Messages = shown
				return writeJSON(out, &copyBundle)
			}

			s := b.Session
			sliced := summary || opts.fromSeq > 0 || opts.toSeq > 0 || opts.head > 0 || opts.tail > 0 || len(opts.roles) > 0
			rangeSummary := formatShownSummary(shown, totalEligible, len(b.Messages), sliced)

			if asMarkdown {
				fmt.Fprintf(out, "# %s\n\n", nonEmpty(s.Title, s.ID))
				fmt.Fprintf(out, "- **ID:** `%s`\n", s.ID)
				fmt.Fprintf(out, "- **Agent:** %s\n", s.Agent)
				if s.Account != "" {
					fmt.Fprintf(out, "- **Account:** %s\n", s.Account)
				}
				fmt.Fprintf(out, "- **Machine:** %s\n", nonEmpty(s.MachineName, s.MachineID))
				if s.RepoName != "" {
					fmt.Fprintf(out, "- **Repo:** %s\n", s.RepoName)
				}
				if s.WorkspacePath != "" {
					fmt.Fprintf(out, "- **Workspace:** `%s`\n", s.WorkspacePath)
				}
				if s.Model != "" {
					fmt.Fprintf(out, "- **Model:** `%s`\n", s.Model)
				}
				fmt.Fprintf(out, "- **Updated:** %s\n", formatTimestamp(s.UpdatedAt))
				if rangeSummary != "" {
					fmt.Fprintf(out, "- **Shown:** %s\n", rangeSummary)
				}
				fmt.Fprint(out, "\n---\n\n")
				for _, m := range shown {
					fmt.Fprintf(out, "### %s (#%d)\n\n", strings.ToUpper(m.Role), m.Seq)
					if opts.includeThinking && m.Thinking != "" {
						fmt.Fprintf(out, "<details><summary>Thinking</summary>\n\n%s\n\n</details>\n\n", m.Thinking)
					}
					if m.Role == "tool" {
						if m.ToolSummary != "" {
							fmt.Fprintf(out, "`%s`\n\n", m.ToolSummary)
						}
					} else if m.Content != "" {
						fmt.Fprintf(out, "%s\n\n", m.Content)
					}
				}
				return nil
			}

			agentDisplay := s.Agent
			if s.Account != "" {
				agentDisplay = fmt.Sprintf("%s (%s)", s.Agent, s.Account)
			}
			fmt.Fprintf(out, "Session:   %s\n", s.ID)
			fmt.Fprintf(out, "Title:     %s\n", nonEmpty(s.Title, "(untitled)"))
			fmt.Fprintf(out, "Agent:     %s  |  Model: %s  |  Machine: %s\n", agentDisplay, nonEmpty(s.Model, "-"), nonEmpty(s.MachineName, s.MachineID))
			fmt.Fprintf(out, "Repo:      %s  (%s)\n", nonEmpty(s.RepoName, "-"), nonEmpty(s.WorkspacePath, "-"))
			fmt.Fprintf(out, "Updated:   %s  |  Messages: %d  |  Tokens: %d in / %d out\n",
				formatTimestamp(s.UpdatedAt), s.MessageCount, s.InputTokens, s.OutputTokens)
			if rangeSummary != "" {
				fmt.Fprintf(out, "Shown:     %s\n", rangeSummary)
			}
			fmt.Fprintln(out, strings.Repeat("─", 72))

			for _, m := range shown {
				ts := ""
				if m.Timestamp > 0 {
					ts = " " + formatTimestamp(m.Timestamp)
				}
				fmt.Fprintf(out, "\n[#%d %s%s]\n", m.Seq, strings.ToUpper(m.Role), ts)
				if opts.includeThinking && m.Thinking != "" {
					fmt.Fprintf(out, "(thinking)\n%s\n", m.Thinking)
				}
				if m.Role == "tool" {
					if m.ToolSummary != "" {
						fmt.Fprintf(out, "%s\n", m.ToolSummary)
					}
				} else if m.Content != "" {
					fmt.Fprintf(out, "%s\n", m.Content)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&includeTools, "tools", false, fmt.Sprintf("include tool call summaries (default on when --from/--to span fewer than %d messages)", showAutoToolsMaxRange))
	cmd.Flags().BoolVar(&summary, "summary", false, "show only the first user request and the final assistant message")
	cmd.Flags().BoolVar(&includeThinking, "thinking", false, "include model thinking blocks")
	cmd.Flags().StringSliceVar(&roles, "role", nil, "filter by message role (user, assistant, tool, system)")
	cmd.Flags().IntVar(&fromSeq, "from", 0, "show messages with sequence number >= N")
	cmd.Flags().IntVar(&toSeq, "to", 0, "show messages with sequence number <= N")
	cmd.Flags().IntVar(&head, "head", 0, "show only the first N displayed messages")
	cmd.Flags().IntVar(&tail, "tail", 0, "show only the last N displayed messages")
	cmd.Flags().BoolVar(&asMarkdown, "markdown", false, "render as Markdown")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON bundle")
	return cmd
}

func newStatusCmd(flags *appFlags) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show index counts, DB size, detected agent directories, and sync config",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := flags.configPath
			if cfgPath == "" {
				cfgPath = config.DefaultConfigPath()
			} else {
				cfgPath = config.ExpandPath(cfgPath)
			}
			_, cfgStatErr := os.Stat(cfgPath)
			cfgExists := cfgStatErr == nil

			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			st, err := store.Open(cfg.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			stats, err := st.Stats(cmd.Context())
			if err != nil {
				return err
			}
			svcStatus, _ := daemon.ServiceStatus()
			var skillStatuses []skill.TargetStatus
			if mgr, merr := skill.ManagerForConfig(cfg); merr == nil {
				skillStatuses = mgr.Status()
			}

			detectedSources := detectAgentSources(cfg)
			home, _ := os.UserHomeDir()
			detectedCandidates := detectStatusCandidates(cfg, home, os.Getenv, runtime.GOOS)
			encStatus := gatherEncryptionStatus(cmd.Context(), cfg)
			payload := map[string]any{
				"machine_id":          cfg.MachineID,
				"machine_name":        cfg.MachineName,
				"config_path":         cfgPath,
				"config_exists":       cfgExists,
				"db_path":             cfg.DBPath,
				"sync":                cfg.Sync,
				"encryption":          encStatus,
				"service":             svcStatus,
				"skills":              skillStatuses,
				"stats":               stats,
				"detected_sources":    detectedSources,
				"detected_candidates": detectedCandidates,
			}
			if inc := cfg.IncludedFiles(); len(inc) > 0 {
				payload["config_includes"] = inc
			}

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, payload)
			}
			fmt.Fprintf(out, "Machine:   %s (%s)\n", cfg.MachineName, cfg.MachineID)
			if cfgExists {
				fmt.Fprintf(out, "Config:    %s\n", cfgPath)
				for _, inc := range cfg.IncludedFiles() {
					fmt.Fprintf(out, "Includes:  %s\n", inc)
				}
			} else {
				fmt.Fprintf(out, "Config:    %s (not created yet)\n", cfgPath)
			}
			fmt.Fprintf(out, "Database:  %s (%s)\n", cfg.DBPath, formatBytes(stats.DBSizeBytes))
			fmt.Fprintf(out, "Sessions:  %d total (%d messages, latest %s)\n",
				stats.TotalSessions, stats.TotalMessages, formatTimestamp(stats.LastUpdatedAt))
			printCountSection(out, "By agent:", 14, stats.ByAgent)
			printCountSection(out, "By account:", 14, stats.ByAccount)
			printCountSection(out, "By machine:", 24, stats.ByMachine)
			if cfg.Sync.Backend != "" {
				encTag := ""
				if cfg.Sync.Encryption.Enabled() {
					if encStatus.KeyOK {
						encTag = fmt.Sprintf(" [encrypted: %s]", cfg.Sync.Encryption.Method)
					} else {
						encTag = fmt.Sprintf(" [encrypted: %s, KEY ERROR: %s]", cfg.Sync.Encryption.Method, encStatus.KeyError)
					}
				} else if encStatus.RemoteFormat == "age" {
					encTag = " [REMOTE REQUIRES age ENCRYPTION]"
				}
				fmt.Fprintf(out, "Sync:      %s (%s)%s\n", cfg.Sync.Backend, cfg.Sync.TargetSummary(), encTag)
				if encStatus.RemoteError != "" {
					fmt.Fprintf(out, "           warn: remote sync check failed: %s\n", encStatus.RemoteError)
				}
				for _, w := range encStatus.Warnings {
					fmt.Fprintf(out, "           warn: %s\n", w)
				}
			} else {
				fmt.Fprintln(out, "Sync:      disabled")
			}
			fmt.Fprintf(out, "Service:   %s\n", svcStatus)
			if len(skillStatuses) > 0 {
				fmt.Fprintf(out, "Skills:    %s\n", formatSkillStatusSummary(skillStatuses))
			}
			fmt.Fprintln(out, "Detected local agent sources:")
			for _, ds := range detectedSources {
				syncTag := ""
				if !ds.SyncEnabled {
					syncTag = " [local-only]"
				}
				if len(ds.Paths) == 0 {
					fmt.Fprintf(out, "  %-22s (none)%s\n", ds.Label, syncTag)
				} else {
					fmt.Fprintf(out, "  %-22s %s%s\n", ds.Label, strings.Join(ds.Paths, ", "), syncTag)
				}
			}
			var unconfigured []statusCandidate
			for _, c := range detectedCandidates {
				if !c.Configured {
					unconfigured = append(unconfigured, c)
				}
			}
			if len(unconfigured) > 0 {
				fmt.Fprintln(out, "Additional detected agent directories (not configured):")
				for _, c := range unconfigured {
					paths := c.UnconfiguredPaths
					if len(paths) == 0 {
						paths = c.Paths
					}
					nameTag := ""
					if c.SuggestedName != "" {
						nameTag = fmt.Sprintf(" (suggested name: %s)", c.SuggestedName)
					}
					fmt.Fprintf(out, "  %-22s %s%s\n", c.Agent, strings.Join(paths, ", "), nameTag)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func newDaemonCmd(flags *appFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run foreground auto-indexer and sync watcher",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return daemon.Run(ctx, cfg, os.Stderr)
		},
	}
}

func newServiceCmd(flags *appFlags) *cobra.Command {
	svc := &cobra.Command{
		Use:   "service",
		Short: "Install, uninstall, restart, or inspect the OS background service (launchd / systemd)",
	}
	svc.AddCommand(
		&cobra.Command{
			Use:   "install",
			Short: "Install and start the background user service",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				cfg, err := flags.loadConfig()
				if err != nil {
					return err
				}
				p, err := daemon.InstallService("", flags.configPath, filepath.Dir(cfg.DBPath))
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Installed and started service: %s\n", p)
				return nil
			},
		},
		&cobra.Command{
			Use:   "uninstall",
			Short: "Stop and remove the background user service",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := daemon.UninstallService(); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "Uninstalled background service.")
				return nil
			},
		},
		&cobra.Command{
			Use:   "restart",
			Short: "Restart the background user service",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				p, err := daemon.RestartService()
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Restarted service: %s\n", p)
				return nil
			},
		},
		&cobra.Command{
			Use:   "status",
			Short: "Show background service status",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := daemon.ServiceStatus()
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), s)
				return nil
			},
		},
	)
	return svc
}

type detectedSource struct {
	Label       string   `json:"label"`
	Agent       string   `json:"agent"`
	Account     string   `json:"account,omitempty"`
	SyncEnabled bool     `json:"sync_enabled"`
	Paths       []string `json:"paths"`
}

type statusCandidate struct {
	Agent             string   `json:"agent"`
	SuggestedName     string   `json:"suggested_name,omitempty"`
	Paths             []string `json:"paths"`
	Configured        bool     `json:"configured"`
	UnconfiguredPaths []string `json:"-"`
}

func detectStatusCandidates(cfg config.Config, home string, getenv func(string) string, goos string) []statusCandidate {
	raw := detectAllAgentCandidates(home, getenv, goos)
	if len(raw) == 0 {
		return nil
	}

	activePaths := make(map[string]bool)
	addActive := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(config.ExpandPathWith(p, home))
		activePaths[clean] = true
	}
	for _, sc := range cfg.Index.Sources {
		for _, p := range sc.AllPaths() {
			addActive(p)
			if base := filepath.Base(p); base == "projects" || base == "sessions" {
				addActive(filepath.Dir(p))
			}
		}
	}
	if resolved, err := config.ResolveSources(cfg); err == nil {
		for _, src := range resolved {
			for _, p := range src.ClaudeProjectsDirs {
				addActive(p)
				if filepath.Base(p) == "projects" {
					addActive(filepath.Dir(p))
				}
			}
			for _, p := range src.CodexHomeDirs {
				addActive(p)
				addActive(filepath.Join(p, "sessions"))
			}
			for _, p := range src.CursorStorePaths {
				addActive(p)
			}
			for _, p := range src.CursorProjectsDirs {
				addActive(p)
				if filepath.Base(p) == "projects" {
					addActive(filepath.Dir(p))
				}
			}
			for _, p := range src.AntigravityRoots {
				addActive(p)
			}
		}
	}

	candCountByAgent := make(map[string]int)
	candDirsByAgent := make(map[string][]string)
	for _, dc := range raw {
		candCountByAgent[dc.Agent]++
		if len(dc.Paths) > 0 {
			candDirsByAgent[dc.Agent] = append(candDirsByAgent[dc.Agent], dc.Paths[0])
		}
	}

	out := make([]statusCandidate, 0, len(raw))
	for _, dc := range raw {
		var unconf []string
		for _, p := range dc.Paths {
			if !activePaths[filepath.Clean(p)] {
				unconf = append(unconf, p)
			}
		}
		suggested := ""
		if candCountByAgent[dc.Agent] > 1 && len(dc.Paths) > 0 {
			suggested = suggestAccountName(dc.Agent, dc.Paths[0], candDirsByAgent[dc.Agent])
		}
		out = append(out, statusCandidate{
			Agent:             dc.Agent,
			SuggestedName:     suggested,
			Paths:             dc.Paths,
			Configured:        len(unconf) == 0,
			UnconfiguredPaths: unconf,
		})
	}
	return out
}

func detectAgentSources(cfg config.Config) []detectedSource {
	sources, err := config.ResolveSources(cfg)
	if err != nil {
		return nil
	}
	out := make([]detectedSource, 0, len(sources))
	for _, src := range sources {
		out = append(out, detectedSource{
			Label:       src.DisplayLabel(),
			Agent:       src.Agent,
			Account:     src.Account,
			SyncEnabled: src.SyncEnabled,
			Paths:       src.DetectedPaths(),
		})
	}
	return out
}

func printCountSection(out io.Writer, heading string, width int, counts map[string]int) {
	if len(counts) == 0 {
		return
	}
	if heading != "" {
		fmt.Fprintln(out, heading)
	}
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		fmt.Fprintf(out, "  %-*s %d\n", width, k, counts[k])
	}
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func resolveRepoFilter(repo string, here bool) (string, error) {
	if !here {
		return repo, nil
	}
	if strings.TrimSpace(repo) != "" {
		return "", fmt.Errorf("cannot combine --here and --repo")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolving working directory: %w", err)
	}
	derived := model.DeriveRepoName(cwd)
	if derived == "" {
		return "", fmt.Errorf("could not derive repository name from %s", cwd)
	}
	return derived, nil
}

type showFilterOpts struct {
	roles           map[string]bool
	includeTools    bool
	includeThinking bool
	asJSON          bool
	fromSeq         int
	toSeq           int
	head            int
	tail            int
}

func buildShowFilterOpts(roles []string, includeTools, includeThinking, asJSON bool, fromSeq, toSeq, head, tail int) (showFilterOpts, error) {
	if fromSeq < 0 || toSeq < 0 {
		return showFilterOpts{}, fmt.Errorf("--from and --to must be non-negative")
	}
	if fromSeq > 0 && toSeq > 0 && fromSeq > toSeq {
		return showFilterOpts{}, fmt.Errorf("--from (%d) cannot be greater than --to (%d)", fromSeq, toSeq)
	}
	if head < 0 || tail < 0 {
		return showFilterOpts{}, fmt.Errorf("--head and --tail must be non-negative")
	}
	if head > 0 && tail > 0 {
		return showFilterOpts{}, fmt.Errorf("cannot combine --head and --tail")
	}

	opts := showFilterOpts{
		includeTools:    includeTools,
		includeThinking: includeThinking,
		asJSON:          asJSON,
		fromSeq:         fromSeq,
		toSeq:           toSeq,
		head:            head,
		tail:            tail,
	}

	if len(roles) > 0 {
		roleSet := make(map[string]bool, len(roles))
		for _, r := range roles {
			for _, part := range strings.Split(r, ",") {
				key := strings.ToLower(strings.TrimSpace(part))
				if key == "" {
					continue
				}
				switch key {
				case "user", "assistant", "tool", "system":
					roleSet[key] = true
				default:
					return showFilterOpts{}, fmt.Errorf("unknown role %q (supported: user, assistant, tool, system)", part)
				}
			}
		}
		if len(roleSet) > 0 {
			opts.roles = roleSet
			if roleSet["tool"] {
				opts.includeTools = true
			}
		}
	}
	return opts, nil
}

func filterShowMessages(msgs []model.Message, opts showFilterOpts) ([]model.Message, int) {
	filtered := make([]model.Message, 0, len(msgs))
	for _, m := range msgs {
		if opts.fromSeq > 0 && m.Seq < opts.fromSeq {
			continue
		}
		if opts.toSeq > 0 && m.Seq > opts.toSeq {
			continue
		}
		if len(opts.roles) > 0 && !opts.roles[m.Role] {
			continue
		}
		if !opts.asJSON && !isMessageVisible(m, opts.includeTools, opts.includeThinking) {
			continue
		}
		filtered = append(filtered, m)
	}
	total := len(filtered)
	if opts.head > 0 && len(filtered) > opts.head {
		filtered = filtered[:opts.head]
	} else if opts.tail > 0 && len(filtered) > opts.tail {
		filtered = filtered[len(filtered)-opts.tail:]
	}
	return filtered, total
}

func isMessageVisible(m model.Message, includeTools, includeThinking bool) bool {
	if m.Role == "tool" {
		if !includeTools {
			return false
		}
		return strings.TrimSpace(m.ToolSummary) != "" || (includeThinking && strings.TrimSpace(m.Thinking) != "")
	}
	return strings.TrimSpace(m.Content) != "" || (includeThinking && strings.TrimSpace(m.Thinking) != "")
}

func formatShownSummary(shown []model.Message, totalEligible, totalAll int, sliced bool) string {
	if !sliced && len(shown) == totalAll {
		return ""
	}
	if len(shown) == 0 {
		return fmt.Sprintf("0 of %d matching messages (%d total)", totalEligible, totalAll)
	}
	return fmt.Sprintf("%d of %d matching messages (seq %d..%d, %d total)",
		len(shown), totalEligible, shown[0].Seq, shown[len(shown)-1].Seq, totalAll)
}

// searchContextMaxChars caps each message printed by `search --context`.
const searchContextMaxChars = 1500

// printSearchContext prints h.Context below a search hit, marking the matched
// message with ">". Messages already printed for the same session (by an
// overlapping window) are skipped. Tool calls show their summary; thinking is
// left out.
func printSearchContext(out io.Writer, h store.SearchHit, printed map[string]bool) {
	if len(h.Context) == 0 {
		return
	}
	for _, m := range h.Context {
		key := fmt.Sprintf("%s#%d", h.Session.ID, m.Seq)
		if printed[key] || !isMessageVisible(m, true, false) {
			continue
		}
		printed[key] = true
		text := m.Content
		if m.Role == "tool" {
			text = m.ToolSummary
		}
		text = strings.TrimSpace(text)
		if n := len([]rune(text)); n > searchContextMaxChars {
			text = string([]rune(text)[:searchContextMaxChars]) +
				fmt.Sprintf(" … [+%d chars: isess show %s --from %d --to %d]", n-searchContextMaxChars, shortID(h.Session.ID), m.Seq, m.Seq)
		}
		marker := " "
		if m.Seq == h.MatchSeq {
			marker = ">"
		}
		fmt.Fprintf(out, "      %s #%d %s: %s\n", marker, m.Seq, strings.ToUpper(m.Role), strings.ReplaceAll(text, "\n", "\n          "))
	}
}

// showAutoToolsMaxRange is the --from/--to span below which `show` includes
// tool calls by default.
const showAutoToolsMaxRange = 20

// summaryMessages returns the first user message and the last assistant
// message with content: the request and, usually, the agent's wrap-up.
func summaryMessages(msgs []model.Message) []model.Message {
	var out []model.Message
	for _, m := range msgs {
		if m.Role == "user" && strings.TrimSpace(m.Content) != "" {
			out = append(out, m)
			break
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == "assistant" && strings.TrimSpace(m.Content) != "" {
			if len(out) == 0 || out[0].Seq != m.Seq {
				out = append(out, m)
			}
			break
		}
	}
	return out
}
