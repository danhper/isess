package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/daemon"
	"github.com/danhper/isess/internal/indexer"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/sessions"
	"github.com/danhper/isess/internal/skill"
	"github.com/danhper/isess/internal/store"
	isync "github.com/danhper/isess/internal/sync"
	"github.com/danhper/isess/skills"
	"github.com/spf13/cobra"
)

const setupGuideText = `# isess Setup & Configuration Guide

One command sets everything up: ` + "`isess setup`" + `. It writes the config, picks
the agent sources to index, optionally configures cross-machine sync and age
encryption, installs the isess Agent Skill, runs the first index (and sync), and
installs the background auto-indexer service (launchd / systemd).

isess indexes coding-agent sessions from Claude Code, Codex, Cursor (IDE + CLI),
and Antigravity into a local SQLite + FTS5 database and optionally syncs them
across machines via a shared folder (iCloud Drive, Syncthing, Dropbox, etc.) or
any S3-compatible object storage (AWS S3, Cloudflare R2, MinIO, Backblaze B2,
DigitalOcean Spaces, Wasabi, Tigris, Garage, Ceph, etc.).

## Quick Start

  isess setup                       # interactive walkthrough (terminal)
  isess setup --yes                 # non-interactive: accept every default
  isess setup --yes --sync-folder "~/Library/Mobile Documents/com~apple~CloudDocs/isess"
  isess setup --yes --sync-s3-bucket my-bucket --sync-s3-region us-east-1
  isess setup --yes --sync-s3-bucket my-bucket --sync-s3-prefix isess \
      --sync-s3-endpoint "https://<account>.r2.cloudflarestorage.com" --sync-s3-region auto --sync-s3-profile r2

Every flag answers the matching question (it is not asked); --yes accepts the
default answer for every remaining question. Without a terminal (e.g. when run
by a coding agent), --yes is required. Re-running setup is safe: the existing
config provides the defaults, and existing [[index.sources]] are kept unless
--source / --local-source is given.

Defaults accepted by --yes:
- machine name: existing value, else hostname
- sync: existing value, else disabled
- encryption: existing value, else off (forced on when the sync store already
  requires age; pass --encrypt to generate ~/.config/isess/age.key)
- sources: existing [[index.sources]], else every detected agent directory
  (sibling accounts such as ~/.claude.personal get an account name derived
  from the directory suffix)
- install the skill for detected agents, index now, sync now, install service
  (skip with --skip-skill, --skip-index, --skip-service)

## File Locations

- Config file: ~/.config/isess/config.toml
  (override with $ISESS_CONFIG, $XDG_CONFIG_HOME, or --config <path>)
- Local DB:    ~/.local/share/isess/index.db
  (override with $ISESS_DATA_DIR, $XDG_DATA_HOME, or --db <path>)
  Keep index.db strictly local; never put it inside a cloud-synced folder.

## Multiple Accounts / Subscriptions

Add ` + "`[[index.sources]]`" + ` entries to ~/.config/isess/config.toml:

  [[index.sources]]
  agent = "claude"
  name  = "work"
  paths = ["~/.claude"]
  sync  = false  # optional: index locally, never push to remote sync folder

  [[index.sources]]
  agent = "claude"
  name  = "personal"
  paths = ["~/.claude.personal"]

  # One account can list multiple paths (e.g. Antigravity IDE + CLI, or Cursor IDE + CLI):
  [[index.sources]]
  agent = "antigravity"
  name  = "work"
  paths = ["~/.gemini/antigravity", "~/.gemini/antigravity-cli"]

Important rules:
- Explicit sources behavior: When ` + "`[[index.sources]]`" + ` is present in config.toml,
  ONLY the sources listed there are indexed, watched by the daemon, shown in
  ` + "`isess status`" + `, and targeted by ` + "`isess skill`" + `. Include every agent/account
  you want to use (if ` + "`[[index.sources]]`" + ` is omitted, all 4 default agents are
  auto-discovered).
- Each entry specifies ` + "`paths = [...]`" + ` with one or more directories for that account.
  Omit paths to use the agent's default location on this machine (CLAUDE_CONFIG_DIR
  and CODEX_HOME are ignored), so one shared source list works across operating systems.
- Supported agents & path conventions:
    claude       root dir (~/.claude, ~/.claude.personal) or .../projects
    codex        root dir (~/.codex, ~/.codex.personal) or .../sessions
    cursor       root dir (~/.cursor, ~/.cursor.personal), .../projects,
                 Cursor user-data dir, or a state.vscdb file path
    antigravity  app-data roots containing brain/ (e.g. ~/.gemini/antigravity,
                 ~/.gemini/antigravity-cli), or a directory of such roots like
                 Orca's agy-sessions (~/.config/orca/agy-sessions or
                 ~/.local/share/orca/agy-sessions on Linux;
                 ~/Library/Application Support/orca/agy-sessions on macOS;
                 subdirs found at scan time)
- sync = false prevents future pushes for that source. It does not delete
  sessions that were already pushed before sync = false was enabled.
- Multi-machine consistency: Use the same ` + "`name`" + ` values across computers so
  ` + "`--account <name>`" + ` filters unify sessions from every machine.

## Complete config.toml Reference

  # include    = ["~/dotfiles/isess/shared.toml"] # optional; loaded first, this file overrides
                                                  # (tables merge, arrays replace; relative to this file)
  machine_id   = "<auto-generated-uuid>"
  machine_name = "my-laptop"
  # db_path    = "~/.local/share/isess/index.db"  # optional; omitted when using default (paths support ~, $HOME, $XDG_*)

  [index]
  # agents = ["claude", "codex", "cursor", "antigravity"] # empty = all agents
  index_thinking     = false
  index_tool_input   = false # also search every tool call's full input (commands, written file contents,
                             # edit text); roughly doubles the DB
  index_tool_output  = false # also search every tool call's full output (command output, file reads,
                             # search results); much larger still
  max_tool_output_bytes = 8192 # per-call cap on stored tool output, -1 = no limit (max_message_bytes still applies)
                             # After enabling either, run ` + "`isess index --full`" + `.
  max_message_bytes  = 65536 # per stored text field; -1 = no limit
  max_age_days       = 365 # only index local sessions modified within the last N days; -1 = no limit (does not prune persisted sessions)
  exclude_matching   = []  # Go regexps matched against workspace paths, e.g. ["^/tmp/agent-run-"]

  [[index.sources]]
  agent = "claude"
  name  = "work"
  paths = ["~/.claude"]
  sync  = false

  [[index.sources]]
  agent = "claude"
  name  = "personal"
  paths = ["~/.claude.personal"]

  [sync]
  backend           = "folder"  # "" (disabled), "folder", or "s3"
  folder_path       = "~/Library/Mobile Documents/com~apple~CloudDocs/isess"
  compact_threshold = 25

  # Or use S3 / S3-compatible object storage (AWS S3, Cloudflare R2, MinIO, Backblaze B2, etc.):
  # [sync]
  # backend           = "s3"
  # compact_threshold = 25
  #
  # [sync.s3]
  # bucket                    = "my-isess-sessions"
  # prefix                    = "isess"                                     # optional key prefix inside bucket
  # region                    = "auto"                                      # e.g. us-east-1, eu-west-1, auto (R2/Tigris)
  # endpoint                  = "https://<account>.r2.cloudflarestorage.com" # omit for AWS S3
  # force_path_style          = true                                        # optional; defaults to true when endpoint is set
  # profile                   = "r2"                                        # optional ~/.aws/{credentials,config} profile
  # access_key_id             = ""                                          # optional static access key ID
  # secret_access_key         = ""                                          # optional static secret key (prefer profile, env, or secret_access_key_command)
  # secret_access_key_command = ["security", "find-generic-password", "-a", "isess", "-s", "isess-s3-secret", "-w"]
  #
  # S3 credentials precedence:
  #   1. ISESS_S3_ACCESS_KEY_ID / ISESS_S3_SECRET_ACCESS_KEY (+ optional ISESS_S3_SESSION_TOKEN)
  #   2. [sync.s3] access_key_id + secret_access_key or secret_access_key_command
  #   3. [sync.s3] profile (~/.aws/credentials and ~/.aws/config, incl. credential_process)
  #   4. AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY (+ optional AWS_SESSION_TOKEN)
  #   5. AWS_PROFILE / default profile in ~/.aws/credentials and ~/.aws/config

  [sync.encryption]
  method           = "age"                                # "" (disabled) or "age"
  identity_file    = "~/.config/isess/age.key" # age X25519/hybrid or unencrypted SSH key (0600, outside sync folder)
  # Or read key from OS keychain / secret manager instead of a file (daemon-safe):
  # identity_command = ["security", "find-generic-password", "-a", "isess", "-s", "isess-age-key", "-w"]
  # identity_command = ["secret-tool", "lookup", "service", "isess-age-key", "account", "isess"]
  # Optional explicit recipients (defaults to the identity's own public key):
  # recipients       = ["age1...", "ssh-ed25519 ..."]
  # recipients_file  = "~/.config/isess/recipients.txt"

  [daemon]
  debounce_seconds   = 5
  sweep_interval_sec = 180
  sync_interval_sec  = 180

## Sync Encryption (age)

Synced objects (` + "`*.jsonl.gz.age`" + `) can be client-side encrypted with ` + "`age`" + `
while keeping the local SQLite DB (` + "`index.db`" + `) unencrypted for fast FTS5 search:

  # Generate a new dedicated age key (~/.config/isess/age.key, 0600):
  isess encryption init

  # Or store the key in macOS Keychain / Linux Secret Service (no key file on disk):
  isess encryption init --keychain

  # Or reuse an existing age key or unencrypted SSH key:
  isess encryption init --identity-file ~/.ssh/id_ed25519

  # Copy/import an existing key onto another machine over SSH or from a password manager:
  isess encryption export | ssh other-host 'isess encryption init --keychain --import-stdin'
  # (Or omit --keychain to write a 0600 ~/.config/isess/age.key file on
  # headless Linux or macOS over SSH when the remote login keychain is locked.)

  # Encrypt all existing plaintext sync files across all machines and mark format.json:
  isess encryption migrate

  # Inspect local key health + remote format/object counts, export key, or rotate keys:
  isess encryption status
  isess encryption pubkey
  isess encryption export      # print key (or -o backup.key) to copy to another machine
  isess encryption reencrypt --old-identity-file ~/.config/isess/age.key.old

Notes:
- Never place ` + "`identity_file`" + ` inside ` + "`sync.folder_path`" + `.
- Passphrase-protected SSH keys cannot be decrypted non-interactively by ` + "`isess daemon`" + `
  (` + "`age`" + ` cannot decrypt via ` + "`ssh-agent`" + `); use a dedicated age key file (` + "`0600`" + `)
  or ` + "`identity_command`" + ` (OS keychain).
- When migrating a machine that already has a running daemon, restart the service
  (` + "`isess service restart`" + `) right after enabling encryption and then verify
  ` + "`isess encryption status`" + ` reports ` + "`plaintext=0`" + ` (re-run ` + "`isess encryption migrate`" + `
  if an older daemon pushed any stray plaintext files before restarting).

## Notes for Coding Agents Setting Up isess

When configuring isess on behalf of a user (see also docs/agent-setup.md in the
repo for the full end-to-end installation + setup runbook):
1. Ensure the ` + "`isess`" + ` binary you invoke is already installed at its permanent
   PATH location before running setup (` + "`isess service install`" + ` pins os.Executable()).
2. Inspect the current state first: ` + "`isess status --json`" + ` (or ` + "`isess status`" + `)
   lists config_path, sync target, active sources, and all detected_candidates
   (including sibling accounts like ~/.claude.personal). Also run
   ` + "`isess encryption status`" + ` if sync is already configured.
3. Confirm with the user BEFORE running ` + "`isess setup --yes`" + ` with sync flags
   (setup immediately indexes and pushes synced sources unless --skip-index is
   passed): which detected directories are real accounts and their names, the
   sync destination (if any), whether any account must stay local-only
   (sync = false), and whether to encrypt.
4. Prepare prerequisites before setup when applicable:
   - S3 credentials: launchd/systemd services do NOT inherit shell env vars
     (ISESS_S3_*, AWS_*). Use a daemon-safe ~/.aws profile (--sync-s3-profile)
     or configure [sync.s3] credentials/secret_access_key_command in config.toml.
   - Joining an already-encrypted sync store (2nd+ machine): import the existing
     key BEFORE setup so initial sync can decrypt:
       isess encryption export | ssh new-host 'isess encryption init --import-stdin'
     (or locally, copy age.key to ~/.config/isess/age.key 0600 or pipe into
     ` + "`isess encryption init --import-stdin`" + `).
   - New encrypted store with OS keychain: run ` + "`isess encryption init --keychain`" + `
     BEFORE ` + "`isess setup --yes`" + ` (--identity-file keychain writes identity_command
     without generating/storing a key).
5. Run setup non-interactively, answering with flags, e.g.:
     isess setup --yes \
       --source claude/personal=~/.claude.personal \
       --local-source claude/work=~/.claude \
       --source codex=~/.codex \
       --sync-folder "<path-to-synced-folder>" --encrypt
   ` + "`--source`" + ` / ` + "`--local-source`" + ` replace ALL existing [[index.sources]]
   (sources not listed are no longer indexed). Format: agent[/name]=path[,path...].
   Copy all paths you want to keep from ` + "`isess status --json`" + ` (including Cursor
   IDE's ` + "`state.vscdb`" + ` and Orca's ` + "`agy-sessions`" + ` container, never its per-session
   subdirs). Alternatively, run ` + "`isess setup --yes --skip-index --skip-service`" + `,
   edit config.toml, then run ` + "`isess index`" + `, ` + "`isess sync`" + `, and ` + "`isess service install`" + `.
6. Check stdout and verify with ` + "`isess status`" + `, ` + "`isess service status`" + `, and
   ` + "`isess encryption status`" + ` (setup exits 0 even if sync/migration/service logs
   a warning). Confirm plaintext=0 if encryption was enabled on an existing store;
   run ` + "`isess encryption migrate`" + ` otherwise. After hand-editing config.toml, run
   ` + "`isess index`" + ` + ` + "`isess service restart`" + ` (use ` + "`isess index --full`" + ` after enabling
   index_tool_input, index_tool_output, or index_thinking).
`

