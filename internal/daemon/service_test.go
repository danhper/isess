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
