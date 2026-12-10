package agecrypt_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/internal/model"
	"github.com/danhper/indexed-sessions/internal/store"
	isync "github.com/danhper/indexed-sessions/internal/sync"
	"github.com/danhper/indexed-sessions/internal/sync/agecrypt"
	"github.com/danhper/indexed-sessions/internal/sync/folder"
	"golang.org/x/crypto/ssh"
)

func makeBundle(id, agent, nativeID, machineID, title, text string, updatedAt int64) *model.SessionBundle {
	b := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: id,
		Session: &model.Session{
			ID:            id,
			Agent:         agent,
			NativeID:      nativeID,
			MachineID:     machineID,
			MachineName:   machineID,
			Title:         title,
			WorkspacePath: "/repo",
			RepoName:      "org/repo",
			StartedAt:     updatedAt - 1000,
			UpdatedAt:     updatedAt,
			MessageCount:  1,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: text, Timestamp: updatedAt},
		},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	return b
}

func TestGenerateAndLoadX25519Identity(t *testing.T) {
	ctx := context.Background()
	keyPath := filepath.Join(t.TempDir(), "sub", "age.key")

	id, err := agecrypt.GenerateIdentityFile(keyPath, false)
	if err != nil {
		t.Fatalf("GenerateIdentityFile: %v", err)
	}
	// Refuses overwrite without force.
	if _, err := agecrypt.GenerateIdentityFile(keyPath, false); err == nil {
		t.Fatalf("expected error overwriting existing key without force")
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(keyPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("expected key file permissions 0600, got %04o", info.Mode().Perm())
		}
	}

	ks, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{
		Method:       "age",
		IdentityFile: keyPath,
	})
	if err != nil {
		t.Fatalf("LoadKeySet: %v", err)
	}
	if !ks.DerivedRecipients || !ks.CanSelfDecrypt() {
		t.Fatalf("expected derived recipients and self-decryptability, got %+v", ks)
	}
	if got := ks.RecipientStrings(); len(got) != 1 || got[0] != id.Recipient().String() {
		t.Fatalf("unexpected derived recipients: %v (want %s)", got, id.Recipient().String())
	}

	plain := []byte("sensitive agent transcript data")
	ct, err := agecrypt.Encrypt(plain, ks.Recipients...)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if !agecrypt.IsAgeCiphertext(ct) || bytes.Contains(ct, plain) {
		t.Fatalf("ciphertext did not look like age output")
	}
	got, err := agecrypt.Decrypt(ct, ks.Identities...)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("Decrypt round-trip failed: got=%q err=%v", got, err)
	}

	// Wrong key fails cleanly.
	other, _ := age.GenerateX25519Identity()
	if _, err := agecrypt.Decrypt(ct, other); err == nil {
		t.Fatalf("expected decryption with wrong key to fail")
	}
}

