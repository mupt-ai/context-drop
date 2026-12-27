package orgserver

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// fixtureEntries observes only fake-worker writes to test storage, not a
// transcript grant. Delivery/tool tests use it where the machine reader must
// not receive messages sent by another person or through another channel.
func fixtureEntries(t *testing.T, o *org, orgName, agent string) []entry {
	t.Helper()
	machine, session, ok := pool.SplitID(agent)
	name, managed := strings.CutPrefix(machine, pool.AgentPrefix)
	if !ok || !managed || session == "" {
		t.Fatalf("not a hire session: %q", agent)
	}
	name = hires.Name + "-log/" + name + "/" + session
	rows, err := o.server.store.db.Query(`SELECT data FROM extension_log WHERE org = ? AND name LIKE ? ORDER BY name, seq`, orgName, name+"/scope/%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var entries []entry
	for rows.Next() {
		var data string
		var e entry
		if err := rows.Scan(&data); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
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
