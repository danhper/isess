// Package agecrypt provides client-side age encryption (X25519, post-quantum
// hybrid, and SSH ed25519/RSA keys) as a SyncStore middleware, along with key
// management, OS keychain integration, and in-place migration/re-encryption.
package agecrypt

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"filippo.io/age"
	"filippo.io/age/agessh"
	"github.com/danhper/isess/internal/config"
	"golang.org/x/crypto/ssh"
)

const (
	// EnvIdentity is an optional environment variable holding a raw age/SSH identity.
	EnvIdentity = "ISESS_AGE_IDENTITY"
	// EnvIdentityFile is an optional environment variable pointing to an identity file.
	EnvIdentityFile = "ISESS_AGE_IDENTITY_FILE"

	// AgeHeaderPrefix is the ASCII header prefix of all standard binary age v1 files.
	AgeHeaderPrefix = "age-encryption.org/v1\n"

	// AgeSuffix is appended to encrypted data object keys in the underlying SyncStore.
	AgeSuffix = ".age"

	identityCommandTimeout = 15 * time.Second
)

// KeySet holds parsed age identities (for decryption) and recipients (for encryption).
type KeySet struct {
	Identities        []age.Identity
	Recipients        []age.Recipient
	IdentitySource    string
	DerivedRecipients bool   // true when Recipients were derived from Identities rather than configured explicitly
	PermissionWarning string // non-empty if an identity file has overly broad Unix permissions
}

// RecipientStrings returns the canonical string form of all recipients in the KeySet.
func (k *KeySet) RecipientStrings() []string {
	out := make([]string, 0, len(k.Recipients))
	for _, r := range k.Recipients {
		out = append(out, RecipientString(r))
	}
	return out
}

// DerivedRecipientStrings returns the canonical public keys derived from Identities.
func (k *KeySet) DerivedRecipientStrings() []string {
	recs, err := DeriveRecipients(k.Identities)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, RecipientString(r))
	}
	return out
}

// CanSelfDecrypt reports whether at least one configured Identity can decrypt
// ciphertext encrypted to the configured Recipients.
func (k *KeySet) CanSelfDecrypt() bool {
	if len(k.Identities) == 0 || len(k.Recipients) == 0 {
		return false
	}
	want := make(map[string]bool, len(k.Recipients))
	for _, r := range k.Recipients {
		want[RecipientString(r)] = true
	}
	for _, pub := range k.DerivedRecipientStrings() {
		if want[pub] {
			return true
		}
	}
	// Fallback to a real encrypt/decrypt probe in case a recipient's text form
	// differs (for example, SSH public keys with trailing comments) or an
	// identity type cannot derive a canonical recipient string.
	probe := []byte("isess-self-decrypt-check")
	ct, err := Encrypt(probe, k.Recipients...)
	if err != nil {
		return false
	}
	pt, err := Decrypt(ct, k.Identities...)
	return err == nil && bytes.Equal(pt, probe)
}

// GenerateIdentityFile creates a new X25519 age key file at path with 0600 permissions.
// If force is false and path already exists, it returns an error.
func GenerateIdentityFile(path string, force bool) (*age.X25519Identity, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("identity file path is empty")
	}
	if !force {
		if _, err := os.Stat(path); err == nil {
			return nil, fmt.Errorf("identity file %s already exists (use --force to overwrite)", path)
		}
	}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, fmt.Errorf("generating age identity: %w", err)
	}
	if err := WriteIdentityFile(path, id, force); err != nil {
		return nil, err
	}
	return id, nil
}

// WriteIdentityFile atomically writes an X25519 age identity to path with 0600 permissions.
func WriteIdentityFile(path string, id *age.X25519Identity, force bool) error {
	content := FormatX25519IdentityFile(id, time.Now().UTC())
	return WriteRawIdentityFile(path, []byte(content), force)
}

// WriteRawIdentityFile atomically writes raw identity bytes to path with 0600 permissions.
func WriteRawIdentityFile(path string, data []byte, force bool) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("identity file path is empty")
	}
	if !force {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("identity file %s already exists (use --force to overwrite)", path)
		}
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating key directory %s: %w", dir, err)
	}
	out := bytes.TrimRight(data, "\r\n")
	out = append(out, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return fmt.Errorf("writing temporary key file: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("setting permissions on key file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("installing key file %s: %w", path, err)
	}
	return nil
}

// FormatX25519IdentityFile renders a standard age-keygen compatible identity file.
func FormatX25519IdentityFile(id *age.X25519Identity, created time.Time) string {
	return fmt.Sprintf("# created: %s\n# public key: %s\n%s\n",
		created.UTC().Format(time.RFC3339),
		id.Recipient().String(),
		id.String(),
	)
}

