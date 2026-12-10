package agecrypt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"filippo.io/age"
	isync "github.com/danhper/indexed-sessions/internal/sync"
)

// Store is a sync.SyncStore middleware that transparently encrypts and decrypts
// session data objects (*.jsonl.gz <-> *.jsonl.gz.age) using age, while keeping
// format.json unencrypted for store-level metadata validation.
type Store struct {
	inner  isync.SyncStore
	keySet *KeySet
}

// NewStore wraps inner with age encryption using keySet.
func NewStore(inner isync.SyncStore, keySet *KeySet) (*Store, error) {
	if inner == nil {
		return nil, errors.New("inner sync store is required")
	}
	if keySet == nil || len(keySet.Identities) == 0 || len(keySet.Recipients) == 0 {
		return nil, errors.New("valid age keySet with identities and recipients is required")
	}
	return &Store{inner: inner, keySet: keySet}, nil
}

// Inner returns the underlying raw SyncStore.
func (s *Store) Inner() isync.SyncStore { return s.inner }

// KeySet returns the KeySet configured on this Store.
func (s *Store) KeySet() *KeySet { return s.keySet }

func isPlaintextMetadataKey(key string) bool {
	return strings.TrimPrefix(strings.TrimSpace(key), "/") == isync.FormatKey
}

func isDataKey(key string) bool {
	return strings.HasSuffix(key, ".jsonl.gz")
}

func (s *Store) physicalKey(logicalKey string) string {
	if isPlaintextMetadataKey(logicalKey) || strings.HasSuffix(logicalKey, AgeSuffix) {
		return logicalKey
	}
	return logicalKey + AgeSuffix
}

// List lists encrypted objects under prefix, stripping the .age suffix to return
// logical keys (e.g. v1/machines/<id>/deltas/<file>.jsonl.gz). Unencrypted
// legacy .jsonl.gz files are intentionally excluded so they are never treated
// as ciphertext; use InspectStore / Migrate to detect and encrypt them.
func (s *Store) List(ctx context.Context, prefix string) ([]isync.ObjectMeta, error) {
	raw, err := s.inner.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]isync.ObjectMeta, 0, len(raw))
	for _, obj := range raw {
		if isPlaintextMetadataKey(obj.Key) {
			out = append(out, obj)
			continue
		}
		if strings.HasSuffix(obj.Key, AgeSuffix) {
			obj.Key = strings.TrimSuffix(obj.Key, AgeSuffix)
			out = append(out, obj)
		}
	}
	return out, nil
}