type setupDeps struct {
	homeDir        string
	getenv         func(string) string
	goos           string
	installService func(binPath, configPath, logDir string) (string, error)
	serviceStatus  func() (string, error)
	skipTTYCheck   bool
}

func defaultSetupDeps() setupDeps {
	home, _ := os.UserHomeDir()
	return setupDeps{
		homeDir:        home,
		getenv:         os.Getenv,
		goos:           runtime.GOOS,
		installService: daemon.InstallService,
		serviceStatus:  daemon.ServiceStatus,
	}
}

// setupOptions holds `isess setup` flags. Each flag answers one wizard
// question (which is then not asked); yes accepts the default answer for every
// remaining question.
type setupOptions struct {
	yes          bool
	machineName  string
	syncFolder   string
	noSync       bool
	s3Bucket     string
	s3Prefix     string
	s3Region     string
	s3Endpoint   string
	s3Profile    string
	s3PathStyle  bool
	encrypt      bool
	identityFile string
	sources      []string
	localSources []string
	skipSkill    bool
	skipIndex    bool
	skipService  bool

	// set from cmd.Flags().Changed
	s3PrefixSet, s3RegionSet, s3EndpointSet, s3ProfileSet, s3PathStyleSet bool
}

func (o *setupOptions) s3Given() bool {
	return o.s3Bucket != "" || o.s3PrefixSet || o.s3RegionSet || o.s3EndpointSet || o.s3ProfileSet || o.s3PathStyleSet
}

