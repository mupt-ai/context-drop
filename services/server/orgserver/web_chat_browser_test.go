package orgserver

import (
	"net/url"
	"os"
	"os/exec"
	"testing"

	"contextdrop.dev/context-drop/core/agentapi"
)

func TestWebChatBrowser(t *testing.T) { runChatBrowser(t, "testdata/chat.cjs") }

func TestWebCloudBrowser(t *testing.T) { runChatBrowser(t, "../../../cloud/console/cloud.cjs") }

func runChatBrowser(t *testing.T, script string) {
	if os.Getenv("CHAT_PLAYWRIGHT") == "" {
		t.Skip("set CHAT_PLAYWRIGHT to a Playwright module with Chromium installed")
	}
	l, _, _, _, _ := staffedLab(t)
	ops := hireOf(t, l.ada, "ops").Agent
	describe := l.server.members("lab")
	if _, err := l.server.keepMessage("lab", Message{From: describe(ops), To: describe(hireOf(t, l.ada, "robbie").Agent), Kind: kindSend, Text: "agent message"}); err != nil {
		t.Fatal(err)
	}
	var sent agentapi.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "first message"}, &sent, 200)
	u, _ := url.Parse(l.ada.base)
	cmd := exec.Command("node", script, u.String())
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
