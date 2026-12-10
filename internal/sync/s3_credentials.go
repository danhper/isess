package sync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/danhper/isess/internal/config"
)

const (
	EnvS3AccessKeyID     = "ISESS_S3_ACCESS_KEY_ID"
	EnvS3SecretAccessKey = "ISESS_S3_SECRET_ACCESS_KEY"
	EnvS3SessionToken    = "ISESS_S3_SESSION_TOKEN"
	EnvS3Region          = "ISESS_S3_REGION"
	EnvS3Endpoint        = "ISESS_S3_ENDPOINT"

	s3CommandTimeout  = 15 * time.Second
	s3CredRefreshSkew = 5 * time.Minute
	s3DefaultRegion   = "us-east-1"
	s3DefaultProfile  = "default"
)

// S3Credentials holds AWS-compatible S3 signing credentials.
type S3Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expiration      time.Time
}

type s3CredProvider interface {
	Resolve(ctx context.Context) (S3Credentials, error)
}

type staticS3CredProvider struct {
	creds S3Credentials
}

func (p staticS3CredProvider) Resolve(context.Context) (S3Credentials, error) {
	return p.creds, nil
}

type s3CredentialProcessProvider struct {
	command string
	now     func() time.Time

	mu     sync.Mutex
	cached *S3Credentials
}

