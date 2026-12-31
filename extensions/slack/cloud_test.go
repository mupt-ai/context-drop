package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensions/sdk"
)

type cloudTestHost struct {
	sdk.Host
	st                  state
	linked, repo, steer string
	status              sdk.CloudStatus
}

func (h *cloudTestHost) Get(_, _ string, v any) (bool, error) { *(v.(*state)) = h.st; return true, nil }
func (h *cloudTestHost) Update(_ context.Context, _, _ string, v any, f func() error) error {
	h.Get("", "", v)
	if err := f(); err != nil {
		return err
	}
	h.st = *(v.(*state))
	return nil
}
func (h *cloudTestHost) LinkedPerson(_, address string) string {
	if address == "@U" {
		return h.linked
	}
	return ""
}
func (h *cloudTestHost) Unseal(string) (string, error) { return "test", nil }
func (h *cloudTestHost) CloudStart(_ context.Context, _, _, repo, prompt string) (string, string, error) {
	h.repo = repo
	return "agent_1", "https://example.org/?org=lab#agents/cloud/agent_1", nil
}
func (h *cloudTestHost) CloudSteer(_ context.Context, _, _, _, text string) error {
	h.steer = text
	return nil
}
func (h *cloudTestHost) CloudStatus(context.Context, string, string, string) (sdk.CloudStatus, error) {
	return h.status, nil
}

func TestCloudThread(t *testing.T) {
	posts := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args map[string]any
		if json.NewDecoder(r.Body).Decode(&args) != nil || args["thread_ts"] != "1" || args["channel"] != "C" {
			t.Error(args)
		}
		posts <- args["text"].(string)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	h := &cloudTestHost{st: state{Installs: []Workspace{{TeamID: "T", BotUserID: "B"}}}}
	e := Ext{host: h, API: srv.URL}
	ev := event{Type: "message", User: "U", Channel: "C", TS: "1", Text: "<@B> cloud <https://github.com/acme/web/issues/42> fix"}
	send := func(shared bool) { e.deliver(t.Context(), "lab", "T", shared, ev) }
	send(false)
	if h.repo != "" || len(posts) != 1 {
		t.Fatal("unlinked launch")
	}
	<-posts
	h.linked = "ada"
	send(true)
	if h.repo != "" {
		t.Fatal("shared launch")
	}
	send(false)
	if h.repo != "acme/web" || len(posts) != 1 || !strings.Contains(<-posts, "#agents/cloud/agent_1") {
		t.Fatal("missing launch")
	}
	ev.TS, ev.ThreadTS, ev.Text = "2", "1", "adjust tests"
	h.linked = "bob"
	send(false)
	if h.steer != "" {
		t.Fatal("relinked user steered")
	}
	h.linked = "ada"
	send(false)
	if h.steer != ev.Text {
		t.Fatal("missing steer")
	}
	thread := h.st.Clouds[0]
	notify := func(c cloudThread) { e.notifyCloud(t.Context(), h, "lab", c) }
	h.status = sdk.CloudStatus{DecisionID: "a", PRURL: "https://github.com/acme/web/pull/3"}
	notify(thread)
	notify(thread)
	if len(posts) != 1 || strings.Contains(<-posts, "pull/") {
		t.Fatal("decision or duplicate")
	}
	h.status.Green = true
	notify(h.st.Clouds[0])
	notify(h.st.Clouds[0])
	if len(posts) != 1 || !strings.Contains(<-posts, "pull/3") {
		t.Fatal("green")
	}
	h.status.Ended = true
	notify(h.st.Clouds[0])
	if len(h.st.Clouds) != 0 {
		t.Fatal("still watching")
	}
}
