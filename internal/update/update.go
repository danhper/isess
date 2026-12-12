package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultRepo is the upstream GitHub repository publishing isess releases.
	DefaultRepo = "danhper/isess"
	// DefaultAPIBaseURL is the default GitHub REST API base URL.
	DefaultAPIBaseURL = "https://api.github.com"

	binaryName         = "isess"
	checksumsAssetName = "checksums.txt"

	maxAPIBytes       = 4 << 20   // 4 MiB
	maxChecksumsBytes = 1 << 20   // 1 MiB
	maxArchiveBytes   = 256 << 20 // 256 MiB
	maxBinaryBytes    = 256 << 20 // 256 MiB
)

// Release describes a GitHub Release returned by the GitHub REST API.
type Release struct {
	TagName    string  `json:"tag_name"`
	Name       string  `json:"name"`
	HTMLURL    string  `json:"html_url"`
	Prerelease bool    `json:"prerelease"`
	Draft      bool    `json:"draft"`
	Assets     []Asset `json:"assets"`
}

// Asset describes one downloadable asset attached to a GitHub Release.
type Asset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

// Client fetches release metadata and verified binaries from GitHub Releases.
type Client struct {
	Repo       string
	APIBaseURL string
	HTTPClient *http.Client
	UserAgent  string
	Token      string
	// SmokeTest optionally overrides the post-extraction executable check
	// before atomically replacing the installed binary.
	SmokeTest func(ctx context.Context, binPath string) error
}

// NewClient constructs a Client using default GitHub settings and any ambient
// GITHUB_TOKEN / GH_TOKEN environment variable.
func NewClient(currentVersion string) *Client {
	token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GH_TOKEN"))
	}
	ua := "isess"
	if v := strings.TrimSpace(currentVersion); v != "" {
		ua = "isess/" + v
	}
	return &Client{
		Repo:       DefaultRepo,
		APIBaseURL: DefaultAPIBaseURL,
		HTTPClient: &http.Client{Timeout: 5 * time.Minute},
		UserAgent:  ua,
		Token:      token,
	}
}

func (c *Client) repo() string {
	if strings.TrimSpace(c.Repo) != "" {
		return strings.Trim(strings.TrimSpace(c.Repo), "/")
	}
	return DefaultRepo
}

func (c *Client) apiBaseURL() string {
	if strings.TrimSpace(c.APIBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.APIBaseURL), "/")
	}
	return DefaultAPIBaseURL
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (c *Client) userAgent() string {
	if strings.TrimSpace(c.UserAgent) != "" {
		return c.UserAgent
	}
	return "isess"
}

func (c *Client) shouldSendAuth(rawURL string) bool {
	if c.Token == "" {
		return false
	}
	reqU, err1 := url.Parse(rawURL)
	apiU, err2 := url.Parse(c.apiBaseURL())
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(reqU.Host, apiU.Host)
}

func (c *Client) newRequest(ctx context.Context, rawURL string, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent())
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if c.shouldSendAuth(rawURL) {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return req, nil
}

// ResolveRelease queries GitHub Releases for either an explicit version tag,
// the latest stable release, or the newest release including prereleases.
func (c *Client) ResolveRelease(ctx context.Context, targetVersion string, includePrerelease bool) (*Release, error) {
	if strings.TrimSpace(targetVersion) != "" {
		tag := NormalizeTag(targetVersion)
		endpoint := fmt.Sprintf("%s/repos/%s/releases/tags/%s", c.apiBaseURL(), c.repo(), url.PathEscape(tag))
		rel, err := c.fetchSingleRelease(ctx, endpoint, fmt.Sprintf("release %s", tag))
		if err != nil {
			return nil, err
		}
		if rel.Draft {
			return nil, fmt.Errorf("release %s is a draft and cannot be installed", tag)
		}
		return rel, nil
	}

	if !includePrerelease {
		endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", c.apiBaseURL(), c.repo())
		return c.fetchSingleRelease(ctx, endpoint, "latest release")
	}

	endpoint := fmt.Sprintf("%s/repos/%s/releases?per_page=30", c.apiBaseURL(), c.repo())
	req, err := c.newRequest(ctx, endpoint, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, formatHTTPError("fetching releases", resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBytes))
	if err != nil {
		return nil, fmt.Errorf("reading releases response: %w", err)
	}
	var releases []Release
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("decoding releases response: %w", err)
	}

	var best *Release
	var bestSem Semver
	var bestHasSem bool
	for i := range releases {
		r := &releases[i]
		if r.Draft || strings.TrimSpace(r.TagName) == "" {
			continue
		}
		sv, ok := ParseSemver(r.TagName)
		if best == nil {
			best = r
			bestSem = sv
			bestHasSem = ok
			continue
		}
		if ok && (!bestHasSem || sv.Compare(bestSem) > 0) {
			best = r
			bestSem = sv
			bestHasSem = true
		}
	}
	if best == nil {
		return nil, fmt.Errorf("no published releases found for %s", c.repo())
	}
	return best, nil
}

