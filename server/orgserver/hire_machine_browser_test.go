package orgserver

import (
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestMemberHirePermissionsBrowser(t *testing.T) {
	if os.Getenv("CHAT_PLAYWRIGHT") == "" {
		t.Skip("set CHAT_PLAYWRIGHT to a Playwright module with Chromium installed")
	}
	f := newAccessFixture(t)
	u, err := url.Parse(f.bob.base)
	if err != nil {
		t.Fatal(err)
	}
	f.server.ConsoleURL = strings.Replace(u.String(), "127.0.0.1", "localhost", 1)
	cmd := exec.Command("node", "testdata/hire-owner.cjs", u.String(), f.server.ConsoleURL)
	cmd.Env = os.Environ()
	for _, cookie := range f.bob.c.Jar.Cookies(u) {
		cmd.Env = append(cmd.Env, "OWNER_COOKIE="+cookie.Name+"="+cookie.Value)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	f.server.ConsoleURL = "" // The fixture API client uses the original host.
	if row := f.machineRow(f.bob); !row.Revoked || string(row.Grant) != "null" || len(row.Pending) != 0 {
		t.Fatalf("after revocation: %+v", row)
	}
}
