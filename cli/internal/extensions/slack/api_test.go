package slack

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestVerifyAcceptsOnlyFreshSignedBodies(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	body := []byte(`{"type":"event_callback"}`)
	h := Sign("shh", body, now)
	if err := Verify("shh", h, body, now.Add(time.Minute)); err != nil {
		t.Fatalf("a fresh signed body: %v", err)
	}
	if err := Verify("shh", h, []byte(`{"type":"other"}`), now); err == nil {
		t.Fatal("a changed body passed")
	}
	if err := Verify("other", h, body, now); err == nil {
		t.Fatal("another app's secret passed")
	}
	if err := Verify("shh", h, body, now.Add(MaxSkew+time.Second)); err == nil {
		t.Fatal("a replayed old request passed")
	}
}

func TestManifestPointsSlackAtTheServer(t *testing.T) {
	raw, _ := json.Marshal(Manifest("Dari Agents", "https://ctx.example.com/", "https://ctx.example.com/v1/slack/events/acme"))
	m := string(raw)
	for _, want := range []string{`"name":"Dari Agents"`, `"display_name":"Dari Agents"`, "https://ctx.example.com/v1/slack/events/acme",
		"https://ctx.example.com/v1/slack/oauth", "message.im", "chat:write.customize", `"openid"`, `"profile"`} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %s", want)
		}
	}
	// Without an events URL, the app subscribes to nothing yet: Slack would check the URL right away.
	raw, _ = json.Marshal(Manifest("Dari Agents", "https://ctx.example.com", ""))
	if strings.Contains(string(raw), "event_subscriptions") {
		t.Errorf("manifest without events subscribes to them: %s", raw)
	}
}
