// Package update resolves, downloads, verifies, and installs isess releases
// from GitHub Releases.
package update

import (
	"cmp"
	"strconv"
	"strings"
)

// Semver represents a parsed Semantic Version 2.0.0 tag.
type Semver struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
	Build      string
}

// NormalizeTag ensures a version tag has a leading "v" (e.g. "0.2.2" -> "v0.2.2").
func NormalizeTag(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		return "v" + s[1:]
	}
	return "v" + s
}

// ParseSemver parses a SemVer 2.0.0 string with an optional leading "v".
func ParseSemver(raw string) (Semver, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Semver{}, false
	}
	if s[0] == 'v' || s[0] == 'V' {
		s = s[1:]
	}

	var build string
	if base, b, ok := strings.Cut(s, "+"); ok {
		s = base
		build = b
	}

	var pre string
	if base, p, ok := strings.Cut(s, "-"); ok {
		if p == "" {
			return Semver{}, false
		}
		s = base
		pre = p
	}

	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Semver{}, false
	}
	major, ok1 := parseNonNegInt(parts[0])
	minor, ok2 := parseNonNegInt(parts[1])
	patch, ok3 := parseNonNegInt(parts[2])
	if !ok1 || !ok2 || !ok3 {
		return Semver{}, false
	}

	return Semver{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Prerelease: pre,
		Build:      build,
	}, true
}

func parseNonNegInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

// Compare returns -1 if v < other, 0 if v == other, or +1 if v > other
// following SemVer 2.0.0 precedence rules (ignoring build metadata).
func (v Semver) Compare(other Semver) int {
	if c := cmp.Compare(v.Major, other.Major); c != 0 {
		return c
	}
	if c := cmp.Compare(v.Minor, other.Minor); c != 0 {
		return c
	}
	if c := cmp.Compare(v.Patch, other.Patch); c != 0 {
		return c
	}
	switch {
	case v.Prerelease == "" && other.Prerelease == "":
		return 0
	case v.Prerelease == "":
		return 1
	case other.Prerelease == "":
		return -1
	default:
		return comparePrerelease(v.Prerelease, other.Prerelease)
	}
}

func comparePrerelease(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := min(len(pa), len(pb))
	for i := 0; i < n; i++ {
		if pa[i] == pb[i] {
			continue
		}
		na, okA := parseNonNegInt(pa[i])
		nb, okB := parseNonNegInt(pb[i])
		switch {
		case okA && okB:
			if c := cmp.Compare(na, nb); c != 0 {
				return c
			}
		case okA:
			// Numeric identifiers always have lower precedence than non-numeric.
			return -1
		case okB:
			return 1
		default:
			return strings.Compare(pa[i], pb[i])
		}
	}
	return cmp.Compare(len(pa), len(pb))
}

// CompareSemver parses and compares two version strings.
func CompareSemver(a, b string) (int, bool) {
	va, okA := ParseSemver(a)
	vb, okB := ParseSemver(b)
	if !okA || !okB {
		return 0, false
	}
	return va.Compare(vb), true
}

// CompareOutcome describes how the current version compares to the target release.
type CompareOutcome struct {
	UpdateNeeded bool
	Status       string // "update available", "up to date", "newer than latest", "downgrade available", "reinstall"
}

// EvaluateUpdate decides whether the binary should be replaced given the
// current version, target release tag, whether --version was explicitly
// specified, and whether --force is set.
func EvaluateUpdate(currentVersion, targetTag string, explicitVersion, force bool) CompareOutcome {
	c, ok := CompareSemver(currentVersion, targetTag)
	if !ok {
		// Current build is "dev" or non-semver: always offer update to release.
		return CompareOutcome{UpdateNeeded: true, Status: "update available"}
	}
	if force {
		if c == 0 {
			return CompareOutcome{UpdateNeeded: true, Status: "reinstall"}
		}
		if c > 0 {
			return CompareOutcome{UpdateNeeded: true, Status: "downgrade available"}
		}
		return CompareOutcome{UpdateNeeded: true, Status: "update available"}
	}
	switch {
	case c < 0:
		return CompareOutcome{UpdateNeeded: true, Status: "update available"}
	case c == 0:
		return CompareOutcome{UpdateNeeded: false, Status: "up to date"}
	default:
		if explicitVersion {
			return CompareOutcome{UpdateNeeded: true, Status: "downgrade available"}
		}
		return CompareOutcome{UpdateNeeded: false, Status: "newer than latest"}
	}
}