// LoadKeySet resolves identities and recipients from cfg (and env overrides).
func LoadKeySet(ctx context.Context, cfg config.EncryptionConfig) (*KeySet, error) {
	ids, source, permWarn, err := LoadIdentities(ctx, cfg)
	if err != nil {
		return nil, err
	}

	var recs []age.Recipient
	derived := false
	if len(cfg.Recipients) > 0 || strings.TrimSpace(cfg.RecipientsFile) != "" {
		recs, err = LoadExplicitRecipients(cfg.Recipients, cfg.RecipientsFile)
		if err != nil {
			return nil, err
		}
	} else {
		recs, err = DeriveRecipients(ids)
		if err != nil {
			return nil, err
		}
		derived = true
	}
	if len(recs) == 0 {
		return nil, errors.New("no age encryption recipients resolved")
	}

	return &KeySet{
		Identities:        ids,
		Recipients:        recs,
		IdentitySource:    source,
		DerivedRecipients: derived,
		PermissionWarning: permWarn,
	}, nil
}

// LoadIdentities resolves age/SSH identities from env vars, identity_command, or identity_file.
func LoadIdentities(ctx context.Context, cfg config.EncryptionConfig) (ids []age.Identity, source string, permWarn string, err error) {
	raw, source, permWarn, err := loadRawIdentityInternal(ctx, cfg)
	if err != nil {
		return nil, source, permWarn, err
	}
	ids, err = ParseIdentitiesBytes(raw, source)
	return ids, source, permWarn, err
}

// LoadRawIdentity reads and validates the raw identity material from whichever
// source is configured (env var, identity_command / OS keychain, or identity_file).
func LoadRawIdentity(ctx context.Context, cfg config.EncryptionConfig) ([]byte, string, error) {
	raw, source, _, err := loadRawIdentityInternal(ctx, cfg)
	if err != nil {
		return nil, source, err
	}
	if _, err := ParseIdentitiesBytes(raw, source); err != nil {
		return nil, source, err
	}
	out := bytes.TrimRight(raw, "\r\n")
	out = append(out, '\n')
	return out, source, nil
}

func loadRawIdentityInternal(ctx context.Context, cfg config.EncryptionConfig) (raw []byte, source string, permWarn string, err error) {
	if envRaw := strings.TrimSpace(os.Getenv(EnvIdentity)); envRaw != "" {
		return []byte(envRaw), "env:" + EnvIdentity, "", nil
	}
	if envFile := strings.TrimSpace(os.Getenv(EnvIdentityFile)); envFile != "" {
		envFile = config.ExpandPath(envFile)
		data, warn, rerr := readIdentityFileBytes(envFile)
		return data, fmt.Sprintf("env:%s (%s)", EnvIdentityFile, envFile), warn, rerr
	}
	if len(cfg.IdentityCommand) > 0 {
		data, cerr := runIdentityCommand(ctx, cfg.IdentityCommand)
		return data, "command:" + cfg.IdentityCommand[0], "", cerr
	}
	if strings.TrimSpace(cfg.IdentityFile) != "" {
		data, warn, rerr := readIdentityFileBytes(cfg.IdentityFile)
		return data, cfg.IdentityFile, warn, rerr
	}
	return nil, "", "", errors.New("no age identity configured; set sync.encryption.identity_file or identity_command in config.toml, or run `isess encryption init`")
}

func readIdentityFileBytes(path string) ([]byte, string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", fmt.Errorf("reading identity file %s: %w", path, err)
	}
	var permWarn string
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		permWarn = fmt.Sprintf("identity file %s has permissions %04o (recommended: 0600)", path, info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, permWarn, fmt.Errorf("reading identity file %s: %w", path, err)
	}
	return data, permWarn, nil
}

// LoadIdentitiesFromFile reads and parses an age or SSH private key file.
func LoadIdentitiesFromFile(path string) ([]age.Identity, string, error) {
	data, permWarn, err := readIdentityFileBytes(path)
	if err != nil {
		return nil, permWarn, err
	}
	ids, err := ParseIdentitiesBytes(data, path)
	return ids, permWarn, err
}

func runIdentityCommand(ctx context.Context, argv []string) ([]byte, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, errors.New("identity_command is empty")
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, identityCommandTimeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("running identity_command %q: %w (%s)", argv[0], err, errMsg)
		}
		return nil, fmt.Errorf("running identity_command %q: %w", argv[0], err)
	}
	return stdout.Bytes(), nil
}

// LoadIdentitiesFromCommand executes cmd and parses its stdout as age/SSH identity material.
func LoadIdentitiesFromCommand(ctx context.Context, argv []string) ([]age.Identity, error) {
	data, err := runIdentityCommand(ctx, argv)
	if err != nil {
		return nil, err
	}
	return ParseIdentitiesBytes(data, "command:"+argv[0])
}

