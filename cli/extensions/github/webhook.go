package github

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensions/internal/webhook"
)

type hint struct {
	Installation struct{ ID int64 }
	Repository   struct {
		FullName string `json:"full_name"`
	}
	Number      int
	SHA, Ref    string
	CheckRun    head `json:"check_run"`
	CheckSuite  head `json:"check_suite"`
	WorkflowRun head `json:"workflow_run"`
}
type head struct {
	SHA string `json:"head_sha"`
}

func (h hint) matches(event string, w prWatch) bool {
	if h.Installation.ID <= 0 || w.Installation != h.Installation.ID || !strings.EqualFold(h.Repository.FullName, w.Repo) {
		return false
	}
	switch event {
	case "pull_request":
		return h.Number == w.PR
	case "push":
		return w.Base != "" && h.Ref == "refs/heads/"+w.Base
	case "check_run":
		h.SHA = h.CheckRun.SHA
	case "check_suite":
		h.SHA = h.CheckSuite.SHA
	case "workflow_run":
		h.SHA = h.WorkflowRun.SHA
	case "status":
	default:
		return false
	}
	return h.SHA != "" && h.SHA == w.Head
}

func (e *Ext) webhook(w http.ResponseWriter, r *http.Request) {
	body := webhook.Read(w, r, e.WebhookSecret, "X-Hub-Signature-256", "sha256=")
	if body == nil {
		return
	}
	var h hint
	if json.Unmarshal(body, &h) != nil {
		w.WriteHeader(400)
		return
	}
	event := r.Header.Get("X-GitHub-Event")
	if h.Installation.ID <= 0 || h.Repository.FullName == "" {
		w.WriteHeader(204)
		return
	}
	org, ok, err := e.host.Owner(Name, strconv.FormatInt(h.Installation.ID, 10))
	if err != nil {
		w.WriteHeader(503)
		return
	}
	if !ok {
		w.WriteHeader(204)
		return
	}
	// Delivery IDs are unsigned. Bound replay bookkeeping by org, not sender.
	key := fmt.Sprintf("%x", sha256.Sum256(body))
	var snapshot subscriptions
	if _, err := e.host.Get(watchStore, org, &snapshot); err != nil {
		w.WriteHeader(503)
		return
	}
	matches := func(p prWatch) bool { return h.matches(event, p) }
	if slices.Contains(snapshot.Recent, key) || !slices.ContainsFunc(snapshot.Watches, matches) {
		w.WriteHeader(204)
		return
	}
	var st subscriptions
	if err := e.host.Update(r.Context(), watchStore, org, &st, func() error {
		if slices.Contains(st.Recent, key) {
			return nil
		}
		found := false
		for i, p := range st.Watches {
			if matches(p) {
				found = true
				st.Watches[i].Next = time.Time{}
			}
		}
		if found {
			st.Recent = append(st.Recent, key)
			if len(st.Recent) > 128 {
				st.Recent = st.Recent[1:]
			}
		}
		return nil
	}); err != nil {
		w.WriteHeader(503)
		return
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
	w.WriteHeader(204)
}
