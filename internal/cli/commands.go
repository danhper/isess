package cli

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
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
	"github.com/spf13/cobra"
)

func newInitCmd(flags *appFlags) *cobra.Command {
	var syncFolder, machineName string
	var s3Bucket, s3Prefix, s3Region, s3Endpoint, s3Profile string
	var s3PathStyle, force bool

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize isess config file and machine identity",
		Long: "Initialize ~/.config/isess/config.toml (or $ISESS_CONFIG) with a\n" +
			"machine identity and optional sync backend (folder or S3-compatible bucket).\n\n" +
			"For an interactive walkthrough (including multiple accounts, skill install,\n" +
			"initial index, and background service), run `isess setup`. Run\n" +
			"`isess setup --help` (or `isess help setup`) for the full config.toml guide.",
		RunE: func(cmd *cobra.Command, args []string) error {
			pathStyleChanged := cmd.Flags().Changed("sync-s3-path-style")
			s3FlagsSet := s3Bucket != "" || s3Prefix != "" || s3Region != "" || s3Endpoint != "" || s3Profile != "" || pathStyleChanged
			if syncFolder != "" && s3FlagsSet {
				return fmt.Errorf("cannot combine --sync-folder with --sync-s3-* flags")
			}

			applySyncFlags := func(cfg *config.Config) (bool, error) {
				if syncFolder != "" {
					cfg.Sync.Backend = "folder"
					cfg.Sync.FolderPath = syncFolder
					cfg.Sync.S3 = config.S3Config{}
					return true, nil
				}
				if s3FlagsSet {
					if cfg.Sync.Backend != "s3" && s3Bucket == "" && cfg.Sync.S3.Bucket == "" {
						return false, fmt.Errorf("--sync-s3-bucket is required when configuring S3 sync")
					}
					cfg.Sync.Backend = "s3"
					cfg.Sync.FolderPath = ""
					if s3Bucket != "" {
						cfg.Sync.S3.Bucket = s3Bucket
					}
					if cmd.Flags().Changed("sync-s3-prefix") {
						cfg.Sync.S3.Prefix = s3Prefix
					}
					if cmd.Flags().Changed("sync-s3-region") {
						cfg.Sync.S3.Region = s3Region
					}
					if cmd.Flags().Changed("sync-s3-endpoint") {
						cfg.Sync.S3.Endpoint = s3Endpoint
					}
					if cmd.Flags().Changed("sync-s3-profile") {
						cfg.Sync.S3.Profile = s3Profile
					}
					if pathStyleChanged {
						v := s3PathStyle
						cfg.Sync.S3.ForcePathStyle = &v
					}
					return true, nil
				}
				return false, nil
			}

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
					changed, err := applySyncFlags(&cfg)
					if err != nil {
						return err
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
					fmt.Fprintf(ensureStdout(cmd), "Config already exists at %s (use --force to overwrite or pass --sync-folder / --sync-s3-bucket to update)\n", cfgPath)
					return nil
				}
			}

			cfg := config.Default()
			if flags.dbPath != "" {
				cfg.DBPath = config.ExpandPath(flags.dbPath)
			}
			if machineName != "" {
				cfg.MachineName = machineName
			}
			if _, err := applySyncFlags(&cfg); err != nil {
				return err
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
				fmt.Fprintf(out, "  sync:         %s (%s)\n", cfg.Sync.Backend, cfg.Sync.TargetSummary())
			} else {
				fmt.Fprintf(out, "  sync:         disabled (enable with `isess init --sync-folder <path>` or `--sync-s3-bucket <bucket>`)\n")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&syncFolder, "sync-folder", "", "synced folder path (e.g. iCloud Drive, Syncthing, Dropbox)")
	cmd.Flags().StringVar(&s3Bucket, "sync-s3-bucket", "", "S3 or S3-compatible bucket name for sync")
	cmd.Flags().StringVar(&s3Prefix, "sync-s3-prefix", "", "optional key prefix inside the S3 bucket (e.g. isess)")
	cmd.Flags().StringVar(&s3Region, "sync-s3-region", "", "S3 region (e.g. us-east-1, eu-west-1, auto)")
	cmd.Flags().StringVar(&s3Endpoint, "sync-s3-endpoint", "", "custom S3-compatible endpoint URL (e.g. R2, MinIO, Backblaze B2)")
	cmd.Flags().StringVar(&s3Profile, "sync-s3-profile", "", "AWS shared credentials/config profile name for S3 sync")
	cmd.Flags().BoolVar(&s3PathStyle, "sync-s3-path-style", false, "force path-style S3 URLs (defaults to true with --sync-s3-endpoint, false for AWS S3)")
	cmd.Flags().StringVar(&machineName, "machine-name", "", "friendly machine name (default hostname)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing config file")
	return cmd
}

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

			st, err := flags.openStore(cfg)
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
			out := ensureStdout(cmd)
			if asJSON {
				return writeJSON(out, rep)
			}
			fmt.Fprintf(out, "Indexed %d sessions (discovered=%d skipped=%d errors=%d) in %dms\n",
				rep.Indexed, rep.Discovered, rep.Skipped, len(rep.Errors), rep.DurationMs)
			if len(rep.ByAgent) > 0 {
				for _, k := range sortedKeys(rep.ByAgent) {
					fmt.Fprintf(out, "  %-12s %d\n", k, rep.ByAgent[k])
				}
			}
			if len(rep.ByAccount) > 0 {
				fmt.Fprintln(out, "By account:")
				for _, k := range sortedKeys(rep.ByAccount) {
					fmt.Fprintf(out, "  %-12s %d\n", k, rep.ByAccount[k])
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
	cmd.Flags().StringSliceVar(&accounts, "account", nil, "limit to specific named accounts (e.g. work, personal)")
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

			eng, err := newSyncEngine(cmd.Context(), cfg, st)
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

type sessionFilterFlags struct {
	agent, account, repo, workspace, machine, sinceStr, untilStr string
	limit                                                        int
	here, asJSON, asFZF                                          bool
}

func (f *sessionFilterFlags) bind(cmd *cobra.Command, defaultLimit int, limitDesc string) {
	cmd.Flags().StringVar(&f.agent, "agent", "", "filter by agent (claude, codex, cursor, agy)")
	cmd.Flags().StringVar(&f.account, "account", "", "filter by named account (e.g. work, personal)")
	cmd.Flags().BoolVar(&f.here, "here", false, "filter to the current working directory's git repository")
	cmd.Flags().StringVar(&f.repo, "repo", "", "filter by repository name substring")
	cmd.Flags().StringVar(&f.workspace, "workspace", "", "filter by workspace path substring")
	cmd.Flags().StringVar(&f.machine, "machine", "", "filter by machine name or id")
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
	var role string
	var refresh bool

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
				Agent:     f.agent,
				Account:   f.account,
				Repo:      resolvedRepo,
				Workspace: f.workspace,
				Machine:   f.machine,
				Role:      role,
				Since:     since,
				Until:     until,
				Limit:     f.limit,
			})
			if err != nil {
				return err
			}

			out := ensureStdout(cmd)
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
				fmt.Fprintln(out, "No matching sessions.")
				return nil
			}
			for _, h := range hits {
				title := nonEmpty(h.Session.Title, "(untitled)")
				repoLabel := nonEmpty(h.Session.RepoName, h.Session.WorkspacePath)
				fmt.Fprintf(out, "[%s] %s  %s  (%s)  %s  [%d hits]\n",
					formatAgentLabel(h.Session.Agent, h.Session.Account),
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
	f.bind(cmd, 25, "maximum sessions to return")
	cmd.Flags().StringVar(&role, "role", "", "filter matching message role (user, assistant, tool, system)")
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
			st, err := flags.openStore(cfg)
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
				Since:       since,
				Until:       until,
				MinMessages: minMsgs,
				Limit:       f.limit,
			})
			if err != nil {
				return err
			}

			out := ensureStdout(cmd)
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
				if f.agent != "" || f.account != "" || resolvedRepo != "" || f.workspace != "" || f.machine != "" || !since.IsZero() || !until.IsZero() {
					fmt.Fprintln(out, "No matching sessions.")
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
	var includeTools, includeThinking, asJSON, asMarkdown bool
	var roles []string
	var fromSeq, toSeq, head, tail int

	cmd := &cobra.Command{
		Use:   "show <session-id>",
		Short: "Display a session transcript by ID or unique prefix",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := buildShowFilterOpts(roles, includeTools, includeThinking, asJSON, fromSeq, toSeq, head, tail)
			if err != nil {
				return err
			}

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

			shown, totalEligible := filterShowMessages(b.Messages, opts)
			out := ensureStdout(cmd)
			if asJSON {
				copyBundle := *b
				copyBundle.Messages = shown
				return writeJSON(out, &copyBundle)
			}

			s := b.Session
			sliced := opts.fromSeq > 0 || opts.toSeq > 0 || opts.head > 0 || opts.tail > 0 || len(opts.roles) > 0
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
	cmd.Flags().BoolVar(&includeTools, "tools", false, "include tool call summaries")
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
			var skillStatuses []skill.TargetStatus
			if mgr, merr := skill.ManagerForConfig(cfg); merr == nil {
				skillStatuses = mgr.Status()
			}

			detectedSources := detectAgentSources(cfg)
			detectedMap := make(map[string][]string, len(detectedSources))
			for _, ds := range detectedSources {
				detectedMap[ds.Label] = append(detectedMap[ds.Label], ds.Paths...)
			}
			encStatus := gatherEncryptionStatus(cmd.Context(), cfg)
			payload := map[string]any{
				"machine_id":       cfg.MachineID,
				"machine_name":     cfg.MachineName,
				"db_path":          cfg.DBPath,
				"sync":             cfg.Sync,
				"encryption":       encStatus,
				"service":          svcStatus,
				"skills":           skillStatuses,
				"stats":            stats,
				"detected":         detectedMap,
				"detected_sources": detectedSources,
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
			if len(stats.ByAccount) > 0 {
				fmt.Fprintln(out, "By account:")
				for _, k := range sortedKeys(stats.ByAccount) {
					fmt.Fprintf(out, "  %-14s %d\n", k, stats.ByAccount[k])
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
				fmt.Fprintf(ensureStdout(cmd), "Installed and started service: %s\n", p)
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
				fmt.Fprintln(ensureStdout(cmd), "Uninstalled background service.")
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
				fmt.Fprintf(ensureStdout(cmd), "Restarted service: %s\n", p)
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
				fmt.Fprintln(ensureStdout(cmd), s)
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

func detectAgentSources(cfg config.Config) []detectedSource {
	sources, err := config.ResolveSources(cfg)
	if err != nil {
		return nil
	}
	out := make([]detectedSource, 0, len(sources))
	for _, src := range sources {
		out = append(out, detectedSource{
			Label:       src.DisplayLabel(),
			Agent:       string(src.Agent),
			Account:     src.Account,
			SyncEnabled: src.SyncEnabled,
			Paths:       src.DetectedPaths(),
		})
	}
	return out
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
