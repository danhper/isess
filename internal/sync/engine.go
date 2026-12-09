package sync

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/danhper/indexed-sessions/internal/model"
	"github.com/danhper/indexed-sessions/internal/store"
)

const (
	machinesPrefix = "v1/machines"
)

type plaintextCounter interface {
	CountPlaintextDataObjects(ctx context.Context) (int, error)
}

// Engine coordinates immutable-delta push, pull, and periodic compaction
// between a local SQLite Store and a pluggable SyncStore.
type Engine struct {
	local            *store.Store
	remote           SyncStore
	machineID        string
	indexThinking    bool
	compactThreshold int
	encryption       string
}

// EngineConfig configures an Engine.
type EngineConfig struct {
	MachineID        string
	IndexThinking    bool
	CompactThreshold int    // default 25
	Encryption       string // "" (none) or "age"
}

// NewEngine creates a sync Engine.
func NewEngine(local *store.Store, remote SyncStore, cfg EngineConfig) (*Engine, error) {
	if local == nil || remote == nil {
		return nil, errors.New("local and remote stores are required")
	}
	if strings.TrimSpace(cfg.MachineID) == "" {
		return nil, errors.New("machine_id is required")
	}
	threshold := cfg.CompactThreshold
	if threshold <= 0 {
		threshold = 25
	}
	return &Engine{
		local:            local,
		remote:           remote,
		machineID:        cfg.MachineID,
		indexThinking:    cfg.IndexThinking,
		compactThreshold: threshold,
		encryption:       strings.ToLower(strings.TrimSpace(cfg.Encryption)),
	}, nil
}

// PushReport summarizes one push pass.
type PushReport struct {
	SessionsPushed int    `json:"sessions_pushed"`
	DeltaKey       string `json:"delta_key,omitempty"`
	BytesWritten   int    `json:"bytes_written"`
	Compacted      bool   `json:"compacted"`
}

// PullReport summarizes one pull pass.
type PullReport struct {
	ObjectsRead     int      `json:"objects_read"`
	SessionsUpdated int      `json:"sessions_updated"`
	SessionsDeleted int      `json:"sessions_deleted"`
	Errors          []string `json:"errors,omitempty"`
}

// SyncReport summarizes a full pull + push sync cycle.
type SyncReport struct {
	Pull       PullReport `json:"pull"`
	Push       PushReport `json:"push"`
	DurationMs int64      `json:"duration_ms"`
}

// Sync runs Pull followed by Push.
func (e *Engine) Sync(ctx context.Context) (SyncReport, error) {
	start := time.Now()
	var rep SyncReport
	var err error
	rep.Pull, err = e.Pull(ctx)
	if err != nil {
		rep.DurationMs = time.Since(start).Milliseconds()
		return rep, err
	}
	rep.Push, err = e.Push(ctx)
	rep.DurationMs = time.Since(start).Milliseconds()
	return rep, err
}

// Push writes one immutable gzipped JSONL delta segment containing all local
// sessions modified since the last push, and triggers compaction if needed.
func (e *Engine) Push(ctx context.Context) (PushReport, error) {
	var rep PushReport
	if err := e.verifyFormat(ctx, false); err != nil {
		return rep, err
	}
	dirty, err := e.local.ListDirtyLocalSessions(ctx, e.machineID)
	if err != nil {
		return rep, err
	}
	if len(dirty) == 0 {
		return rep, nil
	}

	// Ensure format marker exists and matches our encryption mode.
	if err := e.verifyFormat(ctx, true); err != nil {
		return rep, err
	}

	payload, err := encodeBundlesGzip(dirty)
	if err != nil {
		return rep, fmt.Errorf("encoding delta segment: %w", err)
	}

	ts := time.Now().UTC().Format("20060102T150405Z")
	key := fmt.Sprintf("%s/%s/deltas/%s-%s.jsonl.gz", machinesPrefix, e.machineID, ts, randomHex(4))
	if err := e.remote.Put(ctx, key, payload); err != nil {
		return rep, fmt.Errorf("writing delta %s: %w", key, err)
	}

	pushed := make(map[string]string, len(dirty))
	for _, b := range dirty {
		if b.Session != nil {
			pushed[b.Session.ID] = b.Session.ContentHash
		}
	}
	if err := e.local.MarkPushed(ctx, pushed); err != nil {
		return rep, fmt.Errorf("recording pushed state: %w", err)
	}

	rep.SessionsPushed = len(dirty)
	rep.DeltaKey = key
	rep.BytesWritten = len(payload)

	// Check if own delta count crossed compactThreshold.
	deltaPrefix := fmt.Sprintf("%s/%s/deltas", machinesPrefix, e.machineID)
	deltas, err := e.remote.List(ctx, deltaPrefix)
	if err == nil && len(deltas) >= e.compactThreshold {
		if cerr := e.Compact(ctx); cerr == nil {
			rep.Compacted = true
		}
	}
	return rep, nil
}

