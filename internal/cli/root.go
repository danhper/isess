// Package cli implements the Cobra command-line interface for isess.
package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/internal/daemon"
	"github.com/danhper/indexed-sessions/internal/store"
	isync "github.com/danhper/indexed-sessions/internal/sync"
	"github.com/danhper/indexed-sessions/internal/sync/folder"
	"github.com/spf13/cobra"
)

type appFlags struct {
	configPath string
	dbPath     string
}

// Execute builds and runs the root isess CLI command.
func Execute() error {
	return NewRootCmd().Execute()
}

// NewRootCmd constructs the Cobra command tree for isess.
func NewRootCmd() *cobra.Command {
	flags := &appFlags{}
	root := &cobra.Command{
		Use:   "isess",
		Short: "Index, search, and sync coding agent sessions across computers",
		Long: "Index, full-text search, and sync coding-agent sessions from Claude Code,\n" +
			"Codex, Cursor (IDE + CLI), and Antigravity into a local SQLite + FTS5 DB.\n\n" +
			"Config: ~/.config/indexed-sessions/config.toml ($ISESS_CONFIG)\n" +
			"Run `isess setup` for an interactive walkthrough, or `isess setup --help`\n" +
			"(`isess help setup`) for the complete setup, multi-account `[[index.sources]]`,\n" +
			"sync, skill, and daemon guide.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&flags.configPath, "config", "", "path to config.toml (default ~/.config/indexed-sessions/config.toml)")
	root.PersistentFlags().StringVar(&flags.dbPath, "db", "", "override local SQLite DB path")

	root.AddCommand(
		newInitCmd(flags),
		newSetupCmd(flags),
		newIndexCmd(flags),
		newSyncCmd(flags),
		newSearchCmd(flags),
		newListCmd(flags),
		newShowCmd(flags),
		newStatusCmd(flags),
		newDaemonCmd(flags),
		newServiceCmd(flags),
		newSkillCmd(flags),
	)
	return root
}

func (f *appFlags) loadConfig() (config.Config, error) {
	cfg, err := config.Load(f.configPath)
	if err != nil {
		return cfg, err
	}
	if f.dbPath != "" {
		cfg.DBPath = f.dbPath
	}
	return cfg, nil
}

func (f *appFlags) openStore(cfg config.Config) (*store.Store, error) {
	return store.Open(cfg.DBPath)
}

func acquireWriteLock(cfg config.Config) (*daemon.FileLock, error) {
	return daemon.AcquireLock(filepath.Join(filepath.Dir(cfg.DBPath), "write.lock"), false)
}

func newSyncEngine(cfg config.Config, st *store.Store) (*isync.Engine, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Sync.Backend)) {
	case "":
		return nil, fmt.Errorf("sync is not configured; run `isess init --sync-folder <dir>` or set [sync] in %s", configPathLabel(cfg))
	case "folder":
		remote, err := folder.New(cfg.Sync.FolderPath)
		if err != nil {
			return nil, err
		}
		return isync.NewEngine(st, remote, isync.EngineConfig{
			MachineID:        cfg.MachineID,
			IndexThinking:    cfg.Index.IndexThinking,
			CompactThreshold: cfg.Sync.CompactThreshold,
		})
	default:
		return nil, fmt.Errorf("unsupported sync backend %q (supported: folder)", cfg.Sync.Backend)
	}
}

func configPathLabel(cfg config.Config) string {
	_ = cfg
	return config.DefaultConfigPath()
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// parseTimeFilter accepts YYYY-MM-DD, RFC3339, or relative durations like "7d",
// "24h", "30m".
func parseTimeFilter(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if strings.HasSuffix(raw, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(raw, "d")); err == nil && days >= 0 {
			return time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour), nil
		}
	}
	if dur, err := time.ParseDuration(raw); err == nil {
		return time.Now().UTC().Add(-dur), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q (use e.g. 7d, 24h, 2026-12-01, or RFC3339)", raw)
}

func formatTimestamp(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).Local().Format("2006-01-02 15:04")
}

func shortAgent(agent string) string {
	switch agent {
	case "claude_code":
		return "claude"
	case "antigravity":
		return "agy"
	default:
		return agent
	}
}

func formatAgentLabel(agent, account string) string {
	base := shortAgent(agent)
	if strings.TrimSpace(account) == "" {
		return base
	}
	return base + "/" + account
}

func shortID(id string) string {
	if idx := strings.IndexByte(id, ':'); idx >= 0 && len(id)-idx-1 > 8 {
		return id[idx+1 : idx+9]
	}
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func formatBytes(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func sanitizeFZF(s string) string {
	s = strings.ReplaceAll(s, "\t", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func ensureStdout(cmd *cobra.Command) io.Writer {
	if w := cmd.OutOrStdout(); w != nil {
		return w
	}
	return os.Stdout
}
