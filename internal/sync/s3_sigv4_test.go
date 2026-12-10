package sync

import (
	"bytes"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestSigV4OfficialAWSS3Vectors(t *testing.T) {
	creds := S3Credentials{
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	fixedTime := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

	t.Run("GET Object", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=0-9")
		signS3Request(req, creds, "us-east-1", s3EmptyPayloadSHA256, fixedTime)

		want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
		if got := req.Header.Get("Authorization"); got != want {
			t.Fatalf("Authorization mismatch:\ngot:  %s\nwant: %s", got, want)
		}
	})

	t.Run("PUT Object", func(t *testing.T) {
		body := []byte("Welcome to Amazon S3.")
		u := &url.URL{
			Scheme:  "https",
			Host:    "examplebucket.s3.amazonaws.com",
			Path:    "/test$file.text",
			RawPath: "/test%24file.text",
		}
		req, err := http.NewRequest(http.MethodPut, u.String(), bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.URL = u
		req.Header.Set("Date", "Fri, 24 May 2013 00:00:00 GMT")
		req.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
		signS3Request(req, creds, "us-east-1", s3SHA256Hex(body), fixedTime)

		want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class, Signature=98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"
		if got := req.Header.Get("Authorization"); got != want {
			t.Fatalf("Authorization mismatch:\ngot:  %s\nwant: %s", got, want)
		}
	})

	t.Run("GET Bucket List Objects", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
		if err != nil {
			t.Fatal(err)
		}
		signS3Request(req, creds, "us-east-1", s3EmptyPayloadSHA256, fixedTime)

		want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"
		if got := req.Header.Get("Authorization"); got != want {
			t.Fatalf("Authorization mismatch:\ngot:  %s\nwant: %s", got, want)
		}
	})
}

func TestSigV4SessionTokenAndPortHandling(t *testing.T) {
	creds := S3Credentials{
		AccessKeyID:     "AKIA_TEMP",
		SecretAccessKey: "secret_temp",
		SessionToken:    "tok-xyz-123",
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	req443, _ := http.NewRequest(http.MethodGet, "https://s3.example.com:443/bucket/key", nil)
	signS3Request(req443, creds, "auto", s3EmptyPayloadSHA256, now)
	if req443.Host != "s3.example.com" {
		t.Fatalf("expected :443 stripped, got Host=%q", req443.Host)
	}
	if req443.Header.Get("X-Amz-Security-Token") != "tok-xyz-123" {
		t.Fatalf("missing session token header")
	}
	if !strings.Contains(req443.Header.Get("Authorization"), "x-amz-security-token") {
		t.Fatalf("expected x-amz-security-token in SignedHeaders: %s", req443.Header.Get("Authorization"))
	}

	req9000, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9000/bucket/key", nil)
	signS3Request(req9000, creds, "us-east-1", s3EmptyPayloadSHA256, now)
	if req9000.Host != "127.0.0.1:9000" {
		t.Fatalf("expected :9000 preserved, got Host=%q", req9000.Host)
	}
}

func TestAWSURIEncode(t *testing.T) {
	if got := awsURIEncode("/v1/machines/a b/file+1~2_3-4.gz", false); got != "/v1/machines/a%20b/file%2B1~2_3-4.gz" {
		t.Fatalf("awsURIEncode(encodeSlash=false) = %q", got)
	}
	if got := awsURIEncode("a/b c", true); got != "a%2Fb%20c" {
		t.Fatalf("awsURIEncode(encodeSlash=true) = %q", got)
	}
}
