package sync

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
	EnvIdentity     = "ISESS_AGE_IDENTITY"
	EnvIdentityFile = "ISESS_AGE_IDENTITY_FILE"
	AgeHeaderPrefix = "age-encryption.org/v1\n"
	AgeSuffix       = ".age"

	identityCommandTimeout = 15 * time.Second
)

// KeySet holds parsed age identities (for decryption) and recipients (for encryption).
type KeySet struct {
	Identities        []age.Identity
	Recipients        []age.Recipient
	IdentitySource    string
	DerivedRecipients bool
	PermissionWarning string
}

func (k *KeySet) RecipientStrings() []string {
	out := make([]string, 0, len(k.Recipients))
	for _, r := range k.Recipients {
		out = append(out, RecipientString(r))
	}
	return out
}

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
	probe := []byte("isess-self-decrypt-check")
	ct, err := Encrypt(probe, k.Recipients...)
	if err != nil {
		return false
	}
	pt, err := Decrypt(ct, k.Identities...)
	return err == nil && bytes.Equal(pt, probe)
}

// AgeStore is a SyncStore middleware that transparently encrypts and decrypts
// session objects (*.jsonl.gz <-> *.jsonl.gz.age) while keeping format.json unencrypted.
type AgeStore struct {
	inner  SyncStore
	keySet *KeySet
}

// NewAgeStore wraps inner with age encryption using keySet.
func NewAgeStore(inner SyncStore, keySet *KeySet) (*AgeStore, error) {
	if inner == nil {
		return nil, errors.New("inner sync store is required")
	}
	if keySet == nil || len(keySet.Identities) == 0 || len(keySet.Recipients) == 0 {
		return nil, errors.New("valid age keySet with identities and recipients is required")
	}
	return &AgeStore{inner: inner, keySet: keySet}, nil
}

func (s *AgeStore) Inner() SyncStore { return s.inner }
func (s *AgeStore) KeySet() *KeySet  { return s.keySet }

func isPlaintextMetadataKey(key string) bool {
	return strings.TrimPrefix(strings.TrimSpace(key), "/") == FormatKey
}

func isDataKey(key string) bool {
	return strings.HasSuffix(key, ".jsonl.gz")
}

func (s *AgeStore) physicalKey(logicalKey string) string {
	if isPlaintextMetadataKey(logicalKey) || strings.HasSuffix(logicalKey, AgeSuffix) {
		return logicalKey
	}
	return logicalKey + AgeSuffix
}

func (s *AgeStore) List(ctx context.Context, prefix string) ([]ObjectMeta, error) {
	raw, err := s.inner.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]ObjectMeta, 0, len(raw))
	for _, obj := range raw {
		if isPlaintextMetadataKey(obj.Key) {
			out = append(out, obj)
		} else if strings.HasSuffix(obj.Key, AgeSuffix) {
			obj.Key = strings.TrimSuffix(obj.Key, AgeSuffix)
			out = append(out, obj)
		}
	}
	return out, nil
}

func (s *AgeStore) Get(ctx context.Context, logicalKey string) ([]byte, error) {
	if isPlaintextMetadataKey(logicalKey) {
		return s.inner.Get(ctx, logicalKey)
	}
	ciphertext, err := s.inner.Get(ctx, s.physicalKey(logicalKey))
	if err != nil {
		return nil, err
	}
	plaintext, err := Decrypt(ciphertext, s.keySet.Identities...)
	if err != nil {
		return nil, fmt.Errorf("decrypting %s: %w", s.physicalKey(logicalKey), err)
	}
	return plaintext, nil
}

func (s *AgeStore) Put(ctx context.Context, logicalKey string, data []byte) error {
	if isPlaintextMetadataKey(logicalKey) {
		return s.inner.Put(ctx, logicalKey, data)
	}
	ciphertext, err := Encrypt(data, s.keySet.Recipients...)
	if err != nil {
		return fmt.Errorf("encrypting %s: %w", logicalKey, err)
	}
	return s.inner.Put(ctx, s.physicalKey(logicalKey), ciphertext)
}

