package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/hires"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// must calls an org endpoint as c, and fails the test when it is refused.
func must(t *testing.T, c agentapi.Client, route string, in, out any) {
	t.Helper()
	requiretest.NoError(t, c.Post(context.Background(), route, in, out))
}

// tell hands a hire a message from c's machine.
func tell(t *testing.T, c agentapi.Client, agent, text string) {
	t.Helper()
	_, err := c.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: agent}, Text: text})
	requiretest.NoError(t, err)
}

// makeHire has b make a hire in the lab's console.
func makeHire(t *testing.T, b *browser, in hireapi.Settings) (made consoleAgent) {
	t.Helper()
	if in.E2BKey == "" && !in.E2BSaved {
		in.E2BKey = "e2b-test-key"
	}
	requiretest.Equal(t, b.call("POST", "agents?org=lab", true, in, &made), http.StatusCreated)
	return made
}

// consoleSend has b message the lab's hire of that name in the console.
func consoleSend(t *testing.T, b *browser, name, text string) {
	t.Helper()
	requiretest.Equal(t, b.call("POST", "agents/"+name+"/messages?org=lab", true, map[string]string{"text": text}, nil), http.StatusAccepted)
}

// rejoined gives a member of the lab another membership epoch, as when they are removed and join again.
func rejoined(t *testing.T, l lab, name, epoch string) {
	t.Helper()
	_, err := l.server.store.db.Exec(`UPDATE org_members SET added_at = ? WHERE org = 'lab' AND user_id IN (SELECT id FROM users WHERE name = ?)`, epoch, name)
	requiretest.NoError(t, err)
}

// asHire is the client a worker calls the server with while it runs a turn of the org's hire, ops.
func asHire(o *org, turn workerTurn) agentapi.Client {
	return agentapi.Client{Membership: agentapi.Membership{Server: o.srv.URL, Org: "acme", Machine: hireapi.Machine("ops"), Credential: turn.Token}}
}

// said returns the hire's transcript entry that holds text, once there is one.
func said(t *testing.T, c agentapi.Client, agent, text string) string {
	t.Helper()
	var got string
	waitFor(t, "the hire's "+text, func() bool {
		res, err := c.Read(context.Background(), agent, agentapi.ReadOptions{})
		if err != nil {
			return false
		}
		for _, e := range res.Entries {
			if strings.Contains(e.Text, text) && !strings.HasPrefix(e.Text, "handled: ") {
				got = e.Text
			}
		}
		return got != ""
	})
	return got
}

// holds reports whether an agent's transcript holds text, after its queue has had a moment to empty.
func holds(t *testing.T, c agentapi.Client, agent, text string) bool {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	res, err := c.Read(context.Background(), agent, agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	return slices.ContainsFunc(res.Entries, func(e agentapi.Entry) bool { return strings.Contains(e.Text, text) })
}

// handledOnce reports whether the hire's transcript holds a message once, and its answer.
func handledOnce(c agentapi.Client, agent, text string) bool {
	res, err := c.Read(context.Background(), agent, agentapi.ReadOptions{})
	if err != nil {
		return false
	}
	asked, answered := 0, false
	for _, e := range res.Entries {
		if e.Type == "user" && strings.HasSuffix(e.Text, "\n\n"+text) {
			asked++
		}
		answered = answered || e.Text == "handled: "+text
	}
	return asked == 1 && answered
}

// waiting is how many messages the org's hire has not finished with.
func waiting(c agentapi.Client) int {
	var l hireapi.List
	if c.Post(context.Background(), "agents/list", struct{}{}, &l) != nil || len(l.Agents) == 0 {
		return -1
	}
	return l.Agents[0].Waiting
}

type scopedEntry struct {
	entry
	Scope string
}

// scopedEntries observes only fake-worker writes to test storage, not a
// transcript grant. Delivery/tool tests use it where the machine reader must
// not receive messages sent by another person or through another channel.
func scopedEntries(t *testing.T, o *org, orgName, agent string) []scopedEntry {
	t.Helper()
	machine, session, ok := agentapi.SplitID(agent)
	name, managed := strings.CutPrefix(machine, agentapi.AgentPrefix)
	requiretest.That(t, ok && managed && session != "", "not a hire session: %q", agent)
	prefix := hires.Name + "-log/" + name + "/" + session + "/scope/"
	rows, err := o.server.store.db.Query(`SELECT name, data FROM extension_log WHERE org = ? AND name LIKE ? ORDER BY name, seq`, orgName, prefix+"%")
	requiretest.NoError(t, err)
	defer rows.Close()
	var entries []scopedEntry
	for rows.Next() {
		var log, data string
		requiretest.NoError(t, rows.Scan(&log, &data))
		e := scopedEntry{Scope: strings.TrimPrefix(log, prefix)}
		requiretest.NoError(t, json.Unmarshal([]byte(data), &e.entry))
		entries = append(entries, e)
	}
	requiretest.NoError(t, rows.Err())
	return entries
}

func fixtureEntries(t *testing.T, o *org, orgName, agent string) []entry {
	t.Helper()
	var entries []entry
	for _, e := range scopedEntries(t, o, orgName, agent) {
		entries = append(entries, e.entry)
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return a.At.Compare(b.At) })
	return entries
}

func fixtureSaid(t *testing.T, o *org, orgName, agent, text string) string {
	t.Helper()
	var got string
	waitFor(t, "the worker to log "+text, func() bool {
		for _, e := range fixtureEntries(t, o, orgName, agent) {
			if strings.Contains(e.Text, text) && !strings.HasPrefix(e.Text, "handled: ") {
				got = e.Text
			}
		}
		return got != ""
	})
	return got
}

func fixtureHandledOnce(t *testing.T, o *org, orgName, agent, text string) bool {
	t.Helper()
	n := 0
	for _, e := range fixtureEntries(t, o, orgName, agent) {
		if e.Role == "assistant" && e.Text == "handled: "+text {
			n++
		}
	}
	return n == 1
}
