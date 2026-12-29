package orgserver

import (
	"net/url"
	"os"
	"os/exec"
	"testing"

	"contextdrop.dev/context-drop/core/pool"
)

func TestWebChatBrowser(t *testing.T) { runConsoleBrowser(t, "chat") }

func TestWebCloudBrowser(t *testing.T) { runConsoleBrowser(t, "cloud") }

func runConsoleBrowser(t *testing.T, script string) {
	if os.Getenv("CHAT_PLAYWRIGHT") == "" {
		t.Skip("set CHAT_PLAYWRIGHT to a Playwright module with Chromium installed")
	}
	l, _, _, _, _ := staffedLab(t)
	if script == "cloud" {
		l.server.devin = &mockCloud{}
	}
	ops := hireOf(t, l.ada, "ops").Agent
	var sent pool.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "first message"}, &sent, 200)
	u, _ := url.Parse(l.ada.base)
	cmd := exec.Command("node", "testdata/"+script+".cjs", u.String())
	cmd.Env = os.Environ()
	for _, c := range l.ada.c.Jar.Cookies(u) {
		cmd.Env = append(cmd.Env, "CHAT_COOKIE="+c.Name+"="+c.Value)
	}
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatal(err)
	}
}