// Pull scans peer machine folders in the SyncStore, reads any unseen immutable
// compacted/delta files, and upserts newer sessions into the local SQLite store.
func (e *Engine) Pull(ctx context.Context) (PullReport, error) {
	var rep PullReport
	if err := e.verifyFormat(ctx, false); err != nil {
		return rep, err
	}
	objects, err := e.remote.List(ctx, machinesPrefix)
	if err != nil {
		return rep, fmt.Errorf("listing remote sync objects: %w", err)
	}
	applied, err := e.local.AppliedObjects(ctx)
	if err != nil {
		return rep, err
	}

	type peerObj struct {
		key       string
		machineID string
		isDelta   bool
	}
	var pending []peerObj
	for _, obj := range objects {
		if !strings.HasSuffix(obj.Key, ".jsonl.gz") {
			continue
		}
		if applied[obj.Key] {
			continue
		}
		mid, kind, ok := parseObjectKey(obj.Key)
		if !ok || mid == e.machineID {
			continue
		}
		pending = append(pending, peerObj{
			key:       obj.Key,
			machineID: mid,
			isDelta:   kind == "deltas",
		})
	}

	// Apply compacted archives before deltas, chronologically within each tier.
	sort.Slice(pending, func(i, j int) bool {
		if pending[i].isDelta != pending[j].isDelta {
			return !pending[i].isDelta
		}
		return pending[i].key < pending[j].key
	})

	for _, item := range pending {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		data, err := e.remote.Get(ctx, item.key)
		if errors.Is(err, ErrNotFound) {
			// Peer likely compacted and pruned this delta between List and Get.
			continue
		}
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("get %s: %v", item.key, err))
			continue
		}

		bundles, err := decodeBundlesGzip(data)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("decode %s: %v", item.key, err))
			continue
		}
		rep.ObjectsRead++

		allOK := true
		for _, b := range bundles {
			switch b.Op {
			case model.OpDelete:
				deleted, derr := e.local.DeleteSession(ctx, b.SessionID, b.DeletedAt)
				if derr != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("delete %s: %v", b.SessionID, derr))
					allOK = false
					continue
				}
				if deleted {
					rep.SessionsDeleted++
				}
			default:
				if b.Session == nil {
					continue
				}
				changed, uerr := e.local.UpsertSession(ctx, b, false, e.indexThinking)
				if uerr != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("upsert %s: %v", b.Session.ID, uerr))
					allOK = false
					continue
				}
				if changed {
					rep.SessionsUpdated++
				}
			}
		}
		if allOK {
			_ = e.local.MarkObjectApplied(ctx, item.key, item.machineID)
		}
	}

	if e.encryption != "" {
		if pc, ok := e.remote.(plaintextCounter); ok {
			if n, perr := pc.CountPlaintextDataObjects(ctx); perr == nil && n > 0 {
				rep.Errors = append(rep.Errors,
					fmt.Sprintf("found %d unencrypted .jsonl.gz object(s) in encrypted sync store; run `isess encryption migrate` to encrypt them", n))
			}
		}
	}

	return rep, nil
}