// Get reads and decrypts logicalKey (passing format.json through unencrypted).
func (s *Store) Get(ctx context.Context, logicalKey string) ([]byte, error) {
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

// Put encrypts data and writes it to logicalKey+".age" (passing format.json through unencrypted).
func (s *Store) Put(ctx context.Context, logicalKey string, data []byte) error {
	if isPlaintextMetadataKey(logicalKey) {
		return s.inner.Put(ctx, logicalKey, data)
	}
	ciphertext, err := Encrypt(data, s.keySet.Recipients...)
	if err != nil {
		return fmt.Errorf("encrypting %s: %w", logicalKey, err)
	}
	return s.inner.Put(ctx, s.physicalKey(logicalKey), ciphertext)
}

// Delete removes logicalKey+".age" (or format.json directly).
func (s *Store) Delete(ctx context.Context, logicalKey string) error {
	return s.inner.Delete(ctx, s.physicalKey(logicalKey))
}

// CountPlaintextDataObjects reports how many unencrypted *.jsonl.gz data objects
// currently exist in the underlying raw store under v1/machines.
func (s *Store) CountPlaintextDataObjects(ctx context.Context) (int, error) {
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
	HasFormat     bool             `json:"has_format"`
	Format        isync.FormatMeta `json:"format"`
	PlaintextKeys []string         `json:"plaintext_keys,omitempty"`
	EncryptedKeys []string         `json:"encrypted_keys,omitempty"`
}

// InspectStore scans a raw SyncStore's format.json and v1/machines objects.
func InspectStore(ctx context.Context, raw isync.SyncStore) (StoreInspection, error) {
	var insp StoreInspection
	meta, exists, err := isync.ReadFormatMeta(ctx, raw)
	if err != nil {
		return insp, err
	}
	insp.HasFormat = exists
	insp.Format = meta

	objs, err := raw.List(ctx, "v1/machines")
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
	OldIdentities             []age.Identity // optional extra identities for decrypting existing ciphertext during rotation
	AllowUnverifiedRecipients bool           // allow migrating/re-encrypting even when the local identity is not in Recipients (skips decryption verification)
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

// Migrate encrypts all existing plaintext *.jsonl.gz objects across all machines
// in raw into *.jsonl.gz.age, verifies decryption before deleting plaintext
// originals, and updates format.json to {"version":1,"encryption":"age"}.
// Unless opts.AllowUnverifiedRecipients is set, Migrate refuses to proceed if
// the local identity in keySet cannot decrypt ciphertext for keySet.Recipients.
func Migrate(ctx context.Context, raw isync.SyncStore, keySet *KeySet, opts MigrateOptions) (MigrateReport, error) {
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
		if errors.Is(err, isync.ErrNotFound) {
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

		cipherBytes, err := Encrypt(plainBytes, keySet.Recipients...)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("encrypt %s: %v", plainKey, err))
			continue
		}
		if verifySelf {
			roundTrip, err := Decrypt(cipherBytes, keySet.Identities...)
			if err != nil || !bytes.Equal(roundTrip, plainBytes) {
				rep.Errors = append(rep.Errors, fmt.Sprintf("verify %s: round-trip decryption mismatch (%v)", plainKey, err))
				continue
			}
		}

		encKey := plainKey + AgeSuffix
		if err := raw.Put(ctx, encKey, cipherBytes); err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("write %s: %v", encKey, err))
			continue
		}
		rep.BytesWritten += int64(len(cipherBytes))

		// Verify the written file can be read back cleanly before deleting plaintext.
		if verifySelf {
			written, err := raw.Get(ctx, encKey)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("read-back %s: %v", encKey, err))
				continue
			}
			roundTrip, err := Decrypt(written, keySet.Identities...)
			if err != nil || !bytes.Equal(roundTrip, plainBytes) {
				rep.Errors = append(rep.Errors, fmt.Sprintf("verify written %s: %v", encKey, err))
				continue
			}
		}

		if err := raw.Delete(ctx, plainKey); err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("delete plaintext %s: %v", plainKey, err))
			continue
		}
		rep.ObjectsMigrated++
		rep.PlaintextDeleted++
	}

	if len(rep.Errors) == 0 && (!insp.HasFormat || insp.Format.Encryption != "age") {
		if opts.DryRun {
			rep.FormatUpdated = true
		} else {
			if err := isync.WriteFormatMeta(ctx, raw, isync.FormatMeta{
				Version:    1,
				Encryption: "age",
			}); err != nil {
				return rep, fmt.Errorf("updating %s: %w", isync.FormatKey, err)
			}
			rep.FormatUpdated = true
		}
	}

	if len(rep.Errors) > 0 {
		return rep, fmt.Errorf("migration completed with %d error(s); plaintext files with errors were preserved", len(rep.Errors))
	}
	return rep, nil
}

// Reencrypt decrypts all existing *.jsonl.gz.age objects (using keySet.Identities
// plus any opts.OldIdentities) and re-encrypts them to keySet.Recipients, then
// also migrates any stray plaintext *.jsonl.gz objects and ensures format.json
// declares encryption = "age".
// Unless opts.AllowUnverifiedRecipients is set, Reencrypt refuses to proceed if
// the local identity in keySet cannot decrypt ciphertext for keySet.Recipients.
func Reencrypt(ctx context.Context, raw isync.SyncStore, keySet *KeySet, opts MigrateOptions) (MigrateReport, error) {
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

	decryptIDs := make([]age.Identity, 0, len(keySet.Identities)+len(opts.OldIdentities))
	decryptIDs = append(decryptIDs, keySet.Identities...)
	decryptIDs = append(decryptIDs, opts.OldIdentities...)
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
		if errors.Is(err, isync.ErrNotFound) {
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

		newCipher, err := Encrypt(plainBytes, keySet.Recipients...)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("encrypt %s: %v", encKey, err))
			continue
		}
		if verifyNew {
			roundTrip, err := Decrypt(newCipher, keySet.Identities...)
			if err != nil || !bytes.Equal(roundTrip, plainBytes) {
				rep.Errors = append(rep.Errors, fmt.Sprintf("verify %s: round-trip decryption failed (%v)", encKey, err))
				continue
			}
		}

		if err := raw.Put(ctx, encKey, newCipher); err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("write %s: %v", encKey, err))
			continue
		}
		rep.BytesWritten += int64(len(newCipher))

		if verifyNew {
			written, err := raw.Get(ctx, encKey)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("read-back %s: %v", encKey, err))
				continue
			}
			roundTrip, err := Decrypt(written, keySet.Identities...)
			if err != nil || !bytes.Equal(roundTrip, plainBytes) {
				rep.Errors = append(rep.Errors, fmt.Sprintf("verify written %s: %v", encKey, err))
				continue
			}
		}
		rep.ObjectsReencrypted++
	}

	// Also encrypt any stray plaintext files if present.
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
