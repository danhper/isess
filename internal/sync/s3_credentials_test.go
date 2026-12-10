package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/isess/internal/config"
)

func s3MapGetenv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolveS3SettingsPrecedence(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	awsDir := filepath.Join(home, ".aws")
	if err := os.MkdirAll(awsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	credsINI := `
[default]
aws_access_key_id = DEFAULT_AK
aws_secret_access_key = DEFAULT_SK

[r2]
aws_access_key_id = R2_AK
aws_secret_access_key = R2_SK
aws_session_token = R2_TOK
`
	configINI := `
[default]
region = us-west-2

[profile r2]
region = auto
endpoint_url = https://acct.r2.cloudflarestorage.com
s3 =
  addressing_style = path
`
	if err := os.WriteFile(filepath.Join(awsDir, "credentials"), []byte(credsINI), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(awsDir, "config"), []byte(configINI), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("ISESS_S3 env overrides config and AWS env", func(t *testing.T) {
		res, err := resolveS3Settings(ctx, config.S3Config{
			Bucket:          "b",
			AccessKeyID:     "CFG_AK",
			SecretAccessKey: "CFG_SK",
		}, s3ResolverEnv{
			homeDir: home,
			getenv: s3MapGetenv(map[string]string{
				EnvS3AccessKeyID:        "ISESS_AK",
				EnvS3SecretAccessKey:    "ISESS_SK",
				EnvS3SessionToken:       "ISESS_TOK",
				EnvS3Region:             "eu-central-1",
				EnvS3Endpoint:           "https://custom.example.com/",
				"AWS_ACCESS_KEY_ID":     "AWS_AK",
				"AWS_SECRET_ACCESS_KEY": "AWS_SK",
				"AWS_REGION":            "ap-northeast-1",
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := res.provider.Resolve(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if c.AccessKeyID != "ISESS_AK" || c.SecretAccessKey != "ISESS_SK" || c.SessionToken != "ISESS_TOK" {
			t.Fatalf("unexpected creds: %+v", c)
		}
		if res.region != "eu-central-1" || res.endpoint != "https://custom.example.com" {
			t.Fatalf("unexpected region/endpoint: %q / %q", res.region, res.endpoint)
		}
	})

	t.Run("explicit profile not hijacked by ambient AWS env vars", func(t *testing.T) {
		res, err := resolveS3Settings(ctx, config.S3Config{
			Bucket:  "b",
			Profile: "r2",
		}, s3ResolverEnv{
			homeDir: home,
			getenv: s3MapGetenv(map[string]string{
				"AWS_ACCESS_KEY_ID":     "WORK_AK",
				"AWS_SECRET_ACCESS_KEY": "WORK_SK",
				"AWS_REGION":            "us-east-2",
				"AWS_ENDPOINT_URL":      "http://localhost:4566",
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := res.provider.Resolve(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if c.AccessKeyID != "R2_AK" || c.SecretAccessKey != "R2_SK" || c.SessionToken != "R2_TOK" {
			t.Fatalf("unexpected profile creds: %+v", c)
		}
		if res.region != "auto" {
			t.Fatalf("expected profile region auto, got %q", res.region)
		}
		if res.endpoint != "https://acct.r2.cloudflarestorage.com" {
			t.Fatalf("expected profile endpoint_url, got %q", res.endpoint)
		}
	})

	t.Run("secret_access_key_command executes and trims output", func(t *testing.T) {
		script := filepath.Join(home, "get-secret.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho '  CMD_SECRET_KEY  '\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		res, err := resolveS3Settings(ctx, config.S3Config{
			Bucket:                 "b",
			AccessKeyID:            "CMD_AK",
			SecretAccessKeyCommand: []string{script},
		}, s3ResolverEnv{homeDir: home, getenv: s3MapGetenv(nil)})
		if err != nil {
			t.Fatal(err)
		}
		c, err := res.provider.Resolve(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if c.AccessKeyID != "CMD_AK" || c.SecretAccessKey != "CMD_SECRET_KEY" {
			t.Fatalf("unexpected creds: %+v", c)
		}
	})

	t.Run("ambient AWS env vars used when no explicit config or profile", func(t *testing.T) {
		res, err := resolveS3Settings(ctx, config.S3Config{Bucket: "b"}, s3ResolverEnv{
			homeDir: home,
			getenv: s3MapGetenv(map[string]string{
				"AWS_ACCESS_KEY_ID":     "ENV_AK",
				"AWS_SECRET_ACCESS_KEY": "ENV_SK",
				"AWS_REGION":            "eu-west-1",
				"AWS_ENDPOINT_URL_S3":   "https://s3.custom.local",
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := res.provider.Resolve(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if c.AccessKeyID != "ENV_AK" || c.SecretAccessKey != "ENV_SK" || res.region != "eu-west-1" || res.endpoint != "https://s3.custom.local" {
			t.Fatalf("unexpected resolved settings: creds=%+v region=%q endpoint=%q", c, res.region, res.endpoint)
		}
	})

	t.Run("default shared credentials profile fallback", func(t *testing.T) {
		res, err := resolveS3Settings(ctx, config.S3Config{Bucket: "b"}, s3ResolverEnv{
			homeDir: home,
			getenv:  s3MapGetenv(nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := res.provider.Resolve(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if c.AccessKeyID != "DEFAULT_AK" || c.SecretAccessKey != "DEFAULT_SK" || res.region != "us-west-2" {
			t.Fatalf("unexpected default profile settings: creds=%+v region=%q", c, res.region)
		}
	})

	t.Run("missing explicit profile returns actionable error", func(t *testing.T) {
		_, err := resolveS3Settings(ctx, config.S3Config{
			Bucket:  "b",
			Profile: "does-not-exist",
		}, s3ResolverEnv{
			homeDir: home,
			getenv: s3MapGetenv(map[string]string{
				"AWS_ACCESS_KEY_ID":     "SHOULD_NOT_FALLBACK",
				"AWS_SECRET_ACCESS_KEY": "SHOULD_NOT_FALLBACK",
			}),
		})
		if err == nil || !strings.Contains(err.Error(), "does-not-exist") {
			t.Fatalf("expected missing profile error, got %v", err)
		}
	})

	t.Run("no credentials anywhere returns clear error", func(t *testing.T) {
		emptyHome := t.TempDir()
		_, err := resolveS3Settings(ctx, config.S3Config{Bucket: "b"}, s3ResolverEnv{
			homeDir: emptyHome,
			getenv:  s3MapGetenv(nil),
		})
		if err == nil || !strings.Contains(err.Error(), "no S3 credentials found") {
			t.Fatalf("expected no credentials error, got %v", err)
		}
	})
}

func TestS3CredentialProcessCachingAndRefresh(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	awsDir := filepath.Join(home, ".aws")
	if err := os.MkdirAll(awsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	counterFile := filepath.Join(home, "count.txt")
	script := filepath.Join(home, "cred-proc.sh")
	scriptBody := `#!/bin/sh
n=0
if [ -f "` + counterFile + `" ]; then
  n=$(cat "` + counterFile + `")
fi
n=$((n + 1))
echo "$n" > "` + counterFile + `"
printf '{"Version":1,"AccessKeyId":"AK_%d","SecretAccessKey":"SK_%d","SessionToken":"TOK_%d","Expiration":"2026-12-10T13:00:00Z"}\n' "$n" "$n" "$n"
`
	if err := os.WriteFile(script, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	configINI := "[profile proc]\nregion = us-east-1\ncredential_process = " + script + "\n"
	if err := os.WriteFile(filepath.Join(awsDir, "config"), []byte(configINI), 0o600); err != nil {
		t.Fatal(err)
	}

	currentTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	res, err := resolveS3Settings(ctx, config.S3Config{
		Bucket:  "b",
		Profile: "proc",
	}, s3ResolverEnv{
		homeDir: home,
		getenv:  s3MapGetenv(nil),
		now:     func() time.Time { return currentTime },
	})
	if err != nil {
		t.Fatal(err)
	}

	c1, err := res.provider.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c1.AccessKeyID != "AK_1" || c1.SessionToken != "TOK_1" {
		t.Fatalf("expected AK_1, got %+v", c1)
	}

	currentTime = time.Date(2026, 12, 10, 12, 50, 0, 0, time.UTC)
	c2, err := res.provider.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c2.AccessKeyID != "AK_1" {
		t.Fatalf("expected cached AK_1 before refresh skew, got %+v", c2)
	}

	currentTime = time.Date(2026, 12, 10, 12, 56, 0, 0, time.UTC)
	c3, err := res.provider.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c3.AccessKeyID != "AK_2" || c3.SecretAccessKey != "SK_2" {
		t.Fatalf("expected refreshed AK_2, got %+v", c3)
	}
}
