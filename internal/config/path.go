package config

import (
	"os"
	"path/filepath"
	"strings"
)

// ExpandPath expands leading ~ and $HOME / ${HOME} (as well as
// $XDG_CONFIG_HOME and $XDG_DATA_HOME) using the current user's home directory
// and environment. Unrelated $VAR sequences and ~otheruser prefixes are left
// unchanged.
func ExpandPath(p string) string {
	home, _ := os.UserHomeDir()
	return expandPathWithEnv(p, home, os.Getenv)
}

// ExpandPathWith expands leading ~ and $HOME / ${HOME} (as well as
// $XDG_CONFIG_HOME and $XDG_DATA_HOME) using home and the process environment.
// Unrelated $VAR sequences and ~otheruser prefixes are left unchanged.
func ExpandPathWith(p, home string) string {
	return expandPathWithEnv(p, home, os.Getenv)
}

func expandPathWithEnv(p, home string, getenv func(string) string) string {
	if p == "" {
		return p
	}
	cleanHome := ""
	if home != "" {
		cleanHome = filepath.Clean(home)
	}
	if cleanHome != "" {
		if p == "~" {
			return cleanHome
		}
		if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
			return filepath.Join(cleanHome, p[2:])
		}
	}
	if !strings.ContainsRune(p, '$') {
		return p
	}
	out, changed := expandAllowedVars(p, cleanHome, getenv)
	if !changed {
		return p
	}
	return filepath.Clean(out)
}

func expandAllowedVars(p, home string, getenv func(string) string) (string, bool) {
	var b strings.Builder
	changed := false
	for i := 0; i < len(p); {
		if p[i] == '$' {
			if i+1 < len(p) && p[i+1] == '{' {
				if closeIdx := strings.IndexByte(p[i+2:], '}'); closeIdx > 0 {
					name := p[i+2 : i+2+closeIdx]
					if val, ok := resolveAllowedVar(name, home, getenv); ok {
						b.WriteString(val)
						i = i + 2 + closeIdx + 1
						changed = true
						continue
					}
				}
			} else if i+1 < len(p) && isEnvIdentByte(p[i+1]) {
				end := i + 1
				for end < len(p) && isEnvIdentByte(p[end]) {
					end++
				}
				name := p[i+1 : end]
				if val, ok := resolveAllowedVar(name, home, getenv); ok {
					b.WriteString(val)
					i = end
					changed = true
					continue
				}
			}
		}
		b.WriteByte(p[i])
		i++
	}
	if !changed {
		return p, false
	}
	return b.String(), true
}

func resolveAllowedVar(name, home string, getenv func(string) string) (string, bool) {
	switch name {
	case "HOME":
		if home != "" {
			return home, true
		}
		return "", false
	case "XDG_CONFIG_HOME":
		return resolveXDGVar("XDG_CONFIG_HOME", home, getenv, ".config")
	case "XDG_DATA_HOME":
		return resolveXDGVar("XDG_DATA_HOME", home, getenv, ".local", "share")
	default:
		return "", false
	}
}

func resolveXDGVar(envKey, home string, getenv func(string) string, rel ...string) (string, bool) {
	if getenv != nil {
		if v := strings.TrimSpace(getenv(envKey)); v != "" {
			return expandPathWithEnv(v, home, nil), true
		}
	}
	if home != "" {
		return filepath.Join(append([]string{home}, rel...)...), true
	}
	return "", false
}

func isEnvIdentByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// ContractHome rewrites paths inside the current user's home directory to use
// a ~/ prefix (or ~ for the home directory itself). Paths outside the home
// directory or relative paths are returned unchanged.
func ContractHome(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return ContractHomeWith(p, home)
}

// ContractHomeWith rewrites paths inside home to use a ~/ prefix (or ~ for
// home itself). Paths outside home or relative paths are returned unchanged.
func ContractHomeWith(p, home string) string {
	if p == "" || home == "" {
		return p
	}
	cleanHome := filepath.Clean(home)
	if cleanHome == "." || cleanHome == string(filepath.Separator) {
		return p
	}
	expanded := ExpandPathWith(p, cleanHome)
	if !filepath.IsAbs(expanded) {
		return p
	}
	cleanP := filepath.Clean(expanded)
	if cleanP == cleanHome {
		return "~"
	}
	prefix := cleanHome + string(filepath.Separator)
	if strings.HasPrefix(cleanP, prefix) {
		rel := cleanP[len(prefix):]
		return "~/" + filepath.ToSlash(rel)
	}
	return p
}
