package persistent

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent comes with its own Slack bot where the org has its own Slack app, and goes with it: the
// server deletes it, and says when it would not go. On the shared app it has none, and is told how people
// reach it and how to get one.
func TestAPersistentAgentGetsItsOwnSlackBotAndTakesItAway(t *testing.T) {
	var mu sync.Mutex
	var bots []map[string]string
	ownApp, left := true, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/acme/agents/create":
			_ = json.NewEncoder(w).Encode(Status{Name: "ops", Agent: "agent-ops/pi-0a1b2c3d"})
		case "/v1/acme/agents/remove":
			_ = json.NewEncoder(w).Encode(map[string]string{"removed": "ops", "apps": left})
		case "/v1/acme/slack/status":
			_ = json.NewEncoder(w).Encode(map[string]bool{"installed": true, "bots_ready": ownApp})
		case "/v1/acme/slack/bots":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			bots = append(bots, in)
			out := map[string]any{}
			switch in["op"] {
			case "create":
				out["bots"] = []bot{{AppID: "A1", Name: "ops", Agent: "agent-ops/pi-0a1b2c3d", InstallURL: "https://slack.com/oauth/v2/authorize?x"}}
			case "list":
				out["bots"] = []bot{{AppID: "A1", Name: "ops", Agent: "agent-ops/pi-0a1b2c3d"}, {AppID: "A2", Name: "maya", Agent: "laptop/cc-1"}}
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	env := extensions.CLI{Org: func() (pool.Membership, error) {
		return pool.Membership{Server: srv.URL, Org: "acme", Machine: "laptop", Credential: "c"}, nil
	}}
	run := func(args ...string) string {
		cmd := Command(env)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}
	if out := run("create", "ops", "--no-open"); !strings.Contains(out, "https://slack.com/oauth/v2/authorize?x") {
		t.Fatalf("create printed no install link:\n%s", out)
	}
	if len(bots) != 1 || bots[0]["op"] != "create" || bots[0]["name"] != "ops" || bots[0]["persistent"] != "ops" {
		t.Fatalf("bot requests %v, want one bot named for the agent and bound to it", bots)
	}
	if out := run("remove", "ops"); strings.Contains(out, "still there") || len(bots) != 1 {
		t.Fatalf("removing it, the CLI asked Slack for %v and said:\n%s", bots, out)
	}
	left = "Slack said no"
	if out := run("remove", "ops"); !strings.Contains(out, "Its Slack bot is still there (Slack said no)") {
		t.Fatalf("its bot would not go, and the CLI said:\n%s", out)
	}

	bots = nil
	run("create", "ops", "--no-bot")
	if len(bots) != 0 {
		t.Fatalf("--no-bot made a bot: %v", bots)
	}

	ownApp = false
	out := run("create", "ops", "--no-open")
	if len(bots) != 0 {
		t.Fatalf("asked for a bot the shared app cannot have: %v", bots)
	}
	if !strings.Contains(out, "answers as the org's app") || !strings.Contains(out, "cdrop slack setup") {
		t.Fatalf("on the shared app, create did not say how people reach it or how to give it a bot:\n%s", out)
	}
}