// ParseIdentitiesBytes parses either a PEM-encoded SSH private key (ed25519 or RSA)
// or a standard age identity file (X25519 / Hybrid, one or more keys).
func ParseIdentitiesBytes(data []byte, sourceLabel string) ([]age.Identity, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("identity source %s is empty", sourceLabel)
	}

	if bytes.Contains(trimmed, []byte("-----BEGIN ")) {
		id, err := agessh.ParseIdentity(trimmed)
		if err != nil {
			var ppErr *ssh.PassphraseMissingError
			if errors.As(err, &ppErr) {
				return nil, fmt.Errorf("SSH key %s is encrypted with a passphrase; age cannot decrypt via ssh-agent and background daemons cannot prompt — use a dedicated age key (`isess encryption init`), an unencrypted key file, or configure identity_command (e.g. macOS Keychain / secret-tool)", sourceLabel)
			}
			return nil, fmt.Errorf("parsing SSH identity from %s: %w", sourceLabel, err)
		}
		return []age.Identity{id}, nil
	}

	ids, err := age.ParseIdentities(bytes.NewReader(trimmed))
	if err != nil {
		return nil, fmt.Errorf("parsing age identities from %s: %w", sourceLabel, err)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no valid age identities found in %s", sourceLabel)
	}
	return ids, nil
}

// LoadExplicitRecipients parses recipients from config strings and an optional recipients file.
func LoadExplicitRecipients(inline []string, filePath string) ([]age.Recipient, error) {
	var out []age.Recipient
	seen := make(map[string]bool)
	add := func(r age.Recipient) {
		s := RecipientString(r)
		if !seen[s] {
			seen[s] = true
			out = append(out, r)
		}
	}

	for _, raw := range inline {
		r, err := ParseRecipient(raw)
		if err != nil {
			return nil, err
		}
		if r != nil {
			add(r)
		}
	}
	if strings.TrimSpace(filePath) != "" {
		f, err := os.Open(filePath)
		if err != nil {
			return nil, fmt.Errorf("opening recipients file %s: %w", filePath, err)
		}
		defer f.Close()
		fileRecs, err := ParseRecipientsReader(f)
		if err != nil {
			return nil, fmt.Errorf("parsing recipients file %s: %w", filePath, err)
		}
		for _, r := range fileRecs {
			add(r)
		}
	}
	return out, nil
}

// ParseRecipientsReader parses one recipient per line (skipping blank lines and # comments).
// Supports standard age (X25519 / Hybrid) and SSH (ssh-ed25519 / ssh-rsa) public keys.
func ParseRecipientsReader(r io.Reader) ([]age.Recipient, error) {
	var out []age.Recipient
	sc := bufio.NewScanner(r)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rec, err := ParseRecipient(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		if rec != nil {
			out = append(out, rec)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ParseRecipient parses a single age1... / age1pq1... or ssh-ed25519 / ssh-rsa public key.
func ParseRecipient(raw string) (age.Recipient, error) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil, nil
	}
	if strings.HasPrefix(line, "ssh-") {
		r, err := agessh.ParseRecipient(line)
		if err != nil {
			return nil, fmt.Errorf("invalid SSH recipient %q: %w", line, err)
		}
		return r, nil
	}
	recs, err := age.ParseRecipients(strings.NewReader(line + "\n"))
	if err != nil {
		return nil, fmt.Errorf("invalid age recipient %q: %w", line, err)
	}
	if len(recs) != 1 {
		return nil, fmt.Errorf("expected 1 age recipient in %q, got %d", line, len(recs))
	}
	return recs[0], nil
}

// DeriveRecipients derives the public recipient for each supported age or SSH identity.
func DeriveRecipients(ids []age.Identity) ([]age.Recipient, error) {
	var out []age.Recipient
	seen := make(map[string]bool)
	for _, id := range ids {
		var r age.Recipient
		switch v := id.(type) {
		case *age.X25519Identity:
			r = v.Recipient()
		case *age.HybridIdentity:
			r = v.Recipient()
		case *agessh.Ed25519Identity:
			r = v.Recipient()
		case *agessh.RSAIdentity:
			r = v.Recipient()
		default:
			return nil, fmt.Errorf("cannot derive public recipient from identity type %T", id)
		}
		s := RecipientString(r)
		if !seen[s] {
			seen[s] = true
			out = append(out, r)
		}
	}
	return out, nil
}

// RecipientString returns the canonical text encoding of a recipient.
func RecipientString(r age.Recipient) string {
	return strings.TrimSpace(fmt.Sprint(r))
}