func (o *setupOptions) syncGiven() bool {
	return o.syncFolder != "" || o.noSync || o.s3Given()
}

func (o *setupOptions) sourcesGiven() bool {
	return len(o.sources) > 0 || len(o.localSources) > 0
}

func (o *setupOptions) validate() error {
	n := 0
	for _, b := range []bool{o.syncFolder != "", o.noSync, o.s3Given()} {
		if b {
			n++
		}
	}
	if n > 1 {
		return fmt.Errorf("--sync-folder, --sync-s3-* and --no-sync are mutually exclusive")
	}
	if o.noSync && (o.encrypt || o.identityFile != "") {
		return fmt.Errorf("--encrypt / --identity-file require a sync destination")
	}
	return nil
}

// applySync writes the sync flags into cfg. It reports an error when S3 flags
// are given without a bucket and none is configured yet.
func (o *setupOptions) applySync(cfg *config.Config) error {
	switch {
	case o.noSync:
		cfg.Sync.Backend = ""
		cfg.Sync.FolderPath = ""
		cfg.Sync.S3 = config.S3Config{}
		cfg.Sync.Encryption = config.EncryptionConfig{}
	case o.syncFolder != "":
		cfg.Sync.Backend = "folder"
		cfg.Sync.FolderPath = o.syncFolder
		cfg.Sync.S3 = config.S3Config{}
	case o.s3Given():
		if o.s3Bucket == "" && (cfg.Sync.Backend != "s3" || cfg.Sync.S3.Bucket == "") {
			return fmt.Errorf("--sync-s3-bucket is required when configuring S3 sync")
		}
		if cfg.Sync.Backend != "s3" {
			cfg.Sync.S3 = config.S3Config{}
		}
		cfg.Sync.Backend = "s3"
		cfg.Sync.FolderPath = ""
		if o.s3Bucket != "" {
			cfg.Sync.S3.Bucket = o.s3Bucket
		}
		if o.s3PrefixSet {
			cfg.Sync.S3.Prefix = strings.Trim(strings.TrimSpace(o.s3Prefix), "/")
		}
		if o.s3RegionSet {
			cfg.Sync.S3.Region = strings.TrimSpace(o.s3Region)
		}
		if o.s3EndpointSet {
			cfg.Sync.S3.Endpoint = strings.TrimRight(strings.TrimSpace(o.s3Endpoint), "/")
		}
		if o.s3ProfileSet {
			cfg.Sync.S3.Profile = strings.TrimSpace(o.s3Profile)
		}
		if o.s3PathStyleSet {
			v := o.s3PathStyle
			cfg.Sync.S3.ForcePathStyle = &v
		}
	}
	return nil
}

