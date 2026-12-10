package config

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestS3ConfigSaveLoadValidationAndJSONRedaction(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")

	pathStyle := true
	cfg := Default()
	cfg.DBPath = filepath.Join(tmp, "index.db")
	cfg.Sync.Backend = " S3 "
	cfg.Sync.S3 = S3Config{
		Bucket:          " my-isess-bucket ",
		Prefix:          "/sessions/prod/",
		Region:          " auto ",
		Endpoint:        "https://acct.r2.cloudflarestorage.com/",
		ForcePathStyle:  &pathStyle,
		AccessKeyID:     "AK_123",
		SecretAccessKey: "SUPER_SECRET_SHOULD_NOT_LEAK",
		SessionToken:    "SESSION_TOK_SECRET",
	}

	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save valid S3 config: %v", err)
	}
	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load valid S3 config: %v", err)
	}
	if loaded.Sync.Backend != "s3" {
		t.Fatalf("Backend = %q, want s3", loaded.Sync.Backend)
	}
	if !loaded.Sync.IsConfigured() {
		t.Fatalf("expected Sync.IsConfigured() == true")
	}
	if loaded.Sync.S3.Bucket != "my-isess-bucket" || loaded.Sync.S3.Prefix != "sessions/prod" ||
		loaded.Sync.S3.Region != "auto" || loaded.Sync.S3.Endpoint != "https://acct.r2.cloudflarestorage.com" {
		t.Fatalf("unexpected normalized S3 config: %+v", loaded.Sync.S3)
	}
	if loaded.Sync.S3.ForcePathStyle == nil || !*loaded.Sync.S3.ForcePathStyle {
		t.Fatalf("expected ForcePathStyle=true, got %v", loaded.Sync.S3.ForcePathStyle)
	}
	wantSummary := "s3://my-isess-bucket/sessions/prod @ https://acct.r2.cloudflarestorage.com"
	if got := loaded.Sync.TargetSummary(); got != wantSummary {
		t.Fatalf("TargetSummary() = %q, want %q", got, wantSummary)
	}

	// Ensure secrets are never serialized into JSON (e.g. `isess status --json`).
	rawJSON, err := json.Marshal(loaded.Sync)
	if err != nil {
		t.Fatalf("json.Marshal(Sync): %v", err)
	}
	if strings.Contains(string(rawJSON), "SUPER_SECRET_SHOULD_NOT_LEAK") || strings.Contains(string(rawJSON), "SESSION_TOK_SECRET") {
		t.Fatalf("S3 secrets leaked into JSON output: %s", string(rawJSON))
	}

	// Validation error cases.
	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:    "unsupported backend",
			mutate:  func(c *Config) { c.Sync.Backend = "ftp" },
			wantErr: "unsupported backend",
		},
		{
			name:    "missing bucket",
			mutate:  func(c *Config) { c.Sync.S3.Bucket = "" },
			wantErr: "sync.s3.bucket is required",
		},
		{
			name:    "bucket with slash",
			mutate:  func(c *Config) { c.Sync.S3.Bucket = "bucket/prefix" },
			wantErr: "without slashes",
		},
		{
			name:    "invalid endpoint scheme",
			mutate:  func(c *Config) { c.Sync.S3.Endpoint = "ftp://example.com" },
			wantErr: "unsupported scheme",
		},
		{
			name: "both secret_access_key and secret_access_key_command",
			mutate: func(c *Config) {
				c.Sync.S3.SecretAccessKey = "secret"
				c.Sync.S3.SecretAccessKeyCommand = []string{"echo", "secret"}
			},
			wantErr: "cannot set both",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := loaded
			tc.mutate(&bad)
			err := Save(filepath.Join(tmp, tc.name+".toml"), bad)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Save(%s): got err=%v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}
