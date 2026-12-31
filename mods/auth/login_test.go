package auth

import (
	"context"
	"testing"

	"contextdrop.dev/context-drop/modkit"
)

func TestLocalPath(t *testing.T) {
	for _, raw := range []string{"//example.org", "https://example.org", "/\\example.org", "/%2fexample.org", "/%5Cexample.org", "///example.org", "relative"} {
		if got := localPath(raw); got != "/" {
			t.Errorf("%q -> %q", raw, got)
		}
	}
	if got := localPath("/auth/device?a=b#frag"); got != "/auth/device?a=b" {
		t.Fatal(got)
	}
}

func TestOrigin(t *testing.T) {
	for _, origin := range []string{"", "http://example.org", "https://user@example.org", "https://example.org/path", "https://example.org?q=x"} {
		if (Config{PublicURL: origin}).validate(context.Background()) == nil {
			t.Error(origin)
		}
	}
	cfg := Config{PublicURL: "http://127.0.0.1:8000", Logins: []*Login{GoogleLogin("fake", "fake")}}
	if err := cfg.validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := modkit.Define(Mod(cfg)); err != nil {
		t.Fatal(err)
	}
}
