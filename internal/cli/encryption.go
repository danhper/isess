package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/danhper/isess/internal/config"
	isync "github.com/danhper/isess/internal/sync"
	"github.com/spf13/cobra"
)

func newEncryptionCmd(flags *appFlags) *cobra.Command {
	enc := &cobra.Command{
		Use:     "encryption",
		Aliases: []string{"encrypt", "enc"},
		Short:   "Configure and manage age encryption for synced sessions",
		Long: "Configure client-side age encryption (X25519, hybrid, or SSH keys) for\n" +
			"synced session objects, inspect remote encryption status, migrate existing\n" +
			"plaintext sync folders, and rotate encryption keys.",
	}

	enc.AddCommand(
		newEncryptionInitCmd(flags),
		newEncryptionStatusCmd(flags),
		newEncryptionPubkeyCmd(flags),
		newEncryptionExportCmd(flags),
		newEncryptionMigrateCmd(flags),
		newEncryptionReencryptCmd(flags),
	)
	return enc
}

func newEncryptionInitCmd(flags *appFlags) *cobra.Command {
	var identityFile, identityCommandStr, recipientsFile string
	var recipients []string
	var generate, useKeychain, importStdin, force bool

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Generate or configure an age/SSH key for encrypted sync",
		Long: "Enable age encryption in config.toml using a dedicated age key file (default),\n" +
			"an existing age or unencrypted SSH private key, or an OS keychain / secret\n" +
			"manager command (`--keychain` or `--identity-command`).",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := flags.configPath
			if cfgPath == "" {
				cfgPath = config.DefaultConfigPath()
			}
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			out := ensureStdout(cmd)

			if useKeychain && identityCommandStr != "" {
				return fmt.Errorf("cannot combine --keychain and --identity-command")
			}

			var generatedSecret string
			var createdNewKey bool

			encCfg := config.EncryptionConfig{
				Method:         "age",
				Recipients:     recipients,
				RecipientsFile: config.ExpandPath(strings.TrimSpace(recipientsFile)),
			}

			switch {
			case identityCommandStr != "":
				argv, err := splitShellArgs(identityCommandStr)
				if err != nil {
					return fmt.Errorf("parsing --identity-command: %w", err)
				}
				if len(argv) == 0 {
					return fmt.Errorf("--identity-command is empty")
				}
				encCfg.IdentityCommand = argv

			case useKeychain:
				var secret string
				switch {
				case importStdin:
					secret, err = readSingleSecretLine(cmd.InOrStdin())
					if err != nil {
						return fmt.Errorf("reading key from stdin: %w", err)
					}
					if _, err := isync.ParseIdentitiesBytes([]byte(secret), "stdin"); err != nil {
						return err
					}
				case identityFile != "":
					raw, err := os.ReadFile(expandTilde(identityFile))
					if err != nil {
						return fmt.Errorf("reading %s: %w", identityFile, err)
					}
					secret, err = extractAgeSecretLine(raw)
					if err != nil {
						return fmt.Errorf("extracting single-line age identity from %s: %w", identityFile, err)
					}
				default:
					id, err := age.GenerateX25519Identity()
					if err != nil {
						return fmt.Errorf("generating age identity: %w", err)
					}
					secret = id.String()
					generatedSecret = secret
					createdNewKey = true
				}
				argv, err := isync.StoreInKeychain(cmd.Context(), secret)
				if err != nil {
					return err
				}
				encCfg.IdentityCommand = argv

			default:
				keyPath := identityFile
				if keyPath == "" {
					if cfg.Sync.Encryption.IdentityFile != "" && !generate {
						keyPath = cfg.Sync.Encryption.IdentityFile
					} else {
						keyPath = filepath.Join(filepath.Dir(cfgPath), "age.key")
					}
				}
				expandedKeyPath := expandTilde(keyPath)
				if cfg.Sync.FolderPath != "" && config.PathWithinDir(expandedKeyPath, cfg.Sync.FolderPath) {
					return fmt.Errorf("identity file %s must not be inside sync folder %s", expandedKeyPath, cfg.Sync.FolderPath)
				}

				_, statErr := os.Stat(expandedKeyPath)
				if generate || os.IsNotExist(statErr) {
					if importStdin {
						secret, err := readSingleSecretLine(cmd.InOrStdin())
						if err != nil {
							return fmt.Errorf("reading key from stdin: %w", err)
						}
						id, err := age.ParseX25519Identity(secret)
						if err != nil {
							return fmt.Errorf("parsing stdin age identity: %w", err)
						}
						if err := isync.WriteIdentityFile(expandedKeyPath, id, force); err != nil {
							return err
						}
					} else {
						if _, err := isync.GenerateIdentityFile(expandedKeyPath, force); err != nil {
							return err
						}
						createdNewKey = true
					}
				} else if statErr != nil {
					return fmt.Errorf("checking identity file %s: %w", expandedKeyPath, statErr)
				}
				encCfg.IdentityFile = expandedKeyPath
			}

			// Validate the configured key material before saving config.toml.
			ks, err := isync.LoadKeySet(cmd.Context(), encCfg)
			if err != nil {
				return err
			}

			cfg.Sync.Encryption = encCfg
			if err := config.Save(cfgPath, cfg); err != nil {
				return err
			}

			fmt.Fprintf(out, "Configured age sync encryption in %s\n", cfgPath)
			fmt.Fprintf(out, "  identity:    %s\n", ks.IdentitySource)
			fmt.Fprintf(out, "  recipients:  %s\n", strings.Join(ks.RecipientStrings(), ", "))
			if ks.PermissionWarning != "" {
				fmt.Fprintf(out, "  warning:     %s\n", ks.PermissionWarning)
			}
			if !ks.CanSelfDecrypt() {
				fmt.Fprintln(out, "  warning:     configured identity cannot decrypt for the configured recipients (add your own public key to recipients for normal sync)")
			}
			if createdNewKey && useKeychain && generatedSecret != "" {
				fmt.Fprintln(out, "\nGenerated secret key stored in OS keychain (save a copy in your password manager to set up other machines):")
				fmt.Fprintf(out, "  %s\n", generatedSecret)
			} else if createdNewKey && encCfg.IdentityFile != "" {
				fmt.Fprintf(out, "\nGenerated new age key at %s (mode 0600).\n", encCfg.IdentityFile)
				fmt.Fprintln(out, "To set up another computer, copy this key file securely (do NOT put it in your sync folder) and run `isess encryption init --identity-file <path>` (or `isess setup`).")
			}

			// Check if the configured sync store has plaintext objects needing migration.
			if cfg.Sync.Backend != "" {
				if raw, rerr := isync.OpenRaw(cmd.Context(), cfg.Sync); rerr == nil {
					if insp, ierr := isync.InspectStore(cmd.Context(), raw); ierr == nil {
						if len(insp.PlaintextKeys) > 0 {
							fmt.Fprintf(out, "\nNext step: found %d existing plaintext sync object(s). Run `isess encryption migrate` to encrypt them.\n", len(insp.PlaintextKeys))
						} else if insp.HasFormat && insp.Format.Encryption != "age" {
							fmt.Fprintln(out, "\nNext step: run `isess encryption migrate` to mark format.json as age-encrypted.")
						}
					}
				}
			}
			fmt.Fprintln(out, "If the background daemon is running, restart it with `isess service restart`.")
			return nil
		},
	}

	cmd.Flags().StringVar(&identityFile, "identity-file", "", "path to existing age/SSH private key, or destination for a new age key (default ~/.config/isess/age.key)")
	cmd.Flags().BoolVar(&generate, "generate", false, "generate a new X25519 age key file")
	cmd.Flags().BoolVar(&useKeychain, "keychain", false, "store key in OS keychain (macOS Keychain / Linux Secret Service) and configure identity_command")
	cmd.Flags().BoolVar(&importStdin, "import-stdin", false, "read an existing AGE-SECRET-KEY-1... from stdin")
	cmd.Flags().StringVar(&identityCommandStr, "identity-command", "", "command that prints the age/SSH private key to stdout (shell-quoted)")
	cmd.Flags().StringArrayVar(&recipients, "recipient", nil, "explicit recipient public key (age1... or ssh-ed25519/ssh-rsa; repeatable)")
	cmd.Flags().StringVar(&recipientsFile, "recipients-file", "", "path to file containing one recipient public key per line")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing key file when generating")
	return cmd
}

