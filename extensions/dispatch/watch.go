package dispatch

import (
	"errors"
	"regexp"
	"strconv"

	"contextdrop.dev/context-drop/extensions"
	provider "contextdrop.dev/context-drop/extensions/api"
	gh "contextdrop.dev/context-drop/extensions/github/api"
	"contextdrop.dev/context-drop/modkit"
)

var (
	pullTarget   = regexp.MustCompile(`^([A-Za-z0-9-]+)/([A-Za-z0-9_.-]+)#([1-9][0-9]*)$`)
	generationID = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
	deliveryID   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	errFeed      = errors.New("GitHub watch feed unavailable or outside scope")
)

func (r *routeConfig) configureWatch(base, head, kind string) bool {
	account, err := strconv.ParseInt(r.account, 10, 64)
	parts := pullTarget.FindStringSubmatch(r.target)
	if r.source.Name != gh.Name || err != nil || account <= 0 || strconv.FormatInt(account, 10) != r.account || parts == nil || parts[2] == "." || parts[2] == ".." {
		return false
	}
	if _, err := strconv.ParseInt(parts[3], 10, 32); err != nil {
		return false
	}
	switch kind {
	case "pull_request.opened", "pull_request.reopened", "pull_request.synchronize", "pull_request.ready_for_review", "pull_request.closed", "pull_request.merged", "check_run.completed":
		r.kind, r.thread = kind, gh.BranchThread(base, head)
		return r.thread != ""
	}
	return false
}

func (r routeConfig) feed(inv modkit.Invoker, state checkpoint) (provider.Feed, error) {
	in := provider.FeedInput{Account: r.account, Target: r.target, Kind: r.kind, Generation: state.Generation, After: state.After}
	// Missing or null is not a zero cursor: accepting it at init could replay history.
	wire, err := modkit.Invoke[struct {
		Generation string
		Cursor     *int64
		Event      *extensions.Incoming
	}](inv, "github.feed", in)
	if err != nil || wire.Cursor == nil || !generationID.MatchString(wire.Generation) || *wire.Cursor < 0 {
		return provider.Feed{}, errFeed
	}
	f := provider.Feed{Generation: wire.Generation, Cursor: *wire.Cursor, Event: wire.Event}
	if state.Generation == "" {
		if f.Event != nil {
			return provider.Feed{}, errFeed
		}
	} else if f.Generation != state.Generation || (f.Event == nil && f.Cursor != state.After) || (f.Event != nil && f.Cursor <= state.After) {
		return provider.Feed{}, errFeed
	}
	return f, nil
}

func (r routeConfig) watchNext(inv modkit.Invoker, state checkpoint) (*provider.Envelope, error) {
	if state.Generation == "" {
		return nil, errFeed
	}
	f, err := r.feed(inv, state)
	if err != nil || f.Event == nil {
		return nil, err
	}
	e := f.Event
	if e.Provider != gh.Name || e.Account != r.account || e.Target != r.target || e.Kind != r.kind || !deliveryID.MatchString(e.Delivery) {
		return nil, errFeed
	}
	// Notify on structured metadata only. A check name, title or sender is
	// neither a trusted instruction nor evidence of aggregate CI status.
	return &provider.Envelope{ID: f.Cursor, Event: extensions.Incoming{Provider: e.Provider, Account: e.Account, Target: e.Target, Kind: e.Kind, Thread: e.Thread, Delivery: e.Delivery}}, nil
}
