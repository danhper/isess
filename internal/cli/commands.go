package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/internal/daemon"
	"github.com/danhper/indexed-sessions/internal/indexer"
	"github.com/danhper/indexed-sessions/internal/store"
	"github.com/danhper/indexed-sessions/sessions/agytranscript"
	"github.com/danhper/indexed-sessions/sessions/cursorcli"
	"github.com/danhper/indexed-sessions/sessions/cursortranscript"
	"github.com/spf13/cobra"
)

func newInitCmd(flags *appFlags) *cobra.Command {
	var syncFolder, machineName string
	var force bool

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize isess config file and machine identity",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := flags.configPath
			if cfgPath == "" {
				cfgPath = config.DefaultConfigPath()
			}
			if !force {
				if _, err := os.Stat(cfgPath); err == nil {
					cfg, err := config.Load(cfgPath)
					if err != nil {
						return err
					}
					changed := false
					if syncFolder != "" {
						cfg.Sync.Backend = "folder"
						cfg.Sync.FolderPath = syncFolder
						changed = true
					}
					if machineName != "" {
						cfg.MachineName = machineName
						changed = true
					}
					if changed {
						if err := config.Save(cfgPath, cfg); err != nil {
							return err
						}
						fmt.Fprintf(ensureStdout(cmd), "Updated %s\n", cfgPath)
						return nil
					}
					fmt.Fprintf(ensureStdout(cmd), "Config already exists at %s (use --force to overwrite or pass --sync-folder to update)\n", cfgPath)
					return nil
				}
			}

			cfg := config.Default()
			if flags.dbPath != "" {
				cfg.DBPath = flags.dbPath
			}
			if machineName != "" {
				cfg.MachineName = machineName
			}
			if syncFolder != "" {
				cfg.Sync.Backend = "folder"
				cfg.Sync.FolderPath = syncFolder
			}
			if err := config.Save(cfgPath, cfg); err != nil {
				return err
			}
			out := ensureStdout(cmd)
			fmt.Fprintf(out, "Wrote config to %s\n", cfgPath)
			fmt.Fprintf(out, "  machine_id:   %s\n", cfg.MachineID)
			fmt.Fprintf(out, "  machine_name: %s\n", cfg.MachineName)
			fmt.Fprintf(out, "  db_path:      %s\n", cfg.DBPath)
			if cfg.Sync.Backend != "" {
				fmt.Fprintf(out, "  sync:         %s (%s)\n", cfg.Sync.Backend, cfg.Sync.FolderPath)
			} else {
				fmt.Fprintf(out, "  sync:         disabled (enable with `isess init --sync-folder <path>`)\n")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&syncFolder, "sync-folder", "", "synced folder path (e.g. iCloud Drive, Syncthing, Dropbox)")
	cmd.Flags().StringVar(&machineName, "machine-name", "", "friendly machine name (default hostname)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing config file")
	return cmd
}