type encryptionStatusPayload struct {
	Enabled             bool                   `json:"enabled"`
	Method              string                 `json:"method,omitempty"`
	IdentitySource      string                 `json:"identity_source,omitempty"`
	IdentityFile        string                 `json:"identity_file,omitempty"`
	IdentityCommand     []string               `json:"identity_command,omitempty"`
	Recipients          []string               `json:"recipients,omitempty"`
	DerivedRecipients   []string               `json:"derived_recipients,omitempty"`
	CanSelfDecrypt      bool                   `json:"can_self_decrypt,omitempty"`
	KeyOK               bool                   `json:"key_ok"`
	KeyError            string                 `json:"key_error,omitempty"`
	PermissionWarning   string                 `json:"permission_warning,omitempty"`
	RemoteConfigured    bool                   `json:"remote_configured"`
	RemoteFormat        string                 `json:"remote_format,omitempty"`
	RemoteEncryptedObjs int                    `json:"remote_encrypted_objects"`
	RemotePlaintextObjs int                    `json:"remote_plaintext_objects"`
	RemoteError         string                 `json:"remote_error,omitempty"`
	Warnings            []string               `json:"warnings,omitempty"`
	Inspection          *isync.StoreInspection `json:"-"`
}

func gatherEncryptionStatus(ctx context.Context, cfg config.Config) encryptionStatusPayload {
	p := encryptionStatusPayload{
		Enabled:         cfg.Sync.Encryption.Enabled(),
		Method:          cfg.Sync.Encryption.Method,
		IdentityFile:    cfg.Sync.Encryption.IdentityFile,
		IdentityCommand: cfg.Sync.Encryption.IdentityCommand,
	}

	if p.Enabled {
		ks, err := isync.LoadKeySet(ctx, cfg.Sync.Encryption)
		if err != nil {
			p.KeyError = err.Error()
		} else {
			p.KeyOK = true
			p.IdentitySource = ks.IdentitySource
			p.Recipients = ks.RecipientStrings()
			p.DerivedRecipients = ks.DerivedRecipientStrings()
			p.CanSelfDecrypt = ks.CanSelfDecrypt()
			p.PermissionWarning = ks.PermissionWarning
			if ks.PermissionWarning != "" {
				p.Warnings = append(p.Warnings, ks.PermissionWarning)
			}
			if !ks.CanSelfDecrypt() {
				p.Warnings = append(p.Warnings, "configured identity does not match any configured recipient")
			}
		}
	}

	if cfg.Sync.Backend != "" {
		p.RemoteConfigured = true
		probeCtx := ctx
		var cancel context.CancelFunc
		if cfg.Sync.Backend == "s3" {
			probeCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
		}
		raw, err := isync.OpenRaw(probeCtx, cfg.Sync)
		if err != nil {
			p.RemoteError = err.Error()
		} else {
			insp, err := isync.InspectStore(probeCtx, raw)
			if err != nil {
				p.RemoteError = err.Error()
			} else {
				p.Inspection = &insp
				p.RemoteEncryptedObjs = len(insp.EncryptedKeys)
				p.RemotePlaintextObjs = len(insp.PlaintextKeys)
				if !insp.HasFormat {
					p.RemoteFormat = "not initialized"
				} else if insp.Format.Encryption == "" {
					p.RemoteFormat = "unencrypted"
				} else {
					p.RemoteFormat = insp.Format.Encryption
				}

				if p.Enabled && len(insp.PlaintextKeys) > 0 {
					p.Warnings = append(p.Warnings, fmt.Sprintf("%d plaintext .jsonl.gz object(s) remain in remote sync store; run `isess encryption migrate`", len(insp.PlaintextKeys)))
				}
				if p.Enabled && insp.HasFormat && insp.Format.Encryption != p.Method {
					p.Warnings = append(p.Warnings, fmt.Sprintf("remote format.json declares %q while local config uses %q; run `isess encryption migrate`", nonEmpty(insp.Format.Encryption, "unencrypted"), p.Method))
				}
				if !p.Enabled && insp.HasFormat && insp.Format.Encryption != "" {
					p.Warnings = append(p.Warnings, fmt.Sprintf("remote sync store requires %q encryption, but local encryption is disabled", insp.Format.Encryption))
				}
			}
		}
	}
	return p
}

