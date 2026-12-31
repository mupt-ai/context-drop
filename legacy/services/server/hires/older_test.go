package hires

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func (h *inboxHost) Head(string, string) (int64, error) { return 1, nil }
func (h *inboxHost) Members(string) (map[string]string, error) {
	return map[string]string{"ada": "1", "bob": "1"}, nil
}

// olderFrom is what a hire brings in, given its old logs by scope. A log that is nil cannot be read.
func olderFrom(t *testing.T, c hire, logs map[string][]transcriptEntry) (got *olderChats, read []string) {
	t.Helper()
	asked := make(chan string, 64)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Scope, Reader string
			Since         string `json:"reader_since"`
			Said          int
		}
		_ = json.NewDecoder(req.Body).Decode(&in)
		requiretest.That(t, in.Said > 0 && (in.Scope == "" || in.Since == "1"), "asked as %+v", in)
		asked <- in.Reader + ":" + in.Scope
		if logs[in.Scope] == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": logs[in.Scope]})
	}))
	t.Cleanup(worker.Close)
	e := &Ext{host: &inboxHost{}, Worker: worker.URL, API: "http://synthetic.invalid", Key: "k", Default: hireapi.Model{Provider: "custom", Model: "fake"}}
	got = (&runner{e: e, org: "test", name: "team"}).older(t.Context(), c, "token")
	close(asked)
	for a := range asked {
		read = append(read, a)
	}
	slices.Sort(read)
	return got, read
}

// What comes in is what was said in the chats known to be a current member's, and before there were scopes, in the
// order it was said, with where it was said and whom the hire answered.
func TestOldChatsAreReadAsOneTimeline(t *testing.T) {
	at := func(n int) time.Time { return time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC) }
	c := hire{Name: "team", scopePolicy: "p", Activity: map[string]activityHistory{
		"ada": {Since: "1", Scopes: []string{"ada-channel"}},
		"bob": {Since: "0", Scopes: []string{"bob-before-he-left"}},
		"eve": {Since: "1", Scopes: []string{"no-member"}},
	}}
	direct := c.baseInputScope(job{Direct: true, Requester: "bob", MemberSince: "1"})
	console := c.baseInputScope(job{Requester: "ada", MemberSince: "1"})
	c.Scopes = []string{"ada-channel", "bob-before-he-left", "no-member", "whose-is-this", direct, console,
		c.baseInputScope(job{OrgKey: "key", KeyOwner: "ada", MemberSince: "1"}),
		c.baseInputScope(job{Requester: "ada", Grant: &senderGrant{Since: "1"}, ID: "paid"}),
		c.baseInputScope(job{Sender: "extension/chat/U1"})}
	logs := map[string][]transcriptEntry{
		"": {{Role: "user", Text: "before scopes", Time: at(1)}},
		"ada-channel": {
			{Role: "user", Text: "<message source=\"chat\" reply_to=\"chat:C1\"></message>\n[2026-01-01 00:00 UTC] From a person in the org: Ada on Chat.\n\nin a channel", Time: at(2)},
			{Role: "tool", Name: "send", Input: `{"to":"chat:C1","text":"on it"}`, Time: at(4)},
			{Role: "tool", Name: "send", Input: `{"to":"chat:C1","text":"never sent"}`, Failed: true, Time: at(4)},
			{Role: "tool", Name: "members", Result: "a long list", Time: at(5)},
			{Role: "user", Text: "<agent_report agent=\"mac/1\" report_to=\"chat:C1\"></agent_report>\ndone", Time: at(6)},
		},
		direct:  {{Role: "user", Text: "a DM", Time: at(3)}, {Role: "assistant", Text: "noted", Time: at(7)}},
		console: {{Role: "user", Text: strings.Repeat("é", olderTextBytes), Time: at(8)}},
	}
	got, read := olderFrom(t, c, logs)
	want := []string{":", "ada:ada-channel", "ada:" + console, "bob:" + direct}
	slices.Sort(want)
	requiretest.Slice(t, read, want)
	requiretest.That(t, !got.unread && len(got.lines) == 7, "%+v", got)
	last := got.lines[6].Text
	requiretest.That(t, len(last) <= olderTextBytes+3 && strings.HasSuffix(last, "é…"), "cut to %d bytes", len(last))
	requiretest.Slice(t, got.lines[:6], []olderLine{
		{At: at(1), Text: "before scopes"},
		{At: at(2), In: "chat:C1", Text: "[2026-01-01 00:00 UTC] From a person in the org: Ada on Chat.\n\nin a channel"},
		{At: at(3), Text: "a DM"},
		{At: at(4), In: "chat:C1", You: true, To: "chat:C1", Text: "on it"},
		{At: at(6), In: "chat:C1", Text: "done"},
		{At: at(7), You: true, Text: "noted"},
	})

	// The log one person read alone stays unread.
	c.Was.PrivateHistory = true
	_, read = olderFrom(t, c, logs)
	requiretest.That(t, len(read) == 3 && !slices.Contains(read, ":"), "read %v", read)

	// Nothing comes in while a log cannot be read, until it has kept the others waiting for long enough.
	logs["ada-channel"] = nil
	got, _ = olderFrom(t, c, logs)
	requiretest.That(t, got.unread && len(got.lines) == 0, "%+v", got)
	c.broughtIn(got, false)
	requiretest.That(t, !c.BroughtIn && c.OlderTries == 1, "%+v", c)
	c.OlderTries = olderTries - 1
	got, _ = olderFrom(t, c, logs)
	requiretest.That(t, !got.unread && len(got.lines) == 3, "%+v", got)
	c.broughtIn(got, true)
	requiretest.That(t, c.BroughtIn, "%+v", c)

	// Of too much, the latest comes in.
	var long []transcriptEntry
	for i := range 40 {
		long = append(long, transcriptEntry{Role: "user", Text: strings.Repeat("x", 60<<10), Time: at(i)})
	}
	got, _ = olderFrom(t, hire{Name: "team"}, map[string][]transcriptEntry{"": long})
	requiretest.That(t, len(got.lines) == 17 && got.lines[16].At.Equal(at(39)), "%d lines", len(got.lines))
}

func TestUnmarkedOrgEntriesArePrivate(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write([]byte(`{"entries":[{"role":"user","text":"unknown"},{"role":"user","text":"mine","own":true}]}`))
	}))
	defer worker.Close()
	e := &Ext{host: &inboxHost{}, Worker: worker.URL, API: "http://synthetic.invalid", Key: "k", Default: hireapi.Model{Provider: "custom", Model: "fake"}}
	entries, err := (&runner{e: e, org: "test"}).readLog(t.Context(), hire{Name: "team"}, "token", job{Requester: "ada", MemberSince: "1"}, orgScope, 10)
	requiretest.NoError(t, err)
	requiretest.That(t, len(entries) == 1 && entries[0].Text == "mine", "got %+v", entries)
}
