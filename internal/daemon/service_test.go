package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type recordedCall struct {
	name string
	args []string
}

func TestRestartServiceNotInstalled(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			home := t.TempDir()
			var calls []recordedCall
			env := serviceEnv{
				goos:    goos,
				homeDir: func() (string, error) { return home, nil },
				getuid:  func() int { return 501 },
				runCombined: func(name string, args ...string) ([]byte, error) {
					calls = append(calls, recordedCall{name: name, args: args})
					return nil, nil
				},
			}

			_, err := env.restartService()
			if err == nil {
				t.Fatalf("expected error when service is not installed")
			}
			if !strings.Contains(err.Error(), "not installed") || !strings.Contains(err.Error(), "isess service install") {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(calls) != 0 {
				t.Fatalf("expected no system commands when service is not installed, got %+v", calls)
			}
		})
	}
}

func TestRestartServiceLinux(t *testing.T) {
	home := t.TempDir()
	svcPath := filepath.Join(home, ".config", "systemd", "user", systemdUnit)
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svcPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls []recordedCall
	env := serviceEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 1000 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	gotPath, err := env.restartService()
	if err != nil {
		t.Fatalf("restartService: %v", err)
	}
	if gotPath != svcPath {
		t.Fatalf("got path %q, want %q", gotPath, svcPath)
	}
	wantCalls := []recordedCall{
		{name: "systemctl", args: []string{"--user", "daemon-reload"}},
		{name: "systemctl", args: []string{"--user", "restart", systemdUnit}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestRestartServiceLinuxError(t *testing.T) {
	home := t.TempDir()
	svcPath := filepath.Join(home, ".config", "systemd", "user", systemdUnit)
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svcPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := serviceEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 1000 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[1] == "restart" {
				return []byte("Failed to restart isess.service\n"), errors.New("exit status 1")
			}
			return nil, nil
		},
	}

	_, err := env.restartService()
	if err == nil || !strings.Contains(err.Error(), "systemctl restart failed") || !strings.Contains(err.Error(), "Failed to restart isess.service") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRestartServiceDarwinLoaded(t *testing.T) {
	home := t.TempDir()
	svcPath := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svcPath, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls []recordedCall
	env := serviceEnv{
		goos:    "darwin",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	gotPath, err := env.restartService()
	if err != nil {
		t.Fatalf("restartService: %v", err)
	}
	if gotPath != svcPath {
		t.Fatalf("got path %q, want %q", gotPath, svcPath)
	}
	wantCalls := []recordedCall{
		{name: "launchctl", args: []string{"kickstart", "-k", "gui/501/" + launchdLabel}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestRestartServiceDarwinNotLoadedFallsBackToBootstrap(t *testing.T) {
	home := t.TempDir()
	svcPath := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svcPath, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls []recordedCall
	env := serviceEnv{
		goos:    "darwin",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			if len(args) > 0 && (args[0] == "kickstart" || args[0] == "print") {
				return []byte("Could not find service"), errors.New("exit status 113")
			}
			return nil, nil
		},
	}

	gotPath, err := env.restartService()
	if err != nil {
		t.Fatalf("restartService: %v", err)
	}
	if gotPath != svcPath {
		t.Fatalf("got path %q, want %q", gotPath, svcPath)
	}
	wantCalls := []recordedCall{
		{name: "launchctl", args: []string{"kickstart", "-k", "gui/501/" + launchdLabel}},
		{name: "launchctl", args: []string{"print", "gui/501/" + launchdLabel}},
		{name: "launchctl", args: []string{"bootstrap", "gui/501", svcPath}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestRestartServiceDarwinKickstartErrorWhenLoaded(t *testing.T) {
	home := t.TempDir()
	svcPath := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svcPath, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls []recordedCall
	env := serviceEnv{
		goos:    "darwin",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			if len(args) > 0 && args[0] == "kickstart" {
				return []byte("permission denied"), errors.New("exit status 1")
			}
			return []byte("state = running"), nil
		},
	}

	_, err := env.restartService()
	if err == nil || !strings.Contains(err.Error(), "launchctl kickstart failed") || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("unexpected error: %v", err)
	}
	wantCalls := []recordedCall{
		{name: "launchctl", args: []string{"kickstart", "-k", "gui/501/" + launchdLabel}},
		{name: "launchctl", args: []string{"print", "gui/501/" + launchdLabel}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestRestartServiceUnsupportedOS(t *testing.T) {
	env := serviceEnv{
		goos:    "windows",
		homeDir: func() (string, error) { return t.TempDir(), nil },
		getuid:  func() int { return 0 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			return nil, nil
		},
	}
	if _, err := env.restartService(); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("expected unsupported OS error, got: %v", err)
	}
}

func TestInstallServiceLinuxRestartsUnit(t *testing.T) {
	home := t.TempDir()
	logDir := filepath.Join(home, "logs")

	var calls []recordedCall
	env := serviceEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 1000 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	svcPath, err := env.installService("/usr/local/bin/isess", "", logDir)
	if err != nil {
		t.Fatalf("installService: %v", err)
	}
	if _, err := os.Stat(svcPath); err != nil {
		t.Fatalf("expected unit file at %s: %v", svcPath, err)
	}
	wantCalls := []recordedCall{
		{name: "systemctl", args: []string{"--user", "daemon-reload"}},
		{name: "systemctl", args: []string{"--user", "enable", systemdUnit}},
		{name: "systemctl", args: []string{"--user", "restart", systemdUnit}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestInstallServiceDarwinEnablesMaterializeDatalessFiles(t *testing.T) {
	home := t.TempDir()
	logDir := filepath.Join(home, "logs")

	var calls []recordedCall
	env := serviceEnv{
		goos:    "darwin",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	svcPath, err := env.installService("/Users/test/.local/bin/isess", "", logDir)
	if err != nil {
		t.Fatalf("installService: %v", err)
	}
	raw, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatalf("reading plist %s: %v", svcPath, err)
	}
	plist := string(raw)
	if !strings.Contains(plist, "<key>MaterializeDatalessFiles</key>\n  <true/>") {
		t.Fatalf("plist missing MaterializeDatalessFiles=true:\n%s", plist)
	}
	wantCalls := []recordedCall{
		{name: "launchctl", args: []string{"bootout", "gui/501", svcPath}},
		{name: "launchctl", args: []string{"bootstrap", "gui/501", svcPath}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestSyncServiceNotInstalled(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			home := t.TempDir()
			var calls []recordedCall
			env := serviceEnv{
				goos:    goos,
				homeDir: func() (string, error) { return home, nil },
				getuid:  func() int { return 501 },
				runCombined: func(name string, args ...string) ([]byte, error) {
					calls = append(calls, recordedCall{name: name, args: args})
					return nil, nil
				},
			}
			res, err := env.syncService("/usr/local/bin/isess", "", filepath.Join(home, "logs"), true)
			if err != nil {
				t.Fatalf("syncService: %v", err)
			}
			if res.Installed || res.Action != "not installed" {
				t.Fatalf("got %+v, want installed=false action='not installed'", res)
			}
			if len(calls) != 0 {
				t.Fatalf("expected no system calls, got %+v", calls)
			}
		})
	}
}

func TestSyncServiceDarwinUpdatesOutdatedPlistAndPreservesConfig(t *testing.T) {
	home := t.TempDir()
	binPath := filepath.Join(home, "bin", "isess")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	customLogDir := filepath.Join(home, "custom-logs")
	customConfig := filepath.Join(home, "my-config.toml")

	svcPath := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Old pre-stamp v0.1.0–v0.2.0 plist without MaterializeDatalessFiles.
	oldPlist := renderDarwinPlistBody(binPath, customConfig, customLogDir, false)
	if err := os.WriteFile(svcPath, []byte(oldPlist), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls []recordedCall
	env := serviceEnv{
		goos:    "darwin",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	// Inspect should report outdated without calling launchctl.
	insp, err := env.inspectService(binPath, "", filepath.Join(home, "default-logs"))
	if err != nil {
		t.Fatalf("inspectService: %v", err)
	}
	if !insp.Installed || insp.Action != "outdated" {
		t.Fatalf("inspectService = %+v, want installed=true action=outdated", insp)
	}
	if len(calls) != 0 {
		t.Fatalf("inspectService ran commands: %+v", calls)
	}

	// Sync should rewrite plist (preserving --config and customLogDir) and bootstrap.
	res, err := env.syncService(binPath, "", filepath.Join(home, "default-logs"), true)
	if err != nil {
		t.Fatalf("syncService: %v", err)
	}
	if !res.Installed || res.Action != "updated" {
		t.Fatalf("syncService = %+v, want installed=true action=updated", res)
	}
	raw, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatal(err)
	}
	plist := string(raw)
	if !strings.Contains(plist, "<key>MaterializeDatalessFiles</key>\n  <true/>") {
		t.Fatalf("updated plist missing MaterializeDatalessFiles:\n%s", plist)
	}
	if !strings.Contains(plist, "<string>--config</string>\n    <string>"+customConfig+"</string>") {
		t.Fatalf("updated plist did not preserve --config:\n%s", plist)
	}
	if !strings.Contains(plist, filepath.Join(customLogDir, "daemon.log")) {
		t.Fatalf("updated plist did not preserve StandardOutPath log dir:\n%s", plist)
	}
	wantCalls := []recordedCall{
		{name: "launchctl", args: []string{"bootout", "gui/501", svcPath}},
		{name: "launchctl", args: []string{"bootstrap", "gui/501", svcPath}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestSyncServiceDarwinUpToDateRestartVsNoOp(t *testing.T) {
	home := t.TempDir()
	binPath := filepath.Join(home, "isess")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(home, "logs")

	var calls []recordedCall
	env := serviceEnv{
		goos:    "darwin",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	if _, err := env.installService(binPath, "", logDir); err != nil {
		t.Fatal(err)
	}
	calls = nil

	// binaryUpdated=false -> up to date, no restart.
	res, err := env.syncService(binPath, "", logDir, false)
	if err != nil {
		t.Fatalf("syncService(false): %v", err)
	}
	if res.Action != "up to date" {
		t.Fatalf("action = %q, want 'up to date'", res.Action)
	}
	if len(calls) != 0 {
		t.Fatalf("expected no calls when up to date and binary not updated, got %+v", calls)
	}

	// binaryUpdated=true -> kickstart restart.
	res, err = env.syncService(binPath, "", logDir, true)
	if err != nil {
		t.Fatalf("syncService(true): %v", err)
	}
	if res.Action != "restarted" {
		t.Fatalf("action = %q, want 'restarted'", res.Action)
	}
	wantCalls := []recordedCall{
		{name: "launchctl", args: []string{"kickstart", "-k", "gui/501/" + launchdLabel}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestSyncServiceLinuxPreservesQuotedConfigAndRestarts(t *testing.T) {
	home := t.TempDir()
	binPath := filepath.Join(home, "my bin", "isess")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, "my config", "config.toml")

	var calls []recordedCall
	env := serviceEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 1000 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	svcPath, err := env.installService(binPath, cfgPath, filepath.Join(home, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	calls = nil

	// Sync without passing configPath should preserve cfgPath -> no rewrite, just restart.
	res, err := env.syncService(binPath, "", filepath.Join(home, "logs"), true)
	if err != nil {
		t.Fatalf("syncService: %v", err)
	}
	if res.Action != "restarted" {
		t.Fatalf("action = %q, want restarted", res.Action)
	}
	wantCalls := []recordedCall{
		{name: "systemctl", args: []string{"--user", "daemon-reload"}},
		{name: "systemctl", args: []string{"--user", "restart", systemdUnit}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}

	// Simulate an outdated managed unit (pre-stamp v0.1.0–v0.2.2) -> should rewrite preserving cfgPath and adding stamp.
	if err := os.WriteFile(svcPath, []byte(renderSystemdUnitBody(binPath, cfgPath)), 0o644); err != nil {
		t.Fatal(err)
	}
	calls = nil
	res, err = env.syncService(binPath, "", filepath.Join(home, "logs"), true)
	if err != nil {
		t.Fatalf("syncService outdated: %v", err)
	}
	if res.Action != "updated" {
		t.Fatalf("action = %q, want updated", res.Action)
	}
	raw, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "--config \""+cfgPath+"\"") {
		t.Fatalf("updated unit lost --config:\n%s", string(raw))
	}
	if hasStamp, valid := verifyManagedStamp("linux", raw); !hasStamp || !valid {
		t.Fatalf("expected valid managed stamp after update, got hasStamp=%v valid=%v\n%s", hasStamp, valid, string(raw))
	}
}

func TestSyncServiceSkipsDifferentExistingBinaryAndPreservesSymlink(t *testing.T) {
	home := t.TempDir()
	binA := filepath.Join(home, "isess-a")
	binB := filepath.Join(home, "isess-b")
	linkA := filepath.Join(home, "isess-link")
	if err := os.WriteFile(binA, []byte("a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binB, []byte("b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binA, linkA); err != nil {
		t.Fatal(err)
	}

	var calls []recordedCall
	env := serviceEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 1000 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	// Install service pointing to symlink linkA.
	svcPath, err := env.installService(linkA, "", filepath.Join(home, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	calls = nil

	// Syncing from binB (different existing binary) must skip without touching service.
	res, err := env.syncService(binB, "", filepath.Join(home, "logs"), true)
	if err != nil {
		t.Fatalf("syncService(binB): %v", err)
	}
	if !res.Installed || res.Action != "skipped" || !strings.Contains(res.Note, linkA) {
		t.Fatalf("got %+v, want skipped mentioning %s", res, linkA)
	}
	if len(calls) != 0 {
		t.Fatalf("expected no calls when skipped, got %+v", calls)
	}

	// Syncing from binA (target of linkA) matches via EvalSymlinks and preserves linkA!
	res, err = env.syncService(binA, "", filepath.Join(home, "logs"), true)
	if err != nil {
		t.Fatalf("syncService(binA): %v", err)
	}
	if res.Action != "restarted" || res.BinaryPath != linkA {
		t.Fatalf("got %+v, want restarted preserving symlink %s", res, linkA)
	}
	raw, _ := os.ReadFile(svcPath)
	if !strings.Contains(string(raw), linkA) {
		t.Fatalf("expected unit to preserve symlink %s:\n%s", linkA, string(raw))
	}

	// If binA + linkA are removed (broken service path), syncing from binB repairs it!
	_ = os.Remove(linkA)
	_ = os.Remove(binA)
	calls = nil
	res, err = env.syncService(binB, "", filepath.Join(home, "logs"), true)
	if err != nil {
		t.Fatalf("syncService(repair): %v", err)
	}
	if res.Action != "updated" || res.BinaryPath != binB {
		t.Fatalf("got %+v, want updated with %s", res, binB)
	}
}

func TestSyncServicePreservesHandEditedDarwinPlist(t *testing.T) {
	home := t.TempDir()
	binPath := filepath.Join(home, "isess")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(home, "logs")

	var calls []recordedCall
	env := serviceEnv{
		goos:    "darwin",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	svcPath, err := env.installService(binPath, "", logDir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(svcPath)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate user hand-editing the stamped plist to add EnvironmentVariables.
	customized := strings.Replace(
		string(raw),
		"</dict>",
		"  <key>EnvironmentVariables</key>\n  <dict><key>ISESS_PPROF</key><string>127.0.0.1:6061</string></dict>\n</dict>",
		1,
	)
	if err := os.WriteFile(svcPath, []byte(customized), 0o644); err != nil {
		t.Fatal(err)
	}
	calls = nil

	// Inspect should report customized without modifying anything.
	insp, err := env.inspectService(binPath, "", logDir)
	if err != nil {
		t.Fatalf("inspectService: %v", err)
	}
	if !insp.Installed || !insp.Customized || insp.Action != "customized" {
		t.Fatalf("inspectService = %+v, want customized", insp)
	}

	// Sync with binaryUpdated=false should leave it alone and not restart.
	res, err := env.syncService(binPath, "", logDir, false)
	if err != nil {
		t.Fatalf("syncService(false): %v", err)
	}
	if !res.Customized || res.Action != "customized" || len(calls) != 0 {
		t.Fatalf("syncService(false) = %+v calls=%+v", res, calls)
	}

	// Sync with binaryUpdated=true should restart WITHOUT overwriting the custom plist!
	res, err = env.syncService(binPath, "", logDir, true)
	if err != nil {
		t.Fatalf("syncService(true): %v", err)
	}
	if !res.Customized || res.Action != "restarted" {
		t.Fatalf("syncService(true) = %+v, want customized + restarted", res)
	}
	after, _ := os.ReadFile(svcPath)
	if string(after) != customized {
		t.Fatalf("hand-edited plist was overwritten!\ngot:\n%s\nwant:\n%s", string(after), customized)
	}
	wantCalls := []recordedCall{
		{name: "launchctl", args: []string{"kickstart", "-k", "gui/501/" + launchdLabel}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestSyncServicePreservesHandEditedLinuxUnit(t *testing.T) {
	home := t.TempDir()
	binPath := filepath.Join(home, "isess")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	var calls []recordedCall
	env := serviceEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 1000 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	svcPath, err := env.installService(binPath, "", filepath.Join(home, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(svcPath)
	customized := strings.Replace(string(raw), "Restart=on-failure\n", "Restart=on-failure\nEnvironment=ISESS_PPROF=127.0.0.1:6061\n", 1)
	if err := os.WriteFile(svcPath, []byte(customized), 0o644); err != nil {
		t.Fatal(err)
	}
	calls = nil

	res, err := env.syncService(binPath, "", filepath.Join(home, "logs"), true)
	if err != nil {
		t.Fatalf("syncService: %v", err)
	}
	if !res.Customized || res.Action != "restarted" {
		t.Fatalf("got %+v, want customized + restarted", res)
	}
	after, _ := os.ReadFile(svcPath)
	if string(after) != customized {
		t.Fatalf("hand-edited systemd unit was overwritten!")
	}
}

func TestSyncServicePreservesBinaryPlist(t *testing.T) {
	home := t.TempDir()
	binPath := filepath.Join(home, "isess")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	svcPath := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	binaryPlist := []byte("bplist00\x00\x01\x02\x03not-xml")
	if err := os.WriteFile(svcPath, binaryPlist, 0o644); err != nil {
		t.Fatal(err)
	}

	var calls []recordedCall
	env := serviceEnv{
		goos:    "darwin",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
		runCombined: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, recordedCall{name: name, args: args})
			return nil, nil
		},
	}

	// Must NOT overwrite binary plist; still restarts when binaryUpdated=true.
	res, err := env.syncService(binPath, "", filepath.Join(home, "logs"), true)
	if err != nil {
		t.Fatalf("syncService: %v", err)
	}
	if !res.Installed || !res.Customized || !res.Unparseable || res.Action != "restarted" {
		t.Fatalf("got %+v, want installed+customized+unparseable+restarted", res)
	}
	after, _ := os.ReadFile(svcPath)
	if string(after) != string(binaryPlist) {
		t.Fatalf("binary plist was overwritten!")
	}
	wantCalls := []recordedCall{
		{name: "launchctl", args: []string{"kickstart", "-k", "gui/501/" + launchdLabel}},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestSyncServiceAutoUpdatesFutureStampedTemplate(t *testing.T) {
	home := t.TempDir()
	binPath := filepath.Join(home, "isess")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(home, "logs")
	svcPath := filepath.Join(home, ".config", "systemd", "user", systemdUnit)
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate an unmodified file written by an older/future stamped template
	// (different body, but its embedded SHA-256 stamp matches that body).
	olderBody := "[Unit]\nDescription=older isess template\n\n[Service]\nExecStart=\"" + binPath + "\" daemon\n"
	stampedOlder := stampSystemdUnit(olderBody)
	if err := os.WriteFile(svcPath, []byte(stampedOlder), 0o644); err != nil {
		t.Fatal(err)
	}

	env := serviceEnv{
		goos:        "linux",
		homeDir:     func() (string, error) { return home, nil },
		getuid:      func() int { return 1000 },
		runCombined: func(name string, args ...string) ([]byte, error) { return nil, nil },
	}

	res, err := env.syncService(binPath, "", logDir, false)
	if err != nil {
		t.Fatalf("syncService: %v", err)
	}
	if res.Customized || res.Action != "updated" {
		t.Fatalf("got %+v, want non-customized updated", res)
	}
	after, _ := os.ReadFile(svcPath)
	if hasStamp, valid := verifyManagedStamp("linux", after); !hasStamp || !valid {
		t.Fatalf("updated unit missing valid stamp:\n%s", string(after))
	}
	if !strings.Contains(string(after), "Restart=on-failure") {
		t.Fatalf("expected new template body:\n%s", string(after))
	}
}
