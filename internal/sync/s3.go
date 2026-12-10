package sync

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/danhper/isess/internal/config"
)

const (
	s3DefaultMaxRetries  = 3
	s3DefaultBaseBackoff = 200 * time.Millisecond
)

// S3Store implements SyncStore backed by Amazon S3 or any S3-compatible object
// storage (Cloudflare R2, MinIO, Backblaze B2, DigitalOcean Spaces, Wasabi,
// Tigris, Garage, Ceph, etc.) using AWS Signature Version 4 and the S3 REST API.
type S3Store struct {
	bucket         string
	prefix         string // "" or "<cleaned>/"
	region         string
	endpoint       *url.URL
	forcePathStyle bool
	creds          s3CredProvider
	client         *http.Client
	now            func() time.Time
	maxRetries     int
	baseBackoff    time.Duration
}

// S3Option customizes S3Store construction (primarily for testing).
type S3Option func(*s3StoreOptions)

type s3StoreOptions struct {
	httpClient  *http.Client
	now         func() time.Time
	getenv      func(string) string
	homeDir     string
	maxRetries  int
	baseBackoff time.Duration
}

// WithS3HTTPClient overrides the HTTP client used for S3 requests.
func WithS3HTTPClient(c *http.Client) S3Option {
	return func(o *s3StoreOptions) { o.httpClient = c }
}

// WithS3Now overrides the clock used for SigV4 timestamps and credential expiry.
func WithS3Now(fn func() time.Time) S3Option {
	return func(o *s3StoreOptions) { o.now = fn }
}

// WithS3Getenv overrides environment variable lookup.
func WithS3Getenv(fn func(string) string) S3Option {
	return func(o *s3StoreOptions) { o.getenv = fn }
}

// WithS3HomeDir overrides the home directory used for ~/.aws/{credentials,config}.
func WithS3HomeDir(dir string) S3Option {
	return func(o *s3StoreOptions) { o.homeDir = dir }
}

// WithS3RetryConfig overrides retry attempts and base backoff duration.
func WithS3RetryConfig(maxRetries int, baseBackoff time.Duration) S3Option {
	return func(o *s3StoreOptions) {
		o.maxRetries = maxRetries
		o.baseBackoff = baseBackoff
	}
}

// NewS3Store creates an S3-compatible SyncStore from cfg.
func NewS3Store(ctx context.Context, cfg config.S3Config, opts ...S3Option) (*S3Store, error) {
	o := s3StoreOptions{
		now:         time.Now,
		maxRetries:  s3DefaultMaxRetries,
		baseBackoff: s3DefaultBaseBackoff,
	}
	for _, fn := range opts {
		fn(&o)
	}

	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		return nil, errors.New("sync.s3.bucket is required")
	}
	if strings.ContainsAny(bucket, "/\\ \t\r\n") {
		return nil, fmt.Errorf("invalid S3 bucket name %q", bucket)
	}

	resolved, err := resolveS3Settings(ctx, cfg, s3ResolverEnv{
		getenv:  o.getenv,
		homeDir: o.homeDir,
		now:     o.now,
	})
	if err != nil {
		return nil, err
	}

	customEndpoint := resolved.endpoint != ""
	endpointStr := resolved.endpoint
	if endpointStr == "" {
		endpointStr = fmt.Sprintf("https://s3.%s.amazonaws.com", resolved.region)
	}
	epURL, err := parseS3EndpointURL(endpointStr)
	if err != nil {
		return nil, fmt.Errorf("invalid S3 endpoint %q: %w", endpointStr, err)
	}

	forcePathStyle := false
	if cfg.ForcePathStyle != nil {
		forcePathStyle = *cfg.ForcePathStyle
	} else if customEndpoint {
		// Most S3-compatible providers (MinIO, R2, B2, Garage, Ceph, LocalStack)
		// work reliably with path-style URLs out of the box without wildcard DNS.
		forcePathStyle = true
	} else if strings.Contains(bucket, ".") {
		// Dotted bucket names fail wildcard TLS validation on *.s3.<region>.amazonaws.com.
		forcePathStyle = true
	}

	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if prefix != "" {
		prefix += "/"
	}

	client := o.httpClient
	if client == nil {
		client = defaultS3HTTPClient()
	}

	return &S3Store{
		bucket:         bucket,
		prefix:         prefix,
		region:         resolved.region,
		endpoint:       epURL,
		forcePathStyle: forcePathStyle,
		creds:          resolved.provider,
		client:         client,
		now:            o.now,
		maxRetries:     o.maxRetries,
		baseBackoff:    o.baseBackoff,
	}, nil
}

