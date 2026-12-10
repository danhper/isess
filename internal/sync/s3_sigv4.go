package sync

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	s3EmptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	s3SigV4Algorithm     = "AWS4-HMAC-SHA256"
	s3SigV4Service       = "s3"
	s3SigV4Terminator    = "aws4_request"
)

// signS3Request signs req using AWS Signature Version 4 for S3.
// payloadHash must be the lowercase hex SHA-256 of the request body
// (or s3EmptyPayloadSHA256 for empty bodies).
func signS3Request(req *http.Request, creds S3Credentials, region, payloadHash string, now time.Time) {
	utc := now.UTC()
	amzDate := utc.Format("20060102T150405Z")
	dateStamp := utc.Format("20060102")

	host := s3CanonicalHost(req)
	req.Host = host

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	} else {
		req.Header.Del("X-Amz-Security-Token")
	}
	req.Header.Del("Authorization")

	canonicalURI := s3CanonicalRequestURI(req.URL)
	canonicalQuery := s3CanonicalQueryString(req.URL.Query())
	canonicalHeaders, signedHeaders := s3CanonicalizeHeaders(req, host)

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/%s/%s", dateStamp, region, s3SigV4Service, s3SigV4Terminator)
	stringToSign := strings.Join([]string{
		s3SigV4Algorithm,
		amzDate,
		credentialScope,
		s3SHA256Hex([]byte(canonicalReq)),
	}, "\n")

	signingKey := s3DeriveSigningKey(creds.SecretAccessKey, dateStamp, region, s3SigV4Service)
	signature := hex.EncodeToString(s3HMACSHA256(signingKey, stringToSign))

	authHeader := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s3SigV4Algorithm, creds.AccessKeyID, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
}

func s3CanonicalHost(req *http.Request) string {
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme == "https" && strings.HasSuffix(host, ":443") {
		return strings.TrimSuffix(host, ":443")
	}
	if scheme == "http" && strings.HasSuffix(host, ":80") {
		return strings.TrimSuffix(host, ":80")
	}
	return host
}

func s3CanonicalRequestURI(u *url.URL) string {
	p := u.Path
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return awsURIEncode(p, false)
}

func s3CanonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type kv struct {
		k, v string
	}
	pairs := make([]kv, 0, len(q))
	for k, vals := range q {
		ek := awsURIEncode(k, true)
		if len(vals) == 0 {
			pairs = append(pairs, kv{k: ek, v: ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, kv{k: ek, v: awsURIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func s3CanonicalizeHeaders(req *http.Request, host string) (canonicalHeaders, signedHeaders string) {
	headers := map[string][]string{
		"host": {host},
	}
	for k, vals := range req.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "user-agent" || lk == "accept-encoding" || lk == "host" {
			continue
		}
		cleaned := make([]string, len(vals))
		for i, v := range vals {
			cleaned[i] = s3CollapseSpaces(strings.TrimSpace(v))
		}
		headers[lk] = append(headers[lk], cleaned...)
	}

	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteByte(':')
		sb.WriteString(strings.Join(headers[k], ","))
		sb.WriteByte('\n')
	}
	return sb.String(), strings.Join(keys, ";")
}

func s3CollapseSpaces(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	inSpace := false
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			if !inSpace {
				sb.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// awsURIEncode implements AWS SigV4 UriEncode (RFC 3986 unreserved characters
// A-Z, a-z, 0-9, '-', '_', '.', '~'; '/' is left unencoded when encodeSlash is false).
func awsURIEncode(s string, encodeSlash bool) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' ||
			(!encodeSlash && c == '/') {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('%')
			sb.WriteByte("0123456789ABCDEF"[c>>4])
			sb.WriteByte("0123456789ABCDEF"[c&0x0F])
		}
	}
	return sb.String()
}

func s3SHA256Hex(data []byte) string {
	if len(data) == 0 {
		return s3EmptyPayloadSHA256
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func s3HMACSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func s3DeriveSigningKey(secret, dateStamp, region, service string) []byte {
	kDate := s3HMACSHA256([]byte("AWS4"+secret), dateStamp)
	kRegion := s3HMACSHA256(kDate, region)
	kService := s3HMACSHA256(kRegion, service)
	return s3HMACSHA256(kService, s3SigV4Terminator)
}