func TestSSHKeysEd25519RSAAndPassphraseError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Unencrypted Ed25519 SSH key.
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edBlock, err := ssh.MarshalPrivateKey(edPriv, "test-ed25519")
	if err != nil {
		t.Fatal(err)
	}
	edPath := filepath.Join(tmp, "id_ed25519")
	if err := os.WriteFile(edPath, pem.EncodeToMemory(edBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	ksEd, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{
		Method:       "age",
		IdentityFile: edPath,
	})
	if err != nil {
		t.Fatalf("LoadKeySet(ed25519): %v", err)
	}
	if !ksEd.CanSelfDecrypt() || len(ksEd.Recipients) != 1 || !strings.HasPrefix(ksEd.RecipientStrings()[0], "ssh-ed25519 ") {
		t.Fatalf("unexpected ed25519 keyset: recipients=%v", ksEd.RecipientStrings())
	}
	ct, err := agecrypt.Encrypt([]byte("hello ed25519"), ksEd.Recipients...)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := agecrypt.Decrypt(ct, ksEd.Identities...)
	if err != nil || string(pt) != "hello ed25519" {
		t.Fatalf("ed25519 decrypt mismatch: %q err=%v", pt, err)
	}

	// 2. Unencrypted RSA SSH key.
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaBlock, err := ssh.MarshalPrivateKey(rsaPriv, "test-rsa")
	if err != nil {
		t.Fatal(err)
	}
	rsaPath := filepath.Join(tmp, "id_rsa")
	if err := os.WriteFile(rsaPath, pem.EncodeToMemory(rsaBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	ksRSA, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{
		Method:       "age",
		IdentityFile: rsaPath,
	})
	if err != nil {
		t.Fatalf("LoadKeySet(rsa): %v", err)
	}
	if !ksRSA.CanSelfDecrypt() || !strings.HasPrefix(ksRSA.RecipientStrings()[0], "ssh-rsa ") {
		t.Fatalf("unexpected rsa keyset: recipients=%v", ksRSA.RecipientStrings())
	}
	ctRSA, err := agecrypt.Encrypt([]byte("hello rsa"), ksRSA.Recipients...)
	if err != nil {
		t.Fatal(err)
	}
	ptRSA, err := agecrypt.Decrypt(ctRSA, ksRSA.Identities...)
	if err != nil || string(ptRSA) != "hello rsa" {
		t.Fatalf("rsa decrypt mismatch: %q err=%v", ptRSA, err)
	}

	// 3. Passphrase-protected SSH key returns actionable error.
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(edPriv, "protected", []byte("secret-passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	encPath := filepath.Join(tmp, "id_ed25519_enc")
	if err := os.WriteFile(encPath, pem.EncodeToMemory(encBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = agecrypt.LoadKeySet(ctx, config.EncryptionConfig{
		Method:       "age",
		IdentityFile: encPath,
	})
	if err == nil || !strings.Contains(err.Error(), "passphrase") || !strings.Contains(err.Error(), "identity_command") {
		t.Fatalf("expected actionable passphrase error, got: %v", err)
	}
}

func TestMultiRecipientAndIdentityCommandAndEnv(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	id1, _ := age.GenerateX25519Identity()
	id2, _ := age.GenerateX25519Identity()

	recFile := filepath.Join(tmp, "recipients.txt")
	if err := os.WriteFile(recFile, []byte("# comment\n"+id2.Recipient().String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Test identity_command (simulates macOS security / Linux secret-tool).
	script := filepath.Join(tmp, "get-key.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' '"+id1.String()+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	ks, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{
		Method:          "age",
		IdentityCommand: []string{script},
		Recipients:      []string{id1.Recipient().String()},
		RecipientsFile:  recFile,
	})
	if err != nil {
		t.Fatalf("LoadKeySet with identity_command: %v", err)
	}
	if len(ks.Recipients) != 2 {
		t.Fatalf("expected 2 recipients (inline + file), got %d", len(ks.Recipients))
	}

	ct, err := agecrypt.Encrypt([]byte("multi-recipient payload"), ks.Recipients...)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []age.Identity{id1, id2} {
		pt, err := agecrypt.Decrypt(ct, id)
		if err != nil || string(pt) != "multi-recipient payload" {
			t.Fatalf("recipient %d failed decrypt: %q err=%v", i, pt, err)
		}
	}

	// Test ISESS_AGE_IDENTITY env override.
	t.Setenv(agecrypt.EnvIdentity, id2.String())
	ksEnv, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{Method: "age"})
	if err != nil {
		t.Fatalf("LoadKeySet via env: %v", err)
	}
	if got := ksEnv.RecipientStrings(); len(got) != 1 || got[0] != id2.Recipient().String() {
		t.Fatalf("unexpected env keyset recipients: %v", got)
	}
}

func TestEncryptedMultiMachineSyncCompactionAndFailClosed(t *testing.T) {
	ctx := context.Background()
	sharedDir := filepath.Join(t.TempDir(), "sync-folder")
	rawRemote, err := folder.New(sharedDir)
	if err != nil {
		t.Fatal(err)
	}

	keyPath := filepath.Join(t.TempDir(), "age.key")
	if _, err := agecrypt.GenerateIdentityFile(keyPath, false); err != nil {
		t.Fatal(err)
	}
	ks, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{Method: "age", IdentityFile: keyPath})
	if err != nil {
		t.Fatal(err)
	}
	encRemote, err := agecrypt.NewStore(rawRemote, ks)
	if err != nil {
		t.Fatal(err)
	}

	storeA, err := store.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storeA.Close()
	storeB, err := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storeB.Close()

	engA, err := isync.NewEngine(storeA, encRemote, isync.EngineConfig{
		MachineID: "mach-a", CompactThreshold: 2, Encryption: "age",
	})
	if err != nil {
		t.Fatal(err)
	}
	engB, err := isync.NewEngine(storeB, encRemote, isync.EngineConfig{
		MachineID: "mach-b", CompactThreshold: 10, Encryption: "age",
	})
	if err != nil {
		t.Fatal(err)
	}

	t1 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC).UnixMilli()
	bA1 := makeBundle("claude_code:a1", "claude_code", "a1", "mach-a", "Secret Alpha", "top-secret-alpha-v1", t1)
	if _, err := storeA.UpsertSession(ctx, bA1, true, false); err != nil {
		t.Fatal(err)
	}
	bB1 := makeBundle("codex:b1", "codex", "b1", "mach-b", "Secret Beta", "top-secret-beta-v1", t1+2000)
	if _, err := storeB.UpsertSession(ctx, bB1, true, false); err != nil {
		t.Fatal(err)
	}

	if rep, err := engA.Push(ctx); err != nil || rep.SessionsPushed != 1 {
		t.Fatalf("A push 1: rep=%+v err=%v", rep, err)
	}
	if rep, err := engB.Push(ctx); err != nil || rep.SessionsPushed != 1 {
		t.Fatalf("B push 1: rep=%+v err=%v", rep, err)
	}

	// Second push on A triggers compaction.
	bA1v2 := makeBundle("claude_code:a1", "claude_code", "a1", "mach-a", "Secret Alpha v2", "top-secret-alpha-v2", t1+5000)
	if _, err := storeA.UpsertSession(ctx, bA1v2, true, false); err != nil {
		t.Fatal(err)
	}
	repA2, err := engA.Push(ctx)
	if err != nil || !repA2.Compacted {
		t.Fatalf("A push 2 (compact): rep=%+v err=%v", repA2, err)
	}

	// Verify raw store files: format.json is unencrypted with encryption=age, and all data files are .jsonl.gz.age.
	insp, err := agecrypt.InspectStore(ctx, rawRemote)
	if err != nil {
		t.Fatal(err)
	}
	if !insp.HasFormat || insp.Format.Encryption != "age" {
		t.Fatalf("expected format.json encryption=age, got %+v", insp)
	}
	if len(insp.PlaintextKeys) != 0 || len(insp.EncryptedKeys) != 2 {
		t.Fatalf("expected 0 plaintext and 2 encrypted objects, got plain=%v enc=%v", insp.PlaintextKeys, insp.EncryptedKeys)
	}
	for _, k := range insp.EncryptedKeys {
		rawBytes, err := rawRemote.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		if !agecrypt.IsAgeCiphertext(rawBytes) {
			t.Fatalf("object %s is not valid age ciphertext", k)
		}
		if bytes.Contains(rawBytes, []byte("top-secret")) {
			t.Fatalf("object %s leaked plaintext!", k)
		}
	}

	// B pulls A's encrypted compacted archive; A pulls B's encrypted delta.
	if rep, err := engB.Pull(ctx); err != nil || rep.SessionsUpdated != 1 || len(rep.Errors) != 0 {
		t.Fatalf("B pull: rep=%+v err=%v", rep, err)
	}
	if rep, err := engA.Pull(ctx); err != nil || rep.SessionsUpdated != 1 || len(rep.Errors) != 0 {
		t.Fatalf("A pull: rep=%+v err=%v", rep, err)
	}
	hits, err := storeB.Search(ctx, store.SearchQuery{Query: "top-secret-alpha-v2"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("B search A's encrypted session: hits=%+v err=%v", hits, err)
	}

	// Unconfigured peer D (encryption disabled) MUST fail closed on both Pull and Push!
	storeD, err := store.Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storeD.Close()
	bD1 := makeBundle("codex:d1", "codex", "d1", "mach-d", "Unencrypted D", "should-never-leak", t1+9000)
	if _, err := storeD.UpsertSession(ctx, bD1, true, false); err != nil {
		t.Fatal(err)
	}
	engDPlain, err := isync.NewEngine(storeD, rawRemote, isync.EngineConfig{MachineID: "mach-d"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engDPlain.Pull(ctx); err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("expected unconfigured peer Pull to fail closed, got: %v", err)
	}
	if _, err := engDPlain.Push(ctx); err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("expected unconfigured peer Push to fail closed, got: %v", err)
	}

	// Verify no plaintext object was written by D.
	insp2, _ := agecrypt.InspectStore(ctx, rawRemote)
	if len(insp2.PlaintextKeys) != 0 {
		t.Fatalf("unconfigured peer leaked plaintext files: %v", insp2.PlaintextKeys)
	}
}

func TestMigratePlaintextToEncryptedAndReencryptRotation(t *testing.T) {
	ctx := context.Background()
	sharedDir := filepath.Join(t.TempDir(), "sync-folder")
	rawRemote, err := folder.New(sharedDir)
	if err != nil {
		t.Fatal(err)
	}

	storeA, _ := store.Open(filepath.Join(t.TempDir(), "a.db"))
	defer storeA.Close()
	storeB, _ := store.Open(filepath.Join(t.TempDir(), "b.db"))
	defer storeB.Close()

	// Phase 1: Unencrypted sync between A and B.
	engAPlain, _ := isync.NewEngine(storeA, rawRemote, isync.EngineConfig{MachineID: "mach-a"})
	engBPlain, _ := isync.NewEngine(storeB, rawRemote, isync.EngineConfig{MachineID: "mach-b"})

	t1 := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC).UnixMilli()
	_, _ = storeA.UpsertSession(ctx, makeBundle("claude_code:a1", "claude_code", "a1", "mach-a", "Legacy A", "legacy-alpha-token", t1), true, false)
	_, _ = storeB.UpsertSession(ctx, makeBundle("codex:b1", "codex", "b1", "mach-b", "Legacy B", "legacy-beta-token", t1+1000), true, false)

	if _, err := engAPlain.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := engBPlain.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := engBPlain.Pull(ctx); err != nil {
		t.Fatal(err)
	}

	// Generate key 1 and verify encrypted Engine refuses to sync before migration.
	key1Path := filepath.Join(t.TempDir(), "age1.key")
	if _, err := agecrypt.GenerateIdentityFile(key1Path, false); err != nil {
		t.Fatal(err)
	}
	ks1, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{Method: "age", IdentityFile: key1Path})
	if err != nil {
		t.Fatal(err)
	}
	encRemote1, err := agecrypt.NewStore(rawRemote, ks1)
	if err != nil {
		t.Fatal(err)
	}
	engAEnc1, _ := isync.NewEngine(storeA, encRemote1, isync.EngineConfig{MachineID: "mach-a", Encryption: "age"})
	if _, err := engAEnc1.Pull(ctx); err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Fatalf("expected encrypted engine to ask for migrate before migration, got: %v", err)
	}

	// Dry-run migrate should not touch anything.
	dryRep, err := agecrypt.Migrate(ctx, rawRemote, ks1, agecrypt.MigrateOptions{DryRun: true})
	if err != nil || dryRep.PlaintextFound != 2 || dryRep.ObjectsMigrated != 2 || !dryRep.FormatUpdated {
		t.Fatalf("unexpected dry-run migrate report: rep=%+v err=%v", dryRep, err)
	}
	inspBefore, _ := agecrypt.InspectStore(ctx, rawRemote)
	if len(inspBefore.PlaintextKeys) != 2 || len(inspBefore.EncryptedKeys) != 0 {
		t.Fatalf("dry-run modified store: %+v", inspBefore)
	}

	// Real migrate encrypts ALL machines' plaintext files in one go and removes plaintext.
	migRep, err := agecrypt.Migrate(ctx, rawRemote, ks1, agecrypt.MigrateOptions{})
	if err != nil {
		t.Fatalf("Migrate: %v (rep=%+v)", err, migRep)
	}
	if migRep.ObjectsMigrated != 2 || migRep.PlaintextDeleted != 2 || !migRep.FormatUpdated {
		t.Fatalf("unexpected migrate report: %+v", migRep)
	}
	inspAfter, _ := agecrypt.InspectStore(ctx, rawRemote)
	if len(inspAfter.PlaintextKeys) != 0 || len(inspAfter.EncryptedKeys) != 2 || inspAfter.Format.Encryption != "age" {
		t.Fatalf("unexpected post-migrate inspection: %+v", inspAfter)
	}

	// Already-synced Machine B upgrades to key 1 -> re-pull is an idempotent no-op!
	engBEnc1, _ := isync.NewEngine(storeB, encRemote1, isync.EngineConfig{MachineID: "mach-b", Encryption: "age"})
	if rep, err := engBEnc1.Pull(ctx); err != nil || rep.ObjectsRead != 0 {
		t.Fatalf("expected idempotent 0-read pull on already-synced peer B, got rep=%+v err=%v", rep, err)
	}

	// Brand-new cold-boot Machine C pulls both migrated sessions cleanly.
	storeC, _ := store.Open(filepath.Join(t.TempDir(), "c.db"))
	defer storeC.Close()
	engCEnc1, _ := isync.NewEngine(storeC, encRemote1, isync.EngineConfig{MachineID: "mach-c", Encryption: "age"})
	if rep, err := engCEnc1.Pull(ctx); err != nil || rep.SessionsUpdated != 2 {
		t.Fatalf("cold-boot C pull after migrate: rep=%+v err=%v", rep, err)
	}

	// Phase 2: Key rotation (re-encrypt from key1 to key2).
	key2Path := filepath.Join(t.TempDir(), "age2.key")
	if _, err := agecrypt.GenerateIdentityFile(key2Path, false); err != nil {
		t.Fatal(err)
	}
	ks2, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{Method: "age", IdentityFile: key2Path})
	if err != nil {
		t.Fatal(err)
	}
	rotRep, err := agecrypt.Reencrypt(ctx, rawRemote, ks2, agecrypt.MigrateOptions{
		OldIdentities: ks1.Identities,
	})
	if err != nil || rotRep.ObjectsReencrypted != 2 {
		t.Fatalf("Reencrypt: rep=%+v err=%v", rotRep, err)
	}

	// Key 1 can no longer decrypt rotated files.
	for _, k := range inspAfter.EncryptedKeys {
		ct, err := rawRemote.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := agecrypt.Decrypt(ct, ks1.Identities...); err == nil {
			t.Fatalf("old key 1 should NOT decrypt rotated object %s", k)
		}
		if _, err := agecrypt.Decrypt(ct, ks2.Identities...); err != nil {
			t.Fatalf("new key 2 failed to decrypt rotated object %s: %v", k, err)
		}
	}

	// Cold-boot Machine D with key 2 pulls both rotated sessions cleanly.
	storeD, _ := store.Open(filepath.Join(t.TempDir(), "d.db"))
	defer storeD.Close()
	encRemote2, _ := agecrypt.NewStore(rawRemote, ks2)
	engDEnc2, _ := isync.NewEngine(storeD, encRemote2, isync.EngineConfig{MachineID: "mach-d", Encryption: "age"})
	if rep, err := engDEnc2.Pull(ctx); err != nil || rep.SessionsUpdated != 2 {
		t.Fatalf("cold-boot D pull after rotation: rep=%+v err=%v", rep, err)
	}
}

func TestMigrateAndReencryptRefuseNonSelfDecryptableRecipients(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sharedDir := filepath.Join(tmp, "sync-folder")
	rawRemote, err := folder.New(sharedDir)
	if err != nil {
		t.Fatal(err)
	}

	// Push one plaintext session archive.
	st, err := store.Open(filepath.Join(tmp, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t1 := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC).UnixMilli()
	if _, err := st.UpsertSession(ctx, makeBundle("claude_code:s1", "claude_code", "s1", "mach-a", "Important History", "precious-content", t1), true, false); err != nil {
		t.Fatal(err)
	}
	engPlain, err := isync.NewEngine(st, rawRemote, isync.EngineConfig{MachineID: "mach-a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engPlain.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Configure a local key, plus a DIFFERENT recipient key that the local key cannot decrypt.
	localKeyPath := filepath.Join(tmp, "local.key")
	if _, err := agecrypt.GenerateIdentityFile(localKeyPath, false); err != nil {
		t.Fatal(err)
	}
	otherID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}

	ksWrong, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{
		Method:       "age",
		IdentityFile: localKeyPath,
		Recipients:   []string{otherID.Recipient().String()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ksWrong.CanSelfDecrypt() {
		t.Fatalf("expected CanSelfDecrypt() == false when local key is omitted from recipients")
	}

	// 1. Migrate MUST refuse by default (both real run and dry-run) and leave plaintext untouched.
	for _, dryRun := range []bool{true, false} {
		if _, err := agecrypt.Migrate(ctx, rawRemote, ksWrong, agecrypt.MigrateOptions{DryRun: dryRun}); err == nil || !strings.Contains(err.Error(), "not among recipients") {
			t.Fatalf("Migrate(dryRun=%v) should refuse non-self-decryptable recipients, got: %v", dryRun, err)
		}
	}
	inspAfterRefusedMigrate, err := agecrypt.InspectStore(ctx, rawRemote)
	if err != nil {
		t.Fatal(err)
	}
	if len(inspAfterRefusedMigrate.PlaintextKeys) != 1 || len(inspAfterRefusedMigrate.EncryptedKeys) != 0 {
		t.Fatalf("refused Migrate modified remote store: %+v", inspAfterRefusedMigrate)
	}
	if inspAfterRefusedMigrate.Format.Encryption != "" {
		t.Fatalf("refused Migrate updated format.json: %+v", inspAfterRefusedMigrate.Format)
	}

	// 2. Migrate properly with the local key (self-decryptable).
	ksLocal, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{
		Method:       "age",
		IdentityFile: localKeyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agecrypt.Migrate(ctx, rawRemote, ksLocal, agecrypt.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate with valid self-decryptable key failed: %v", err)
	}
	inspEncrypted, err := agecrypt.InspectStore(ctx, rawRemote)
	if err != nil || len(inspEncrypted.EncryptedKeys) != 1 {
		t.Fatalf("expected 1 encrypted object after migrate, got insp=%+v err=%v", inspEncrypted, err)
	}
	encKey := inspEncrypted.EncryptedKeys[0]
	origCipher, err := rawRemote.Get(ctx, encKey)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Reencrypt MUST refuse by default (both real run and dry-run) and leave existing ciphertext untouched.
	for _, dryRun := range []bool{true, false} {
		if _, err := agecrypt.Reencrypt(ctx, rawRemote, ksWrong, agecrypt.MigrateOptions{DryRun: dryRun}); err == nil || !strings.Contains(err.Error(), "not among recipients") {
			t.Fatalf("Reencrypt(dryRun=%v) should refuse non-self-decryptable recipients, got: %v", dryRun, err)
		}
	}
	afterRefusedCipher, err := rawRemote.Get(ctx, encKey)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origCipher, afterRefusedCipher) {
		t.Fatalf("refused Reencrypt overwrote encrypted archive")
	}
	if _, err := agecrypt.Decrypt(afterRefusedCipher, ksLocal.Identities...); err != nil {
		t.Fatalf("local key should still decrypt original archive: %v", err)
	}

	// 4. Explicit AllowUnverifiedRecipients override allows Reencrypt to proceed when intentionally requested.
	rotRep, err := agecrypt.Reencrypt(ctx, rawRemote, ksWrong, agecrypt.MigrateOptions{
		AllowUnverifiedRecipients: true,
	})
	if err != nil || rotRep.ObjectsReencrypted != 1 {
		t.Fatalf("Reencrypt with AllowUnverifiedRecipients failed: rep=%+v err=%v", rotRep, err)
	}
	newCipher, err := rawRemote.Get(ctx, encKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agecrypt.Decrypt(newCipher, otherID); err != nil {
		t.Fatalf("other recipient should decrypt after explicit AllowUnverifiedRecipients reencrypt: %v", err)
	}
	if _, err := agecrypt.Decrypt(newCipher, ksLocal.Identities...); err == nil {
		t.Fatalf("local key should no longer decrypt after reencrypting exclusively to otherID")
	}
}

func TestCanSelfDecryptWithCommentedSSHRecipient(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "commented-test")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(tmp, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	commentedRecipient := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " alice@laptop"

	ks, err := agecrypt.LoadKeySet(ctx, config.EncryptionConfig{
		Method:       "age",
		IdentityFile: keyPath,
		Recipients:   []string{commentedRecipient},
	})
	if err != nil {
		t.Fatalf("LoadKeySet: %v", err)
	}
	if !ks.CanSelfDecrypt() {
		t.Fatalf("expected CanSelfDecrypt() == true for matching SSH recipient with trailing comment")
	}
}