func newIndexCmd(flags *appFlags) *cobra.Command {
	var agents []string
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

			st, err := flags.openStore(cfg)
			if err != nil {
				return err
			}
			defer st.Close()

			rep, err := indexer.Run(cmd.Context(), cfg, st, indexer.Options{
				Agents: agents,
				Full:   full,
				Since:  since,
			})
			if err != nil {
				return err
			}
			out := ensureStdout(cmd)
			if asJSON {
				return writeJSON(out, rep)
			}
			fmt.Fprintf(out, "Indexed %d sessions (discovered=%d skipped=%d errors=%d) in %dms\n",
				rep.Indexed, rep.Discovered, rep.Skipped, len(rep.Errors), rep.DurationMs)
			if len(rep.ByAgent) > 0 {
				keys := make([]string, 0, len(rep.ByAgent))
				for k := range rep.ByAgent {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					fmt.Fprintf(out, "  %-12s %d\n", k, rep.ByAgent[k])
				}
			}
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
	cmd.Flags().BoolVar(&full, "full", false, "ignore ingest cursors and re-index all sessions")
	cmd.Flags().StringVar(&sinceStr, "since", "", "only index sessions modified since (e.g. 7d, 24h, 2026-12-01)")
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

			st, err := flags.openStore(cfg)
			if err != nil {
				return err
			}
			defer st.Close()

			eng, err := newSyncEngine(cfg, st)
			if err != nil {
				return err
			}

			out := ensureStdout(cmd)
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
				fmt.Fprintf(out, "Pulled %d updated, %d deleted from %d objects (errors=%d)\n",
					rep.SessionsUpdated, rep.SessionsDeleted, rep.ObjectsRead, len(rep.Errors))
				return nil
			}

			rep, err := eng.Sync(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(out, rep)
			}
			fmt.Fprintf(out, "Synced in %dms: pulled=%d (objects=%d deleted=%d) pushed=%d (%s, compacted=%v)\n",
				rep.DurationMs, rep.Pull.SessionsUpdated, rep.Pull.ObjectsRead, rep.Pull.SessionsDeleted,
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

func newSearchCmd(flags *appFlags) *cobra.Command {
	var agent, repo, workspace, machine, role, sinceStr, untilStr string
	var limit int
	var asJSON, asFZF, refresh bool

	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Full-text search across indexed sessions",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			since, err := parseTimeFilter(sinceStr)
			if err != nil {
				return err
			}
			until, err := parseTimeFilter(untilStr)
			if err != nil {
				return err
			}
			st, err := flags.openStore(cfg)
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
				Agent:     agent,
				Repo:      repo,
				Workspace: workspace,
				Machine:   machine,
				Role:      role,
				Since:     since,
				Until:     until,
				Limit:     limit,
			})
			if err != nil {
				return err
			}

			out := ensureStdout(cmd)
			if asJSON {
				return writeJSON(out, hits)
			}
			if asFZF {
				for _, h := range hits {
					fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\n",
						h.Session.ID,
						shortAgent(h.Session.Agent),
						formatTimestamp(h.Session.UpdatedAt),
						sanitizeFZF(h.Session.RepoName),
						sanitizeFZF(h.Session.Title),
						sanitizeFZF(h.Snippet),
					)
				}
				return nil
			}
			if len(hits) == 0 {
				fmt.Fprintln(out, "No matching sessions.")
				return nil
			}
			for _, h := range hits {
				title := h.Session.Title
				if title == "" {
					title = "(untitled)"
				}
				repoLabel := h.Session.RepoName
				if repoLabel == "" {
					repoLabel = h.Session.WorkspacePath
				}
				fmt.Fprintf(out, "[%s] %s  %s  (%s)  %s  [%d hits]\n",
					shortAgent(h.Session.Agent),
					shortID(h.Session.ID),
					formatTimestamp(h.Session.UpdatedAt),
					repoLabel,
					title,
					h.HitCount,
				)
				if snip := sanitizeFZF(h.Snippet); snip != "" {
					fmt.Fprintf(out, "    %s: %s\n", h.MatchRole, snip)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&agent, "agent", "", "filter by agent (claude, codex, cursor, agy)")
	cmd.Flags().StringVar(&repo, "repo", "", "filter by repository name substring")
	cmd.Flags().StringVar(&workspace, "workspace", "", "filter by workspace path substring")
	cmd.Flags().StringVar(&machine, "machine", "", "filter by machine name or id")
	cmd.Flags().StringVar(&role, "role", "", "filter matching message role (user, assistant, tool, system)")
	cmd.Flags().StringVar(&sinceStr, "since", "", "sessions updated since (e.g. 7d, 24h, 2026-12-01)")
	cmd.Flags().StringVar(&untilStr, "until", "", "sessions updated before")
	cmd.Flags().IntVarP(&limit, "limit", "n", 25, "maximum sessions to return")
	cmd.Flags().BoolVar(&refresh, "refresh", false, "run a quick incremental index before searching")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	cmd.Flags().BoolVar(&asFZF, "fzf", false, "tab-delimited output for fzf")
	return cmd
}