func newEncryptionStatusCmd(flags *appFlags) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show sync encryption configuration, key health, and remote store state",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			st := gatherEncryptionStatus(cmd.Context(), cfg)
			out := ensureStdout(cmd)
			if asJSON {
				return writeJSON(out, st)
			}

			if st.Enabled {
				fmt.Fprintf(out, "Encryption:  %s\n", st.Method)
				if st.KeyOK {
					fmt.Fprintf(out, "Identity:    %s (OK)\n", st.IdentitySource)
					fmt.Fprintf(out, "Recipients:  %s\n", strings.Join(st.Recipients, ", "))
				} else {
					fmt.Fprintf(out, "Identity:    ERROR (%s)\n", st.KeyError)
				}
			} else {
				fmt.Fprintln(out, "Encryption:  disabled")
			}

			if st.RemoteConfigured {
				if st.RemoteError != "" {
					fmt.Fprintf(out, "Remote:      ERROR (%s)\n", st.RemoteError)
				} else {
					fmt.Fprintf(out, "Remote:      format=%s (encrypted=%d, plaintext=%d)\n",
						st.RemoteFormat, st.RemoteEncryptedObjs, st.RemotePlaintextObjs)
				}
			} else {
				fmt.Fprintln(out, "Remote:      sync disabled")
			}

			for _, w := range st.Warnings {
				fmt.Fprintf(out, "Warning:     %s\n", w)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func newEncryptionPubkeyCmd(flags *appFlags) *cobra.Command {
	var configured bool

	cmd := &cobra.Command{
		Use:   "pubkey",
		Short: "Print public recipient key(s) for sharing or multi-recipient configs",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			if !cfg.Sync.Encryption.Enabled() {
				return fmt.Errorf("sync encryption is not configured; run `isess encryption init` first")
			}
			ks, err := isync.LoadKeySet(cmd.Context(), cfg.Sync.Encryption)
			if err != nil {
				return err
			}
			keys := ks.DerivedRecipientStrings()
			if configured {
				keys = ks.RecipientStrings()
			}
			out := ensureStdout(cmd)
			for _, k := range keys {
				fmt.Fprintln(out, k)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&configured, "configured", false, "print configured encryption recipients instead of identity-derived public keys")
	return cmd
}

func newEncryptionExportCmd(flags *appFlags) *cobra.Command {
	var outputPath string
	var force bool

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export the configured private encryption key (from keychain, command, or file)",
		Long: "Read and validate the configured sync encryption private key (whether stored\n" +
			"in the OS keychain via identity_command, an identity_file, or env vars) and\n" +
			"print it to stdout or write it to a 0600 file with -o.\n\n" +
			"Example (copy key to another machine's keychain without touching disk):\n" +
			"  isess encryption export | ssh other-host 'isess encryption init --keychain --import-stdin'",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			if !cfg.Sync.Encryption.Enabled() {
				return fmt.Errorf("sync encryption is not configured; run `isess encryption init` first")
			}

			raw, _, err := isync.LoadRawIdentity(cmd.Context(), cfg.Sync.Encryption)
			if err != nil {
				return err
			}

			out := ensureStdout(cmd)
			if strings.TrimSpace(outputPath) != "" {
				target := expandTilde(outputPath)
				if cfg.Sync.FolderPath != "" && config.PathWithinDir(target, cfg.Sync.FolderPath) {
					return fmt.Errorf("output path %s must not be inside sync folder %s", target, cfg.Sync.FolderPath)
				}
				if err := isync.WriteRawIdentityFile(target, raw, force); err != nil {
					return err
				}
				fmt.Fprintf(out, "Exported encryption key to %s (mode 0600)\n", target)
				return nil
			}

			if isTerminalWriter(out) {
				errOut := cmd.ErrOrStderr()
				if errOut == nil {
					errOut = os.Stderr
				}
				fmt.Fprintln(errOut, "Warning: printing private key to terminal; keep it secret and never place it in your sync folder.")
			}
			_, err = out.Write(raw)
			return err
		},
	}
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "write exported key to file (mode 0600) instead of stdout")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite --output file if it already exists")
	return cmd
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && isTerminalFile(f)
}