// Compact collapses this machine's delta segments and existing compacted archives
// into immutable monthly archives (compacted/<YYYY-MM>-<hash8>.jsonl.gz) and
// removes superseded files.
func (e *Engine) Compact(ctx context.Context) error {
	if err := e.verifyFormat(ctx, false); err != nil {
		return err
	}
	ownPrefix := fmt.Sprintf("%s/%s", machinesPrefix, e.machineID)
	objects, err := e.remote.List(ctx, ownPrefix)
	if err != nil {
		return err
	}

	var compactedKeys, deltaKeys []string
	for _, obj := range objects {
		if !strings.HasSuffix(obj.Key, ".jsonl.gz") {
			continue
		}
		_, kind, ok := parseObjectKey(obj.Key)
		if !ok {
			continue
		}
		if kind == "compacted" {
			compactedKeys = append(compactedKeys, obj.Key)
		} else if kind == "deltas" {
			deltaKeys = append(deltaKeys, obj.Key)
		}
	}
	if len(deltaKeys) == 0 {
		return nil
	}

	sort.Strings(compactedKeys)
	sort.Strings(deltaKeys)
	allKeys := append(append([]string{}, compactedKeys...), deltaKeys...)

	latest := make(map[string]*model.SessionBundle)
	for _, k := range allKeys {
		data, err := e.remote.Get(ctx, k)
		if err != nil {
			return fmt.Errorf("compacting read %s: %w", k, err)
		}
		bundles, err := decodeBundlesGzip(data)
		if err != nil {
			return fmt.Errorf("compacting decode %s: %w", k, err)
		}
		for _, b := range bundles {
			sid := b.SessionID
			if sid == "" && b.Session != nil {
				sid = b.Session.ID
			}
			if sid == "" {
				continue
			}
			prev, ok := latest[sid]
			if !ok || isBundleNewer(b, prev) {
				latest[sid] = b
			}
		}
	}

	byMonth := make(map[string][]*model.SessionBundle)
	for _, b := range latest {
		month := bundleMonth(b)
		byMonth[month] = append(byMonth[month], b)
	}

	existingSet := make(map[string]bool, len(compactedKeys))
	for _, k := range compactedKeys {
		existingSet[k] = true
	}

	keepKeys := make(map[string]bool)
	for month, bundles := range byMonth {
		sort.Slice(bundles, func(i, j int) bool { return bundles[i].SessionID < bundles[j].SessionID })
		payload, err := encodeBundlesGzip(bundles)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(payload)
		hash8 := hex.EncodeToString(sum[:])[:8]
		newKey := fmt.Sprintf("%s/%s/compacted/%s-%s.jsonl.gz", machinesPrefix, e.machineID, month, hash8)
		keepKeys[newKey] = true
		if !existingSet[newKey] {
			if err := e.remote.Put(ctx, newKey, payload); err != nil {
				return fmt.Errorf("writing compacted %s: %w", newKey, err)
			}
		}
	}

	// Delete superseded deltas and outdated compacted archives only after all new
	// compacted files are durably written.
	for _, k := range deltaKeys {
		_ = e.remote.Delete(ctx, k)
	}
	for _, k := range compactedKeys {
		if !keepKeys[k] {
			_ = e.remote.Delete(ctx, k)
		}
	}
	return nil
}

func parseObjectKey(key string) (machineID, kind string, ok bool) {
	// Expected: v1/machines/<machine-id>/(deltas|compacted)/<file>.jsonl.gz
	parts := strings.Split(key, "/")
	if len(parts) != 5 || parts[0] != "v1" || parts[1] != "machines" {
		return "", "", false
	}
	if parts[3] != "deltas" && parts[3] != "compacted" {
		return "", "", false
	}
	return parts[2], parts[3], true
}

func bundleMonth(b *model.SessionBundle) string {
	var ts int64
	if b.Op == model.OpDelete {
		ts = b.DeletedAt
	} else if b.Session != nil {
		ts = b.Session.UpdatedAt
	}
	if ts <= 0 {
		return "0000-00"
	}
	return time.UnixMilli(ts).UTC().Format("2006-01")
}