func newListCmd(flags *appFlags) *cobra.Command {
	var agent, repo, workspace, machine, sinceStr, untilStr string
	var limit int
	var asJSON, asFZF bool

	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List recent indexed sessions",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			since, err := parseTimeFilter(sinceStr)
			if err != nil {
				return err
			}
			until, err := parseTimeFilter(untilStr)
			if err != nil {
				return err
			}
			st, err := flags.openStore(cfg)
			if err != nil {
				return err
			}
			defer st.Close()

			sessions, err := st.ListSessions(cmd.Context(), store.ListQuery{
				Agent:     agent,
				Repo:      repo,
				Workspace: workspace,
				Machine:   machine,
				Since:     since,
				Until:     until,
				Limit:     limit,
			})
			if err != nil {
				return err
			}

			out := ensureStdout(cmd)
			if asJSON {
				return writeJSON(out, sessions)
			}
			if asFZF {
				for _, s := range sessions {
					fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n",
						s.ID,
						shortAgent(s.Agent),
						formatTimestamp(s.UpdatedAt),
						sanitizeFZF(s.RepoName),
						sanitizeFZF(s.Title),
					)
				}
				return nil
			}
			if len(sessions) == 0 {
				fmt.Fprintln(out, "No sessions indexed yet. Run `isess index`.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tAGENT\tUPDATED\tREPO\tMSGS\tTITLE")
			for _, s := range sessions {
				title := s.Title
				if title == "" {
					title = "(untitled)"
				}
				if len(title) > 72 {
					title = title[:69] + "..."
				}
				repoLabel := s.RepoName
				if len(repoLabel) > 28 {
					repoLabel = repoLabel[:25] + "..."
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
					shortID(s.ID), shortAgent(s.Agent), formatTimestamp(s.UpdatedAt),
					repoLabel, s.MessageCount, title)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&agent, "agent", "", "filter by agent (claude, codex, cursor, agy)")
	cmd.Flags().StringVar(&repo, "repo", "", "filter by repository name substring")
	cmd.Flags().StringVar(&workspace, "workspace", "", "filter by workspace path substring")
	cmd.Flags().StringVar(&machine, "machine", "", "filter by machine name or id")
	cmd.Flags().StringVar(&sinceStr, "since", "", "sessions updated since (e.g. 7d, 24h, 2026-12-01)")
	cmd.Flags().StringVar(&untilStr, "until", "", "sessions updated before")
	cmd.Flags().IntVarP(&limit, "limit", "n", 30, "maximum sessions to show")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	cmd.Flags().BoolVar(&asFZF, "fzf", false, "tab-delimited output for fzf")
	return cmd
}