func (s *AgeStore) Delete(ctx context.Context, logicalKey string) error {
	return s.inner.Delete(ctx, s.physicalKey(logicalKey))
}

func (s *AgeStore) CountPlaintextDataObjects(ctx context.Context) (int, error) {
	insp, err := InspectStore(ctx, s.inner)
	if err != nil {
		return 0, err
	}
	return len(insp.PlaintextKeys), nil
}

// Encrypt encrypts plaintext into binary age v1 format for recipients.
func Encrypt(plaintext []byte, recipients ...age.Recipient) ([]byte, error) {
	if len(recipients) == 0 {
		return nil, errors.New("at least one age recipient is required")
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, recipients...)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(plaintext); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Decrypt decrypts binary age v1 ciphertext using identities.
func Decrypt(ciphertext []byte, identities ...age.Identity) ([]byte, error) {
	if len(identities) == 0 {
		return nil, errors.New("at least one age identity is required")
	}
	if !IsAgeCiphertext(ciphertext) {
		return nil, errors.New("data is not valid age ciphertext")
	}
	r, err := age.Decrypt(bytes.NewReader(ciphertext), identities...)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// IsAgeCiphertext reports whether data begins with the standard age v1 header.
func IsAgeCiphertext(data []byte) bool {
	return bytes.HasPrefix(data, []byte(AgeHeaderPrefix))
}

// StoreInspection summarizes the encryption state of a raw SyncStore.
type StoreInspection struct {
	HasFormat     bool       `json:"has_format"`
	Format        FormatMeta `json:"format"`
	PlaintextKeys []string   `json:"plaintext_keys,omitempty"`
	EncryptedKeys []string   `json:"encrypted_keys,omitempty"`
}

// InspectStore scans a raw SyncStore's format.json and v1/machines objects.
func InspectStore(ctx context.Context, raw SyncStore) (StoreInspection, error) {
	var insp StoreInspection
	meta, exists, err := ReadFormatMeta(ctx, raw)
	if err != nil {
		return insp, err
	}
	insp.HasFormat = exists
	insp.Format = meta

	objs, err := raw.List(ctx, machinesPrefix)
	if err != nil {
		return insp, fmt.Errorf("listing sync objects: %w", err)
	}
	for _, obj := range objs {
		switch {
		case strings.HasSuffix(obj.Key, ".jsonl.gz.age"):
			insp.EncryptedKeys = append(insp.EncryptedKeys, obj.Key)
		case isDataKey(obj.Key):
			insp.PlaintextKeys = append(insp.PlaintextKeys, obj.Key)
		}
	}
	return insp, nil
}

// MigrateOptions configures Migrate and Reencrypt operations.
type MigrateOptions struct {
	DryRun                    bool
	OldIdentities             []age.Identity
	AllowUnverifiedRecipients bool
}

// MigrateReport summarizes a Migrate or Reencrypt run.
type MigrateReport struct {
	DryRun             bool     `json:"dry_run"`
	PlaintextFound     int      `json:"plaintext_found"`
	EncryptedFound     int      `json:"encrypted_found"`
	ObjectsMigrated    int      `json:"objects_migrated"`
	ObjectsReencrypted int      `json:"objects_reencrypted"`
	PlaintextDeleted   int      `json:"plaintext_deleted"`
	BytesWritten       int64    `json:"bytes_written"`
	FormatUpdated      bool     `json:"format_updated"`
	Errors             []string `json:"errors,omitempty"`
}

func encryptVerifyAndPut(ctx context.Context, raw SyncStore, destKey string, plainBytes []byte, keySet *KeySet, verifySelf bool) (int64, error) {
	cipherBytes, err := Encrypt(plainBytes, keySet.Recipients...)
	if err != nil {
		return 0, fmt.Errorf("encrypt %s: %w", destKey, err)
	}
	if verifySelf {
		roundTrip, err := Decrypt(cipherBytes, keySet.Identities...)
		if err != nil || !bytes.Equal(roundTrip, plainBytes) {
			return 0, fmt.Errorf("verify %s: round-trip decryption mismatch (%v)", destKey, err)
		}
	}
	if err := raw.Put(ctx, destKey, cipherBytes); err != nil {
		return 0, fmt.Errorf("write %s: %w", destKey, err)
	}
	if verifySelf {
		written, err := raw.Get(ctx, destKey)
		if err != nil {
			return int64(len(cipherBytes)), fmt.Errorf("read-back %s: %w", destKey, err)
		}
		roundTrip, err := Decrypt(written, keySet.Identities...)
		if err != nil || !bytes.Equal(roundTrip, plainBytes) {
			return int64(len(cipherBytes)), fmt.Errorf("verify written %s: %v", destKey, err)
		}
	}
	return int64(len(cipherBytes)), nil
}

// Migrate encrypts all existing plaintext *.jsonl.gz objects into *.jsonl.gz.age,
// verifies decryption before deleting originals, and updates format.json.
func Migrate(ctx context.Context, raw SyncStore, keySet *KeySet, opts MigrateOptions) (MigrateReport, error) {
	var rep MigrateReport
	rep.DryRun = opts.DryRun
	if raw == nil || keySet == nil || len(keySet.Recipients) == 0 {
		return rep, errors.New("raw store and keySet with recipients are required")
	}
	verifySelf := keySet.CanSelfDecrypt()
	if !verifySelf && !opts.AllowUnverifiedRecipients {
		return rep, errors.New("configured local identity is not among recipients; refusing to migrate and delete plaintext without decryption verification (add your public key from `isess encryption pubkey` to recipients, or pass --allow-unverified-recipients to override)")
	}

	insp, err := InspectStore(ctx, raw)
	if err != nil {
		return rep, err
	}
	rep.PlaintextFound = len(insp.PlaintextKeys)
	rep.EncryptedFound = len(insp.EncryptedKeys)

	for _, plainKey := range insp.PlaintextKeys {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		if opts.DryRun {
			rep.ObjectsMigrated++
			continue
		}
		plainBytes, err := raw.Get(ctx, plainKey)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("read %s: %v", plainKey, err))
			continue
		}
		if IsAgeCiphertext(plainBytes) {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%s already contains age ciphertext", plainKey))
			continue
		}
		n, err := encryptVerifyAndPut(ctx, raw, plainKey+AgeSuffix, plainBytes, keySet, verifySelf)
		rep.BytesWritten += n
		if err != nil {
			rep.Errors = append(rep.Errors, err.Error())
			continue
		}
		if err := raw.Delete(ctx, plainKey); err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("delete plaintext %s: %v", plainKey, err))
			continue
		}
		rep.ObjectsMigrated++
		rep.PlaintextDeleted++
	}

	if len(rep.Errors) == 0 && (!insp.HasFormat || insp.Format.Encryption != "age") {
		if !opts.DryRun {
			if err := WriteFormatMeta(ctx, raw, FormatMeta{Version: 1, Encryption: "age"}); err != nil {
				return rep, fmt.Errorf("updating %s: %w", FormatKey, err)
			}
		}
		rep.FormatUpdated = true
	}
	if len(rep.Errors) > 0 {
		return rep, fmt.Errorf("migration completed with %d error(s); plaintext files with errors were preserved", len(rep.Errors))
	}
	return rep, nil
}