func newEncryptionMigrateCmd(flags *appFlags) *cobra.Command {
	var dryRun, asJSON, allowUnverifiedRecipients bool

	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Encrypt all existing plaintext sync objects in the remote store",
		Long: "Encrypt all existing plaintext *.jsonl.gz objects across all machines in the\n" +
			"configured SyncStore into *.jsonl.gz.age, verify decryption before deleting\n" +
			"plaintext originals, and update format.json to require age encryption.",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			if !cfg.Sync.Encryption.Enabled() {
				return fmt.Errorf("sync encryption is not enabled; run `isess encryption init` first")
			}
			lk, err := acquireWriteLock(cfg)
			if err != nil {
				return err
			}
			defer lk.Release()

			raw, err := isync.OpenRaw(cmd.Context(), cfg.Sync)
			if err != nil {
				return err
			}
			ks, err := isync.LoadKeySet(cmd.Context(), cfg.Sync.Encryption)
			if err != nil {
				return fmt.Errorf("loading age encryption keys: %w", err)
			}

			rep, merr := isync.Migrate(cmd.Context(), raw, ks, isync.MigrateOptions{
				DryRun:                    dryRun,
				AllowUnverifiedRecipients: allowUnverifiedRecipients,
			})
			out := ensureStdout(cmd)
			if asJSON {
				_ = writeJSON(out, rep)
				return merr
			}
			prefix := "Migrated"
			if dryRun {
				prefix = "[dry-run] Would migrate"
			}
			fmt.Fprintf(out, "%s %d plaintext object(s) (existing_encrypted=%d, deleted_plaintext=%d, written=%s, format_updated=%v)\n",
				prefix, rep.ObjectsMigrated, rep.EncryptedFound, rep.PlaintextDeleted, formatBytes(rep.BytesWritten), rep.FormatUpdated)
			for _, e := range rep.Errors {
				fmt.Fprintf(out, "  error: %s\n", e)
			}
			if merr == nil && !dryRun {
				fmt.Fprintln(out, "Sync store now requires age encryption. Ensure other machines have the same key configured and restart their daemons (`isess service restart`).")
			}
			return merr
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "report what would be migrated without modifying remote files")
	cmd.Flags().BoolVar(&allowUnverifiedRecipients, "allow-unverified-recipients", false, "allow migrating even if the local key is not among recipients (skips decryption verification; may lock out this machine)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON report")
	return cmd
}

