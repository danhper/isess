package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	launchdLabel = "com.danhper.isess"
	systemdUnit  = "isess.service"
)

type serviceEnv struct {
	goos        string
	homeDir     func() (string, error)
	getuid      func() int
	runCombined func(name string, args ...string) ([]byte, error)
}

func defaultServiceEnv() serviceEnv {
	return serviceEnv{
		goos:    runtime.GOOS,
		homeDir: os.UserHomeDir,
		getuid:  os.Getuid,
		runCombined: func(name string, args ...string) ([]byte, error) {
			return exec.Command(name, args...).CombinedOutput()
		},
	}
}

// ServicePath returns the OS user-service unit/plist path.
func ServicePath() (string, error) {
	return defaultServiceEnv().servicePath()
}

func (e serviceEnv) servicePath() (string, error) {
	home, err := e.homeDir()
	if err != nil {
		return "", err
	}
	switch e.goos {
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist"), nil
	case "linux":
		return filepath.Join(home, ".config", "systemd", "user", systemdUnit), nil
	default:
		return "", fmt.Errorf("service management is not supported on %s", e.goos)
	}
}

// InstallService writes and loads a macOS launchd user agent or Linux systemd
// user service running `isess daemon`.
func InstallService(binPath, configPath, logDir string) (string, error) {
	return defaultServiceEnv().installService(binPath, configPath, logDir)
}

func (e serviceEnv) installService(binPath, configPath, logDir string) (string, error) {
	if binPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		binPath = exe
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return "", err
	}
	svcPath, err := e.servicePath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		return "", err
	}

	switch e.goos {
	case "darwin":
		argsXML := fmt.Sprintf("    <string>%s</string>\n    <string>daemon</string>\n", xmlEscape(binPath))
		if configPath != "" {
			argsXML += fmt.Sprintf("    <string>--config</string>\n    <string>%s</string>\n", xmlEscape(configPath))
		}
		logPath := filepath.Join(logDir, "daemon.log")
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
%s  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, launchdLabel, argsXML, xmlEscape(logPath), xmlEscape(logPath))
		if err := os.WriteFile(svcPath, []byte(plist), 0o644); err != nil {
			return "", err
		}
		uid := fmt.Sprintf("gui/%d", e.getuid())
		_, _ = e.runCombined("launchctl", "bootout", uid, svcPath)
		if out, err := e.runCombined("launchctl", "bootstrap", uid, svcPath); err != nil {
			return svcPath, fmt.Errorf("launchctl bootstrap failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return svcPath, nil

	case "linux":
		execLine := fmt.Sprintf("%q daemon", binPath)
		if configPath != "" {
			execLine += fmt.Sprintf(" --config %q", configPath)
		}
		unit := fmt.Sprintf(`[Unit]
Description=isess agent session indexer and sync daemon
After=network.target

[Service]
ExecStart=%s
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
`, execLine)
		if err := os.WriteFile(svcPath, []byte(unit), 0o644); err != nil {
			return "", err
		}
		_, _ = e.runCombined("systemctl", "--user", "daemon-reload")
		if out, err := e.runCombined("systemctl", "--user", "enable", systemdUnit); err != nil {
			return svcPath, fmt.Errorf("systemctl enable failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		if out, err := e.runCombined("systemctl", "--user", "restart", systemdUnit); err != nil {
			return svcPath, fmt.Errorf("systemctl restart failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return svcPath, nil
	default:
		return "", fmt.Errorf("unsupported OS %s", e.goos)
	}
}

// RestartService restarts an already-installed OS user service.
func RestartService() (string, error) {
	return defaultServiceEnv().restartService()
}

func (e serviceEnv) restartService() (string, error) {
	svcPath, err := e.servicePath()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(svcPath); err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("background service is not installed (%s); run `isess service install` first", svcPath)
		}
		return "", err
	}

	switch e.goos {
	case "darwin":
		uid := fmt.Sprintf("gui/%d", e.getuid())
		target := fmt.Sprintf("%s/%s", uid, launchdLabel)
		if out, err := e.runCombined("launchctl", "kickstart", "-k", target); err != nil {
			// If the plist exists on disk but isn't loaded yet, bootstrap it.
			if _, printErr := e.runCombined("launchctl", "print", target); printErr != nil {
				if bOut, bErr := e.runCombined("launchctl", "bootstrap", uid, svcPath); bErr != nil {
					return svcPath, fmt.Errorf("launchctl bootstrap failed: %w (%s)", bErr, strings.TrimSpace(string(bOut)))
				}
				return svcPath, nil
			}
			return svcPath, fmt.Errorf("launchctl kickstart failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return svcPath, nil

	case "linux":
		_, _ = e.runCombined("systemctl", "--user", "daemon-reload")
		if out, err := e.runCombined("systemctl", "--user", "restart", systemdUnit); err != nil {
			return svcPath, fmt.Errorf("systemctl restart failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return svcPath, nil

	default:
		return "", fmt.Errorf("service management is not supported on %s", e.goos)
	}
}

// UninstallService stops and removes the OS user service.
func UninstallService() error {
	return defaultServiceEnv().uninstallService()
}

func (e serviceEnv) uninstallService() error {
	svcPath, err := e.servicePath()
	if err != nil {
		return err
	}
	switch e.goos {
	case "darwin":
		uid := fmt.Sprintf("gui/%d", e.getuid())
		_, _ = e.runCombined("launchctl", "bootout", uid, svcPath)
	case "linux":
		_, _ = e.runCombined("systemctl", "--user", "disable", "--now", systemdUnit)
	}
	if err := os.Remove(svcPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ServiceStatus returns a short status summary of the installed user service.
func ServiceStatus() (string, error) {
	return defaultServiceEnv().serviceStatus()
}

func (e serviceEnv) serviceStatus() (string, error) {
	svcPath, err := e.servicePath()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(svcPath); os.IsNotExist(err) {
		return fmt.Sprintf("not installed (%s)", svcPath), nil
	}
	switch e.goos {
	case "darwin":
		uid := fmt.Sprintf("gui/%d/%s", e.getuid(), launchdLabel)
		out, err := e.runCombined("launchctl", "print", uid)
		if err != nil {
			return fmt.Sprintf("installed at %s (not loaded)", svcPath), nil
		}
		for _, line := range strings.Split(string(out), "\n") {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(t, "state =") || strings.HasPrefix(t, "pid =") {
				return fmt.Sprintf("installed at %s (%s)", svcPath, t), nil
			}
		}
		return fmt.Sprintf("installed & loaded (%s)", svcPath), nil
	case "linux":
		out, _ := e.runCombined("systemctl", "--user", "is-active", systemdUnit)
		return fmt.Sprintf("installed at %s (%s)", svcPath, strings.TrimSpace(string(out))), nil
	default:
		return "unsupported", nil
	}
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
}