// Reencrypt decrypts all existing *.jsonl.gz.age objects and re-encrypts them to
// keySet.Recipients, then also migrates any stray plaintext *.jsonl.gz objects.
func Reencrypt(ctx context.Context, raw SyncStore, keySet *KeySet, opts MigrateOptions) (MigrateReport, error) {
	var rep MigrateReport
	rep.DryRun = opts.DryRun
	if raw == nil || keySet == nil || len(keySet.Recipients) == 0 {
		return rep, errors.New("raw store and keySet with recipients are required")
	}
	verifyNew := keySet.CanSelfDecrypt()
	if !verifyNew && !opts.AllowUnverifiedRecipients {
		return rep, errors.New("configured local identity is not among recipients; refusing to overwrite encrypted archives without decryption verification (add your public key from `isess encryption pubkey` to recipients, or pass --allow-unverified-recipients to override)")
	}

	insp, err := InspectStore(ctx, raw)
	if err != nil {
		return rep, err
	}
	rep.PlaintextFound = len(insp.PlaintextKeys)
	rep.EncryptedFound = len(insp.EncryptedKeys)

	decryptIDs := append(append([]age.Identity{}, keySet.Identities...), opts.OldIdentities...)
	if len(decryptIDs) == 0 && len(insp.EncryptedKeys) > 0 {
		return rep, errors.New("at least one identity is required to decrypt existing objects")
	}

	for _, encKey := range insp.EncryptedKeys {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		if opts.DryRun {
			rep.ObjectsReencrypted++
			continue
		}
		oldCipher, err := raw.Get(ctx, encKey)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("read %s: %v", encKey, err))
			continue
		}
		plainBytes, err := Decrypt(oldCipher, decryptIDs...)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("decrypt %s: %v", encKey, err))
			continue
		}
		n, err := encryptVerifyAndPut(ctx, raw, encKey, plainBytes, keySet, verifyNew)
		rep.BytesWritten += n
		if err != nil {
			rep.Errors = append(rep.Errors, err.Error())
			continue
		}
		rep.ObjectsReencrypted++
	}

	if len(insp.PlaintextKeys) > 0 || !insp.HasFormat || insp.Format.Encryption != "age" {
		mrep, merr := Migrate(ctx, raw, keySet, opts)
		rep.ObjectsMigrated += mrep.ObjectsMigrated
		rep.PlaintextDeleted += mrep.PlaintextDeleted
		rep.BytesWritten += mrep.BytesWritten
		rep.FormatUpdated = rep.FormatUpdated || mrep.FormatUpdated
		rep.Errors = append(rep.Errors, mrep.Errors...)
		if merr != nil && len(rep.Errors) == 0 {
			return rep, merr
		}
	}
	if len(rep.Errors) > 0 {
		return rep, fmt.Errorf("re-encryption completed with %d error(s)", len(rep.Errors))
	}
	return rep, nil
}