func newEncryptionReencryptCmd(flags *appFlags) *cobra.Command {
	var oldIdentityFiles []string
	var dryRun, asJSON, allowUnverifiedRecipients bool

	cmd := &cobra.Command{
		Use:   "reencrypt",
		Short: "Re-encrypt all remote sync objects to the currently configured recipients",
		Long: "Decrypt all remote *.jsonl.gz.age objects (using the configured identity plus\n" +
			"any --old-identity-file keys) and re-encrypt them to the current recipients\n" +
			"for key rotation or recipient changes. Also migrates any stray plaintext files.",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			if !cfg.Sync.Encryption.Enabled() {
				return fmt.Errorf("sync encryption is not enabled; run `isess encryption init` first")
			}
			lk, err := acquireWriteLock(cfg)
			if err != nil {
				return err
			}
			defer lk.Release()

			raw, err := isync.OpenRaw(cmd.Context(), cfg.Sync)
			if err != nil {
				return err
			}
			ks, err := isync.LoadKeySet(cmd.Context(), cfg.Sync.Encryption)
			if err != nil {
				return fmt.Errorf("loading age encryption keys: %w", err)
			}

			var oldIDs []age.Identity
			for _, p := range oldIdentityFiles {
				ids, _, err := isync.LoadIdentitiesFromFile(expandTilde(p))
				if err != nil {
					return fmt.Errorf("loading --old-identity-file %s: %w", p, err)
				}
				oldIDs = append(oldIDs, ids...)
			}

			rep, rerr := isync.Reencrypt(cmd.Context(), raw, ks, isync.MigrateOptions{
				DryRun:                    dryRun,
				OldIdentities:             oldIDs,
				AllowUnverifiedRecipients: allowUnverifiedRecipients,
			})
			out := ensureStdout(cmd)
			if asJSON {
				_ = writeJSON(out, rep)
				return rerr
			}
			prefix := "Re-encrypted"
			if dryRun {
				prefix = "[dry-run] Would re-encrypt"
			}
			fmt.Fprintf(out, "%s %d object(s) (migrated_plaintext=%d, written=%s, format_updated=%v)\n",
				prefix, rep.ObjectsReencrypted, rep.ObjectsMigrated, formatBytes(rep.BytesWritten), rep.FormatUpdated)
			for _, e := range rep.Errors {
				fmt.Fprintf(out, "  error: %s\n", e)
			}
			return rerr
		},
	}
	cmd.Flags().StringArrayVar(&oldIdentityFiles, "old-identity-file", nil, "additional identity file(s) used to decrypt existing ciphertext during key rotation")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "report what would be re-encrypted without modifying remote files")
	cmd.Flags().BoolVar(&allowUnverifiedRecipients, "allow-unverified-recipients", false, "allow re-encrypting even if the local key is not among recipients (skips decryption verification; may lock out this machine)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON report")
	return cmd
}

