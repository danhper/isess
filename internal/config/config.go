package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/sessions"
)

// Config holds user-level configuration for isess.
type Config struct {
	// Include lists other config files loaded before this one, in order;
	// values in this file override them. Relative paths resolve against the
	// including file's directory.
	Include     []string     `toml:"include,omitempty"`
	MachineID   string       `toml:"machine_id"`
	MachineName string       `toml:"machine_name"`
	DBPath      string       `toml:"db_path,omitempty"`
	Index       IndexConfig  `toml:"index"`
	Sync        SyncConfig   `toml:"sync"`
	Daemon      DaemonConfig `toml:"daemon"`

	// includedFiles lists every file read through include, in load order.
	includedFiles []string
}

// IncludedFiles returns the absolute paths of the files loaded through
// include (directly or nested), in load order.
func (c Config) IncludedFiles() []string { return c.includedFiles }

// SourceConfig configures one named or custom agent account/storage directory.
// When any [[index.sources]] entries exist in config.toml, ONLY the configured
// sources are indexed, watched, and targeted by `isess skill`. When
// [[index.sources]] is empty, all default local agent stores are discovered.
// Use Paths to list one or more directories belonging to the same account (for
// example, Antigravity + Antigravity CLI, or Cursor IDE + Cursor CLI). Without
// Paths, the agent's default locations on this machine are used.
type SourceConfig struct {
	Agent string   `toml:"agent"`           // claude, codex, cursor, antigravity (aliases accepted)
	Name  string   `toml:"name,omitempty"`  // optional account label (e.g. "work", "personal")
	Paths []string `toml:"paths,omitempty"` // root/store paths belonging to this account
	Sync  *bool    `toml:"sync,omitempty"`  // nil/true = push to sync store; false = local-only
}

// AllPaths returns all non-empty, home-expanded, deduplicated paths configured
// on this source, or the agent's default locations when Paths is empty.
func (s SourceConfig) AllPaths() []string {
	if paths := s.ExplicitPaths(); len(paths) > 0 {
		return paths
	}
	slug, ok := model.ParseAgent(s.Agent)
	if !ok {
		return nil
	}
	home, _ := os.UserHomeDir()
	return dedupePaths(defaultSourcePaths(slug, home, os.Getenv, sessions.DefaultCursorStorePath, sessions.DefaultAntigravityRoots))
}

// ExplicitPaths returns the non-empty, home-expanded, deduplicated paths set in
// config, without falling back to defaults.
func (s SourceConfig) ExplicitPaths() []string {
	return dedupePaths(cleanExpandedPaths(s.Paths))
}

// SyncEnabled reports whether sessions from this source should be pushed to the
// remote sync store (defaults to true when Sync is omitted).
func (s SourceConfig) SyncEnabled() bool {
	return s.Sync == nil || *s.Sync
}

// DefaultMaxToolOutputBytes is the default per-call cap on stored tool output.
// Most useful matches sit near the start of an output, and on a real index an
// 8 KiB cap keeps ~70% of the output text.
const DefaultMaxToolOutputBytes = 8 * 1024

// DefaultMaxAgeDays is the default lookback window for local session indexing.
// Sessions older than this are skipped during indexing; already-indexed or
// synced sessions are never removed.
const DefaultMaxAgeDays = 365

// IndexConfig controls local session collection and FTS indexing.
type IndexConfig struct {
	Agents          []string `toml:"agents,omitempty"`
	IndexThinking   bool     `toml:"index_thinking"`
	IndexToolInput  bool     `toml:"index_tool_input"`
	IndexToolOutput bool     `toml:"index_tool_output"`
	// MaxMessageBytes caps each stored text field; -1 disables the cap.
	MaxMessageBytes int `toml:"max_message_bytes"`
	// MaxToolOutputBytes caps each stored tool output (index_tool_output);
	// max_message_bytes still applies on top. -1 disables this cap.
	MaxToolOutputBytes int `toml:"max_tool_output_bytes"`
	// MaxAgeDays limits local indexing to sessions modified within the last N
	// days; 0 (or unset) defaults to DefaultMaxAgeDays (365) and -1 disables
	// the limit. This only affects indexing, never persistence.
	MaxAgeDays int `toml:"max_age_days"`
	// ExcludePaths skips sessions whose workspace path contains any of these
	// substrings (case-insensitive).
	ExcludePaths []string `toml:"exclude_paths,omitempty"`
	// ExcludeMatching skips sessions whose workspace path matches any of these
	// Go regular expressions (e.g. "^/tmp/agent-run-").
	ExcludeMatching []string       `toml:"exclude_matching,omitempty"`
	Sources         []SourceConfig `toml:"sources,omitempty"`
}

