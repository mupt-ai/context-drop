package hires

import "testing"

func TestHandoffRequiresDifferentScopeAtQueueHead(t *testing.T) {
	st := hire{}
	active := job{ID: "active", Sender: "same"}
	active.Scope = st.inputScope(active)
	waiting := job{ID: "waiting", Sender: "same", Tries: 1}
	other := job{ID: "other", Sender: "different"}
	st.Pending = []job{active, waiting, other}
	if handoffNeeded(st, active, nil) {
		t.Fatal("a compatible but unoffered input or one behind it cannot stop the active run")
	}
	if !handoffNeeded(st, active, []string{waiting.ID}) {
		t.Fatal("the first unoffered input needs a handoff when it has another authority")
	}
	app := job{ID: "app", API: &apiRef{Key: "test", Conversation: "room"}}
	app.Scope = st.inputScope(app)
	waiting.API = app.API
	st.Pending = []job{app, waiting}
	if handoffNeeded(st, app, nil) {
		t.Fatal("same app and conversation are separately receipted, not interrupted")
	}
}