func (c *Client) fetchSingleRelease(ctx context.Context, endpoint, label string) (*Release, error) {
	req, err := c.newRequest(ctx, endpoint, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", label, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%s not found in %s", label, c.repo())
	}
	if resp.StatusCode != http.StatusOK {
		return nil, formatHTTPError("fetching "+label, resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBytes))
	if err != nil {
		return nil, fmt.Errorf("reading %s response: %w", label, err)
	}
	var rel Release
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("decoding %s response: %w", label, err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return nil, fmt.Errorf("%s response missing tag_name", label)
	}
	return &rel, nil
}

func formatHTTPError(action string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(body))
	var apiErr struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &apiErr) == nil && strings.TrimSpace(apiErr.Message) != "" {
		msg = strings.TrimSpace(apiErr.Message)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		if strings.Contains(strings.ToLower(msg), "rate limit") || resp.Header.Get("X-RateLimit-Remaining") == "0" {
			return fmt.Errorf("%s: GitHub API rate limit exceeded (set GITHUB_TOKEN to raise the limit)", action)
		}
	}
	if msg != "" {
		return fmt.Errorf("%s: HTTP %d: %s", action, resp.StatusCode, msg)
	}
	return fmt.Errorf("%s: HTTP %d", action, resp.StatusCode)
}

// ArchiveName returns the release tarball filename for a given tag, OS, and arch.
func ArchiveName(tag, goos, goarch string) string {
	return fmt.Sprintf("isess_%s_%s_%s.tar.gz", tag, goos, goarch)
}

// FindAssets locates the platform release tarball and checksums.txt in rel.
func FindAssets(rel *Release, goos, goarch string) (archive Asset, checksums Asset, err error) {
	if rel == nil {
		return Asset{}, Asset{}, errors.New("nil release")
	}
	wantArchive := ArchiveName(rel.TagName, goos, goarch)
	var foundArchive, foundChecksums bool
	var available []string
	for _, a := range rel.Assets {
		if a.Name == wantArchive {
			archive = a
			foundArchive = true
		} else if a.Name == checksumsAssetName {
			checksums = a
			foundChecksums = true
		}
		if strings.HasPrefix(a.Name, "isess_") && strings.HasSuffix(a.Name, ".tar.gz") {
			available = append(available, a.Name)
		}
	}
	if !foundArchive {
		if len(available) > 0 {
			return Asset{}, Asset{}, fmt.Errorf("no prebuilt binary for %s/%s in release %s (available: %s); install from source with `go install github.com/danhper/isess/cmd/isess@%s`",
				goos, goarch, rel.TagName, strings.Join(available, ", "), rel.TagName)
		}
		return Asset{}, Asset{}, fmt.Errorf("release %s does not contain %s", rel.TagName, wantArchive)
	}
	if !foundChecksums {
		return Asset{}, Asset{}, fmt.Errorf("release %s is missing %s; refusing to install unverified binary", rel.TagName, checksumsAssetName)
	}
	return archive, checksums, nil
}

// ParseChecksum extracts the expected lowercase SHA-256 hex digest for filename
// from sha256sum / shasum output.
func ParseChecksum(data []byte, filename string) (string, error) {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name != filename {
			continue
		}
		if len(sum) != 64 {
			return "", fmt.Errorf("invalid SHA-256 checksum length for %s", filename)
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return "", fmt.Errorf("invalid SHA-256 checksum hex for %s: %w", filename, err)
		}
		return sum, nil
	}
	return "", fmt.Errorf("checksum for %s not found in %s", filename, checksumsAssetName)
}

// ResolveTargetBinary returns the real path of the binary to replace, resolving
// symlinks and rejecting temporary `go run` executables.
func ResolveTargetBinary(exePath string) (string, error) {
	if strings.TrimSpace(exePath) == "" {
		var err error
		exePath, err = os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolving current executable path: %w", err)
		}
	}
	resolved, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		return "", fmt.Errorf("resolving executable symlinks for %s: %w", exePath, err)
	}
	if isGoRunBinary(resolved) {
		return "", fmt.Errorf("cannot self-update a temporary `go run` binary (%s); build or install `isess` first", resolved)
	}
	return resolved, nil
}

func isGoRunBinary(p string) bool {
	sep := string(filepath.Separator)
	return strings.Contains(p, sep+"go-build") && strings.Contains(p, sep+"exe"+sep)
}