// Since returns the local indexing cutoff time relative to now, or the zero
// Time when MaxAgeDays is disabled (< 0).
func (c IndexConfig) Since(now time.Time) time.Time {
	days := c.MaxAgeDays
	if days == 0 {
		days = DefaultMaxAgeDays
	}
	if days < 0 {
		return time.Time{}
	}
	return now.UTC().AddDate(0, 0, -days)
}

// EncryptionConfig configures optional client-side encryption for synced objects.
type EncryptionConfig struct {
	Method          string   `toml:"method,omitempty" json:"method,omitempty"`                     // "" (disabled) or "age"
	IdentityFile    string   `toml:"identity_file,omitempty" json:"identity_file,omitempty"`       // path to age or SSH private key file
	IdentityCommand []string `toml:"identity_command,omitempty" json:"identity_command,omitempty"` // command printing age/SSH identity to stdout (e.g. macOS Keychain, secret-tool)
	Recipients      []string `toml:"recipients,omitempty" json:"recipients,omitempty"`             // optional explicit age1.../ssh-... public keys (defaults to identity's recipient)
	RecipientsFile  string   `toml:"recipients_file,omitempty" json:"recipients_file,omitempty"`   // optional file with one recipient per line
}

// Enabled reports whether sync encryption is enabled.
func (e EncryptionConfig) Enabled() bool {
	return strings.ToLower(strings.TrimSpace(e.Method)) != ""
}

// S3Config configures an S3 or S3-compatible object storage sync backend
// (AWS S3, Cloudflare R2, MinIO, Backblaze B2, DigitalOcean Spaces, Wasabi,
// Tigris, Garage, Ceph, etc.).
type S3Config struct {
	Bucket                 string   `toml:"bucket,omitempty" json:"bucket,omitempty"`
	Prefix                 string   `toml:"prefix,omitempty" json:"prefix,omitempty"`
	Region                 string   `toml:"region,omitempty" json:"region,omitempty"`
	Endpoint               string   `toml:"endpoint,omitempty" json:"endpoint,omitempty"`
	ForcePathStyle         *bool    `toml:"force_path_style,omitempty" json:"force_path_style,omitempty"`
	Profile                string   `toml:"profile,omitempty" json:"profile,omitempty"`
	AccessKeyID            string   `toml:"access_key_id,omitempty" json:"access_key_id,omitempty"`
	SecretAccessKey        string   `toml:"secret_access_key,omitempty" json:"-"`
	SecretAccessKeyCommand []string `toml:"secret_access_key_command,omitempty" json:"secret_access_key_command,omitempty"`
	SessionToken           string   `toml:"session_token,omitempty" json:"-"`
}

// SyncConfig configures cross-machine synchronization.
type SyncConfig struct {
	Backend          string           `toml:"backend" json:"backend"`                     // "" (disabled), "folder", or "s3"
	FolderPath       string           `toml:"folder_path,omitempty" json:"folder_path"`   // path inside iCloud / Syncthing / Dropbox / local dir
	S3               S3Config         `toml:"s3,omitempty" json:"s3,omitempty"`           // S3 / S3-compatible object storage settings
	CompactThreshold int              `toml:"compact_threshold" json:"compact_threshold"` // compact deltas after N files (default 25)
	Encryption       EncryptionConfig `toml:"encryption,omitempty" json:"encryption"`     // optional client-side encryption for synced objects
}

