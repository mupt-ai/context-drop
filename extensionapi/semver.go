package extensionapi

import (
	"fmt"
	"strconv"
	"strings"
)

// Semver is a parsed MAJOR.MINOR.PATCH semantic version (with optional prerelease).
type Semver struct {
	Major int
	Minor int
	Patch int
	Pre   string
}

// ParseSemver parses a semantic version such as "1.2.3" or "v1.2.3-beta.1".
func ParseSemver(s string) (Semver, error) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "v"))
	if s == "" {
		return Semver{}, fmt.Errorf("empty version")
	}
	// Strip build metadata (+...).
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Semver{}, fmt.Errorf("want MAJOR.MINOR.PATCH, got %q", s)
	}
	maj, err := parseNonNegInt(parts[0])
	if err != nil {
		return Semver{}, fmt.Errorf("major version: %w", err)
	}
	min, err := parseNonNegInt(parts[1])
	if err != nil {
		return Semver{}, fmt.Errorf("minor version: %w", err)
	}
	pat, err := parseNonNegInt(parts[2])
	if err != nil {
		return Semver{}, fmt.Errorf("patch version: %w", err)
	}
	return Semver{Major: maj, Minor: min, Patch: pat, Pre: pre}, nil
}

func parseNonNegInt(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty number")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid number %q", s)
	}
	return n, nil
}

// Compare returns -1 if v < other, 0 if equal, or +1 if v > other.
func (v Semver) Compare(other Semver) int {
	if v.Major != other.Major {
		if v.Major < other.Major {
			return -1
		}
		return 1
	}
	if v.Minor != other.Minor {
		if v.Minor < other.Minor {
			return -1
		}
		return 1
	}
	if v.Patch != other.Patch {
		if v.Patch < other.Patch {
			return -1
		}
		return 1
	}
	switch {
	case v.Pre == other.Pre:
		return 0
	case v.Pre == "":
		return 1
	case other.Pre == "":
		return -1
	case v.Pre < other.Pre:
		return -1
	default:
		return 1
	}
}

func (v Semver) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if v.Pre != "" {
		s += "-" + v.Pre
	}
	return s
}

