package cli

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
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/daemon"
	"github.com/danhper/isess/internal/skill"
	"github.com/danhper/isess/internal/store"
	"github.com/danhper/isess/internal/update"
	"github.com/spf13/cobra"
)

func buildTestReleaseServer(t *testing.T, tag string, binBytes []byte) *httptest.Server {
	t.Helper()
	archiveName := update.ArchiveName(tag, runtime.GOOS, runtime.GOARCH)
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	hdr := &tar.Header{
		Name:     "isess_" + tag + "_" + runtime.GOOS + "_" + runtime.GOARCH + "/isess",
		Mode:     0o755,
		Size:     int64(len(binBytes)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binBytes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	tarData := buf.Bytes()
	sumBytes := sha256.Sum256(tarData)
	sum := hex.EncodeToString(sumBytes[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/danhper/isess/releases/latest", "/repos/danhper/isess/releases/tags/" + tag:
			_ = json.NewEncoder(w).Encode(update.Release{
				TagName: tag,
				HTMLURL: "https://github.com/danhper/isess/releases/tag/" + tag,
				Assets: []update.Asset{
					{Name: archiveName, BrowserDownloadURL: srv.URL + "/download/" + archiveName},
					{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/download/checksums.txt"},
				},
			})
		case "/download/" + archiveName:
			_, _ = w.Write(tarData)
		case "/download/checksums.txt":
			_, _ = w.Write([]byte(sum + "  " + archiveName + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSelfUpdateCheckReadOnly(t *testing.T) {
	srv := buildTestReleaseServer(t, "v0.3.0", []byte("new-bin"))
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	claudeSkill := filepath.Join(home, ".claude", "skills", "isess", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(claudeSkill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeSkill, []byte("old-skill"), 0o644); err != nil {
		t.Fatal(err)
	}

	flags := &appFlags{
		configPath: filepath.Join(tmp, "nonexistent-config.toml"),
		dbPath:     filepath.Join(tmp, "index.db"),
	}
	deps := selfUpdateDeps{
		currentVersion: func() string { return "v0.2.2" },
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		executable:     func() (string, error) { return filepath.Join(tmp, "isess"), nil },
		newClient: func(cur string) *update.Client {
			return &update.Client{APIBaseURL: srv.URL, HTTPClient: srv.Client()}
		},
		skillManager: func(cfg config.Config) (*skill.Manager, error) {
			return &skill.Manager{HomeDir: home, GOOS: "darwin", Content: []byte("new-skill")}, nil
		},
		inspectService: func(binPath, configPath, logDir string) (daemon.ServiceUpdateResult, error) {
			return daemon.ServiceUpdateResult{Installed: true, Action: "up to date", ServicePath: "/tmp/plist"}, nil
		},
	}

	cmd := newSelfUpdateCmdWithDeps(flags, deps)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--check", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	var rep selfUpdateReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, out.String())
	}
	if !rep.UpdateAvailable || rep.BinaryUpdated || rep.TargetVersion != "v0.3.0" || rep.CurrentVersion != "v0.2.2" {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if rep.Service == nil || rep.Service.Action != "up to date" {
		t.Fatalf("unexpected service status: %+v", rep.Service)
	}
	// Ensure --check did NOT modify the skill file or create the DB.
	gotSkill, _ := os.ReadFile(claudeSkill)
	if string(gotSkill) != "old-skill" {
		t.Fatalf("--check modified skill file")
	}
	if _, err := os.Stat(flags.dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--check created DB file")
	}
}

func TestSelfUpdateReplacesBinaryAndInvokesNewPostUpdate(t *testing.T) {
	newBinContent := []byte("#!/bin/sh\necho 'isess version v0.3.0'\n")
	srv := buildTestReleaseServer(t, "v0.3.0", newBinContent)

	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "isess")
	if err := os.WriteFile(binPath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.toml")
	dbPath := filepath.Join(tmp, "index.db")

	var invokedBin string
	var invokedArgs []string
	deps := selfUpdateDeps{
		currentVersion: func() string { return "v0.2.2" },
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		executable:     func() (string, error) { return binPath, nil },
		newClient: func(cur string) *update.Client {
			return &update.Client{
				APIBaseURL: srv.URL,
				HTTPClient: srv.Client(),
				SmokeTest:  func(ctx context.Context, p string) error { return nil },
			}
		},
		runCommand: func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			invokedBin = bin
			invokedArgs = append([]string(nil), args...)
			// Confirm the binary on disk was ALREADY replaced before --post-update runs!
			diskBytes, err := os.ReadFile(bin)
			if err != nil {
				return nil, nil, err
			}
			if !bytes.Equal(diskBytes, newBinContent) {
				t.Errorf("binary on disk not updated before post-update hook")
			}
			rep := postUpdateReport{
				Skills: []skill.ActionResult{
					{Agent: "claude", Action: "updated", SkillFile: "/home/u/.claude/skills/isess/SKILL.md"},
				},
				Service: &daemon.ServiceUpdateResult{
					Installed:   true,
					Action:      "restarted",
					ServicePath: "/home/u/Library/LaunchAgents/com.danhper.isess.plist",
				},
				DBMigrated: true,
			}
			raw, _ := json.Marshal(rep)
			return raw, nil, nil
		},
	}

	flags := &appFlags{configPath: cfgPath, dbPath: dbPath}
	cmd := newSelfUpdateCmdWithDeps(flags, deps)
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if invokedBin != binPath {
		t.Fatalf("post-update invoked %q, want %q", invokedBin, binPath)
	}
	wantArgs := []string{"self-update", "--post-update", "--binary-updated", "--json", "--config", cfgPath, "--db", dbPath}
	if !reflect.DeepEqual(invokedArgs, wantArgs) {
		t.Fatalf("post-update args = %v, want %v", invokedArgs, wantArgs)
	}

	text := out.String()
	for _, want := range []string{"Updated isess: v0.2.2 -> v0.3.0", "updated", "claude", "Service:   restarted"} {
		if !strings.Contains(text, want) {
			t.Errorf("output missing %q:\n%s", want, text)
		}
	}
}

func TestPostUpdateLocalUpdatesOnlyInstalledOutdatedSkillsAndSyncsServiceAndDB(t *testing.T) {
	// Skill discovery honours these; a developer shell may point them at a real account.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")

	// Install outdated skill for claude, up-to-date skill for codex, nothing for cursor/antigravity.
	claudeFile := filepath.Join(home, ".claude", "skills", "isess", "SKILL.md")
	codexFile := filepath.Join(home, ".codex", "skills", "isess", "SKILL.md")
	cursorDir := filepath.Join(home, ".cursor")
	for _, p := range []string{filepath.Dir(claudeFile), filepath.Dir(codexFile), cursorDir} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(claudeFile, []byte("old-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexFile, []byte("new-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create an existing DB so migration runs.
	dbPath := filepath.Join(tmp, "data", "index.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	var syncCalledWithUpdated bool
	deps := selfUpdateDeps{
		executable: func() (string, error) { return filepath.Join(tmp, "isess"), nil },
		skillManager: func(cfg config.Config) (*skill.Manager, error) {
			return &skill.Manager{HomeDir: home, GOOS: "darwin", Content: []byte("new-content")}, nil
		},
		syncService: func(binPath, configPath, logDir string, binaryUpdated bool) (daemon.ServiceUpdateResult, error) {
			syncCalledWithUpdated = binaryUpdated
			return daemon.ServiceUpdateResult{Installed: true, Action: "updated", ServicePath: "/tmp/svc"}, nil
		},
	}

	flags := &appFlags{
		configPath: filepath.Join(tmp, "config.toml"),
		dbPath:     dbPath,
	}
	cmd := newSelfUpdateCmdWithDeps(flags, deps)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--post-update", "--binary-updated", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute --post-update: %v", err)
	}

	var rep postUpdateReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal postUpdateReport: %v\n%s", err, out.String())
	}
	if !rep.DBMigrated {
		t.Fatalf("expected DBMigrated=true")
	}
	if !syncCalledWithUpdated || rep.Service == nil || rep.Service.Action != "updated" {
		t.Fatalf("unexpected service sync: called=%v rep=%+v", syncCalledWithUpdated, rep.Service)
	}

	// Verify claude was updated, codex was unchanged, and cursor was NOT installed.
	gotClaude, _ := os.ReadFile(claudeFile)
	if string(gotClaude) != "new-content" {
		t.Fatalf("claude skill = %q, want new-content", string(gotClaude))
	}
	if _, err := os.Stat(filepath.Join(cursorDir, "skills", "isess", "SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cursor skill should NOT have been installed when not previously installed")
	}
	actions := make(map[string]string)
	for _, r := range rep.Skills {
		actions[r.Agent] = r.Action
	}
	if actions["claude"] != "updated" || actions["codex"] != "unchanged" || len(actions) != 2 {
		t.Fatalf("skill actions = %+v, want claude=updated codex=unchanged", actions)
	}
}

func TestSelfUpdateAlreadyUpToDateStillRefreshesOutdatedSkill(t *testing.T) {
	// Skill discovery honours these; a developer shell may point them at a real account.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	srv := buildTestReleaseServer(t, "v0.3.0", []byte("unused"))
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	claudeFile := filepath.Join(home, ".claude", "skills", "isess", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(claudeFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeFile, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	var svcBinaryUpdated bool
	deps := selfUpdateDeps{
		currentVersion: func() string { return "v0.3.0" },
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		executable:     func() (string, error) { return filepath.Join(tmp, "isess"), nil },
		newClient: func(cur string) *update.Client {
			return &update.Client{APIBaseURL: srv.URL, HTTPClient: srv.Client()}
		},
		skillManager: func(cfg config.Config) (*skill.Manager, error) {
			return &skill.Manager{HomeDir: home, GOOS: "darwin", Content: []byte("fresh")}, nil
		},
		syncService: func(binPath, configPath, logDir string, binaryUpdated bool) (daemon.ServiceUpdateResult, error) {
			svcBinaryUpdated = binaryUpdated
			return daemon.ServiceUpdateResult{Installed: true, Action: "up to date", ServicePath: "/tmp/svc"}, nil
		},
	}

	flags := &appFlags{configPath: filepath.Join(tmp, "config.toml"), dbPath: filepath.Join(tmp, "index.db")}
	cmd := newSelfUpdateCmdWithDeps(flags, deps)
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if svcBinaryUpdated {
		t.Fatalf("expected binaryUpdated=false when binary was already up to date")
	}
	gotClaude, _ := os.ReadFile(claudeFile)
	if string(gotClaude) != "fresh" {
		t.Fatalf("expected stale skill to be refreshed, got %q", string(gotClaude))
	}
	if !strings.Contains(out.String(), "already up to date (v0.3.0)") {
		t.Fatalf("unexpected output:\n%s", out.String())
	}
}

func TestSelfUpdateDowngradeFallbackToLegacyCommands(t *testing.T) {
	srv := buildTestReleaseServer(t, "v0.2.2", []byte("legacy-bin"))
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "isess")
	if err := os.WriteFile(binPath, []byte("new-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	var calls [][]string
	deps := selfUpdateDeps{
		currentVersion: func() string { return "v0.3.0" },
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		executable:     func() (string, error) { return binPath, nil },
		newClient: func(cur string) *update.Client {
			return &update.Client{
				APIBaseURL: srv.URL,
				HTTPClient: srv.Client(),
				SmokeTest:  func(ctx context.Context, p string) error { return nil },
			}
		},
		runCommand: func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			calls = append(calls, append([]string(nil), args...))
			switch {
			case len(args) >= 1 && args[0] == "self-update":
				return nil, []byte(`error: unknown command "self-update" for "isess"`), errors.New("exit status 1")
			case len(args) >= 2 && args[0] == "skill" && args[1] == "status":
				raw, _ := json.Marshal([]skill.TargetStatus{
					{Agent: "claude", State: skill.StateOutdated, SkillFile: "/h/.claude/skills/isess/SKILL.md"},
					{Agent: "codex", State: skill.StateNotInstalled, SkillFile: "/h/.codex/skills/isess/SKILL.md"},
				})
				return raw, nil, nil
			case len(args) >= 2 && args[0] == "skill" && args[1] == "install":
				raw, _ := json.Marshal([]skill.ActionResult{
					{Agent: "claude", Action: "updated", SkillFile: "/h/.claude/skills/isess/SKILL.md"},
				})
				return raw, nil, nil
			case len(args) >= 2 && args[0] == "service" && args[1] == "status":
				return []byte("installed at /tmp/plist (state = running)\n"), nil, nil
			case len(args) >= 2 && args[0] == "service" && args[1] == "restart":
				return []byte("Restarted service: /tmp/plist\n"), nil, nil
			default:
				return nil, nil, errors.New("unexpected command")
			}
		},
	}

	flags := &appFlags{}
	cmd := newSelfUpdateCmdWithDeps(flags, deps)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--version", "v0.2.2", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute downgrade: %v", err)
	}

	var rep selfUpdateReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !rep.BinaryUpdated || rep.TargetVersion != "v0.2.2" {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if len(rep.Skills) != 1 || rep.Skills[0].Agent != "claude" || rep.Skills[0].Action != "updated" {
		t.Fatalf("unexpected skills: %+v", rep.Skills)
	}
	if rep.Service == nil || rep.Service.Action != "restarted" {
		t.Fatalf("unexpected service: %+v", rep.Service)
	}
	if len(calls) != 5 {
		t.Fatalf("expected 5 fallback calls, got %d: %+v", len(calls), calls)
	}
}

func TestSelfUpdateRejectsVersionWithPrerelease(t *testing.T) {
	cmd := newSelfUpdateCmdWithDeps(&appFlags{}, defaultSelfUpdateDeps())
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"--version", "v0.2.2", "--prerelease"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "cannot combine") {
		t.Fatalf("expected flag conflict error, got: %v", err)
	}
}

func TestSelfUpdatePostUpdatePartialErrorWritesReportAndReturnsError(t *testing.T) {
	srv := buildTestReleaseServer(t, "v0.3.0", []byte("new-bin"))
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "isess")
	if err := os.WriteFile(binPath, []byte("old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	deps := selfUpdateDeps{
		currentVersion: func() string { return "v0.2.2" },
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		executable:     func() (string, error) { return binPath, nil },
		newClient: func(cur string) *update.Client {
			return &update.Client{
				APIBaseURL: srv.URL,
				HTTPClient: srv.Client(),
				SmokeTest:  func(ctx context.Context, p string) error { return nil },
			}
		},
		runCommand: func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			rep := postUpdateReport{
				Skills: []skill.ActionResult{{Agent: "claude", Action: "updated", SkillFile: "/h/.claude/skills/isess/SKILL.md"}},
				Service: &daemon.ServiceUpdateResult{
					Installed:   true,
					Action:      "outdated",
					ServicePath: "/h/.config/systemd/user/isess.service",
				},
				Errors: []string{"updating background service: systemctl restart failed"},
			}
			raw, _ := json.Marshal(rep)
			return raw, []byte("error: updating background service: systemctl restart failed\n"), errors.New("exit status 1")
		},
	}

	cmd := newSelfUpdateCmdWithDeps(&appFlags{}, deps)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--json"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "systemctl restart failed") {
		t.Fatalf("expected post-update error, got: %v", err)
	}

	var rep selfUpdateReport
	if jerr := json.Unmarshal(out.Bytes(), &rep); jerr != nil {
		t.Fatalf("stdout should still be valid JSON on partial post-update failure: %v\n%s", jerr, out.String())
	}
	if !rep.BinaryUpdated || len(rep.Skills) != 1 || len(rep.Errors) != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
}

func TestSelfUpdateSkipFlagsForwardedToPostUpdate(t *testing.T) {
	srv := buildTestReleaseServer(t, "v0.3.0", []byte("new-bin"))
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "isess")
	if err := os.WriteFile(binPath, []byte("old-bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	var gotArgs []string
	deps := selfUpdateDeps{
		currentVersion: func() string { return "v0.2.2" },
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		executable:     func() (string, error) { return binPath, nil },
		newClient: func(cur string) *update.Client {
			return &update.Client{
				APIBaseURL: srv.URL,
				HTTPClient: srv.Client(),
				SmokeTest:  func(ctx context.Context, p string) error { return nil },
			}
		},
		runCommand: func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
			gotArgs = append([]string(nil), args...)
			raw, _ := json.Marshal(postUpdateReport{})
			return raw, nil, nil
		},
	}

	cmd := newSelfUpdateCmdWithDeps(&appFlags{}, deps)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--skip-skills", "--skip-service"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	want := []string{"self-update", "--post-update", "--binary-updated", "--json", "--skip-skills", "--skip-service"}
	if !reflect.DeepEqual(gotArgs, want) {
		t.Fatalf("forwarded args = %v, want %v", gotArgs, want)
	}
}

func TestSelfUpdateCustomizedServiceInteractivePrompt(t *testing.T) {
	t.Run("accept overwrite preserves parsed config", func(t *testing.T) {
		srv := buildTestReleaseServer(t, "v0.3.0", []byte("new-bin"))
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "isess")
		if err := os.WriteFile(binPath, []byte("old-bin"), 0o755); err != nil {
			t.Fatal(err)
		}

		var calls [][]string
		deps := selfUpdateDeps{
			currentVersion: func() string { return "v0.2.2" },
			goos:           runtime.GOOS,
			goarch:         runtime.GOARCH,
			executable:     func() (string, error) { return binPath, nil },
			newClient: func(cur string) *update.Client {
				return &update.Client{
					APIBaseURL: srv.URL,
					HTTPClient: srv.Client(),
					SmokeTest:  func(ctx context.Context, p string) error { return nil },
				}
			},
			isInteractive: func(cmd *cobra.Command) bool { return true },
			runCommand: func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
				calls = append(calls, append([]string(nil), args...))
				if len(args) > 0 && args[0] == "self-update" {
					rep := postUpdateReport{
						Service: &daemon.ServiceUpdateResult{
							Installed:   true,
							Action:      "restarted",
							Customized:  true,
							ServicePath: "/h/Library/LaunchAgents/com.danhper.isess.plist",
							ConfigPath:  "/h/custom/config.toml",
							Note:        "service file has local modifications; restarted without overwriting",
						},
					}
					raw, _ := json.Marshal(rep)
					return raw, nil, nil
				}
				return []byte("Installed and started service\n"), nil, nil
			},
		}

		cmd := newSelfUpdateCmdWithDeps(&appFlags{}, deps)
		var out bytes.Buffer
		cmd.SetIn(strings.NewReader("y\n"))
		cmd.SetOut(&out)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute: %v", err)
		}

		if len(calls) != 2 {
			t.Fatalf("expected post-update + service install calls, got %+v", calls)
		}
		wantInstall := []string{"--config", "/h/custom/config.toml", "service", "install"}
		if !reflect.DeepEqual(calls[1], wantInstall) {
			t.Fatalf("service install args = %v, want %v", calls[1], wantInstall)
		}
		if !strings.Contains(out.String(), "Service:   updated") {
			t.Fatalf("expected updated service output, got:\n%s", out.String())
		}
	})

	t.Run("decline overwrite keeps customized service", func(t *testing.T) {
		srv := buildTestReleaseServer(t, "v0.3.0", []byte("new-bin"))
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "isess")
		if err := os.WriteFile(binPath, []byte("old-bin"), 0o755); err != nil {
			t.Fatal(err)
		}

		var calls [][]string
		deps := selfUpdateDeps{
			currentVersion: func() string { return "v0.2.2" },
			goos:           runtime.GOOS,
			goarch:         runtime.GOARCH,
			executable:     func() (string, error) { return binPath, nil },
			newClient: func(cur string) *update.Client {
				return &update.Client{
					APIBaseURL: srv.URL,
					HTTPClient: srv.Client(),
					SmokeTest:  func(ctx context.Context, p string) error { return nil },
				}
			},
			isInteractive: func(cmd *cobra.Command) bool { return true },
			runCommand: func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
				calls = append(calls, append([]string(nil), args...))
				rep := postUpdateReport{
					Service: &daemon.ServiceUpdateResult{
						Installed:   true,
						Action:      "restarted",
						Customized:  true,
						Unparseable: true,
						ServicePath: "/h/Library/LaunchAgents/com.danhper.isess.plist",
						Note:        "service file could not be parsed (e.g. binary plist or custom format); restarted without overwriting",
					},
				}
				raw, _ := json.Marshal(rep)
				return raw, nil, nil
			},
		}

		cmd := newSelfUpdateCmdWithDeps(&appFlags{}, deps)
		var out bytes.Buffer
		cmd.SetIn(strings.NewReader("\n"))
		cmd.SetOut(&out)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute: %v", err)
		}

		if len(calls) != 1 {
			t.Fatalf("expected only post-update call when declining overwrite, got %+v", calls)
		}
		text := out.String()
		for _, want := range []string{"could not be parsed", "Overwrite it with the updated default template? [y/N]", "Service:   restarted", "isess service install"} {
			if !strings.Contains(text, want) {
				t.Errorf("output missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("non-interactive never prompts and keeps customized service", func(t *testing.T) {
		srv := buildTestReleaseServer(t, "v0.3.0", []byte("new-bin"))
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "isess")
		if err := os.WriteFile(binPath, []byte("old-bin"), 0o755); err != nil {
			t.Fatal(err)
		}

		var calls [][]string
		deps := selfUpdateDeps{
			currentVersion: func() string { return "v0.2.2" },
			goos:           runtime.GOOS,
			goarch:         runtime.GOARCH,
			executable:     func() (string, error) { return binPath, nil },
			newClient: func(cur string) *update.Client {
				return &update.Client{
					APIBaseURL: srv.URL,
					HTTPClient: srv.Client(),
					SmokeTest:  func(ctx context.Context, p string) error { return nil },
				}
			},
			isInteractive: func(cmd *cobra.Command) bool { return false },
			runCommand: func(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
				calls = append(calls, append([]string(nil), args...))
				rep := postUpdateReport{
					Service: &daemon.ServiceUpdateResult{
						Installed:   true,
						Action:      "restarted",
						Customized:  true,
						ServicePath: "/h/Library/LaunchAgents/com.danhper.isess.plist",
						Note:        "service file has local modifications; restarted without overwriting",
					},
				}
				raw, _ := json.Marshal(rep)
				return raw, nil, nil
			},
		}

		cmd := newSelfUpdateCmdWithDeps(&appFlags{}, deps)
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("execute: %v", err)
		}

		if len(calls) != 1 {
			t.Fatalf("expected only 1 call in non-interactive mode, got %+v", calls)
		}
		if strings.Contains(out.String(), "Overwrite") {
			t.Fatalf("unexpected prompt in non-interactive mode:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "restarted without overwriting") {
			t.Fatalf("expected non-interactive note:\n%s", out.String())
		}
	})
}