// parseSourceFlags parses --source / --local-source values of the form
// agent[/name]=path[,path...].
func parseSourceFlags(sources, localSources []string) ([]config.SourceConfig, error) {
	var out []config.SourceConfig
	parse := func(raw string, local bool) error {
		spec, paths, ok := strings.Cut(raw, "=")
		if !ok {
			return fmt.Errorf("invalid source %q (expected agent[/name]=path[,path...])", raw)
		}
		agentRaw, name, _ := strings.Cut(strings.TrimSpace(spec), "/")
		slug, ok := model.ParseAgent(agentRaw)
		if !ok {
			return fmt.Errorf("invalid source %q: unknown agent %q (use claude, codex, cursor, or antigravity)", raw, agentRaw)
		}
		parsed := splitCommaPaths(paths)
		if len(parsed) == 0 {
			return fmt.Errorf("invalid source %q: no path given", raw)
		}
		sc := config.SourceConfig{Agent: model.ConfigAgentKey(slug), Name: strings.TrimSpace(name), Paths: parsed}
		if local {
			f := false
			sc.Sync = &f
		}
		out = append(out, sc)
		return nil
	}
	for _, raw := range sources {
		if err := parse(raw, false); err != nil {
			return nil, err
		}
	}
	for _, raw := range localSources {
		if err := parse(raw, true); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func newSetupCmd(flags *appFlags) *cobra.Command {
	opts := &setupOptions{}
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Set up isess: config, sources, sync, skill, index, and background service",
		Long:  setupGuideText,
		Example: "  isess setup\n" +
			"  isess setup --yes\n" +
			"  isess setup --yes --sync-folder ~/Dropbox/isess --encrypt\n" +
			"  isess setup --yes --source claude/personal=~/.claude.personal --local-source claude/work=~/.claude",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			opts.s3PrefixSet = f.Changed("sync-s3-prefix")
			opts.s3RegionSet = f.Changed("sync-s3-region")
			opts.s3EndpointSet = f.Changed("sync-s3-endpoint")
			opts.s3ProfileSet = f.Changed("sync-s3-profile")
			opts.s3PathStyleSet = f.Changed("sync-s3-path-style")
			return runSetup(cmd.Context(), cmd, flags, opts, defaultSetupDeps())
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&opts.yes, "yes", "y", false, "accept the default answer for every question not answered by a flag (required without a terminal)")
	f.StringVar(&opts.machineName, "machine-name", "", "friendly machine name (default: existing value or hostname)")
	f.StringVar(&opts.syncFolder, "sync-folder", "", "sync through a shared folder (iCloud Drive, Syncthing, Dropbox, ...)")
	f.BoolVar(&opts.noSync, "no-sync", false, "disable cross-machine sync")
	f.StringVar(&opts.s3Bucket, "sync-s3-bucket", "", "sync through an S3 or S3-compatible bucket")
	f.StringVar(&opts.s3Prefix, "sync-s3-prefix", "", "optional key prefix inside the S3 bucket (e.g. isess)")
	f.StringVar(&opts.s3Region, "sync-s3-region", "", "S3 region (e.g. us-east-1, eu-west-1, auto)")
	f.StringVar(&opts.s3Endpoint, "sync-s3-endpoint", "", "custom S3-compatible endpoint URL (R2, MinIO, Backblaze B2, ...)")
	f.StringVar(&opts.s3Profile, "sync-s3-profile", "", "AWS shared credentials/config profile name for S3 sync")
	f.BoolVar(&opts.s3PathStyle, "sync-s3-path-style", false, "force path-style S3 URLs (defaults to true with --sync-s3-endpoint)")
	f.BoolVar(&opts.encrypt, "encrypt", false, "encrypt synced sessions with age (generates ~/.config/isess/age.key if missing)")
	f.StringVar(&opts.identityFile, "identity-file", "", "age/SSH private key for sync encryption (implies --encrypt), or \"keychain\"")
	f.StringArrayVar(&opts.sources, "source", nil, "agent source to index, agent[/name]=path[,path...] (repeatable; replaces [[index.sources]])")
	f.StringArrayVar(&opts.localSources, "local-source", nil, "like --source, but never pushed to the sync store (sync = false)")
	f.BoolVar(&opts.skipSkill, "skip-skill", false, "do not install the isess agent skill")
	f.BoolVar(&opts.skipIndex, "skip-index", false, "do not run the initial index and sync")
	f.BoolVar(&opts.skipService, "skip-service", false, "do not install/restart the background service")
	return cmd
}

func runSetup(ctx context.Context, cmd *cobra.Command, flags *appFlags, opts *setupOptions, deps setupDeps) error {
	if err := opts.validate(); err != nil {
		return err
	}
	if !opts.yes && !deps.skipTTYCheck && !isInteractiveInput(cmd) {
		return fmt.Errorf("no interactive terminal: re-run as `isess setup --yes` to accept defaults, answering questions with flags (see `isess setup --help`)")
	}
	err := runSetupWizardInner(ctx, cmd, flags, opts, deps)
	if errors.Is(err, io.EOF) {
		fmt.Fprintln(cmd.OutOrStdout(), "\nSetup canceled.")
		return nil
	}
	return err
}

func runSetupWizardInner(ctx context.Context, cmd *cobra.Command, flags *appFlags, opts *setupOptions, deps setupDeps) error {
	out := cmd.OutOrStdout()
	var prompter *linePrompter
	if opts.yes {
		prompter = &linePrompter{out: out, autoAccept: true}
	} else {
		var err error
		prompter, err = newLinePrompter(cmd.InOrStdin(), out, !deps.skipTTYCheck && isInteractiveInput(cmd))
		if err != nil {
			return err
		}
	}
	defer prompter.Close()

	flagSources, err := parseSourceFlags(opts.sources, opts.localSources)
	if err != nil {
		return err
	}

	cfgPath := flags.configPath
	if cfgPath == "" {
		cfgPath = config.DefaultConfigPath()
	}

	cfg, err := flags.loadConfig()
	if err != nil {
		return err
	}
	_, configExisted := os.Stat(cfgPath)

	if opts.yes {
		fmt.Fprintln(out, "isess Setup (accepting defaults)")
	} else {
		fmt.Fprintln(out, "isess Setup")
	}
	fmt.Fprintln(out, strings.Repeat("─", 40))
	if configExisted == nil {
		fmt.Fprintf(out, "Updating existing config: %s\n\n", cfgPath)
	} else {
		fmt.Fprintf(out, "Creating config: %s\n\n", cfgPath)
	}

	// Step 1: Machine name
	machineName := strings.TrimSpace(opts.machineName)
	if machineName == "" {
		machineName, err = prompter.PromptLine("Machine name", cfg.MachineName, nil)
		if err != nil {
			return err
		}
	}
	if machineName != "" {
		cfg.MachineName = machineName
	}

	// Step 2: Cross-machine sync destination (folder or S3-compatible bucket)
	if err := setupSyncStep(&cfg, opts, prompter, deps.homeDir); err != nil {
		return err
	}
	syncConfigured := cfg.Sync.IsConfigured()
	if !syncConfigured && (opts.encrypt || opts.identityFile != "") {
		return fmt.Errorf("--encrypt / --identity-file require a sync destination (--sync-folder or --sync-s3-bucket)")
	}

	// Step 2b: Optional age encryption for synced objects
	var remotePlaintextCount int
	if syncConfigured {
		remotePlaintextCount, err = setupEncryptionStep(ctx, out, &cfg, cfgPath, opts, prompter, deps)
		if err != nil {
			return err
		}
	}

	// Step 3: Agent sources ([[index.sources]])
	if err := setupSourcesStep(out, &cfg, flagSources, syncConfigured, prompter, deps); err != nil {
		return err
	}

	// Step 4: Save config.toml
	if err := config.Save(cfgPath, cfg); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}
	// Reload normalized config so ~ paths in newly added sources are expanded.
	cfg, err = config.Load(cfgPath)
	if err != nil {
		return err
	}
	if flags.dbPath != "" {
		cfg.DBPath = config.ExpandPath(flags.dbPath)
	}

	fmt.Fprintf(out, "\nSaved config to %s\n", cfgPath)
	fmt.Fprintf(out, "  machine: %s (%s)\n", cfg.MachineName, cfg.MachineID)
	if cfg.Sync.Backend != "" {
		encSuffix := ""
		if cfg.Sync.Encryption.Enabled() {
			encSuffix = fmt.Sprintf(" [encrypted: %s]", cfg.Sync.Encryption.Method)
		}
		fmt.Fprintf(out, "  sync:    %s (%s)%s\n", cfg.Sync.Backend, cfg.Sync.TargetSummary(), encSuffix)
	} else {
		fmt.Fprintln(out, "  sync:    disabled")
	}
	if len(cfg.Index.Sources) > 0 {
		fmt.Fprintf(out, "  sources: %d configured\n", len(cfg.Index.Sources))
	}

	// Step 5: Install Agent Skill (SKILL.md)
	if err := setupSkillStep(out, cfg, opts, prompter, deps); err != nil {
		return err
	}

	// Step 6: Initial index (and sync if configured)
	if err := setupInitialIndexStep(ctx, out, cfg, remotePlaintextCount, opts, prompter); err != nil {
		return err
	}

	// Step 7: Background service
	if err := setupServiceStep(out, cfg, flags.configPath, opts, prompter, deps); err != nil {
		return err
	}

	fmt.Fprintln(out, "\nSetup complete! Try `isess status`, `isess list`, or `isess search <query>`.")
	return nil
}