func defaultS3HTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	tr.TLSHandshakeTimeout = 15 * time.Second
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{
		Transport: tr,
		// Never auto-follow redirects: cross-host redirects drop Authorization headers
		// and fail on PUT requests. Handle 301/307 explicitly with clear region/endpoint errors.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func parseS3EndpointURL(raw string) (*url.URL, error) {
	candidate := strings.TrimRight(strings.TrimSpace(raw), "/")
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q (use http or https)", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("missing host")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u, nil
}

func cleanS3SyncKey(key string) (string, error) {
	clean := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(key)), "/")
	if clean == "" || clean == "." || strings.Contains(clean, "..") {
		return "", fmt.Errorf("invalid sync key %q", key)
	}
	return clean, nil
}

func (s *S3Store) objectKey(key string) (string, error) {
	clean, err := cleanS3SyncKey(key)
	if err != nil {
		return "", err
	}
	return s.prefix + clean, nil
}

func (s *S3Store) buildURL(objKey string, query url.Values) *url.URL {
	u := *s.endpoint
	var fullPath string
	if s.forcePathStyle {
		fullPath = joinS3URLPath(u.Path, s.bucket, objKey)
	} else {
		u.Host = s.bucket + "." + u.Host
		fullPath = joinS3URLPath(u.Path, objKey)
	}
	u.Path = fullPath
	u.RawPath = awsURIEncode(fullPath, false)
	if len(query) > 0 {
		u.RawQuery = s3CanonicalQueryString(query)
	}
	return &u
}

func joinS3URLPath(parts ...string) string {
	var segs []string
	for _, p := range parts {
		p = strings.Trim(p, "/")
		if p != "" {
			segs = append(segs, p)
		}
	}
	if len(segs) == 0 {
		return "/"
	}
	return "/" + strings.Join(segs, "/")
}

type s3ListBucketResult struct {
	Contents              []s3ListObject `xml:"Contents"`
	IsTruncated           bool           `xml:"IsTruncated"`
	NextContinuationToken string         `xml:"NextContinuationToken"`
	EncodingType          string         `xml:"EncodingType"`
}

type s3ListObject struct {
	Key          string `xml:"Key"`
	Size         int64  `xml:"Size"`
	LastModified string `xml:"LastModified"`
}

