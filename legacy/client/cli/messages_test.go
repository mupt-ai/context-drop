package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// memberServer is an org's server that knows a person, ben, a group, devs, and a hire, ops. calls are what it was asked.
func memberServer(t *testing.T) (calls func() []string) {
	t.Helper()
	members := map[string]string{
		"ben":  `{"id":"ben","kind":"person","name":"Ben Hong"}`,
		"devs": `{"id":"devs","kind":"group","name":"ben, ops"}`,
		"ops":  `{"id":"agent-ops/pi-0a1b2c3d","machine":"agent-ops","role":"main","kind":"hire","status":"idle"}`,
	}
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		who := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.URL.Path == "/v1/acme/list/view" {
			var found []string
			for name, member := range members {
				if strings.Contains(string(body), `"id":"`+name+`"`) {
					found = append(found, member)
				}
			}
			fmt.Fprintf(w, `{"members":[%s]}`, strings.Join(found, ","))
			return
		}
		got = append(got, strings.TrimSpace(fmt.Sprintf("%s %s %s %s", who, r.Method, r.URL.RequestURI(), body)))
		switch {
		case r.URL.Path == "/v1/acme/links":
			fmt.Fprint(w, `{"open":"https://app.example.com/?org=acme#links"}`)
		case r.Method == "GET":
			fmt.Fprint(w, `{"messages":[{"id":"m1","at":1798131731000,"from":{"id":"u_1","name":"Ben\u001b[2J Hong"},"text":"\u001b]52;c;aGk=\u0007ship it?","human":true}]}`)
		default:
			fmt.Fprint(w, `{"results":[{"id":"u_1","delivered":false,"reason":"Ben Hong has not set up notifications"}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	requiretest.NoError(t, agentapi.SaveMembership(os.Getenv("CONTEXT_DROP_HOME"), agentapi.Membership{Server: srv.URL, Machine: "laptop", Org: "acme", Credential: "machine"}))
	return func() []string { return got }
}

// A name is a person's, a group's or a hire's before it is a session's here, whatever a command does with it, and a
// session's ID is always its own.
func TestANameIsAMembersBeforeASessionsHere(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	session := f.agent(42, "/work/ben")
	calls := memberServer(t)
	last := func() string {
		if all := calls(); len(all) > 0 {
			return all[len(all)-1]
		}
		return ""
	}

	out, said, err := executeRoot(t, "send", "ben", "hi")
	requiretest.That(t, err == nil && out == "" && strings.Contains(said, "saved for ben: Ben Hong has not set up notifications"), "send: %q %q %v", out, said, err)
	requiretest.That(t, strings.HasPrefix(last(), "machine POST /v1/acme/send ") && strings.Contains(last(), `"to":"ben"`), "called %q", last())
	sent := len(calls())
	_, _, err = executeRoot(t, "send", session, "hi")
	requiretest.That(t, err == nil && len(calls()) == sent && strings.Contains(f.commands(), "tmux send-keys"), "to a session's ID: %v, called %q", err, last())

	for args, why := range map[string]string{"ask ben why": "ask is for agents", "ask devs why": "ask is for agents", "read devs": "is a group", "read ben --follow": "is a person", "send ben hi --wait": "takes a message only"} {
		if _, _, err := executeRoot(t, strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want %q", args, err, why)
		}
	}
	for _, args := range []string{"send nobody hi", "send --local ben hi"} {
		if _, _, err := executeRoot(t, strings.Fields(args)...); err == nil || len(calls()) != sent {
			t.Errorf("%s: %v, called %q", args, err, last())
		}
	}
}

// A person's messages are read and answered with their own key, never with this machine's credential.
func TestAPersonsMessagesTakeTheirKey(t *testing.T) {
	newFakeMachine(t, "darwin")
	calls := memberServer(t)
	t.Setenv(apiKeyEnv, "")
	for _, args := range []string{"inbox", "reply m1 yes", "read ben"} {
		if _, _, err := executeRoot(t, strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), apiKeyEnv) {
			t.Errorf("%s with no key: %v", args, err)
		}
	}
	requiretest.Equal(t, len(calls()), 0)

	t.Setenv(apiKeyEnv, "cdk_person")
	for _, tc := range []struct{ args, out, call string }{
		{"inbox", "ship it?", "cdk_person GET /v1/messages?to=me"},
		{"inbox --read", "ship it?", "cdk_person GET /v1/messages?to=me&limit=1&after=m1"},
		{"read ben -n 5", "ship it?", "cdk_person GET /v1/messages?limit=5&with=ben"},
		{"reply m1 yes, ship it", "", `cdk_person POST /v1/messages/m1/reply {"text":"yes, ship it"}`},
		{"link", "https://app.example.com/?org=acme#links", "machine POST /v1/acme/links {}"},
	} {
		out, _, err := executeRoot(t, strings.Fields(tc.args)...)
		all := calls()
		requiretest.That(t, err == nil && strings.Contains(out, tc.out) && !strings.ContainsAny(out, "\x1b\x07") && all[len(all)-1] == tc.call, "%s: %q, %v, called %q", tc.args, out, err, all)
	}
}
