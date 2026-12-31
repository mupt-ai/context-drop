package orgserver

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// A hire from before the org's shared memory takes up in it what was said to it in each member's chats, once: also when
// a log cannot be read at first, or the worker is one that brings nothing in yet. It answers all the while, and nobody
// is shown what others said.
func TestOldChatsComeIntoTheOrgsMemoryOnce(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent
	_, session, _ := agentapi.SplitID(ops)
	since := func(b *browser) (at string) {
		requiretest.NoError(t, l.server.store.db.QueryRow(`SELECT added_at FROM org_members WHERE org = 'lab' AND user_id = ?`, b.me().User.ID).Scan(&at))
		return at
	}
	logs := map[string]string{"ada-dm": "from ada", "bob-dm": "from bob", "outsider": "from outside", "": "before scopes"}
	for scope, text := range logs {
		name := "agents-log/ops/" + session
		if scope != "" {
			name += "/scope/" + scope
		}
		for i, e := range []entry{{Role: "user", Text: text}, {Role: "assistant", Text: "answered " + text}, {Role: "tool", Name: "bash", Result: "output"}} {
			e.At = time.Now().Add(-time.Hour)
			data, _ := json.Marshal(e)
			requiretest.NoError(t, l.server.store.AppendLog(name, "lab", sdk.Entry{Seq: int64(i + 1), ID: fmt.Sprintf("%s%d", scope, i), Data: string(data)}))
		}
	}
	setAgentState(t, l, "ops", func(a map[string]any) {
		a["scopes"] = []any{"ada-dm", "bob-dm", "outsider"}
		a["activity"] = map[string]any{
			l.ada.me().User.ID: map[string]any{"since": since(l.ada), "scopes": []any{"ada-dm"}},
			l.bob.me().User.ID: map[string]any{"since": since(l.bob), "scopes": []any{"bob-dm"}},
		}
	})
	older := func() (out []string) {
		for _, e := range scopedEntries(t, l.org, "lab", ops) {
			if e.Scope == "org" && e.Role == "older" {
				out = append(out, e.Text)
			}
		}
		slices.Sort(out)
		return out
	}
	turns := 0
	say := func(text string) {
		t.Helper()
		consoleSend(t, l.ada, "ops", text)
		turns++
		waitTurnCount(t, w, turns)
		waitFor(t, "the answer", func() bool {
			return consoleAgents(t, l.ada)["ops"].Waiting == 0 && fixtureHandledOnce(t, l.org, "lab", ops, text)
		})
	}

	w.BreakReads.Store(1)
	say("one log is broken")
	requiretest.Equal(t, len(older()), 0)
	w.OldWorker.Store(true)
	say("the worker is old")
	requiretest.Equal(t, len(older()), 0)
	w.OldWorker.Store(false)
	say("all is well")
	all := []string{"answered before scopes", "answered from ada", "answered from bob", "before scopes", "from ada", "from bob"}
	requiretest.Slice(t, older(), all)
	say("and again")
	requiretest.Slice(t, older(), all)
	requiretest.That(t, strings.Contains(agentsState(t, l), `"brought_in":true`), "it does not know that they are in")

	raw, _ := json.Marshal(consoleReadHire(t, l.ada, ops))
	requiretest.That(t, !strings.Contains(string(raw), "from bob"), "Ada is shown Bob's: %s", raw)
}
