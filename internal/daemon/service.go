package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const (
	launchdLabel       = "com.danhper.isess"
	systemdUnit        = "isess.service"
	managedStampPrefix = "isess-managed sha256:"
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

func (e serviceEnv) renderService(binPath, configPath, logDir string) (string, error) {
	switch e.goos {
	case "darwin":
		body := renderDarwinPlistBody(binPath, configPath, logDir, true)
		return stampDarwinPlist(body), nil

	case "linux":
		body := renderSystemdUnitBody(binPath, configPath)
		return stampSystemdUnit(body), nil

	default:
		return "", fmt.Errorf("unsupported OS %s", e.goos)
	}
}

func renderDarwinPlistBody(binPath, configPath, logDir string, materializeDataless bool) string {
	argsXML := fmt.Sprintf("    <string>%s</string>\n    <string>daemon</string>\n", xmlEscape(binPath))
	if configPath != "" {
		argsXML += fmt.Sprintf("    <string>--config</string>\n    <string>%s</string>\n", xmlEscape(configPath))
	}
	logPath := filepath.Join(logDir, "daemon.log")
	materializeXML := ""
	if materializeDataless {
		materializeXML = "  <key>MaterializeDatalessFiles</key>\n  <true/>\n"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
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
%s  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, launchdLabel, argsXML, materializeXML, xmlEscape(logPath), xmlEscape(logPath))
}

func renderSystemdUnitBody(binPath, configPath string) string {
	execLine := fmt.Sprintf("%q daemon", binPath)
	if configPath != "" {
		execLine += fmt.Sprintf(" --config %q", configPath)
	}
	return fmt.Sprintf(`[Unit]
Description=isess agent session indexer and sync daemon
After=network.target

[Service]
ExecStart=%s
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
`, execLine)
}

func contentSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func stampDarwinPlist(body string) string {
	stamp := fmt.Sprintf("<!-- %s%s -->\n", managedStampPrefix, contentSHA256(body))
	const anchor = "<plist version=\"1.0\">\n"
	if idx := strings.Index(body, anchor); idx >= 0 {
		return body[:idx] + stamp + body[idx:]
	}
	return stamp + body
}

func stampSystemdUnit(body string) string {
	return fmt.Sprintf("# %s%s\n%s", managedStampPrefix, contentSHA256(body), body)
}

// verifyManagedStamp checks whether data carries a valid isess-managed SHA-256
// comment matching the rest of the file. Any hand-edit (or conversion to a
// binary plist) invalidates or removes the stamp.
func verifyManagedStamp(goos string, data []byte) (hasStamp bool, valid bool) {
	lines := strings.SplitAfter(string(data), "\n")
	stampIdx := -1
	var wantHex string

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		var candidate string
		switch goos {
		case "darwin":
			if strings.HasPrefix(trimmed, "<!-- "+managedStampPrefix) && strings.HasSuffix(trimmed, " -->") {
				candidate = strings.TrimSuffix(strings.TrimPrefix(trimmed, "<!-- "+managedStampPrefix), " -->")
			}
		case "linux":
			if strings.HasPrefix(trimmed, "# "+managedStampPrefix) {
				candidate = strings.TrimPrefix(trimmed, "# "+managedStampPrefix)
			}
		}
		if candidate == "" {
			continue
		}
		if stampIdx >= 0 {
			// Ambiguous duplicate stamp.
			return true, false
		}
		stampIdx = i
		wantHex = strings.TrimSpace(candidate)
	}

	if stampIdx < 0 {
		return false, false
	}
	if len(wantHex) != 64 {
		return true, false
	}
	if _, err := hex.DecodeString(wantHex); err != nil {
		return true, false
	}

	var b strings.Builder
	for i, line := range lines {
		if i == stampIdx {
			continue
		}
		b.WriteString(line)
	}
	return true, contentSHA256(b.String()) == strings.ToLower(wantHex)
}