func setupSyncStep(cfg *config.Config, opts *setupOptions, prompter *linePrompter, home string) error {
	if err := opts.applySync(cfg); err != nil {
		return err
	}
	if opts.syncGiven() {
		return nil
	}
	currentSync := ""
	switch cfg.Sync.Backend {
	case "folder":
		if cfg.Sync.FolderPath != "" {
			currentSync = config.ContractHomeWith(cfg.Sync.FolderPath, home)
		}
	case "s3":
		if cfg.Sync.S3.Bucket != "" {
			currentSync = "s3://" + cfg.Sync.S3.Bucket
			if p := strings.Trim(cfg.Sync.S3.Prefix, "/"); p != "" {
				currentSync += "/" + p
			}
		}
	}
	syncVal, err := prompter.PromptLine(
		`Sync destination (folder path, s3://bucket[/prefix], Tab completes, Enter to skip, "none" to disable)`,
		currentSync,
		&pathCompleter{home: home},
	)
	if err != nil {
		return err
	}
	trimmedSync := strings.TrimSpace(syncVal)
	lowerSync := strings.ToLower(trimmedSync)
	switch {
	case lowerSync == "", lowerSync == "skip":
		return nil
	case lowerSync == "none", lowerSync == "-", lowerSync == "disable", lowerSync == "off":
		cfg.Sync.Backend = ""
		cfg.Sync.FolderPath = ""
		cfg.Sync.S3 = config.S3Config{}
		return nil
	case lowerSync == "s3", strings.HasPrefix(lowerSync, "s3://"):
		return promptS3SyncConfig(cfg, trimmedSync, strings.HasPrefix(lowerSync, "s3://"), prompter)
	default:
		cfg.Sync.Backend = "folder"
		cfg.Sync.FolderPath = trimmedSync
		cfg.Sync.S3 = config.S3Config{}
		return nil
	}
}

func promptS3SyncConfig(cfg *config.Config, rawURI string, hadURI bool, prompter *linePrompter) error {
	bucket, prefix := parseS3URI(rawURI)
	if bucket == "" {
		bucket = cfg.Sync.S3.Bucket
	}
	var err error
	if bucket == "" {
		if bucket, err = prompter.PromptLine("  S3 bucket name", "", nil); err != nil {
			return err
		}
		bucket = strings.TrimSpace(bucket)
	}
	if bucket == "" {
		return fmt.Errorf("S3 bucket name cannot be empty")
	}
	if !hadURI {
		if prefix, err = prompter.PromptLine("  S3 key prefix (optional, e.g. isess)", cfg.Sync.S3.Prefix, nil); err != nil {
			return err
		}
	}
	endpoint, err := prompter.PromptLine("  S3 endpoint URL (blank for AWS S3, e.g. https://<acct>.r2.cloudflarestorage.com)", cfg.Sync.S3.Endpoint, nil)
	if err != nil {
		return err
	}
	defaultRegion := cfg.Sync.S3.Region
	if defaultRegion == "" {
		epLower := strings.ToLower(endpoint)
		if strings.Contains(epLower, "r2.cloudflarestorage.com") || strings.Contains(epLower, "tigris") {
			defaultRegion = "auto"
		} else {
			defaultRegion = "us-east-1"
		}
	}
	region, err := prompter.PromptLine("  S3 region", defaultRegion, nil)
	if err != nil {
		return err
	}
	profile, err := prompter.PromptLine("  AWS credentials profile (optional, blank for env/default/static keys)", cfg.Sync.S3.Profile, nil)
	if err != nil {
		return err
	}

	var accessKeyID, secretAccessKey string
	var secretCmd []string
	if strings.TrimSpace(profile) == "" {
		accessKeyID, err = prompter.PromptLine("  S3 access key ID (optional, blank to use env vars or ~/.aws/credentials)", cfg.Sync.S3.AccessKeyID, nil)
		if err != nil {
			return err
		}
		accessKeyID = strings.TrimSpace(accessKeyID)
		if accessKeyID != "" {
			secretVal, err := prompter.PromptLine("  S3 secret access key (blank to keep existing or configure secret_access_key_command later)", "", nil)
			if err != nil {
				return err
			}
			if s := strings.TrimSpace(secretVal); s != "" {
				secretAccessKey = s
			} else {
				secretAccessKey = cfg.Sync.S3.SecretAccessKey
				secretCmd = cfg.Sync.S3.SecretAccessKeyCommand
			}
		}
	}

	cfg.Sync.Backend = "s3"
	cfg.Sync.FolderPath = ""
	cfg.Sync.S3 = config.S3Config{
		Bucket:                 bucket,
		Prefix:                 strings.Trim(strings.TrimSpace(prefix), "/"),
		Region:                 strings.TrimSpace(region),
		Endpoint:               strings.TrimRight(strings.TrimSpace(endpoint), "/"),
		ForcePathStyle:         cfg.Sync.S3.ForcePathStyle,
		Profile:                strings.TrimSpace(profile),
		AccessKeyID:            accessKeyID,
		SecretAccessKey:        secretAccessKey,
		SecretAccessKeyCommand: secretCmd,
		SessionToken:           cfg.Sync.S3.SessionToken,
	}
	return nil
}

