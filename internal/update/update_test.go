package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSemverParseAndCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.2.1", "v0.2.2", -1},
		{"v0.2.2", "v0.2.2", 0},
		{"v0.2.2", "0.2.2", 0},
		{"v0.3.0", "v0.2.9", 1},
		{"v1.0.0", "v0.99.99", 1},
		{"v0.3.0-alpha.1", "v0.3.0-alpha.2", -1},
		{"v0.3.0-alpha.2", "v0.3.0-alpha.10", -1},
		{"v0.3.0-alpha.1", "v0.3.0-beta.1", -1},
		{"v0.3.0-rc.1", "v0.3.0", -1},
		{"v0.3.0", "v0.3.0-rc.1", 1},
		{"v0.2.2+build.1", "v0.2.2+build.2", 0},
		{"v0.0.0-20261210184633-a91a022e1b2c+dirty", "v0.2.2", -1},
		{"v0.2.3-0.20261212000000-abcdef123456", "v0.2.2", 1},
		{"v0.2.3-0.20261212000000-abcdef123456", "v0.2.3", -1},
	}
	for _, tc := range cases {
		got, ok := CompareSemver(tc.a, tc.b)
		if !ok {
			t.Fatalf("CompareSemver(%q, %q) returned ok=false", tc.a, tc.b)
		}
		if got != tc.want {
			t.Errorf("CompareSemver(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}

	if _, ok := ParseSemver("dev"); ok {
		t.Fatalf("expected ParseSemver(\"dev\") to fail")
	}
	if _, ok := ParseSemver("v1.2"); ok {
		t.Fatalf("expected ParseSemver(\"v1.2\") to fail")
	}
	if _, ok := ParseSemver("v1.2.3-"); ok {
		t.Fatalf("expected ParseSemver(\"v1.2.3-\") to fail")
	}
}

func TestEvaluateUpdate(t *testing.T) {
	tests := []struct {
		cur, target     string
		explicit, force bool
		wantNeeded      bool
		wantStatus      string
	}{
		{"dev", "v0.2.2", false, false, true, "update available"},
		{"v0.2.1", "v0.2.2", false, false, true, "update available"},
		{"v0.2.2", "v0.2.2", false, false, false, "up to date"},
		{"v0.2.2", "v0.2.2", false, true, true, "reinstall"},
		{"v0.3.0", "v0.2.2", false, false, false, "newer than latest"},
		{"v0.3.0", "v0.2.2", true, false, true, "downgrade available"},
		{"v0.3.0", "v0.2.2", false, true, true, "downgrade available"},
	}
	for _, tc := range tests {
		got := EvaluateUpdate(tc.cur, tc.target, tc.explicit, tc.force)
		if got.UpdateNeeded != tc.wantNeeded || got.Status != tc.wantStatus {
			t.Errorf("EvaluateUpdate(%q, %q, explicit=%v, force=%v) = %+v, want needed=%v status=%q",
				tc.cur, tc.target, tc.explicit, tc.force, got, tc.wantNeeded, tc.wantStatus)
		}
	}
}

func TestParseChecksum(t *testing.T) {
	sum := strings.Repeat("a", 64)
	data := []byte("# comment\n" +
		strings.Repeat("b", 64) + "  other.tar.gz\n" +
		strings.ToUpper(sum) + "  *isess_v0.3.0_darwin_arm64.tar.gz\n")

	got, err := ParseChecksum(data, "isess_v0.3.0_darwin_arm64.tar.gz")
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	if got != sum {
		t.Fatalf("got %q, want %q", got, sum)
	}

	if _, err := ParseChecksum(data, "missing.tar.gz"); err == nil {
		t.Fatalf("expected error for missing file")
	}
}

func buildTarGz(t *testing.T, entries map[string][]byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for name, content := range entries {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o755,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(h[:])
}

func TestResolveReleaseModes(t *testing.T) {
	var seenAuthAPI bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer test-token" {
			seenAuthAPI = true
		}
		switch r.URL.Path {
		case "/repos/danhper/isess/releases/latest":
			_ = json.NewEncoder(w).Encode(Release{TagName: "v0.2.2", HTMLURL: "https://example/v0.2.2"})
		case "/repos/danhper/isess/releases/tags/v0.2.1":
			_ = json.NewEncoder(w).Encode(Release{TagName: "v0.2.1", HTMLURL: "https://example/v0.2.1"})
		case "/repos/danhper/isess/releases":
			_ = json.NewEncoder(w).Encode([]Release{
				{TagName: "v0.4.0-draft", Draft: true},
				{TagName: "v0.2.2"},
				{TagName: "v0.3.0-rc.1", Prerelease: true},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Client{
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
		Token:      "test-token",
	}

	rel, err := c.ResolveRelease(context.Background(), "", false)
	if err != nil || rel.TagName != "v0.2.2" {
		t.Fatalf("latest: rel=%+v err=%v", rel, err)
	}
	if !seenAuthAPI {
		t.Fatalf("expected Authorization header on API request")
	}

	rel, err = c.ResolveRelease(context.Background(), "0.2.1", false)
	if err != nil || rel.TagName != "v0.2.1" {
		t.Fatalf("explicit tag: rel=%+v err=%v", rel, err)
	}

	rel, err = c.ResolveRelease(context.Background(), "", true)
	if err != nil || rel.TagName != "v0.3.0-rc.1" {
		t.Fatalf("prerelease: rel=%+v err=%v", rel, err)
	}

	if _, err := c.ResolveRelease(context.Background(), "v9.9.9", false); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}
}

func TestResolveReleaseRateLimitMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	defer srv.Close()

	c := &Client{APIBaseURL: srv.URL, HTTPClient: srv.Client()}
	_, err := c.ResolveRelease(context.Background(), "", false)
	if err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Fatalf("expected rate limit hint with GITHUB_TOKEN, got: %v", err)
	}
}

func TestDownloadAndInstallEndToEndAndAuthIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script smoke test requires POSIX sh")
	}

	tag := "v0.3.0"
	archiveName := ArchiveName(tag, runtime.GOOS, runtime.GOARCH)
	newScript := []byte("#!/bin/sh\necho 'isess version v0.3.0'\n")
	tarBytes, sum := buildTarGz(t, map[string][]byte{
		"isess_" + tag + "_" + runtime.GOOS + "_" + runtime.GOARCH + "/isess":     newScript,
		"isess_" + tag + "_" + runtime.GOOS + "_" + runtime.GOARCH + "/README.md": []byte("readme"),
	})

	// Serve assets from a separate host (different port) to verify the API token
	// is NOT leaked to asset downloads.
	var assetGotAuth bool
	assetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			assetGotAuth = true
		}
		switch r.URL.Path {
		case "/" + archiveName:
			_, _ = w.Write(tarBytes)
		case "/checksums.txt":
			_, _ = w.Write([]byte(sum + "  " + archiveName + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer assetSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Release{
			TagName: tag,
			Assets: []Asset{
				{Name: archiveName, BrowserDownloadURL: assetSrv.URL + "/" + archiveName},
				{Name: "checksums.txt", BrowserDownloadURL: assetSrv.URL + "/checksums.txt"},
			},
		})
	}))
	defer apiSrv.Close()

	dir := t.TempDir()
	realBin := filepath.Join(dir, "isess-real")
	linkBin := filepath.Join(dir, "isess")
	if err := os.WriteFile(realBin, []byte("#!/bin/sh\necho 'isess version v0.2.2'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realBin, linkBin); err != nil {
		t.Fatal(err)
	}

	target, err := ResolveTargetBinary(linkBin)
	if err != nil {
		t.Fatalf("ResolveTargetBinary: %v", err)
	}
	resolvedExpected, _ := filepath.EvalSymlinks(realBin)
	if target != resolvedExpected {
		t.Fatalf("target = %q, want %q", target, resolvedExpected)
	}

	c := &Client{
		APIBaseURL: apiSrv.URL,
		HTTPClient: apiSrv.Client(),
		Token:      "secret-api-token",
	}
	rel, err := c.ResolveRelease(context.Background(), "", false)
	if err != nil {
		t.Fatalf("ResolveRelease: %v", err)
	}
	if err := c.DownloadAndInstall(context.Background(), rel, runtime.GOOS, runtime.GOARCH, target); err != nil {
		t.Fatalf("DownloadAndInstall: %v", err)
	}
	if assetGotAuth {
		t.Fatalf("Authorization token leaked to asset download server")
	}

	gotBytes, err := os.ReadFile(realBin)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, newScript) {
		t.Fatalf("replaced binary content = %q, want %q", string(gotBytes), string(newScript))
	}
	// Symlink should remain intact.
	info, err := os.Lstat(linkBin)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected symlink %s to remain intact", linkBin)
	}
}

