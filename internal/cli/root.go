// Package cli implements the Cobra command-line interface for isess.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/daemon"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/store"
	isync "github.com/danhper/isess/internal/sync"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type appFlags struct {
	configPath string
	dbPath     string
}

// Version is the isess version, overridden at build time via
// -ldflags "-X github.com/danhper/isess/internal/cli.Version=...".
var Version = "dev"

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
			"Config: ~/.config/isess/config.toml ($ISESS_CONFIG)\n" +
			"Get started with `isess setup` (interactive), or `isess setup --yes` to accept\n" +
			"detected defaults non-interactively. `isess setup --help` is the complete setup,\n" +
			"multi-account `[[index.sources]]`, sync, encryption, skill, and service guide.",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&flags.configPath, "config", "", "path to config.toml (default ~/.config/isess/config.toml)")
	root.PersistentFlags().StringVar(&flags.dbPath, "db", "", "override local SQLite DB path")

	root.AddCommand(
		newSetupCmd(flags),
		newIndexCmd(flags),
		newSyncCmd(flags),
		newEncryptionCmd(flags),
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
		cfg.DBPath = config.ExpandPath(f.dbPath)
	}
	return cfg, nil
}

func (f *appFlags) openStore(cfg config.Config) (*store.Store, error) {
	return store.Open(cfg.DBPath)
}

func acquireWriteLock(cfg config.Config) (*daemon.FileLock, error) {
	return daemon.AcquireLock(filepath.Join(filepath.Dir(cfg.DBPath), "write.lock"), false)
}

func newSyncEngine(ctx context.Context, cfg config.Config, st *store.Store) (*isync.Engine, error) {
	return isync.NewEngineFromConfig(ctx, cfg, st)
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

func formatAgentLabel(agent, account string) string {
	base := model.ShortAgent(agent)
	if strings.TrimSpace(account) == "" {
		return base
	}
	return base + "/" + account
}

func isTerminalFile(f *os.File) bool {
	if f == nil {
		return false
	}
	// A real TTY check: /dev/null is also a character device.
	return term.IsTerminal(int(f.Fd()))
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
