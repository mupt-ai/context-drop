package api

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// BranchThread identifies a PR's ordered pair of short refs without adding
// branch names to the shared inbox. Missing or invalid refs never match.
func BranchThread(base, head string) string {
	for _, ref := range []string{base, head} {
		if ref == "" || ref == "@" || !utf8.ValidString(ref) || strings.IndexFunc(ref, unicode.IsControl) >= 0 || strings.ContainsAny(ref, " ~^:?*[\\") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.HasPrefix(ref, "-") || strings.HasSuffix(ref, ".") {
			return ""
		}
		for _, part := range strings.Split(ref, "/") {
			if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
				return ""
			}
		}
	}
	return fmt.Sprintf("github:refs:v1:%x", sha256.Sum256([]byte(base+"\x00"+head)))
}