func isBundleNewer(in, cur *model.SessionBundle) bool {
	inTS := bundleTimestamp(in)
	curTS := bundleTimestamp(cur)
	if inTS != curTS {
		return inTS > curTS
	}
	inLen := len(in.Messages)
	curLen := len(cur.Messages)
	if inLen != curLen {
		return inLen > curLen
	}
	var inHash, curHash string
	if in.Session != nil {
		inHash = in.Session.ContentHash
	}
	if cur.Session != nil {
		curHash = cur.Session.ContentHash
	}
	return inHash > curHash
}

func bundleTimestamp(b *model.SessionBundle) int64 {
	if b == nil {
		return 0
	}
	if b.Op == model.OpDelete {
		return b.DeletedAt
	}
	if b.Session != nil {
		return b.Session.UpdatedAt
	}
	return 0
}

func encodeBundlesGzip(bundles []*model.SessionBundle) ([]byte, error) {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	for _, b := range bundles {
		raw, err := json.Marshal(b)
		if err != nil {
			gz.Close()
			return nil, err
		}
		if _, err := gz.Write(raw); err != nil {
			gz.Close()
			return nil, err
		}
		if _, err := gz.Write([]byte{'\n'}); err != nil {
			gz.Close()
			return nil, err
		}
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeBundlesGzip(data []byte) ([]*model.SessionBundle, error) {
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gr.Close()

	br := bufio.NewReaderSize(gr, 64*1024)
	var out []*model.SessionBundle
	for {
		line, err := br.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var b model.SessionBundle
			if uerr := json.Unmarshal(trimmed, &b); uerr != nil {
				return nil, uerr
			}
			out = append(out, &b)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return out, nil
}

func (e *Engine) verifyFormat(ctx context.Context, allowInit bool) error {
	meta, exists, err := ReadFormatMeta(ctx, e.remote)
	if err != nil {
		return err
	}
	if !exists {
		if e.encryption != "" {
			if pc, ok := e.remote.(plaintextCounter); ok {
				if n, perr := pc.CountPlaintextDataObjects(ctx); perr == nil && n > 0 {
					return fmt.Errorf("remote sync store contains %d unencrypted .jsonl.gz object(s); run `isess encryption migrate` to encrypt existing synced objects", n)
				}
			}
		}
		if allowInit {
			if err := WriteFormatMeta(ctx, e.remote, FormatMeta{
				Version:    1,
				Encryption: e.encryption,
			}); err != nil {
				return fmt.Errorf("writing %s: %w", FormatKey, err)
			}
		}
		return nil
	}

	if meta.Encryption == e.encryption {
		return nil
	}
	if meta.Encryption != "" && e.encryption == "" {
		return fmt.Errorf("remote sync store requires %q encryption (see %s), but sync.encryption is not configured; configure [sync.encryption] in config.toml or run `isess setup`", meta.Encryption, FormatKey)
	}
	if meta.Encryption == "" && e.encryption != "" {
		plainCount := 0
		if pc, ok := e.remote.(plaintextCounter); ok {
			if n, perr := pc.CountPlaintextDataObjects(ctx); perr == nil {
				plainCount = n
			}
		}
		if plainCount > 0 {
			return fmt.Errorf("remote sync store is currently unencrypted (%d plaintext object(s)); run `isess encryption migrate` to encrypt existing synced objects and enable %q encryption", plainCount, e.encryption)
		}
		if allowInit {
			if err := WriteFormatMeta(ctx, e.remote, FormatMeta{
				Version:    1,
				Encryption: e.encryption,
			}); err != nil {
				return fmt.Errorf("updating %s: %w", FormatKey, err)
			}
			return nil
		}
		return fmt.Errorf("remote sync store is marked unencrypted in %s; run `isess encryption migrate` to switch it to %q encryption", FormatKey, e.encryption)
	}
	return fmt.Errorf("remote sync store uses %q encryption, which does not match local config (%q)", meta.Encryption, e.encryption)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
