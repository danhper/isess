package agecrypt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

const (
	// KeychainService is the default service name used in macOS Keychain and Linux Secret Service.
	KeychainService = "isess-age-key"
	// KeychainAccount is the default account name used in macOS Keychain and Linux Secret Service.
	KeychainAccount = "isess"
)

// DefaultKeychainCommand returns the OS-specific identity_command for reading the
// age identity from the local keychain (macOS Keychain or Linux Secret Service).
func DefaultKeychainCommand() ([]string, error) {
	return DefaultKeychainCommandForOS(runtime.GOOS)
}

// DefaultKeychainCommandForOS returns the identity_command for the specified GOOS.
func DefaultKeychainCommandForOS(goos string) ([]string, error) {
	switch goos {
	case "darwin":
		return []string{"security", "find-generic-password", "-a", KeychainAccount, "-s", KeychainService, "-w"}, nil
	case "linux":
		return []string{"secret-tool", "lookup", "service", KeychainService, "account", KeychainAccount}, nil
	default:
		return nil, fmt.Errorf("OS keychain integration is not supported on %s (use identity_file or a custom identity_command)", goos)
	}
}

// KeychainAvailable reports whether the OS keychain CLI tool is installed on PATH.
func KeychainAvailable() bool {
	cmd, err := DefaultKeychainCommand()
	if err != nil || len(cmd) == 0 {
		return false
	}
	_, err = exec.LookPath(cmd[0])
	return err == nil
}

// StoreInKeychain stores an age secret key string (e.g. AGE-SECRET-KEY-1...) in
// macOS Keychain or Linux Secret Service without passing the secret on argv.
func StoreInKeychain(ctx context.Context, secret string) ([]string, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, errors.New("secret key is empty")
	}
	// Validate that secret is a single line so keychain storage is unambiguous.
	if strings.ContainsAny(secret, "\r\n") {
		return nil, errors.New("only single-line age identities (AGE-SECRET-KEY-1...) can be stored via --keychain; for multi-line keys use identity_file")
	}

	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("security"); err != nil {
			return nil, fmt.Errorf("macOS `security` CLI not found: %w", err)
		}
		// Use interactive mode (-i) over stdin so the secret never appears in process argv.
		cmd := exec.CommandContext(ctx, "security", "-i")
		stdinLine := fmt.Sprintf("add-generic-password -U -a %s -s %s -w %s\n", KeychainAccount, KeychainService, secret)
		cmd.Stdin = strings.NewReader(stdinLine)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("storing key in macOS Keychain: %w (%s)", err, strings.TrimSpace(out.String()))
		}
		return DefaultKeychainCommandForOS("darwin")

	case "linux":
		if _, err := exec.LookPath("secret-tool"); err != nil {
			return nil, fmt.Errorf("`secret-tool` not found (install libsecret-tools or use identity_file): %w", err)
		}
		cmd := exec.CommandContext(ctx, "secret-tool", "store",
			"--label=isess age sync encryption key",
			"service", KeychainService,
			"account", KeychainAccount,
		)
		cmd.Stdin = strings.NewReader(secret)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("storing key in Linux Secret Service: %w (%s)", err, strings.TrimSpace(out.String()))
		}
		return DefaultKeychainCommandForOS("linux")

	default:
		return nil, fmt.Errorf("OS keychain storage is not supported on %s", runtime.GOOS)
	}
}
