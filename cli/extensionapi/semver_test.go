package extensionapi

import "testing"

// A caret or tilde range stops short of the next release, and of that release's prereleases with it:
// 2.0.0-rc.1 sorts below 2.0.0 and is still the next major.
func TestARangeStopsBeforeTheNextReleasesPrereleases(t *testing.T) {
	for _, c := range []struct {
		version, constraint string
		want                bool
	}{
		{"1.9.0", "^1.2.3", true},
		{"2.0.0", "^1.2.3", false},
		{"2.0.0-rc.1", "^1.2.3", false},
		{"0.3.0-rc.1", "^0.2.3", false},
		{"0.0.3", "^0.0.3", true},
		{"0.0.4-rc.1", "^0.0.3", false},
		{"1.2.9", "~1.2.3", true},
		{"1.3.0-rc.1", "~1.2.3", false},
		{"2.0.0-rc.1", "~1", false},
	} {
		got, err := MatchSemverRange(c.version, c.constraint)
		if err != nil {
			t.Fatalf("%s in %s: %v", c.version, c.constraint, err)
		}
		if got != c.want {
			t.Errorf("%s in %s = %v, want %v", c.version, c.constraint, got, c.want)
		}
	}
}