// List returns all objects under prefix, ordered by logical key.
func (s *S3Store) List(ctx context.Context, prefix string) ([]ObjectMeta, error) {
	cleanPrefix := strings.Trim(path.Clean("/"+strings.TrimSpace(prefix)), "/")
	if cleanPrefix == "." {
		cleanPrefix = ""
	}
	if strings.Contains(cleanPrefix, "..") {
		return nil, fmt.Errorf("invalid sync prefix %q", prefix)
	}

	s3Prefix := s.prefix + cleanPrefix

	var out []ObjectMeta
	var token string
	seenTokens := make(map[string]bool)

	for {
		q := url.Values{}
		q.Set("list-type", "2")
		if s3Prefix != "" {
			q.Set("prefix", s3Prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}

		reqURL := s.buildURL("", q)
		status, respHeaders, body, err := s.doRequest(ctx, http.MethodGet, reqURL, nil, "")
		if err != nil {
			return nil, fmt.Errorf("s3 list %q: %w", prefix, err)
		}
		if status < 200 || status >= 300 {
			return nil, s.formatHTTPError("list", prefix, status, respHeaders, body)
		}

		var res s3ListBucketResult
		if err := xml.Unmarshal(body, &res); err != nil {
			return nil, fmt.Errorf("s3 list %q: decoding XML response: %w", prefix, err)
		}

		for _, obj := range res.Contents {
			rawKey := obj.Key
			if strings.EqualFold(res.EncodingType, "url") {
				if unescaped, uerr := url.QueryUnescape(rawKey); uerr == nil {
					rawKey = unescaped
				}
			}
			if s.prefix != "" {
				if !strings.HasPrefix(rawKey, s.prefix) {
					continue
				}
				rawKey = strings.TrimPrefix(rawKey, s.prefix)
			}
			if rawKey == "" || strings.HasSuffix(rawKey, "/") {
				continue
			}
			// Enforce path-segment boundary matching (e.g. "v1/machines/m1" must not
			// match "v1/machines/m10/...") to stay consistent with FolderStore.
			if cleanPrefix != "" && rawKey != cleanPrefix && !strings.HasPrefix(rawKey, cleanPrefix+"/") {
				continue
			}
			var modTime time.Time
			if lm := strings.TrimSpace(obj.LastModified); lm != "" {
				if t, perr := time.Parse(time.RFC3339Nano, lm); perr == nil {
					modTime = t.UTC()
				} else if t, perr := time.Parse(time.RFC3339, lm); perr == nil {
					modTime = t.UTC()
				}
			}
			out = append(out, ObjectMeta{
				Key:     rawKey,
				Size:    obj.Size,
				ModTime: modTime,
			})
		}

		if !res.IsTruncated || res.NextContinuationToken == "" {
			break
		}
		if seenTokens[res.NextContinuationToken] {
			return nil, fmt.Errorf("s3 list %q: server returned repeating continuation token", prefix)
		}
		seenTokens[res.NextContinuationToken] = true
		token = res.NextContinuationToken
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Get reads the complete bytes of key, returning ErrNotFound if absent.
func (s *S3Store) Get(ctx context.Context, key string) ([]byte, error) {
	objKey, err := s.objectKey(key)
	if err != nil {
		return nil, err
	}
	reqURL := s.buildURL(objKey, nil)
	status, respHeaders, body, err := s.doRequest(ctx, http.MethodGet, reqURL, nil, "")
	if err != nil {
		return nil, fmt.Errorf("s3 get %q: %w", key, err)
	}
	if status == http.StatusNotFound {
		if code := parseS3ErrorCode(body); code == "NoSuchBucket" {
			return nil, s.formatHTTPError("get", key, status, respHeaders, body)
		}
		return nil, ErrNotFound
	}
	if status < 200 || status >= 300 {
		return nil, s.formatHTTPError("get", key, status, respHeaders, body)
	}
	return body, nil
}

// Put writes data to key.
func (s *S3Store) Put(ctx context.Context, key string, data []byte) error {
	objKey, err := s.objectKey(key)
	if err != nil {
		return err
	}
	reqURL := s.buildURL(objKey, nil)
	status, respHeaders, body, err := s.doRequest(ctx, http.MethodPut, reqURL, data, s3ContentTypeForKey(key))
	if err != nil {
		return fmt.Errorf("s3 put %q: %w", key, err)
	}
	if status < 200 || status >= 300 {
		return s.formatHTTPError("put", key, status, respHeaders, body)
	}
	return nil
}

// Delete removes key (idempotent if already absent).
func (s *S3Store) Delete(ctx context.Context, key string) error {
	objKey, err := s.objectKey(key)
	if err != nil {
		return err
	}
	reqURL := s.buildURL(objKey, nil)
	status, respHeaders, body, err := s.doRequest(ctx, http.MethodDelete, reqURL, nil, "")
	if err != nil {
		return fmt.Errorf("s3 delete %q: %w", key, err)
	}
	if status == http.StatusNotFound {
		if code := parseS3ErrorCode(body); code == "NoSuchBucket" {
			return s.formatHTTPError("delete", key, status, respHeaders, body)
		}
		return nil
	}
	if status < 200 || status >= 300 {
		return s.formatHTTPError("delete", key, status, respHeaders, body)
	}
	return nil
}

func s3ContentTypeForKey(key string) string {
	lower := strings.ToLower(key)
	switch {
	case strings.HasSuffix(lower, ".json"):
		return "application/json"
	case strings.HasSuffix(lower, ".gz"):
		return "application/gzip"
	default:
		return "application/octet-stream"
	}
}

func (s *S3Store) doRequest(ctx context.Context, method string, reqURL *url.URL, payload []byte, contentType string) (int, http.Header, []byte, error) {
	payloadHash := s3SHA256Hex(payload)

	attempts := s.maxRetries + 1
	if attempts < 1 {
		attempts = 1
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, nil, nil, err
		}
		if attempt > 0 {
			backoff := s.baseBackoff << (attempt - 1)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return 0, nil, nil, ctx.Err()
			case <-timer.C:
			}
		}

		creds, err := s.creds.Resolve(ctx)
		if err != nil {
			return 0, nil, nil, err
		}

		var bodyReader io.Reader
		if len(payload) > 0 {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, reqURL.String(), bodyReader)
		if err != nil {
			return 0, nil, nil, err
		}
		urlCopy := *reqURL
		req.URL = &urlCopy
		req.ContentLength = int64(len(payload))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		signS3Request(req, creds, s.region, payloadHash, s.now())

		resp, err := s.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, nil, ctx.Err()
			}
			lastErr = err
			if attempt < attempts-1 {
				continue
			}
			return 0, nil, nil, lastErr
		}

		respBody, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				return 0, nil, nil, ctx.Err()
			}
			lastErr = readErr
			if attempt < attempts-1 {
				continue
			}
			return 0, nil, nil, lastErr
		}

		if isS3RetryableStatus(resp.StatusCode) && attempt < attempts-1 {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		return resp.StatusCode, resp.Header, respBody, nil
	}
	return 0, nil, nil, lastErr
}