// matchesLegacyServiceTemplate checks whether an unstamped file exactly matches
// one of the templates shipped by isess v0.1.0–v0.2.2 before hash comments
// were introduced.
func matchesLegacyServiceTemplate(goos string, data []byte, parsed parsedService, fallbackLogDir string) bool {
	content := string(data)
	switch goos {
	case "darwin":
		logDir := parsed.logDir
		if logDir == "" {
			logDir = fallbackLogDir
		}
		return content == renderDarwinPlistBody(parsed.binPath, parsed.configPath, logDir, true) ||
			content == renderDarwinPlistBody(parsed.binPath, parsed.configPath, logDir, false)
	case "linux":
		return content == renderSystemdUnitBody(parsed.binPath, parsed.configPath)
	default:
		return false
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

	rendered, err := e.renderService(binPath, configPath, logDir)
	if err != nil {
		return "", err
	}

	switch e.goos {
	case "darwin":
		if err := os.WriteFile(svcPath, []byte(rendered), 0o644); err != nil {
			return "", err
		}
		uid := fmt.Sprintf("gui/%d", e.getuid())
		_, _ = e.runCombined("launchctl", "bootout", uid, svcPath)
		if out, err := e.runCombined("launchctl", "bootstrap", uid, svcPath); err != nil {
			return svcPath, fmt.Errorf("launchctl bootstrap failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return svcPath, nil

	case "linux":
		if err := os.WriteFile(svcPath, []byte(rendered), 0o644); err != nil {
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

// ServiceUpdateResult describes the inspection or synchronization outcome of
// the OS background service during self-update.
type ServiceUpdateResult struct {
	Installed   bool   `json:"installed"`
	Action      string `json:"action"` // "not installed", "up to date", "outdated", "updated", "restarted", "customized", "skipped", "unsupported"
	Customized  bool   `json:"customized,omitempty"`
	Unparseable bool   `json:"unparseable,omitempty"`
	ServicePath string `json:"service_path,omitempty"`
	BinaryPath  string `json:"binary_path,omitempty"`
	ConfigPath  string `json:"config_path,omitempty"`
	Note        string `json:"note,omitempty"`
}

// InspectService checks whether the OS background service is installed and
// whether its service definition matches the current binary's template without
// modifying anything.
func InspectService(binPath, configPath, logDir string) (ServiceUpdateResult, error) {
	return defaultServiceEnv().inspectService(binPath, configPath, logDir)
}

// SyncService updates and reloads an installed OS background service if its
// definition is managed and outdated, or restarts it when binaryUpdated is
// true. Customized or unparseable service files are never overwritten
// automatically; when binaryUpdated is true they are restarted in place.
func SyncService(binPath, configPath, logDir string, binaryUpdated bool) (ServiceUpdateResult, error) {
	return defaultServiceEnv().syncService(binPath, configPath, logDir, binaryUpdated)
}

type servicePlan struct {
	res          ServiceUpdateResult
	targetBin    string
	targetConfig string
	targetLogDir string
	needsRewrite bool
	canRestart   bool
	canRewrite   bool
}

func (e serviceEnv) planServiceSync(binPath, configPath, logDir string) (servicePlan, error) {
	if e.goos != "darwin" && e.goos != "linux" {
		return servicePlan{
			res: ServiceUpdateResult{
				Installed: false,
				Action:    "unsupported",
				Note:      fmt.Sprintf("service management is not supported on %s", e.goos),
			},
		}, nil
	}

	if binPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return servicePlan{}, err
		}
		binPath = exe
	}

	svcPath, err := e.servicePath()
	if err != nil {
		return servicePlan{}, err
	}
	existingBytes, err := os.ReadFile(svcPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return servicePlan{
				res: ServiceUpdateResult{
					Installed:   false,
					Action:      "not installed",
					ServicePath: svcPath,
				},
			}, nil
		}
		return servicePlan{}, err
	}

	parsed, parseOK := parseInstalledService(e.goos, existingBytes)
	if !parseOK {
		return servicePlan{
			res: ServiceUpdateResult{
				Installed:   true,
				Action:      "customized",
				Customized:  true,
				Unparseable: true,
				ServicePath: svcPath,
				ConfigPath:  configPath,
				Note:        "service file could not be parsed (e.g. binary plist or custom format); left unchanged",
			},
			canRestart: true,
		}, nil
	}

	targetConfig := configPath
	if targetConfig == "" {
		targetConfig = parsed.configPath
	}
	targetLogDir := parsed.logDir
	if targetLogDir == "" {
		targetLogDir = logDir
	}

	targetBin := binPath
	if parsed.binPath != "" {
		if sameExecutablePath(parsed.binPath, binPath) {
			// Preserve the exact path recorded in the service file (e.g. a
			// stable symlink such as ~/.local/bin/isess).
			targetBin = parsed.binPath
		} else if _, statErr := os.Stat(parsed.binPath); statErr == nil {
			// Existing service points to a different binary that still exists;
			// avoid hijacking it unexpectedly.
			return servicePlan{
				res: ServiceUpdateResult{
					Installed:   true,
					Action:      "skipped",
					ServicePath: svcPath,
					BinaryPath:  parsed.binPath,
					ConfigPath:  parsed.configPath,
					Note:        fmt.Sprintf("service uses a different binary (%s); run `isess service install` to switch it to %s", parsed.binPath, binPath),
				},
			}, nil
		}
		// If parsed.binPath no longer exists on disk, repair it to binPath.
	}

	hasStamp, stampValid := verifyManagedStamp(e.goos, existingBytes)
	managedUnmodified := (hasStamp && stampValid) ||
		(!hasStamp && matchesLegacyServiceTemplate(e.goos, existingBytes, parsed, logDir))

	if !managedUnmodified {
		return servicePlan{
			res: ServiceUpdateResult{
				Installed:   true,
				Action:      "customized",
				Customized:  true,
				ServicePath: svcPath,
				BinaryPath:  targetBin,
				ConfigPath:  targetConfig,
				Note:        "service file has local modifications; left unchanged",
			},
			targetBin:    targetBin,
			targetConfig: targetConfig,
			targetLogDir: targetLogDir,
			canRestart:   true,
		}, nil
	}

	want, err := e.renderService(targetBin, targetConfig, targetLogDir)
	if err != nil {
		return servicePlan{}, err
	}
	needsRewrite := string(existingBytes) != want
	action := "up to date"
	if needsRewrite {
		action = "outdated"
	}
	return servicePlan{
		res: ServiceUpdateResult{
			Installed:   true,
			Action:      action,
			ServicePath: svcPath,
			BinaryPath:  targetBin,
			ConfigPath:  targetConfig,
		},
		targetBin:    targetBin,
		targetConfig: targetConfig,
		targetLogDir: targetLogDir,
		needsRewrite: needsRewrite,
		canRewrite:   true,
		canRestart:   true,
	}, nil
}

func (e serviceEnv) inspectService(binPath, configPath, logDir string) (ServiceUpdateResult, error) {
	plan, err := e.planServiceSync(binPath, configPath, logDir)
	if err != nil {
		return ServiceUpdateResult{}, err
	}
	return plan.res, nil
}

func (e serviceEnv) syncService(binPath, configPath, logDir string, binaryUpdated bool) (ServiceUpdateResult, error) {
	plan, err := e.planServiceSync(binPath, configPath, logDir)
	if err != nil {
		return ServiceUpdateResult{}, err
	}

	if plan.canRewrite && plan.needsRewrite {
		svcPath, err := e.installService(plan.targetBin, plan.targetConfig, plan.targetLogDir)
		if err != nil {
			plan.res.ServicePath = svcPath
			return plan.res, err
		}
		plan.res.ServicePath = svcPath
		plan.res.Action = "updated"
		return plan.res, nil
	}

	if plan.canRestart && binaryUpdated {
		svcPath, err := e.restartService()
		if err != nil {
			plan.res.ServicePath = svcPath
			return plan.res, err
		}
		plan.res.ServicePath = svcPath
		plan.res.Action = "restarted"
		if plan.res.Unparseable {
			plan.res.Note = "service file could not be parsed (e.g. binary plist or custom format); restarted without overwriting"
		} else if plan.res.Customized {
			plan.res.Note = "service file has local modifications; restarted without overwriting"
		}
		return plan.res, nil
	}

	return plan.res, nil
}

func sameExecutablePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	if errA == nil && errB == nil && filepath.Clean(ra) == filepath.Clean(rb) {
		return true
	}
	return false
}

type parsedService struct {
	binPath    string
	configPath string
	logDir     string
}

func parseInstalledService(goos string, data []byte) (parsedService, bool) {
	switch goos {
	case "darwin":
		return parseDarwinPlist(data)
	case "linux":
		binPath, configPath, ok := parseSystemdUnit(data)
		return parsedService{binPath: binPath, configPath: configPath}, ok
	default:
		return parsedService{}, false
	}
}

func parseDarwinPlist(data []byte) (parsedService, bool) {
	dec := xml.NewDecoder(strings.NewReader(string(data)))
	var currentKey string
	var inArgs bool
	var args []string
	var dictDepth int
	var logDir string

	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// Binary plist or malformed XML: fail closed rather than silently
			// treating missing fields as defaults.
			return parsedService{}, false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				dictDepth++
			case "key":
				if dictDepth == 1 {
					var k string
					if err := dec.DecodeElement(&k, &t); err != nil {
						return parsedService{}, false
					}
					currentKey = strings.TrimSpace(k)
				}
			case "array":
				if dictDepth == 1 && currentKey == "ProgramArguments" {
					inArgs = true
				}
			case "string":
				var val string
				if err := dec.DecodeElement(&val, &t); err != nil {
					return parsedService{}, false
				}
				if inArgs {
					args = append(args, val)
				} else if dictDepth == 1 && currentKey == "StandardOutPath" && val != "" {
					logDir = filepath.Dir(val)
					currentKey = ""
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "array":
				if inArgs {
					inArgs = false
					currentKey = ""
				}
			case "dict":
				if dictDepth > 0 {
					dictDepth--
				}
			}
		}
	}

	binPath, configPath := extractServiceArgs(args)
	if binPath == "" {
		return parsedService{}, false
	}
	return parsedService{binPath: binPath, configPath: configPath, logDir: logDir}, true
}

func parseSystemdUnit(data []byte) (binPath, configPath string, ok bool) {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "ExecStart=") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "ExecStart="))
		args := splitExecStart(val)
		binPath, configPath = extractServiceArgs(args)
		return binPath, configPath, binPath != ""
	}
	return "", "", false
}

func extractServiceArgs(args []string) (binPath, configPath string) {
	if len(args) == 0 {
		return "", ""
	}
	binPath = args[0]
	for i := 1; i < len(args); i++ {
		if args[i] == "--config" && i+1 < len(args) {
			configPath = args[i+1]
			break
		}
		if strings.HasPrefix(args[i], "--config=") {
			configPath = strings.TrimPrefix(args[i], "--config=")
			break
		}
	}
	return binPath, configPath
}

func splitExecStart(s string) []string {
	var out []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '"' {
			start := i
			i++
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				i++
			}
			raw := s[start:i]
			if unq, err := strconv.Unquote(raw); err == nil {
				out = append(out, unq)
			} else {
				out = append(out, strings.Trim(raw, `"`))
			}
			continue
		}
		start := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		out = append(out, s[start:i])
	}
	return out
}