// IsConfigured reports whether a sync backend and its required target are set.
func (s SyncConfig) IsConfigured() bool {
	switch strings.ToLower(strings.TrimSpace(s.Backend)) {
	case "folder":
		return strings.TrimSpace(s.FolderPath) != ""
	case "s3":
		return strings.TrimSpace(s.S3.Bucket) != ""
	default:
		return false
	}
}

// TargetSummary returns a concise human-readable description of the configured
// sync destination (directory path for folder, s3://bucket[/prefix] for s3).
func (s SyncConfig) TargetSummary() string {
	switch strings.ToLower(strings.TrimSpace(s.Backend)) {
	case "folder":
		return s.FolderPath
	case "s3":
		bucket := strings.TrimSpace(s.S3.Bucket)
		if bucket == "" {
			return ""
		}
		target := "s3://" + bucket
		if p := strings.Trim(strings.TrimSpace(s.S3.Prefix), "/"); p != "" {
			target += "/" + p
		}
		if ep := strings.TrimSpace(s.S3.Endpoint); ep != "" {
			target += " @ " + ep
		}
		return target
	default:
		return ""
	}
}

// DaemonConfig controls background watching and periodic sync.
type DaemonConfig struct {
	DebounceSeconds  int `toml:"debounce_seconds"`   // default 5
	SweepIntervalSec int `toml:"sweep_interval_sec"` // default 180 (3m)
	SyncIntervalSec  int `toml:"sync_interval_sec"`  // default 180 (3m)
}

// DefaultConfigPath returns ~/.config/isess/config.toml (or ISESS_CONFIG).
func DefaultConfigPath() string {
	if p := os.Getenv("ISESS_CONFIG"); p != "" {
		return ExpandPath(p)
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(ExpandPath(xdg), "isess", "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "config.toml"
	}
	return filepath.Join(home, ".config", "isess", "config.toml")
}

// DefaultDataDir returns ~/.local/share/isess (or ISESS_DATA_DIR).
func DefaultDataDir() string {
	if p := os.Getenv("ISESS_DATA_DIR"); p != "" {
		return ExpandPath(p)
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(ExpandPath(xdg), "isess")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".isess"
	}
	return filepath.Join(home, ".local", "share", "isess")
}

// DefaultDBPath returns the default local SQLite database path.
func DefaultDBPath() string {
	return filepath.Join(DefaultDataDir(), "index.db")
}

// Default returns a populated default configuration.
func Default() Config {
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	return Config{
		MachineID:   newUUID(),
		MachineName: host,
		DBPath:      DefaultDBPath(),
		Index: IndexConfig{
			MaxMessageBytes:    64 * 1024,
			MaxToolOutputBytes: DefaultMaxToolOutputBytes,
			MaxAgeDays:         DefaultMaxAgeDays,
		},
		Sync: SyncConfig{
			CompactThreshold: 25,
		},
		Daemon: DaemonConfig{
			DebounceSeconds:  5,
			SweepIntervalSec: 180,
			SyncIntervalSec:  180,
		},
	}
}

// Load reads config from path (or DefaultConfigPath if empty). If the file does
// not exist, it returns defaults with a stable machine_id persisted in the data
// directory so repeated runs before `isess setup` still share one machine identity.
func Load(path string) (Config, error) {
	if path == "" {
		path = DefaultConfigPath()
	} else {
		path = ExpandPath(path)
	}
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg.MachineID = loadOrCreateMachineID(filepath.Dir(cfg.DBPath))
			cfg.normalize()
			return cfg, nil
		}
		return Config{}, fmt.Errorf("reading config %s: %w", path, err)
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing config %s: %w", path, err)
	}
	if len(cfg.Include) > 0 {
		tree, includes, files, err := loadTree(path, nil)
		if err != nil {
			return Config{}, err
		}
		merged, err := toml.Marshal(tree)
		if err != nil {
			return Config{}, fmt.Errorf("merging config %s: %w", path, err)
		}
		cfg = Default()
		if err := toml.Unmarshal(merged, &cfg); err != nil {
			return Config{}, fmt.Errorf("parsing config %s with its includes: %w", path, err)
		}
		cfg.Include = includes
		cfg.includedFiles = files[:len(files)-1]
	}
	cfg.normalize()
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