func setupEncryptionStep(
	ctx context.Context,
	out io.Writer,
	cfg *config.Config,
	cfgPath string,
	opts *setupOptions,
	prompter *linePrompter,
	deps setupDeps,
) (int, error) {
	var remotePlaintextCount int
	var remoteRequiresAge bool

	probeSync := cfg.Sync
	if probeSync.Backend == "folder" {
		probeSync.FolderPath = config.ExpandPathWith(strings.TrimSpace(probeSync.FolderPath), deps.homeDir)
	}
	probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
	if rawStore, err := isync.OpenRaw(probeCtx, probeSync); err == nil {
		if insp, err := isync.InspectStore(probeCtx, rawStore); err == nil {
			remotePlaintextCount = len(insp.PlaintextKeys)
			remoteRequiresAge = insp.HasFormat && insp.Format.Encryption == "age"
		}
	}
	probeCancel()

	enableEnc := cfg.Sync.Encryption.Enabled()
	switch {
	case remoteRequiresAge:
		if cfg.Sync.Backend == "folder" {
			fmt.Fprintln(out, "\nRemote sync folder requires age encryption.")
		} else {
			fmt.Fprintln(out, "\nRemote sync store requires age encryption.")
		}
		enableEnc = true
	case opts.encrypt || opts.identityFile != "":
		enableEnc = true
	default:
		var err error
		if enableEnc, err = prompter.PromptYesNo("Encrypt synced sessions at rest with age?", enableEnc); err != nil {
			return 0, err
		}
	}

	if !enableEnc {
		cfg.Sync.Encryption = config.EncryptionConfig{}
		return remotePlaintextCount, nil
	}

	defaultKey := cfg.Sync.Encryption.IdentityFile
	if defaultKey == "" && len(cfg.Sync.Encryption.IdentityCommand) > 0 {
		defaultKey = "keychain"
	}
	if defaultKey == "" {
		defaultKey = filepath.Join(filepath.Dir(cfgPath), "age.key")
	}
	keyPrompt := `  Age/SSH private key file path (new path generates key, or "keychain")`
	if remoteRequiresAge {
		keyPrompt = `  Existing age/SSH private key file path (or "keychain")`
	}
	keyVal := opts.identityFile
	if keyVal == "" {
		var err error
		keyVal, err = prompter.PromptLine(keyPrompt, config.ContractHomeWith(defaultKey, deps.homeDir), &pathCompleter{home: deps.homeDir})
		if err != nil {
			return 0, err
		}
	}

	cfg.Sync.Encryption.Method = "age"
	if strings.EqualFold(strings.TrimSpace(keyVal), "keychain") {
		if len(cfg.Sync.Encryption.IdentityCommand) == 0 {
			kcCmd, err := isync.DefaultKeychainCommandForOS(deps.goos)
			if err != nil {
				return 0, err
			}
			cfg.Sync.Encryption.IdentityCommand = kcCmd
		}
		cfg.Sync.Encryption.IdentityFile = ""
		fmt.Fprintf(out, "  Configured keychain identity_command: %s\n", strings.Join(cfg.Sync.Encryption.IdentityCommand, " "))
		fmt.Fprintln(out, "  (Run `isess encryption init --keychain` to generate/import a key into your OS keychain if not already stored.)")
		return remotePlaintextCount, nil
	}

	expandedKey := config.ExpandPathWith(strings.TrimSpace(keyVal), deps.homeDir)
	if expandedKey == "" {
		expandedKey = filepath.Join(filepath.Dir(cfgPath), "age.key")
	}
	if cfg.Sync.Backend == "folder" && cfg.Sync.FolderPath != "" &&
		config.PathWithinDir(expandedKey, config.ExpandPathWith(strings.TrimSpace(cfg.Sync.FolderPath), deps.homeDir)) {
		return 0, fmt.Errorf("identity file %s must not be inside sync folder %s", expandedKey, cfg.Sync.FolderPath)
	}
	cfg.Sync.Encryption.IdentityFile = expandedKey
	cfg.Sync.Encryption.IdentityCommand = nil
	if _, err := os.Stat(expandedKey); os.IsNotExist(err) {
		shortKey := config.ContractHomeWith(expandedKey, deps.homeDir)
		switch {
		case !remoteRequiresAge:
			id, err := isync.GenerateIdentityFile(expandedKey, false)
			if err != nil {
				return 0, err
			}
			fmt.Fprintf(out, "  Generated new age key: %s (0600)\n", shortKey)
			fmt.Fprintf(out, "  Public key:            %s\n", id.Recipient().String())
			fmt.Fprintln(out, "  Copy this key file securely to your other computers (never place it in the sync folder).")
		case prompter.autoAccept:
			return 0, fmt.Errorf("the sync store is age-encrypted but key %s does not exist: import the existing key first (e.g. `isess encryption export | ssh <this-host> 'isess encryption init --import-stdin'`), or pass --identity-file", shortKey)
		default:
			fmt.Fprintf(out, "  Note: %s does not exist yet — copy your existing age key there before running `isess sync`.\n", shortKey)
		}
	}
	return remotePlaintextCount, nil
}

func setupSourcesStep(
	out io.Writer,
	cfg *config.Config,
	flagSources []config.SourceConfig,
	syncConfigured bool,
	prompter *linePrompter,
	deps setupDeps,
) error {
	detected := detectAllAgentCandidates(deps.homeDir, deps.getenv, deps.goos)
	candidates := make(map[string][]string)
	for _, dc := range detected {
		candidates[dc.Agent] = append(candidates[dc.Agent], dc.Paths...)
	}

	fmt.Fprintln(out)
	if len(flagSources) > 0 {
		cfg.Index.Sources = flagSources
		fmt.Fprintln(out, "Agent sources (from flags):")
		printSourceList(out, cfg.Index.Sources, deps.homeDir)
		return nil
	}
	if len(cfg.Index.Sources) > 0 {
		fmt.Fprintln(out, "Currently configured [[index.sources]]:")
		printSourceList(out, cfg.Index.Sources, deps.homeDir)
		reconfigure, err := prompter.PromptYesNo("Reconfigure agent sources?", false)
		if err != nil || !reconfigure {
			return err
		}
	}

	var newSources []config.SourceConfig
	existingByPath := make(map[string]config.SourceConfig)
	for _, sc := range cfg.Index.Sources {
		for _, p := range sc.AllPaths() {
			existingByPath[filepath.Clean(config.ExpandPathWith(p, deps.homeDir))] = sc
		}
	}

	candCountByAgent := make(map[string]int)
	candDirsByAgent := make(map[string][]string)
	for _, dc := range detected {
		candCountByAgent[dc.Agent]++
		if len(dc.Paths) > 0 {
			candDirsByAgent[dc.Agent] = append(candDirsByAgent[dc.Agent], dc.Paths[0])
		}
	}

	if len(detected) > 0 {
		fmt.Fprintln(out, "Detected local agents (only selected sources will be indexed):")
		for _, dc := range detected {
			fmt.Fprintf(out, "  - %-12s %s\n", dc.Agent, formatShortPaths(dc.Paths, deps.homeDir))
		}
		fmt.Fprintln(out)

		for _, dc := range detected {
			displayPaths := formatShortPaths(dc.Paths, deps.homeDir)
			include, err := prompter.PromptYesNo(fmt.Sprintf("Include %s (%s)?", dc.Agent, displayPaths), true)
			if err != nil {
				return err
			}
			if !include {
				continue
			}

			suggestedName := ""
			defaultSync := true
			if prev, ok := matchExistingSource(dc.Paths, existingByPath, deps.homeDir); ok {
				suggestedName = prev.Name
				defaultSync = prev.SyncEnabled()
			} else if candCountByAgent[dc.Agent] > 1 && len(dc.Paths) > 0 {
				suggestedName = suggestAccountName(dc.Agent, dc.Paths[0], candDirsByAgent[dc.Agent])
			}

			name, err := prompter.PromptLine(fmt.Sprintf("  Account name for %s (%s) (optional)", dc.Agent, displayPaths), suggestedName, nil)
			if err != nil {
				return err
			}
			sc := config.SourceConfig{Agent: dc.Agent, Name: name, Paths: dc.Paths}
			if syncConfigured {
				label := dc.Agent
				if name != "" {
					label += "/" + name
				}
				syncIt, err := prompter.PromptYesNo(fmt.Sprintf("  Sync %q sessions to the sync store?", label), defaultSync)
				if err != nil {
					return err
				}
				if !syncIt {
					f := false
					sc.Sync = &f
				}
			}
			newSources = append(newSources, sc)
		}
	} else {
		fmt.Fprintln(out, "No local agent directories detected automatically.")
	}

	sourcePathCompleter := &pathCompleter{home: deps.homeDir, fileExts: []string{".vscdb"}, commaList: true}
	agentCompleter := &wordCompleter{words: []string{"claude", "codex", "cursor", "antigravity"}}
	defaultAgent := "claude"
	for !prompter.autoAccept {
		addPrompt := "Add another agent source directory?"
		if len(newSources) == 0 {
			addPrompt = "Add an agent source directory?"
		}
		addMore, err := prompter.PromptYesNo(addPrompt, len(newSources) == 0)
		if err != nil {
			return err
		}
		if !addMore {
			break
		}
		agRaw, err := prompter.PromptLine("  Agent (claude, codex, cursor, antigravity)", defaultAgent, agentCompleter)
		if err != nil {
			return err
		}
		slug, ok := model.ParseAgent(agRaw)
		if !ok {
			fmt.Fprintf(out, "  Unknown agent %q (use claude, codex, cursor, or antigravity).\n", agRaw)
			continue
		}
		agKey := model.ConfigAgentKey(slug)
		defaultAgent = agKey
		defPath, examplePath := defaultPathAndExample(slug, candidates[agKey], newSources, deps.homeDir)
		rawPaths, err := prompter.PromptLine(fmt.Sprintf("  Directory path(s), comma-separated (e.g. %s)", examplePath), defPath, sourcePathCompleter)
		if err != nil {
			return err
		}
		parsedPaths := splitCommaPaths(rawPaths)
		if len(parsedPaths) == 0 {
			fmt.Fprintln(out, "  Skipped (empty path).")
			continue
		}
		name, err := prompter.PromptLine("  Account name (e.g. work, personal)", suggestAccountName(agKey, parsedPaths[0], nil), nil)
		if err != nil {
			return err
		}
		sc := config.SourceConfig{Agent: agKey, Name: name, Paths: parsedPaths}
		if syncConfigured {
			syncIt, err := prompter.PromptYesNo(fmt.Sprintf("  Sync %q sessions to the sync store?", nonEmpty(name, parsedPaths[0])), true)
			if err != nil {
				return err
			}
			if !syncIt {
				f := false
				sc.Sync = &f
			}
		}
		newSources = append(newSources, sc)
	}

	if len(newSources) > 0 {
		cfg.Index.Sources = newSources
	}
	return nil
}

