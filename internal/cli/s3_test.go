package cli

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/store"
	"github.com/spf13/cobra"
)

type cliMockS3 struct {
	mu      sync.Mutex
	bucket  string
	objects map[string][]byte
}

func newCLIMockS3(bucket string) *cliMockS3 {
	return &cliMockS3{
		bucket:  bucket,
		objects: make(map[string][]byte),
	}
}

func (m *cliMockS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>missing SigV4</Message></Error>`)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(p, "/")
	if bucket != m.bucket {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `<Error><Code>NoSuchBucket</Code><Message>bucket not found</Message></Error>`)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("list-type") == "2" && key == "" {
			prefix := r.URL.Query().Get("prefix")
			var keys []string
			for k := range m.objects {
				if strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			type item struct {
				Key          string `xml:"Key"`
				LastModified string `xml:"LastModified"`
				Size         int64  `xml:"Size"`
			}
			type resp struct {
				XMLName  xml.Name `xml:"ListBucketResult"`
				Contents []item   `xml:"Contents"`
			}
			var out resp
			for _, k := range keys {
				out.Contents = append(out.Contents, item{
					Key:          k,
					LastModified: time.Now().UTC().Format(time.RFC3339),
					Size:         int64(len(m.objects[k])),
				})
			}
			b, _ := xml.Marshal(out)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
			return
		}
		data, ok := m.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `<Error><Code>NoSuchKey</Code><Message>not found</Message></Error>`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)

	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		m.objects[key] = body
		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		delete(m.objects, key)
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestS3CLISyncEncryptionAndStatusEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	isolateSetupEnv(t, tmp)

	mock := newCLIMockS3("isess-cli-bucket")
	srv := httptest.NewServer(mock)
	defer srv.Close()

	t.Setenv("ISESS_S3_ACCESS_KEY_ID", "AK_CLI")
	t.Setenv("ISESS_S3_SECRET_ACCESS_KEY", "SK_CLI_TOP_SECRET")

	cfg1 := filepath.Join(tmp, "m1.toml")
	db1 := filepath.Join(tmp, "m1.db")
	cfg2 := filepath.Join(tmp, "m2.toml")
	db2 := filepath.Join(tmp, "m2.db")

	run := func(cfgPath, dbPath string, args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetIn(strings.NewReader(""))
		cmd.SetArgs(append([]string{"--config", cfgPath, "--db", dbPath}, args...))
		err := cmd.Execute()
		return buf.String(), err
	}

	// Reject combining --sync-folder and --sync-s3-bucket.
	if _, err := run(cfg1, db1, "setup", "--yes", "--skip-skill", "--skip-index", "--skip-service", "--sync-folder", tmp, "--sync-s3-bucket", "b"); err == nil {
		t.Fatalf("expected error combining --sync-folder and --sync-s3-bucket")
	}

	// 1. Initialize machine 1 with S3 backend.
	out, err := run(cfg1, db1, "setup", "--yes", "--skip-skill", "--skip-index", "--skip-service",
		"--machine-name", "laptop-1",
		"--sync-s3-bucket", "isess-cli-bucket",
		"--sync-s3-prefix", "dev",
		"--sync-s3-region", "auto",
		"--sync-s3-endpoint", srv.URL,
	)
	if err != nil {
		t.Fatalf("init m1: %v\n%s", err, out)
	}
	if !strings.Contains(out, "s3 (s3://isess-cli-bucket/dev @ "+srv.URL+")") {
		t.Fatalf("unexpected init output:\n%s", out)
	}

	// Seed a local session in machine 1.
	loaded1, err := config.Load(cfg1)
	if err != nil {
		t.Fatal(err)
	}
	st1, err := store.Open(db1)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC).UnixMilli()
	b := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "codex:s3-cli-1",
		Session: &model.Session{
			ID:           "codex:s3-cli-1",
			Agent:        "codex",
			NativeID:     "s3-cli-1",
			MachineID:    loaded1.MachineID,
			MachineName:  "laptop-1",
			Title:        "S3 CLI sync test",
			RepoName:     "danhper/isess",
			StartedAt:    now - 1000,
			UpdatedAt:    now,
			MessageCount: 1,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "s3 compatible object storage sync works", Timestamp: now},
		},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st1.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatal(err)
	}
	st1.Close()

	// 2. Push from machine 1 to S3.
	if out, err := run(cfg1, db1, "sync", "--push-only"); err != nil || !strings.Contains(out, "Pushed 1 sessions") {
		t.Fatalf("m1 push: err=%v out=%s", err, out)
	}

	// 3. Enable age encryption and migrate objects in S3.
	keyPath := filepath.Join(tmp, "shared-age.key")
	if out, err := run(cfg1, db1, "encryption", "init", "--identity-file", keyPath); err != nil {
		t.Fatalf("encryption init: %v\n%s", err, out)
	}
	if out, err := run(cfg1, db1, "encryption", "migrate"); err != nil || !strings.Contains(out, "Migrated 1 plaintext object(s)") {
		t.Fatalf("encryption migrate on S3: err=%v out=%s", err, out)
	}

	// 4. Verify `isess status` (plain and --json) displays S3 target and never leaks secrets.
	statusOut, err := run(cfg1, db1, "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(statusOut, "s3 (s3://isess-cli-bucket/dev @ "+srv.URL+") [encrypted: age]") {
		t.Fatalf("unexpected status output:\n%s", statusOut)
	}
	statusJSON, err := run(cfg1, db1, "status", "--json")
	if err != nil {
		t.Fatalf("status --json: %v", err)
	}
	if strings.Contains(statusJSON, "SK_CLI_TOP_SECRET") {
		t.Fatalf("secret leaked in status --json:\n%s", statusJSON)
	}

	// 5. Machine 2 sets up with the same S3 bucket + age key, pulls, and searches!
	// (A separate data dir gives it its own machine_id, like a real second computer.)
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "m2-data"))
	if _, err := run(cfg2, db2, "setup", "--yes", "--skip-skill", "--skip-index", "--skip-service",
		"--machine-name", "desktop-2",
		"--sync-s3-bucket", "isess-cli-bucket",
		"--sync-s3-prefix", "dev",
		"--sync-s3-region", "auto",
		"--sync-s3-endpoint", srv.URL,
		"--identity-file", keyPath,
	); err != nil {
		t.Fatalf("setup m2: %v", err)
	}
	if out, err := run(cfg2, db2, "sync", "--pull-only"); err != nil || !strings.Contains(out, "Pulled 1 updated") {
		t.Fatalf("m2 pull: err=%v out=%s", err, out)
	}
	searchOut, err := run(cfg2, db2, "search", "object storage")
	if err != nil || !strings.Contains(searchOut, "S3 CLI sync test") {
		t.Fatalf("m2 search: err=%v out=%s", err, searchOut)
	}
}

func TestSetupWizardS3Backend(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")

	mock := newCLIMockS3("wizard-bucket")
	srv := httptest.NewServer(mock)
	defer srv.Close()

	cfgPath := filepath.Join(home, "config.toml")
	dbPath := filepath.Join(home, "index.db")

	answers := strings.Join([]string{
		"s3-workstation",        // 1. Machine name
		"s3://wizard-bucket/v1", // 2. Sync destination
		srv.URL,                 //    S3 endpoint URL
		"auto",                  //    S3 region
		"",                      //    AWS profile (blank)
		"AK_WIZ",                //    Access key ID
		"SK_WIZ",                //    Secret access key
		"n",                     // 2b. Encrypt with age? -> n
		"n",                     // 3. Add an agent source directory? -> n
		"n",                     // 4. Install skill? -> n
		"y",                     // 5. Index now? -> y
		"y",                     // 6. Sync now? -> y
		"n",                     // 7. Install background service? -> n
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(answers))

	deps := setupDeps{
		homeDir:      home,
		getenv:       func(string) string { return "" },
		goos:         "linux",
		skipTTYCheck: true,
	}
	if err := runSetup(context.Background(), cmd, &appFlags{configPath: cfgPath, dbPath: dbPath}, &setupOptions{}, deps); err != nil {
		t.Fatalf("runSetup(s3): %v\nOutput:\n%s", err, out.String())
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sync.Backend != "s3" || cfg.Sync.S3.Bucket != "wizard-bucket" || cfg.Sync.S3.Prefix != "v1" ||
		cfg.Sync.S3.Endpoint != srv.URL || cfg.Sync.S3.Region != "auto" ||
		cfg.Sync.S3.AccessKeyID != "AK_WIZ" || cfg.Sync.S3.SecretAccessKey != "SK_WIZ" {
		t.Fatalf("unexpected saved S3 config: %+v", cfg.Sync)
	}
	if !strings.Contains(out.String(), "s3 (s3://wizard-bucket/v1 @ "+srv.URL+")") {
		t.Fatalf("expected S3 summary in setup output:\n%s", out.String())
	}
}
