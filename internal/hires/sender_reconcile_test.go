package hires

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A lost subscription receipt is probed without creating a model request or
// passing any payer credential. Terminal evidence can settle that exact input;
// a denied or unavailable probe must retain it and fence the next payer.
func TestSenderReconcileRequiresTerminalOwnJournal(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			const token = "fake-lease"
			j := job{ID: "alpha", Tries: 1, Scope: "alpha-private-scope", Grant: &senderGrant{}}
			h := &timeoutInboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), ModelFrom: senderPlan, Turn: j.ID, Unsettled: j.ID, UnsettledScope: j.Scope, Pending: []job{j, {ID: "beta", Text: "other payer"}}}}
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls++
				if req.URL.Path != "/v1/turn/status" {
					t.Errorf("unexpected worker route: %s", req.URL.Path)
					http.Error(w, "unexpected", 500)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
					http.Error(w, "bad", 400)
					return
				}
				if body["id"] != "alpha" || body["scope"] != "alpha-private-scope" || body["token"] != token {
					t.Errorf("probe crossed authority: %v", body)
				}
				if _, present := body["key"]; present {
					t.Errorf("payer credential sent to status probe: %v", body)
				}
				if status != http.StatusOK {
					http.Error(w, "revoked", status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"done"}`))
			}))
			defer server.Close()
			e := &Ext{host: h, API: "http://synthetic.invalid", Worker: server.URL, WorkerToken: "fake-worker"}
			r := &runner{e: e, org: "test", name: "team", session: "session", token: token}
			reconciled := r.reconcileSender(t.Context(), h.agent, j, token)
			if calls != 1 {
				t.Fatalf("expected one status-only probe, got %d", calls)
			}
			if status == http.StatusOK {
				if !reconciled || len(h.agent.Pending) != 1 || h.agent.Pending[0].ID != "beta" || h.agent.Unsettled != "" || h.agent.Turn != "" {
					t.Fatalf("terminal receipt not reconciled: %+v", h.agent)
				}
				// If alpha was already off the queue, its terminal receipt must
				// let beta proceed on the first claim, not count a phantom retry.
				h.agent.Unsettled, h.agent.UnsettledScope = j.ID, j.Scope
				beta, err := r.claim()
				if err != nil {
					t.Fatal(err)
				}
				previousScope := beta.turnJob().Scope
				h.agent.Model = Model{Provider: "custom", Model: "changed-during-probe"}
				if !r.reconcileSender(t.Context(), beta, *beta.turnJob(), token) || h.agent.Unsettled != "" {
					t.Fatal("terminal orphan not cleared")
				}
				fresh, err := r.claim()
				if err != nil || fresh.turnJob().Tries != 1 || fresh.turnJob().Scope == previousScope {
					t.Fatal("orphan recovery must stay on first delivery and use current policy")
				}
			} else if reconciled || len(h.agent.Pending) != 2 || h.agent.Pending[0].ID != "alpha" || h.agent.Unsettled != "alpha" || h.agent.Turn != "alpha" {
				t.Fatalf("denied probe released unresolved payer: %+v", h.agent)
			}
		})
	}
}