func setupSkillStep(out io.Writer, cfg config.Config, opts *setupOptions, prompter *linePrompter, deps setupDeps) error {
	fmt.Fprintln(out)
	if opts.skipSkill {
		return nil
	}
	installSkill, err := prompter.PromptYesNo("Install/update the isess agent skill (SKILL.md)?", true)
	if err != nil || !installSkill {
		return err
	}
	mgr := &skill.Manager{
		HomeDir: deps.homeDir,
		Getenv:  deps.getenv,
		GOOS:    deps.goos,
		Content: skills.SkillMD,
		Sources: cfg.Index.Sources,
	}
	targets := mgr.Targets()
	statuses := mgr.Status()
	var defaultIdx []int
	for i, st := range statuses {
		if st.Detected {
			defaultIdx = append(defaultIdx, i)
		}
	}
	picked, canceled, err := promptSkillSelectionFunc(
		out,
		func(p string) (string, error) { return prompter.ReadLine(p, nil) },
		mgr, targets, statuses, defaultIdx,
		"Select agents/accounts to install the `isess` skill for:",
		"detected",
	)
	if err != nil || canceled || len(picked) == 0 {
		return err
	}
	results, err := mgr.Install(picked)
	if err != nil {
		return err
	}
	return printSkillActionResults(out, results)
}

func setupInitialIndexStep(
	ctx context.Context,
	out io.Writer,
	cfg config.Config,
	remotePlaintextCount int,
	opts *setupOptions,
	prompter *linePrompter,
) error {
	fmt.Fprintln(out)
	if opts.skipIndex {
		return nil
	}
	doIndex, err := prompter.PromptYesNo("Index local sessions now?", true)
	if err != nil || !doIndex {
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

	rep, err := indexer.Run(ctx, cfg, st, indexer.Options{})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Indexed %d sessions (discovered=%d skipped=%d errors=%d) in %dms\n",
		rep.Indexed, rep.Discovered, rep.Skipped, len(rep.Errors), rep.DurationMs)

	if !cfg.Sync.IsConfigured() {
		return nil
	}
	if cfg.Sync.Encryption.Enabled() && remotePlaintextCount > 0 {
		doMigrate, err := prompter.PromptYesNo(
			fmt.Sprintf("Encrypt %d existing plaintext sync object(s) in remote store now?", remotePlaintextCount), true)
		if err != nil {
			return err
		}
		if doMigrate {
			if rawStore, err := isync.OpenRaw(ctx, cfg.Sync); err != nil {
				fmt.Fprintf(out, "  migration skipped: %v\n", err)
			} else if ks, err := isync.LoadKeySet(ctx, cfg.Sync.Encryption); err != nil {
				fmt.Fprintf(out, "  migration skipped: %v\n", err)
			} else if mrep, err := isync.Migrate(ctx, rawStore, ks, isync.MigrateOptions{}); err != nil {
				fmt.Fprintf(out, "  migration error: %v\n", err)
			} else {
				fmt.Fprintf(out, "Migrated %d plaintext object(s) to age encryption.\n", mrep.ObjectsMigrated)
			}
		}
	}
	doSync, err := prompter.PromptYesNo("Run initial sync now?", true)
	if err != nil || !doSync {
		return err
	}
	if eng, err := isync.NewEngineFromConfig(ctx, cfg, st); err != nil {
		fmt.Fprintf(out, "  sync skipped: %v\n", err)
	} else if srep, err := eng.Sync(ctx); err != nil {
		fmt.Fprintf(out, "  sync error: %v\n", err)
	} else {
		fmt.Fprintf(out, "Synced: pulled=%d pushed=%d (%dms)\n",
			srep.Pull.SessionsUpdated, srep.Push.SessionsPushed, srep.DurationMs)
	}
	return nil
}

func setupServiceStep(
	out io.Writer,
	cfg config.Config,
	configPath string,
	opts *setupOptions,
	prompter *linePrompter,
	deps setupDeps,
) error {
	if opts.skipService {
		return nil
	}
	svcLabel := "Install and start the background auto-indexer service (launchd/systemd)?"
	if deps.serviceStatus != nil {
		if st, err := deps.serviceStatus(); err == nil {
			lower := strings.ToLower(st)
			if strings.Contains(lower, "running") || strings.Contains(lower, "(active)") {
				svcLabel = "Restart the background auto-indexer service so it watches updated sources?"
			}
		}
	}
	fmt.Fprintln(out)
	doService, err := prompter.PromptYesNo(svcLabel, true)
	if err != nil || !doService || deps.installService == nil {
		return err
	}
	svcPath, err := deps.installService("", configPath, filepath.Dir(cfg.DBPath))
	if err != nil {
		fmt.Fprintf(out, "Warning: could not install background service: %v\n", err)
		fmt.Fprintln(out, "You can retry later with `isess service install` or run `isess daemon` manually.")
	} else {
		fmt.Fprintf(out, "Installed and started service: %s\n", svcPath)
	}
	return nil
}

func printSourceList(out io.Writer, sources []config.SourceConfig, home string) {
	for _, s := range sources {
		syncLabel := ""
		if !s.SyncEnabled() {
			syncLabel = " [local-only]"
		}
		label := s.Agent
		if s.Name != "" {
			label += "/" + s.Name
		}
		fmt.Fprintf(out, "  - %-18s %s%s\n", label, formatShortPaths(s.AllPaths(), home), syncLabel)
	}
}

type detectedCandidate struct {
	Agent string
	Paths []string
}