// MatchSemverRange reports whether version satisfies constraint.
// Supported syntax:
//   - "*" or "" (any version)
//   - exact: "1.2.3", "=1.2.3"
//   - caret: "^1.2.3" (>=1.2.3 <2.0.0; for 0.x.y: >=0.x.y <0.(x+1).0; for 0.0.z: ==0.0.z)
//   - tilde: "~1.2.3" (>=1.2.3 <1.3.0)
//   - comparators: ">=1.0.0", ">1.0.0", "<=2.0.0", "<2.0.0"
//   - wildcards: "1.x", "1.2.x", "1.*", "1"
//   - space- or comma-separated AND constraints: ">=1.0.0 <2.0.0"
//   - "||"-separated OR groups: "^1.0.0 || ^2.0.0"
func MatchSemverRange(version, constraint string) (bool, error) {
	v, err := ParseSemver(version)
	if err != nil {
		return false, err
	}
	constraint = strings.TrimSpace(constraint)
	if constraint == "" || constraint == "*" {
		return true, nil
	}
	orGroups := strings.Split(constraint, "||")
	for _, group := range orGroups {
		ok, err := matchAndGroup(v, strings.TrimSpace(group))
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func matchAndGroup(v Semver, group string) (bool, error) {
	if group == "" {
		return false, fmt.Errorf("empty semver range")
	}
	// Allow comma or whitespace separation.
	normalized := strings.ReplaceAll(group, ",", " ")
	tokens := strings.Fields(normalized)
	if len(tokens) == 0 {
		return false, fmt.Errorf("empty semver range")
	}
	for _, tok := range tokens {
		ok, err := matchClause(v, tok)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func matchClause(v Semver, clause string) (bool, error) {
	if clause == "*" || clause == "x" || clause == "X" {
		return true, nil
	}
	switch {
	case strings.HasPrefix(clause, ">="):
		bound, err := parsePartial(clause[2:])
		if err != nil {
			return false, err
		}
		return v.Compare(bound) >= 0, nil
	case strings.HasPrefix(clause, "<="):
		bound, err := parsePartial(clause[2:])
		if err != nil {
			return false, err
		}
		return v.Compare(bound) <= 0, nil
	case strings.HasPrefix(clause, ">"):
		bound, err := parsePartial(clause[1:])
		if err != nil {
			return false, err
		}
		return v.Compare(bound) > 0, nil
	case strings.HasPrefix(clause, "<"):
		bound, err := parsePartial(clause[1:])
		if err != nil {
			return false, err
		}
		return v.Compare(bound) < 0, nil
	case strings.HasPrefix(clause, "="):
		bound, err := ParseSemver(clause[1:])
		if err != nil {
			return false, err
		}
		return v.Compare(bound) == 0, nil
	case strings.HasPrefix(clause, "^"):
		min, err := parsePartial(clause[1:])
		if err != nil {
			return false, err
		}
		if v.Compare(min) < 0 {
			return false, nil
		}
		var upper Semver
		switch {
		case min.Major > 0:
			upper = Semver{Major: min.Major + 1}
		case min.Minor > 0:
			upper = Semver{Major: 0, Minor: min.Minor + 1}
		default:
			upper = Semver{Major: 0, Minor: 0, Patch: min.Patch + 1}
		}
		return v.before(upper), nil
	case strings.HasPrefix(clause, "~"):
		min, parts, err := parsePartialCount(clause[1:])
		if err != nil {
			return false, err
		}
		if v.Compare(min) < 0 {
			return false, nil
		}
		var upper Semver
		if parts == 1 {
			upper = Semver{Major: min.Major + 1}
		} else {
			upper = Semver{Major: min.Major, Minor: min.Minor + 1}
		}
		return v.before(upper), nil
	}
	// Wildcard or partial version like "1", "1.x", "1.2.x", "1.*".
	clean := strings.TrimPrefix(clause, "v")
	parts := strings.Split(clean, ".")
	if len(parts) <= 3 && (len(parts) < 3 || isWildcard(parts[len(parts)-1]) || (len(parts) >= 2 && isWildcard(parts[1]))) {
		if isWildcard(parts[0]) {
			return true, nil
		}
		maj, err := parseNonNegInt(parts[0])
		if err != nil {
			return false, fmt.Errorf("invalid range %q", clause)
		}
		if v.Major != maj {
			return false, nil
		}
		if len(parts) == 1 || isWildcard(parts[1]) {
			return true, nil
		}
		min, err := parseNonNegInt(parts[1])
		if err != nil {
			return false, fmt.Errorf("invalid range %q", clause)
		}
		if v.Minor != min {
			return false, nil
		}
		if len(parts) == 2 || isWildcard(parts[2]) {
			return true, nil
		}
	}
	exact, err := ParseSemver(clause)
	if err != nil {
		return false, fmt.Errorf("invalid semver range %q: %w", clause, err)
	}
	return v.Compare(exact) == 0, nil
}

// before reports whether v comes before the release upper, the end of a caret or tilde range, with upper's
// own prereleases left out: 2.0.0-rc.1 sorts below 2.0.0 and is no part of ^1.2.3.
func (v Semver) before(upper Semver) bool {
	v.Pre = ""
	return v.Compare(upper) < 0
}

func isWildcard(s string) bool { return s == "*" || s == "x" || s == "X" }

func parsePartial(s string) (Semver, error) {
	v, _, err := parsePartialCount(s)
	return v, err
}

func parsePartialCount(s string) (Semver, int, error) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "v"))
	if s == "" {
		return Semver{}, 0, fmt.Errorf("empty version")
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return Semver{}, 0, fmt.Errorf("invalid version %q", s)
	}
	var nums [3]int
	count := 0
	for i, p := range parts {
		if isWildcard(p) {
			break
		}
		n, err := parseNonNegInt(p)
		if err != nil {
			return Semver{}, 0, fmt.Errorf("invalid version %q: %w", s, err)
		}
		nums[i] = n
		count++
	}
	if count == 0 {
		return Semver{}, 0, fmt.Errorf("invalid version %q", s)
	}
	return Semver{Major: nums[0], Minor: nums[1], Patch: nums[2], Pre: pre}, count, nil
}