func readSingleSecretLine(r io.Reader) (string, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return line, nil
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("no key found on stdin")
}

func extractAgeSecretLine(data []byte) (string, error) {
	ids, err := age.ParseIdentities(strings.NewReader(string(data)))
	if err != nil {
		return "", err
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("expected exactly 1 age identity, found %d", len(ids))
	}
	if x, ok := ids[0].(*age.X25519Identity); ok {
		return x.String(), nil
	}
	if h, ok := ids[0].(*age.HybridIdentity); ok {
		return h.String(), nil
	}
	return "", fmt.Errorf("unsupported identity type %T for keychain storage", ids[0])
}

func expandTilde(p string) string {
	return config.ExpandPath(strings.TrimSpace(p))
}

// splitShellArgs splits a shell-quoted command string into argv tokens
// supporting single quotes, double quotes, and backslash escapes.
func splitShellArgs(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case quote == '"':
			if c == '"' {
				quote = 0
			} else if c == '\\' && i+1 < len(s) && strings.ContainsRune(`"\\$`, rune(s[i+1])) {
				i++
				cur.WriteByte(s[i])
			} else {
				cur.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote = c
			inToken = true
		case c == '\\':
			if i+1 >= len(s) {
				return nil, fmt.Errorf("trailing backslash")
			}
			i++
			cur.WriteByte(s[i])
			inToken = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unclosed %c quote", quote)
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}
