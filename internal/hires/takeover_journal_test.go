package hires

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
)

// A gate at the transactional boundary catches a handler that validates an old
// owner before the boundary and then appends without using the fenced API.
type journalTakeoverHost struct {
	corehost.CoreHost
	agent            hire
	entered, release chan struct{}
	entries          []extensionapi.Entry
	unfenced         bool
}

func (h *journalTakeoverHost) Append(_ string, _ string, e extensionapi.Entry) error {
	h.unfenced = true
	h.entries = append(h.entries, e)
	return nil
}
func (h *journalTakeoverHost) FencedLog(_ context.Context, _, _, _, credential string, v any, authorize func(corehost.CheckMembership) (string, error), op func(corehost.LockedLog) error) error {
	if h.entered != nil {
		close(h.entered)
		<-h.release
		h.entered = nil
	}
	if hostOf(credential) != h.agent.Host {
		return corehost.ErrHeld
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	if _, err := authorize(func(string, string, string) (bool, error) { return true, nil }); err != nil {
		return err
	}
	return op(journalTakeoverLog{h})
}

type journalTakeoverLog struct{ h *journalTakeoverHost }

func (l journalTakeoverLog) Append(e extensionapi.Entry) error {
	l.h.entries = append(l.h.entries, e)
	return nil
}
func (journalTakeoverLog) Entries(int64) ([]extensionapi.Entry, error) { return nil, nil }
func (journalTakeoverLog) Page(int64, int, int) ([]extensionapi.Entry, bool, error) {
	return nil, false, nil
}

func TestLogCommitHandlerFencesLeaseAtAppend(t *testing.T) {
	j := job{ID: "turn-1", Sender: "synthetic"}
	agent := hire{Name: "team", Session: "same", Host: hostOf("old"), Turn: j.ID}
	h := &journalTakeoverHost{entered: make(chan struct{}), release: make(chan struct{})}
	ext := &Ext{host: h}
	ext.bindPolicy(orgState{}, &agent)
	j.Scope = agent.inputScope(j)
	agent.Pending = []job{j}
	h.agent = agent
	commit := func(token, id string) int {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"turn":"`+j.ID+`","scope":"`+j.Scope+`","seq":1,"id":"`+id+`","data":"{}"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		ext.handleLogCommit(res, req, extensionapi.Caller{Org: "test", Machine: Machine("team")})
		return res.Code
	}
	done := make(chan int, 1)
	go func() { done <- commit("old", "loser") }()
	select {
	case <-h.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not enter fenced transaction")
	}
	h.agent.Host = hostOf("new")
	close(h.release)
	select {
	case status := <-done:
		if status != http.StatusConflict {
			t.Fatalf("old commit HTTP %d, want 409", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old handler did not return")
	}
	if code := commit("new", "winner"); code != http.StatusOK {
		t.Fatalf("new commit HTTP %d", code)
	}
	if h.unfenced || len(h.entries) != 1 || h.entries[0].ID != "winner" {
		t.Fatalf("wrong append: unfenced=%v entries=%+v", h.unfenced, h.entries)
	}
}