// Save writes cfg to path (creating parent directories as needed). Paths under
// the user's home directory are contracted to ~/... and db_path is omitted when
// equal to DefaultDBPath().
func Save(path string, cfg Config) error {
	if path == "" {
		path = DefaultConfigPath()
	} else {
		path = ExpandPath(path)
	}
	cfg.normalize()
	if err := cfg.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var data []byte
	var err error
	if len(cfg.Include) > 0 {
		data, err = marshalWithIncludes(path, cfg)
	} else {
		data, err = toml.Marshal(cfg.forSave())
	}
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c Config) forSave() Config {
	out := c
	if out.DBPath != "" {
		if filepath.Clean(out.DBPath) == filepath.Clean(DefaultDBPath()) {
			out.DBPath = ""
		} else {
			out.DBPath = ContractHome(out.DBPath)
		}
	}
	out.Index.ExcludePaths = contractPaths(out.Index.ExcludePaths)
	if len(out.Index.Sources) > 0 {
		sources := make([]SourceConfig, len(out.Index.Sources))
		for i, s := range out.Index.Sources {
			sources[i] = s
			sources[i].Paths = contractPaths(s.Paths)
		}
		out.Index.Sources = sources
	}
	if out.Sync.FolderPath != "" {
		out.Sync.FolderPath = ContractHome(out.Sync.FolderPath)
	}
	if out.Sync.Encryption.IdentityFile != "" {
		out.Sync.Encryption.IdentityFile = ContractHome(out.Sync.Encryption.IdentityFile)
	}
	if out.Sync.Encryption.RecipientsFile != "" {
		out.Sync.Encryption.RecipientsFile = ContractHome(out.Sync.Encryption.RecipientsFile)
	}
	return out
}