// GenerateIdentityFile creates a new X25519 age key file at path with 0600 permissions.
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
	return WriteRawIdentityFile(path, []byte(FormatX25519IdentityFile(id, time.Now().UTC())), force)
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
	out := append(bytes.TrimRight(data, "\r\n"), '\n')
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
	} else {
		recs, err = DeriveRecipients(ids)
		derived = true
	}
	if err != nil {
		return nil, err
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
func LoadIdentities(ctx context.Context, cfg config.EncryptionConfig) ([]age.Identity, string, string, error) {
	raw, source, permWarn, err := loadRawIdentityInternal(ctx, cfg)
	if err != nil {
		return nil, source, permWarn, err
	}
	ids, err := ParseIdentitiesBytes(raw, source)
	return ids, source, permWarn, err
}

// LoadRawIdentity reads and validates the raw identity material.
func LoadRawIdentity(ctx context.Context, cfg config.EncryptionConfig) ([]byte, string, error) {
	raw, source, _, err := loadRawIdentityInternal(ctx, cfg)
	if err != nil {
		return nil, source, err
	}
	if _, err := ParseIdentitiesBytes(raw, source); err != nil {
		return nil, source, err
	}
	return append(bytes.TrimRight(raw, "\r\n"), '\n'), source, nil
}

func loadRawIdentityInternal(ctx context.Context, cfg config.EncryptionConfig) ([]byte, string, string, error) {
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
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, identityCommandTimeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errMsg := strings.TrimSpace(stderr.String()); errMsg != "" {
			return nil, fmt.Errorf("running identity_command %q: %w (%s)", argv[0], err, errMsg)
		}
		return nil, fmt.Errorf("running identity_command %q: %w", argv[0], err)
	}
	return stdout.Bytes(), nil
}

// ParseIdentitiesBytes parses an SSH private key or standard age identity file.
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
		if r == nil {
			return
		}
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
		add(r)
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
func ParseRecipientsReader(r io.Reader) ([]age.Recipient, error) {
	var out []age.Recipient
	sc := bufio.NewScanner(r)
	for lineNo := 1; sc.Scan(); lineNo++ {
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
	return out, sc.Err()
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