// DownloadAndInstall downloads the release asset for goos/goarch, verifies its
// SHA-256 checksum against checksums.txt, extracts the isess binary, smoke-tests
// it, and atomically replaces targetPath.
func (c *Client) DownloadAndInstall(ctx context.Context, rel *Release, goos, goarch, targetPath string) error {
	archiveAsset, checksumsAsset, err := FindAssets(rel, goos, goarch)
	if err != nil {
		return err
	}

	checksumData, err := c.downloadBytes(ctx, checksumsAsset.BrowserDownloadURL, maxChecksumsBytes)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", checksumsAsset.Name, err)
	}
	wantSum, err := ParseChecksum(checksumData, archiveAsset.Name)
	if err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp("", "isess-update-*")
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	archivePath := filepath.Join(tmpDir, archiveAsset.Name)
	gotSum, err := c.downloadToFile(ctx, archiveAsset.BrowserDownloadURL, archivePath, maxArchiveBytes)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", archiveAsset.Name, err)
	}
	if gotSum != wantSum {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", archiveAsset.Name, gotSum, wantSum)
	}

	// Stage the extracted binary directly inside targetPath's directory so the
	// final os.Rename is atomic and stays on the same filesystem.
	targetDir := filepath.Dir(targetPath)
	mode := os.FileMode(0o755)
	if info, statErr := os.Stat(targetPath); statErr == nil {
		mode = info.Mode().Perm() | 0o100
	}

	stagedPath, err := extractBinaryFromTarGz(archivePath, binaryName, targetDir, mode)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("permission denied writing to %s (re-run with appropriate permissions or install isess in a user-writable directory such as ~/.local/bin): %w", targetDir, err)
		}
		return err
	}
	cleanupStaged := true
	defer func() {
		if cleanupStaged {
			_ = os.Remove(stagedPath)
		}
	}()

	smoke := c.SmokeTest
	if smoke == nil {
		smoke = defaultSmokeTest
	}
	if err := smoke(ctx, stagedPath); err != nil {
		return fmt.Errorf("verifying downloaded binary failed: %w", err)
	}

	if err := os.Rename(stagedPath, targetPath); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("permission denied replacing %s (re-run with appropriate permissions or install isess in a user-writable directory such as ~/.local/bin): %w", targetPath, err)
		}
		return fmt.Errorf("replacing %s: %w", targetPath, err)
	}
	cleanupStaged = false
	return nil
}

func defaultSmokeTest(ctx context.Context, binPath string) error {
	out, err := exec.CommandContext(ctx, binPath, "--version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s --version exited with error: %w (%s)", binPath, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (c *Client) downloadBytes(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	req, err := c.newRequest(ctx, rawURL, "")
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, formatHTTPError("downloading "+rawURL, resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds maximum allowed size (%d bytes)", limit)
	}
	return data, nil
}

func (c *Client) downloadToFile(ctx context.Context, rawURL, dstPath string, limit int64) (string, error) {
	req, err := c.newRequest(ctx, rawURL, "")
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", formatHTTPError("downloading "+rawURL, resp)
	}

	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	limited := io.LimitReader(resp.Body, limit+1)
	n, err := io.Copy(io.MultiWriter(f, h), limited)
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", fmt.Errorf("archive exceeds maximum allowed size (%d bytes)", limit)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func extractBinaryFromTarGz(archivePath, wantName, stageDir string, mode os.FileMode) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("opening archive: %w", err)
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("decompressing archive: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("reading archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		clean := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if clean == "." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/../") {
			continue
		}
		parts := strings.Split(clean, "/")
		if len(parts) > 2 || parts[len(parts)-1] != wantName {
			continue
		}

		tmp, err := os.CreateTemp(stageDir, ".isess-update-*")
		if err != nil {
			return "", fmt.Errorf("creating staged binary in %s: %w", stageDir, err)
		}
		tmpPath := tmp.Name()
		n, copyErr := io.Copy(tmp, io.LimitReader(tr, maxBinaryBytes+1))
		if copyErr != nil {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("extracting %s: %w", wantName, copyErr)
		}
		if n == 0 {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("extracted %s binary is empty", wantName)
		}
		if n > maxBinaryBytes {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("extracted %s binary exceeds maximum allowed size", wantName)
		}
		if err := tmp.Chmod(mode); err != nil {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("chmod staged binary: %w", err)
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("syncing staged binary: %w", err)
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("closing staged binary: %w", err)
		}
		return tmpPath, nil
	}

	return "", fmt.Errorf("binary %q not found in archive %s", wantName, filepath.Base(archivePath))
}