func isS3RetryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

type s3ErrorXML struct {
	Code     string `xml:"Code"`
	Message  string `xml:"Message"`
	Region   string `xml:"Region"`
	Endpoint string `xml:"Endpoint"`
}

func parseS3ErrorCode(body []byte) string {
	var e s3ErrorXML
	if err := xml.Unmarshal(body, &e); err == nil {
		return strings.TrimSpace(e.Code)
	}
	return ""
}

func (s *S3Store) formatHTTPError(op, key string, status int, headers http.Header, body []byte) error {
	var e s3ErrorXML
	_ = xml.Unmarshal(body, &e)

	code := strings.TrimSpace(e.Code)
	msg := strings.TrimSpace(e.Message)

	var detail string
	switch {
	case code != "" && msg != "":
		detail = fmt.Sprintf("%s: %s", code, msg)
	case code != "":
		detail = code
	case msg != "":
		detail = msg
	default:
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200] + "..."
		}
		if snippet != "" {
			detail = snippet
		} else {
			detail = http.StatusText(status)
		}
	}

	hintRegion := strings.TrimSpace(e.Region)
	if hintRegion == "" && headers != nil {
		hintRegion = strings.TrimSpace(headers.Get("X-Amz-Bucket-Region"))
	}
	hint := ""
	if hintRegion != "" && hintRegion != s.region {
		hint = fmt.Sprintf(" (bucket region is %q; set sync.s3.region = %q)", hintRegion, hintRegion)
	} else if ep := strings.TrimSpace(e.Endpoint); ep != "" {
		hint = fmt.Sprintf(" (endpoint: %s)", ep)
	}

	return fmt.Errorf("s3 %s %q (bucket=%s): HTTP %d %s%s", op, key, s.bucket, status, detail, hint)
}