func TestDownloadAndInstallChecksumMismatchLeavesOriginalIntact(t *testing.T) {
	tag := "v0.3.0"
	archiveName := ArchiveName(tag, runtime.GOOS, runtime.GOARCH)
	tarBytes, _ := buildTarGz(t, map[string][]byte{
		"isess_" + tag + "_" + runtime.GOOS + "_" + runtime.GOARCH + "/isess": []byte("new"),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + archiveName:
			_, _ = w.Write(tarBytes)
		case "/checksums.txt":
			_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  " + archiveName + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	bin := filepath.Join(dir, "isess")
	if err := os.WriteFile(bin, []byte("original"), 0o755); err != nil {
		t.Fatal(err)
	}

	c := &Client{APIBaseURL: srv.URL, HTTPClient: srv.Client()}
	rel := &Release{
		TagName: tag,
		Assets: []Asset{
			{Name: archiveName, BrowserDownloadURL: srv.URL + "/" + archiveName},
			{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/checksums.txt"},
		},
	}
	err := c.DownloadAndInstall(context.Background(), rel, runtime.GOOS, runtime.GOARCH, bin)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got: %v", err)
	}
	got, _ := os.ReadFile(bin)
	if string(got) != "original" {
		t.Fatalf("original binary was modified: %q", string(got))
	}
}

func TestDownloadAndInstallSmokeTestFailureAbortsReplacement(t *testing.T) {
	tag := "v0.3.0"
	archiveName := ArchiveName(tag, runtime.GOOS, runtime.GOARCH)
	tarBytes, sum := buildTarGz(t, map[string][]byte{
		"isess_" + tag + "_" + runtime.GOOS + "_" + runtime.GOARCH + "/isess": []byte("broken-binary"),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + archiveName:
			_, _ = w.Write(tarBytes)
		case "/checksums.txt":
			_, _ = w.Write([]byte(sum + "  " + archiveName + "\n"))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	bin := filepath.Join(dir, "isess")
	if err := os.WriteFile(bin, []byte("original"), 0o755); err != nil {
		t.Fatal(err)
	}

	c := &Client{
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
		SmokeTest: func(ctx context.Context, binPath string) error {
			return errors.New("exec format error")
		},
	}
	rel := &Release{
		TagName: tag,
		Assets: []Asset{
			{Name: archiveName, BrowserDownloadURL: srv.URL + "/" + archiveName},
			{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/checksums.txt"},
		},
	}
	err := c.DownloadAndInstall(context.Background(), rel, runtime.GOOS, runtime.GOARCH, bin)
	if err == nil || !strings.Contains(err.Error(), "verifying downloaded binary failed") {
		t.Fatalf("expected smoke test failure, got: %v", err)
	}
	got, _ := os.ReadFile(bin)
	if string(got) != "original" {
		t.Fatalf("original binary was overwritten despite smoke test failure")
	}
	// Ensure no leftover .isess-update-* temp files remain in dir.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("expected staged temp file to be cleaned up, dir entries: %d", len(entries))
	}
}

func TestExtractBinaryRejectsTraversalAndMissingChecksums(t *testing.T) {
	dir := t.TempDir()
	tarBytes, _ := buildTarGz(t, map[string][]byte{
		"../isess": []byte("evil"),
	})
	archivePath := filepath.Join(dir, "bad.tar.gz")
	if err := os.WriteFile(archivePath, tarBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractBinaryFromTarGz(archivePath, "isess", dir, 0o755); err == nil {
		t.Fatalf("expected error for path traversal archive")
	}

	rel := &Release{
		TagName: "v0.3.0",
		Assets: []Asset{
			{Name: ArchiveName("v0.3.0", "linux", "amd64"), BrowserDownloadURL: "https://example/a.tar.gz"},
		},
	}
	if _, _, err := FindAssets(rel, "linux", "amd64"); err == nil || !strings.Contains(err.Error(), "checksums.txt") {
		t.Fatalf("expected missing checksums.txt error, got: %v", err)
	}
}

func TestIsGoRunBinary(t *testing.T) {
	if !isGoRunBinary("/var/folders/xx/T/go-build12345/b001/exe/isess") {
		t.Fatalf("expected go-build exe path to be detected")
	}
	if isGoRunBinary("/Users/daniel/.local/bin/isess") {
		t.Fatalf("unexpected go-build detection for normal binary path")
	}
}
