package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const launchdLabel = "com.danhper.isess"

// ServicePath returns the OS user-service unit/plist path.
func ServicePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist"), nil
	case "linux":
		return filepath.Join(home, ".config", "systemd", "user", "isess.service"), nil
	default:
		return "", fmt.Errorf("service management is not supported on %s", runtime.GOOS)
	}
}

// InstallService writes and loads a macOS launchd user agent or Linux systemd
// user service running `isess daemon`.
func InstallService(binPath, configPath, logDir string) (string, error) {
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
	svcPath, err := ServicePath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o755); err != nil {
		return "", err
	}

	switch runtime.GOOS {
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
		uid := fmt.Sprintf("gui/%d", os.Getuid())
		_ = exec.Command("launchctl", "bootout", uid, svcPath).Run()
		if out, err := exec.Command("launchctl", "bootstrap", uid, svcPath).CombinedOutput(); err != nil {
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
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		if out, err := exec.Command("systemctl", "--user", "enable", "--now", "isess.service").CombinedOutput(); err != nil {
			return svcPath, fmt.Errorf("systemctl enable failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return svcPath, nil
	default:
		return "", fmt.Errorf("unsupported OS %s", runtime.GOOS)
	}
}

// UninstallService stops and removes the OS user service.
func UninstallService() error {
	svcPath, err := ServicePath()
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		uid := fmt.Sprintf("gui/%d", os.Getuid())
		_ = exec.Command("launchctl", "bootout", uid, svcPath).Run()
	case "linux":
		_ = exec.Command("systemctl", "--user", "disable", "--now", "isess.service").Run()
	}
	if err := os.Remove(svcPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ServiceStatus returns a short status summary of the installed user service.
func ServiceStatus() (string, error) {
	svcPath, err := ServicePath()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(svcPath); os.IsNotExist(err) {
		return fmt.Sprintf("not installed (%s)", svcPath), nil
	}
	switch runtime.GOOS {
	case "darwin":
		uid := fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel)
		out, err := exec.Command("launchctl", "print", uid).CombinedOutput()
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
		out, _ := exec.Command("systemctl", "--user", "is-active", "isess.service").CombinedOutput()
		return fmt.Sprintf("installed at %s (%s)", svcPath, strings.TrimSpace(string(out))), nil
	default:
		return "unsupported", nil
	}
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
}