func (p *s3CredentialProcessProvider) Resolve(ctx context.Context) (S3Credentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now
	if p.now != nil {
		now = p.now
	}
	if p.cached != nil {
		if p.cached.Expiration.IsZero() || now().Add(s3CredRefreshSkew).Before(p.cached.Expiration) {
			return *p.cached, nil
		}
	}

	argv, err := splitS3ShellArgs(p.command)
	if err != nil {
		return S3Credentials{}, fmt.Errorf("parsing credential_process: %w", err)
	}
	if len(argv) == 0 {
		return S3Credentials{}, errors.New("credential_process is empty")
	}

	out, err := runS3CommandOutput(ctx, argv, "credential_process")
	if err != nil {
		return S3Credentials{}, err
	}

	var parsed struct {
		Version         int    `json:"Version"`
		AccessKeyId     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		SessionToken    string `json:"SessionToken"`
		Expiration      string `json:"Expiration"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return S3Credentials{}, fmt.Errorf("parsing credential_process JSON output: %w", err)
	}
	if strings.TrimSpace(parsed.AccessKeyId) == "" || strings.TrimSpace(parsed.SecretAccessKey) == "" {
		return S3Credentials{}, errors.New("credential_process output missing AccessKeyId or SecretAccessKey")
	}
	creds := S3Credentials{
		AccessKeyID:     strings.TrimSpace(parsed.AccessKeyId),
		SecretAccessKey: strings.TrimSpace(parsed.SecretAccessKey),
		SessionToken:    strings.TrimSpace(parsed.SessionToken),
	}
	if exp := strings.TrimSpace(parsed.Expiration); exp != "" {
		t, err := time.Parse(time.RFC3339, exp)
		if err != nil {
			t, err = time.Parse(time.RFC3339Nano, exp)
		}
		if err != nil {
			return S3Credentials{}, fmt.Errorf("parsing credential_process Expiration %q: %w", exp, err)
		}
		creds.Expiration = t.UTC()
	}
	p.cached = &creds
	return creds, nil
}

type resolvedS3Settings struct {
	provider s3CredProvider
	region   string
	endpoint string
}

type s3ResolverEnv struct {
	getenv  func(string) string
	homeDir string
	now     func() time.Time
}

func resolveS3Settings(ctx context.Context, cfg config.S3Config, env s3ResolverEnv) (resolvedS3Settings, error) {
	getenv := env.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	home := env.homeDir
	if home == "" {
		home, _ = os.UserHomeDir()
	}

	explicitProfile := strings.TrimSpace(cfg.Profile)
	var prof awsProfileData
	var profLoaded bool
	loadProfile := func(name string) awsProfileData {
		if !profLoaded {
			prof = loadAWSProfile(name, home, getenv)
			profLoaded = true
		}
		return prof
	}

	// Resolve region and endpoint with explicit config / ISESS_S3_* / explicit profile
	// taking precedence over ambient AWS_* env vars so work AWS env vars do not
	// accidentally hijack a personal S3/R2 sync config.
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = strings.TrimSpace(getenv(EnvS3Region))
	}
	if region == "" && explicitProfile != "" {
		region = loadProfile(explicitProfile).Region
	}
	if region == "" {
		region = s3FirstNonEmpty(getenv("AWS_REGION"), getenv("AWS_DEFAULT_REGION"))
	}
	if region == "" && explicitProfile == "" {
		fallbackProf := s3FirstNonEmpty(getenv("AWS_PROFILE"), getenv("AWS_DEFAULT_PROFILE"), s3DefaultProfile)
		region = loadProfile(fallbackProf).Region
	}
	if region == "" {
		region = s3DefaultRegion
	}

	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(getenv(EnvS3Endpoint))
	}
	if endpoint == "" && explicitProfile != "" {
		endpoint = loadProfile(explicitProfile).EndpointURL
	}
	if endpoint == "" && explicitProfile == "" {
		endpoint = s3FirstNonEmpty(getenv("AWS_ENDPOINT_URL_S3"), getenv("AWS_ENDPOINT_URL"))
	}
	if endpoint == "" && explicitProfile == "" {
		fallbackProf := s3FirstNonEmpty(getenv("AWS_PROFILE"), getenv("AWS_DEFAULT_PROFILE"), s3DefaultProfile)
		endpoint = loadProfile(fallbackProf).EndpointURL
	}

	provider, err := resolveS3Credentials(ctx, cfg, explicitProfile, loadProfile, getenv, env.now)
	if err != nil {
		return resolvedS3Settings{}, err
	}

	return resolvedS3Settings{
		provider: provider,
		region:   region,
		endpoint: strings.TrimRight(strings.TrimSpace(endpoint), "/"),
	}, nil
}

func resolveS3Credentials(
	ctx context.Context,
	cfg config.S3Config,
	explicitProfile string,
	loadProfile func(string) awsProfileData,
	getenv func(string) string,
	now func() time.Time,
) (s3CredProvider, error) {
	// 1. isess-specific environment overrides.
	if ak, sk := strings.TrimSpace(getenv(EnvS3AccessKeyID)), strings.TrimSpace(getenv(EnvS3SecretAccessKey)); ak != "" || sk != "" {
		if ak == "" || sk == "" {
			return nil, fmt.Errorf("both %s and %s must be set when using ISESS_S3_* credentials", EnvS3AccessKeyID, EnvS3SecretAccessKey)
		}
		return staticS3CredProvider{creds: S3Credentials{
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			SessionToken:    strings.TrimSpace(getenv(EnvS3SessionToken)),
		}}, nil
	}

	// 2. Explicit credentials in [sync.s3] (static secret or secret_access_key_command).
	if cfg.AccessKeyID != "" || cfg.SecretAccessKey != "" || len(cfg.SecretAccessKeyCommand) > 0 {
		if cfg.AccessKeyID == "" {
			return nil, errors.New("sync.s3.access_key_id is required when secret_access_key or secret_access_key_command is set")
		}
		if cfg.SecretAccessKey != "" && len(cfg.SecretAccessKeyCommand) > 0 {
			return nil, errors.New("sync.s3: cannot set both secret_access_key and secret_access_key_command")
		}
		secret := cfg.SecretAccessKey
		if len(cfg.SecretAccessKeyCommand) > 0 {
			out, err := runS3CommandOutput(ctx, cfg.SecretAccessKeyCommand, "secret_access_key_command")
			if err != nil {
				return nil, err
			}
			secret = strings.TrimSpace(string(out))
			if secret == "" {
				return nil, errors.New("sync.s3.secret_access_key_command returned empty output")
			}
		}
		if secret == "" {
			return nil, errors.New("sync.s3.secret_access_key or secret_access_key_command is required when access_key_id is set")
		}
		return staticS3CredProvider{creds: S3Credentials{
			AccessKeyID:     cfg.AccessKeyID,
			SecretAccessKey: secret,
			SessionToken:    cfg.SessionToken,
		}}, nil
	}

	// 3. Explicit AWS shared profile in [sync.s3].
	if explicitProfile != "" {
		p := loadProfile(explicitProfile)
		prov, err := s3ProviderFromProfile(ctx, explicitProfile, p, now)
		if err != nil {
			return nil, err
		}
		if prov != nil {
			return prov, nil
		}
		return nil, fmt.Errorf("S3 credentials not found for AWS profile %q in ~/.aws/credentials or ~/.aws/config", explicitProfile)
	}

	// 4. Standard AWS environment variables.
	if ak, sk := strings.TrimSpace(getenv("AWS_ACCESS_KEY_ID")), strings.TrimSpace(getenv("AWS_SECRET_ACCESS_KEY")); ak != "" || sk != "" {
		if ak == "" || sk == "" {
			return nil, errors.New("both AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY must be set")
		}
		return staticS3CredProvider{creds: S3Credentials{
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			SessionToken:    strings.TrimSpace(getenv("AWS_SESSION_TOKEN")),
		}}, nil
	}

	// 5. Standard AWS shared credentials/config profile (AWS_PROFILE or "default").
	profName := s3FirstNonEmpty(getenv("AWS_PROFILE"), getenv("AWS_DEFAULT_PROFILE"), s3DefaultProfile)
	p := loadProfile(profName)
	prov, err := s3ProviderFromProfile(ctx, profName, p, now)
	if err != nil {
		return nil, err
	}
	if prov != nil {
		return prov, nil
	}

	return nil, errors.New("no S3 credentials found; configure [sync.s3] (profile, access_key_id + secret_access_key_command/secret_access_key), set ISESS_S3_ACCESS_KEY_ID/ISESS_S3_SECRET_ACCESS_KEY or AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, or configure ~/.aws/credentials")
}

func s3ProviderFromProfile(ctx context.Context, name string, p awsProfileData, now func() time.Time) (s3CredProvider, error) {
	if p.AccessKeyID != "" || p.SecretAccessKey != "" {
		if p.AccessKeyID == "" || p.SecretAccessKey == "" {
			return nil, fmt.Errorf("AWS profile %q has incomplete credentials (both aws_access_key_id and aws_secret_access_key are required)", name)
		}
		return staticS3CredProvider{creds: S3Credentials{
			AccessKeyID:     p.AccessKeyID,
			SecretAccessKey: p.SecretAccessKey,
			SessionToken:    p.SessionToken,
		}}, nil
	}
	if p.CredentialProcess != "" {
		prov := &s3CredentialProcessProvider{
			command: p.CredentialProcess,
			now:     now,
		}
		// Validate immediately so misconfigurations surface clearly at Open/New time.
		if _, err := prov.Resolve(ctx); err != nil {
			return nil, fmt.Errorf("AWS profile %q: %w", name, err)
		}
		return prov, nil
	}
	return nil, nil
}

type awsProfileData struct {
	AccessKeyID       string
	SecretAccessKey   string
	SessionToken      string
	CredentialProcess string
	Region            string
	EndpointURL       string
}

func loadAWSProfile(profile, home string, getenv func(string) string) awsProfileData {
	credsPath := strings.TrimSpace(getenv("AWS_SHARED_CREDENTIALS_FILE"))
	if credsPath != "" {
		credsPath = config.ExpandPathWith(credsPath, home)
	} else if home != "" {
		credsPath = filepath.Join(home, ".aws", "credentials")
	}

	configPath := strings.TrimSpace(getenv("AWS_CONFIG_FILE"))
	if configPath != "" {
		configPath = config.ExpandPathWith(configPath, home)
	} else if home != "" {
		configPath = filepath.Join(home, ".aws", "config")
	}

	var out awsProfileData
	if configPath != "" {
		if vals := readAWSINIProfile(configPath, profile, true); len(vals) > 0 {
			applyAWSProfileMap(&out, vals)
		}
	}
	if credsPath != "" {
		if vals := readAWSINIProfile(credsPath, profile, false); len(vals) > 0 {
			applyAWSProfileMap(&out, vals)
		}
	}
	return out
}

func applyAWSProfileMap(dst *awsProfileData, vals map[string]string) {
	if v := vals["aws_access_key_id"]; v != "" {
		dst.AccessKeyID = v
	}
	if v := vals["aws_secret_access_key"]; v != "" {
		dst.SecretAccessKey = v
	}
	if v := vals["aws_session_token"]; v != "" {
		dst.SessionToken = v
	}
	if v := vals["credential_process"]; v != "" {
		dst.CredentialProcess = v
	}
	if v := vals["region"]; v != "" {
		dst.Region = v
	}
	if v := vals["endpoint_url"]; v != "" {
		dst.EndpointURL = v
	}
}

func readAWSINIProfile(filePath, profile string, isConfigFile bool) map[string]string {
	f, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer f.Close()

	wantSections := []string{profile}
	if isConfigFile && profile != s3DefaultProfile {
		wantSections = []string{"profile " + profile, profile}
	}

	sections := make(map[string]map[string]string)
	var curSection string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		rawLine := sc.Text()
		// Skip indented nested sub-properties (e.g. `s3 =\n  addressing_style = path`).
		if len(rawLine) > 0 && (rawLine[0] == ' ' || rawLine[0] == '\t') {
			continue
		}
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			curSection = strings.TrimSpace(line[1 : len(line)-1])
			if strings.HasPrefix(curSection, "profile") && len(curSection) > len("profile") && (curSection[7] == ' ' || curSection[7] == '\t') {
				curSection = "profile " + strings.TrimSpace(curSection[7:])
			}
			continue
		}
		if curSection == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		if key == "" {
			continue
		}
		if sections[curSection] == nil {
			sections[curSection] = make(map[string]string)
		}
		sections[curSection][key] = val
	}

	for _, name := range wantSections {
		if m, ok := sections[name]; ok {
			return m
		}
	}
	return nil
}

func runS3CommandOutput(ctx context.Context, argv []string, label string) ([]byte, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, fmt.Errorf("%s is empty", label)
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, s3CommandTimeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("running %s %q: %w (%s)", label, argv[0], err, msg)
		}
		return nil, fmt.Errorf("running %s %q: %w", label, argv[0], err)
	}
	return stdout.Bytes(), nil
}

func splitS3ShellArgs(s string) ([]string, error) {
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

func s3FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if tv := strings.TrimSpace(v); tv != "" {
			return tv
		}
	}
	return ""
}