func newShowCmd(flags *appFlags) *cobra.Command {
	var includeTools, includeThinking, asJSON, asMarkdown bool

	cmd := &cobra.Command{
		Use:   "show <session-id>",
		Short: "Display a session transcript by ID or unique prefix",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			st, err := flags.openStore(cfg)
			if err != nil {
				return err
			}
			defer st.Close()

			b, err := st.GetSessionBundle(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			out := ensureStdout(cmd)
			if asJSON {
				return writeJSON(out, b)
			}

			s := b.Session
			if asMarkdown {
				fmt.Fprintf(out, "# %s\n\n", nonEmpty(s.Title, s.ID))
				fmt.Fprintf(out, "- **ID:** `%s`\n", s.ID)
				fmt.Fprintf(out, "- **Agent:** %s\n", s.Agent)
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
				fmt.Fprintf(out, "- **Updated:** %s\n\n---\n\n", formatTimestamp(s.UpdatedAt))
				for _, m := range b.Messages {
					if m.Role == "tool" && !includeTools {
						continue
					}
					fmt.Fprintf(out, "### %s\n\n", strings.ToUpper(m.Role))
					if includeThinking && m.Thinking != "" {
						fmt.Fprintf(out, "<details><summary>Thinking</summary>\n\n%s\n\n</details>\n\n", m.Thinking)
					}
					if m.Role == "tool" {
						fmt.Fprintf(out, "`%s`\n\n", m.ToolSummary)
					} else if m.Content != "" {
						fmt.Fprintf(out, "%s\n\n", m.Content)
					}
				}
				return nil
			}

			fmt.Fprintf(out, "Session:   %s\n", s.ID)
			fmt.Fprintf(out, "Title:     %s\n", nonEmpty(s.Title, "(untitled)"))
			fmt.Fprintf(out, "Agent:     %s  |  Model: %s  |  Machine: %s\n", s.Agent, nonEmpty(s.Model, "-"), nonEmpty(s.MachineName, s.MachineID))
			fmt.Fprintf(out, "Repo:      %s  (%s)\n", nonEmpty(s.RepoName, "-"), nonEmpty(s.WorkspacePath, "-"))
			fmt.Fprintf(out, "Updated:   %s  |  Messages: %d  |  Tokens: %d in / %d out\n",
				formatTimestamp(s.UpdatedAt), s.MessageCount, s.InputTokens, s.OutputTokens)
			fmt.Fprintln(out, strings.Repeat("─", 72))

			for _, m := range b.Messages {
				if m.Role == "tool" && !includeTools {
					continue
				}
				ts := ""
				if m.Timestamp > 0 {
					ts = " " + formatTimestamp(m.Timestamp)
				}
				fmt.Fprintf(out, "\n[%s%s]\n", strings.ToUpper(m.Role), ts)
				if includeThinking && m.Thinking != "" {
					fmt.Fprintf(out, "(thinking)\n%s\n", m.Thinking)
				}
				if m.Role == "tool" {
					fmt.Fprintf(out, "%s\n", m.ToolSummary)
				} else if m.Content != "" {
					fmt.Fprintf(out, "%s\n", m.Content)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&includeTools, "tools", false, "include tool call summaries")
	cmd.Flags().BoolVar(&includeThinking, "thinking", false, "include model thinking blocks")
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
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			st, err := flags.openStore(cfg)
			if err != nil {
				return err
			}
			defer st.Close()

			stats, err := st.Stats(cmd.Context())
			if err != nil {
				return err
			}
			svcStatus, _ := daemon.ServiceStatus()

			detected := detectAgentPaths(cfg)
			payload := map[string]any{
				"machine_id":   cfg.MachineID,
				"machine_name": cfg.MachineName,
				"db_path":      cfg.DBPath,
				"sync":         cfg.Sync,
				"service":      svcStatus,
				"stats":        stats,
				"detected":     detected,
			}

			out := ensureStdout(cmd)
			if asJSON {
				return writeJSON(out, payload)
			}
			fmt.Fprintf(out, "Machine:   %s (%s)\n", cfg.MachineName, cfg.MachineID)
			fmt.Fprintf(out, "Database:  %s (%s)\n", cfg.DBPath, formatBytes(stats.DBSizeBytes))
			fmt.Fprintf(out, "Sessions:  %d total (%d messages, latest %s)\n",
				stats.TotalSessions, stats.TotalMessages, formatTimestamp(stats.LastUpdatedAt))
			if len(stats.ByAgent) > 0 {
				fmt.Fprintln(out, "By agent:")
				keys := sortedKeys(stats.ByAgent)
				for _, k := range keys {
					fmt.Fprintf(out, "  %-14s %d\n", k, stats.ByAgent[k])
				}
			}
			if len(stats.ByMachine) > 0 {
				fmt.Fprintln(out, "By machine:")
				keys := sortedKeys(stats.ByMachine)
				for _, k := range keys {
					fmt.Fprintf(out, "  %-24s %d\n", k, stats.ByMachine[k])
				}
			}
			if cfg.Sync.Backend != "" {
				fmt.Fprintf(out, "Sync:      %s (%s)\n", cfg.Sync.Backend, cfg.Sync.FolderPath)
			} else {
				fmt.Fprintln(out, "Sync:      disabled")
			}
			fmt.Fprintf(out, "Service:   %s\n", svcStatus)
			fmt.Fprintln(out, "Detected local agent sources:")
			for _, name := range []string{"claude_code", "codex", "cursor_ide", "cursor_cli", "antigravity"} {
				paths := detected[name]
				if len(paths) == 0 {
					fmt.Fprintf(out, "  %-14s (none)\n", name)
				} else {
					fmt.Fprintf(out, "  %-14s %s\n", name, strings.Join(paths, ", "))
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
		Short: "Install, uninstall, or inspect the OS background service (launchd / systemd)",
	}
	svc.AddCommand(
		&cobra.Command{
			Use:   "install",
			Short: "Install and start the background user service",
			RunE: func(cmd *cobra.Command, args []string) error {
				cfg, err := flags.loadConfig()
				if err != nil {
					return err
				}
				p, err := daemon.InstallService("", flags.configPath, filepath.Dir(cfg.DBPath))
				if err != nil {
					return err
				}
				fmt.Fprintf(ensureStdout(cmd), "Installed and started service: %s\n", p)
				return nil
			},
		},
		&cobra.Command{
			Use:   "uninstall",
			Short: "Stop and remove the background user service",
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := daemon.UninstallService(); err != nil {
					return err
				}
				fmt.Fprintln(ensureStdout(cmd), "Uninstalled background service.")
				return nil
			},
		},
		&cobra.Command{
			Use:   "status",
			Short: "Show background service status",
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := daemon.ServiceStatus()
				if err != nil {
					return err
				}
				fmt.Fprintln(ensureStdout(cmd), s)
				return nil
			},
		},
	)
	return svc
}

func detectAgentPaths(cfg config.Config) map[string][]string {
	home, _ := os.UserHomeDir()
	res := map[string][]string{}
	check := func(key, p string) {
		if p == "" {
			return
		}
		if _, err := os.Stat(p); err == nil {
			res[key] = append(res[key], p)
		}
	}

	if cfg.Index.ClaudeProjectsDir != "" {
		check("claude_code", cfg.Index.ClaudeProjectsDir)
	} else if env := os.Getenv("CLAUDE_CONFIG_DIR"); env != "" {
		check("claude_code", filepath.Join(env, "projects"))
	} else if home != "" {
		check("claude_code", filepath.Join(home, ".claude", "projects"))
	}

	if cfg.Index.CodexHomeDir != "" {
		check("codex", filepath.Join(cfg.Index.CodexHomeDir, "sessions"))
	} else if env := os.Getenv("CODEX_HOME"); env != "" {
		check("codex", filepath.Join(env, "sessions"))
	} else if home != "" {
		check("codex", filepath.Join(home, ".codex", "sessions"))
	}

	if len(cfg.Index.CursorStorePaths) > 0 {
		for _, p := range cfg.Index.CursorStorePaths {
			check("cursor_ide", p)
		}
	} else {
		check("cursor_ide", cursortranscript.DefaultStorePath())
	}
	if cfg.Index.CursorProjectsDir != "" {
		check("cursor_cli", cfg.Index.CursorProjectsDir)
	} else {
		check("cursor_cli", cursorcli.DefaultProjectsDir())
	}

	agyRoots := cfg.Index.AntigravityRoots
	if len(agyRoots) == 0 {
		agyRoots = agytranscript.DefaultRoots()
	}
	for _, r := range agyRoots {
		check("antigravity", r)
	}
	return res
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// Keep context import used cleanly for future subcommands.
var _ = context.Background
