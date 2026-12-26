package telemetry

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxText is the most of a message that is sent.
const maxText = 300

var (
	quoted     = regexp.MustCompile("'[^']*'|\"[^\"]*\"|`[^`]*`")
	identifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.]{0,39}$`)
	scrubbers  = []struct {
		re   *regexp.Regexp
		with string
	}{
		{regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S+`), "<url>"},
		{regexp.MustCompile(`[^\s@<>()]+@[^\s@<>()]+\.[A-Za-z]{2,}`), "<email>"},
		{regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`), "<ip>"},
		{regexp.MustCompile(`\[?\b[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{0,4}){3,7}\b\]?(?::\d+)?`), "<ip>"},
		{regexp.MustCompile(`(?:~|\.{1,2})?(?:/[^\s/'"(),:;]+){2,}/?`), "<path>"},
		{regexp.MustCompile(`[A-Za-z]:\\\S+`), "<path>"},
	}
	// tokenish is a run that may be a secret or an ID; one with a digit in it is taken for one.
	tokenish = regexp.MustCompile(`[A-Za-z0-9_\-+/=]{16,}`)
	digits   = regexp.MustCompile(`\d{4,}`)
	spaces   = regexp.MustCompile(`\s+`)
)

// Scrub takes from a message what could be anyone's data, keeping the words code wrote: quoted
// text (unless it is an identifier, such as a property's name), addresses, emails, paths, IPs,
// anything token-like, and long numbers. It keeps at most maxText characters.
func Scrub(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ToValidUTF8(s, "")
	s = quoted.ReplaceAllStringFunc(s, func(q string) string {
		if identifier.MatchString(q[1 : len(q)-1]) {
			return q
		}
		return q[:1] + "…" + q[:1]
	})
	for _, r := range scrubbers {
		s = r.re.ReplaceAllString(s, r.with)
	}
	s = tokenish.ReplaceAllStringFunc(s, func(t string) string {
		if strings.ContainsAny(t, "0123456789") {
			return "<id>"
		}
		return t
	})
	s = digits.ReplaceAllString(s, "<n>")
	return truncate(strings.TrimSpace(spaces.ReplaceAllString(s, " ")), maxText)
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}