func detectAllAgentCandidates(home string, getenv func(string) string, goos string) []detectedCandidate {
	if home == "" {
		return nil
	}
	entries, _ := os.ReadDir(home)

	var claudeDirs, codexDirs, extraCursorDirs, agyDirs []string
	var primaryCursorPaths []string

	addUniquePath := func(dst *[]string, p string, wantDir bool) {
		if p == "" {
			return
		}
		c := filepath.Clean(p)
		info, err := os.Stat(c)
		if err != nil || info.IsDir() != wantDir {
			return
		}
		for _, prev := range *dst {
			if prev == c {
				return
			}
		}
		*dst = append(*dst, c)
	}

	isBackupName := func(name string) bool {
		lower := strings.ToLower(name)
		for _, suf := range []string{".bak", ".old", ".backup", ".tmp", "-bak", "-old", "-backup"} {
			if strings.HasSuffix(lower, suf) {
				return true
			}
		}
		return false
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if isBackupName(name) {
			continue
		}
		full := filepath.Join(home, name)
		switch {
		case name == ".claude" || strings.HasPrefix(name, ".claude.") || strings.HasPrefix(name, ".claude-"):
			addUniquePath(&claudeDirs, full, true)
		case name == ".codex" || strings.HasPrefix(name, ".codex.") || strings.HasPrefix(name, ".codex-"):
			addUniquePath(&codexDirs, full, true)
		case name == ".cursor":
			addUniquePath(&primaryCursorPaths, full, true)
		case strings.HasPrefix(name, ".cursor.") || strings.HasPrefix(name, ".cursor-"):
			// Avoid unrelated dirs like ~/.cursor-server unless they look like a Cursor profile.
			if dirExists(filepath.Join(full, "projects")) || dirExists(filepath.Join(full, "skills")) {
				addUniquePath(&extraCursorDirs, full, true)
			}
		}
	}

	if getenv != nil {
		if env := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); env != "" {
			addUniquePath(&claudeDirs, config.ExpandPathWith(env, home), true)
		}
		if env := strings.TrimSpace(getenv("CODEX_HOME")); env != "" {
			addUniquePath(&codexDirs, config.ExpandPathWith(env, home), true)
		}
	}

	// Detect Cursor IDE state.vscdb alongside ~/.cursor.
	var cursorIDEStore string
	if goos == "darwin" {
		cursorIDEStore = filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
	} else {
		cursorIDEStore = filepath.Join(home, ".config", "Cursor", "User", "globalStorage", "state.vscdb")
	}
	addUniquePath(&primaryCursorPaths, cursorIDEStore, false)

	// Detect Antigravity roots (~/.gemini/antigravity, ~/.gemini/antigravity-cli,
	// Orca agy-sessions). Orca creates one subdirectory per launched session, so
	// the agy-sessions container itself is recorded; it is expanded at scan time.
	addUniquePath(&agyDirs, filepath.Join(home, ".gemini", "antigravity"), true)
	addUniquePath(&agyDirs, filepath.Join(home, ".gemini", "antigravity-cli"), true)
	for _, base := range sessions.OrcaContainerDirs(home, goos, getenv) {
		addUniquePath(&agyDirs, base, true)
	}

	sort.Strings(claudeDirs)
	sort.Strings(codexDirs)
	sort.Strings(extraCursorDirs)
	sort.Strings(agyDirs)

	var out []detectedCandidate
	for _, d := range claudeDirs {
		out = append(out, detectedCandidate{Agent: "claude", Paths: []string{d}})
	}
	for _, d := range codexDirs {
		out = append(out, detectedCandidate{Agent: "codex", Paths: []string{d}})
	}
	if len(primaryCursorPaths) > 0 {
		out = append(out, detectedCandidate{Agent: "cursor", Paths: primaryCursorPaths})
	}
	for _, d := range extraCursorDirs {
		out = append(out, detectedCandidate{Agent: "cursor", Paths: []string{d}})
	}
	if len(agyDirs) > 0 {
		out = append(out, detectedCandidate{Agent: "antigravity", Paths: agyDirs})
	}
	return out
}

func formatShortPaths(paths []string, home string) string {
	short := make([]string, len(paths))
	for i, p := range paths {
		short[i] = config.ContractHomeWith(p, home)
	}
	return strings.Join(short, ", ")
}

func matchExistingSource(paths []string, existingByPath map[string]config.SourceConfig, home string) (config.SourceConfig, bool) {
	for _, p := range paths {
		if sc, ok := existingByPath[filepath.Clean(config.ExpandPathWith(p, home))]; ok {
			return sc, true
		}
	}
	return config.SourceConfig{}, false
}

func suggestAccountName(agent, dir string, siblings []string) string {
	base := filepath.Base(filepath.Clean(dir))
	for _, prefix := range []string{"." + agent + ".", "." + agent + "-", agent + ".", agent + "-"} {
		if strings.HasPrefix(strings.ToLower(base), prefix) {
			if suffix := strings.TrimSpace(base[len(prefix):]); suffix != "" {
				return suffix
			}
		}
	}
	// If this is the default ~/.claude alongside ~/.claude.personal, suggest "work".
	if strings.EqualFold(base, "."+agent) {
		for _, sib := range siblings {
			if strings.Contains(strings.ToLower(filepath.Base(sib)), "personal") {
				return "work"
			}
		}
		return "default"
	}
	return ""
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func defaultPathAndExample(slug string, detected []string, existing []config.SourceConfig, home string) (defaultPath, example string) {
	var canonicalDefaults []string
	switch slug {
	case model.AgentClaudeCode:
		canonicalDefaults = []string{"~/.claude"}
		example = "~/.claude.personal"
	case model.AgentCodex:
		canonicalDefaults = []string{"~/.codex"}
		example = "~/.codex.personal"
	case model.AgentCursor:
		canonicalDefaults = []string{"~/.cursor"}
		example = "~/.cursor.personal"
	case model.AgentAntigravity:
		canonicalDefaults = []string{"~/.gemini/antigravity", "~/.gemini/antigravity-cli"}
		example = "~/.gemini/antigravity, ~/.gemini/antigravity-cli"
	}

	used := make(map[string]bool, len(existing))
	for _, s := range existing {
		if exSlug, ok := model.ParseAgent(s.Agent); ok && exSlug == slug {
			for _, p := range s.AllPaths() {
				used[filepath.Clean(config.ExpandPathWith(p, home))] = true
			}
		}
	}

	pickUnadded := func(list []string, contract bool) []string {
		var out []string
		for _, item := range list {
			clean := filepath.Clean(config.ExpandPathWith(item, home))
			if used[clean] {
				continue
			}
			if contract {
				out = append(out, config.ContractHomeWith(clean, home))
			} else {
				out = append(out, item)
			}
		}
		return out
	}

	for _, candidates := range [][]string{pickUnadded(detected, true), pickUnadded(canonicalDefaults, false)} {
		if len(candidates) == 0 {
			continue
		}
		if slug == model.AgentAntigravity {
			return strings.Join(candidates, ", "), example
		}
		return candidates[0], example
	}
	return "", example
}

func splitCommaPaths(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseS3URI(raw string) (bucket, prefix string) {
	s := strings.TrimSpace(raw)
	if len(s) < len("s3://") || !strings.EqualFold(s[:5], "s3://") {
		return "", ""
	}
	rest := strings.TrimLeft(s[5:], "/")
	if rest == "" {
		return "", ""
	}
	b, p, _ := strings.Cut(rest, "/")
	return strings.TrimSpace(b), strings.Trim(strings.TrimSpace(p), "/")
}
