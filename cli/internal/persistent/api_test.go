package persistent

import (
	"slices"
	"strings"
	"testing"
)

// An agent no app has a key to is told nothing of apps, and has no message_app. One that has keys answers an
// app's message with message_app and the tools its key gave, and any other message with neither.
func TestAnAppsMessageGivesOnlyMessageAppAndItsKeysTools(t *testing.T) {
	plain := persistent{Name: "ops", Sandbox: true}
	if slices.Contains(plain.tools(), appTool) || strings.Contains(systemPrompt("acme", plain), "# Apps") {
		t.Fatal("an agent with no API keys was given message_app or told of apps")
	}
	keyed := plain
	keyed.APIKeys = []apiKey{{ID: "k1", Label: "a", Tools: []string{"list_agents", "bash"}}, {ID: "k2", Label: "b"}}
	if !strings.Contains(systemPrompt("acme", keyed), "# Apps") {
		t.Fatal("an agent with API keys is not told of apps")
	}
	other, _ := turnTools(keyed, job{ID: "j0"})
	if slices.Contains(other, appTool) || !slices.Contains(other, "message_slack") {
		t.Fatalf("a message from no app: %v", other)
	}
	got, refused := turnTools(keyed, job{ID: "j1", API: &apiRef{Key: "k1"}})
	if refused != "" || !slices.Equal(got, []string{"list_agents", appTool, "bash"}) {
		t.Fatalf("an app's message, key k1: %v %q", got, refused)
	}
	if got, _ := turnTools(keyed, job{ID: "j2", API: &apiRef{Key: "k2"}}); !slices.Equal(got, []string{appTool}) {
		t.Fatalf("an app's message, key k2: %v", got)
	}
	if _, refused := turnTools(keyed, job{ID: "j3", API: &apiRef{Key: "gone"}}); refused == "" {
		t.Fatal("a revoked key's message was answered")
	}
	// The server checks each call against the message the agent is on.
	keyed.Pending = []job{{ID: "j2", API: &apiRef{Key: "k2"}}}
	keyed.Turn = "j2"
	if keyed.mayCallNow(appTool) != "" || keyed.mayCallNow("list_agents") == "" || keyed.mayCallNow("message_slack") == "" {
		t.Fatal("while answering k2's app, a tool beside message_app was let through, or message_app was not")
	}
	keyed.Pending, keyed.Turn = []job{{ID: "j0"}}, "j0"
	if keyed.mayCallNow(appTool) == "" || keyed.mayCallNow("message_slack") != "" {
		t.Fatal("outside an app's message, message_app was let through, or another tool was not")
	}
}
