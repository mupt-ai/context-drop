package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/services/server/orgserver"
)

// said is what the org's console shows its agents said to each other, oldest first.
func (c teammate) said() []orgserver.Message {
	c.t.Helper()
	link, err := c.WebLogin(context.Background())
	if err != nil {
		c.t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	call := func(method, path string, in, out any) {
		c.t.Helper()
		var body bytes.Buffer
		if in != nil {
			json.NewEncoder(&body).Encode(in)
		}
		req, _ := http.NewRequest(method, c.Server+"/api/"+path, &body)
		req.Header.Set("X-Context-Drop", "web")
		resp, err := browser.Do(req)
		if err != nil {
			c.t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			c.t.Fatalf("%s %s: %s", method, path, resp.Status)
		}
		if out != nil {
			json.NewDecoder(resp.Body).Decode(out)
		}
	}
	_, token, _ := strings.Cut(link, "#login=")
	call("POST", "session", map[string]string{"token": token}, nil)
	var page struct {
		Messages []orgserver.Message `json:"messages"`
	}
	call("GET", "messages", nil, &page)
	return page.Messages
}

func TestTheOrgSeesWhatSharedAgentsOnOneMachineSayToEachOther(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	app, taxes := f.agent(42, "/work/app"), f.agent(43, "/home/me/taxes")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	org := joinTeammate(t, server, token)
	if _, _, err := executeRoot(t, "share", app); err != nil {
		t.Fatal(err)
	}

	// A message to an agent the machine does not share is delivered, and stays on the machine.
	f.inside(42)
	if _, _, err := executeRoot(t, "send", taxes, "what", "is", "the", "refund?"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.commands(), "what is the refund?") {
		t.Fatalf("the message was not delivered; ran:\n%s", f.commands())
	}
	if got := org.said(); len(got) != 0 {
		t.Fatalf("the org saw a message to an agent nobody shared: %+v", got)
	}

	// Once both are shared, the org sees what one says to the other, by ID on this machine or in the org.
	if _, _, err := executeRoot(t, "share", taxes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "send", taxes, "rebase", "on", "main"); err != nil {
		t.Fatal(err)
	}
	f.inside(43)
	if _, _, err := executeRoot(t, "send", "laptop/"+app, "done"); err != nil {
		t.Fatal(err)
	}
	got := org.said()
	if len(got) != 2 || got[0].Text != "rebase on main" || got[0].From.ID != "laptop/"+app || got[0].To.ID != "laptop/"+taxes || got[0].Error != nil ||
		got[0].Via == "" || got[1].Text != "done" || got[1].From.ID != "laptop/"+taxes || got[1].Conv != got[0].Conv {
		t.Fatalf("the org saw %+v", got)
	}

	// A person at the terminal is not an agent: what they send an agent is not a message between agents.
	selfPID = func() int { return 1 }
	if _, _, err := executeRoot(t, "send", app, "from", "a", "person"); err != nil {
		t.Fatal(err)
	}
	if got := org.said(); len(got) != 2 {
		t.Fatalf("the org saw a person's message as an agent's: %+v", got)
	}
}