func (c *Config) normalize() {
	c.DBPath = strings.TrimSpace(c.DBPath)
	if c.DBPath == "" {
		c.DBPath = DefaultDBPath()
	}
	c.DBPath = ExpandPath(c.DBPath)
	if c.MachineID == "" {
		c.MachineID = loadOrCreateMachineID(filepath.Dir(c.DBPath))
	}
	if c.MachineName == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			c.MachineName = h
		} else {
			c.MachineName = "unknown"
		}
	}
	// 0 (or unset) means the default; any negative value means no limit.
	switch {
	case c.Index.MaxMessageBytes == 0:
		c.Index.MaxMessageBytes = 64 * 1024
	case c.Index.MaxMessageBytes < 0:
		c.Index.MaxMessageBytes = -1 // model.NoLimit
	}
	switch {
	case c.Index.MaxToolOutputBytes == 0:
		c.Index.MaxToolOutputBytes = DefaultMaxToolOutputBytes
	case c.Index.MaxToolOutputBytes < 0:
		c.Index.MaxToolOutputBytes = -1 // model.NoLimit
	}
	switch {
	case c.Index.MaxAgeDays == 0:
		c.Index.MaxAgeDays = DefaultMaxAgeDays
	case c.Index.MaxAgeDays < 0:
		c.Index.MaxAgeDays = -1
	}
	c.Index.ExcludePaths = cleanExpandedPaths(c.Index.ExcludePaths)
	if len(c.Index.Sources) > 0 {
		sources := make([]SourceConfig, len(c.Index.Sources))
		for i, s := range c.Index.Sources {
			sources[i] = s
			sources[i].Agent = strings.TrimSpace(s.Agent)
			sources[i].Name = strings.TrimSpace(s.Name)
			sources[i].Paths = cleanExpandedPaths(s.Paths)
		}
		c.Index.Sources = sources
	}
	c.Sync.Backend = strings.ToLower(strings.TrimSpace(c.Sync.Backend))
	c.Sync.FolderPath = expandTrimmed(c.Sync.FolderPath)
	c.Sync.S3.Bucket = strings.TrimSpace(c.Sync.S3.Bucket)
	c.Sync.S3.Prefix = strings.Trim(strings.TrimSpace(c.Sync.S3.Prefix), "/")
	c.Sync.S3.Region = strings.TrimSpace(c.Sync.S3.Region)
	c.Sync.S3.Endpoint = strings.TrimRight(strings.TrimSpace(c.Sync.S3.Endpoint), "/")
	c.Sync.S3.Profile = strings.TrimSpace(c.Sync.S3.Profile)
	c.Sync.S3.AccessKeyID = strings.TrimSpace(c.Sync.S3.AccessKeyID)
	c.Sync.S3.SecretAccessKey = strings.TrimSpace(c.Sync.S3.SecretAccessKey)
	c.Sync.S3.SessionToken = strings.TrimSpace(c.Sync.S3.SessionToken)
	c.Sync.S3.SecretAccessKeyCommand = cleanStrings(c.Sync.S3.SecretAccessKeyCommand)
	if c.Sync.CompactThreshold <= 0 {
		c.Sync.CompactThreshold = 25
	}
	c.Sync.Encryption.Method = strings.ToLower(strings.TrimSpace(c.Sync.Encryption.Method))
	c.Sync.Encryption.IdentityFile = expandTrimmed(c.Sync.Encryption.IdentityFile)
	c.Sync.Encryption.RecipientsFile = expandTrimmed(c.Sync.Encryption.RecipientsFile)
	c.Sync.Encryption.Recipients = cleanStrings(c.Sync.Encryption.Recipients)
	c.Sync.Encryption.IdentityCommand = cleanStrings(c.Sync.Encryption.IdentityCommand)
	if c.Daemon.DebounceSeconds <= 0 {
		c.Daemon.DebounceSeconds = 5
	}
	if c.Daemon.SweepIntervalSec <= 0 {
		c.Daemon.SweepIntervalSec = 180
	}
	if c.Daemon.SyncIntervalSec <= 0 {
		c.Daemon.SyncIntervalSec = 180
	}
}

func (c Config) DebounceDuration() time.Duration {
	return time.Duration(c.Daemon.DebounceSeconds) * time.Second
}

func (c Config) SweepInterval() time.Duration {
	return time.Duration(c.Daemon.SweepIntervalSec) * time.Second
}

func (c Config) SyncInterval() time.Duration {
	return time.Duration(c.Daemon.SyncIntervalSec) * time.Second
}

func loadOrCreateMachineID(dataDir string) string {
	p := filepath.Join(dataDir, "machine_id")
	if b, err := os.ReadFile(p); err == nil {
		if id := strings.TrimSpace(string(b)); id != "" {
			return id
		}
	}
	id := newUUID()
	if err := os.MkdirAll(dataDir, 0o755); err == nil {
		_ = os.WriteFile(p, []byte(id+"\n"), 0o600)
	}
	return id
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func expandTrimmed(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return ""
	}
	return ExpandPath(s)
}

func cleanStrings(in []string) []string {
	if len(in) == 0 {
		return in
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func contractPaths(in []string) []string {
	if len(in) == 0 {
		return in
	}
	out := make([]string, len(in))
	for i, p := range in {
		out[i] = ContractHome(p)
	}
	return out
}

func cleanExpandedPaths(in []string) []string {
	if len(in) == 0 {
		return in
	}
	out := make([]string, 0, len(in))
	for _, p := range in {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, ExpandPath(t))
		}
	}
	return out
}

// ExcludeMatchers compiles index.exclude_matching into regular expressions.
func (c IndexConfig) ExcludeMatchers() ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for i, p := range c.ExcludeMatching {
		if strings.TrimSpace(p) == "" {
			return nil, fmt.Errorf("index.exclude_matching[%d]: empty pattern would exclude every session", i)
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("index.exclude_matching[%d]: %w", i, err)
		}
		out = append(out, re)
	}
	return out, nil
}
