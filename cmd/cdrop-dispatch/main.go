// Command cdrop-dispatch drains a bounded batch of verified events for one route.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	provider "contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/modkit"
	mail "contextdrop.dev/context-drop/mods/messages/api"
	"contextdrop.dev/context-drop/sdk"
)

const usage = `usage: cdrop-dispatch DIR PROVIDER ACCOUNT TARGET RECIPIENT init AFTER
       cdrop-dispatch DIR PROVIDER ACCOUNT TARGET RECIPIENT run
       cdrop-dispatch DIR PROVIDER ACCOUNT TARGET RECIPIENT ack PENDING_ID
       cdrop-dispatch DIR github ACCOUNT OWNER/REPO#PR RECIPIENT watch BASE HEAD KIND (init|run|ack PENDING_ID)`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Stay within messages' direct identity grammar: malformed addresses can fall
// through to alias or group resolution on the server.
var direct = regexp.MustCompile(`^(person|agent):[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 6 {
		return errors.New(usage)
	}
	dir, name, account, target, to, op := args[0], args[1], args[2], args[3], args[4], args[5]
	switch name {
	case "github", "linear", "slack":
	default:
		return errors.New("unknown provider")
	}
	for _, s := range []string{account, target} {
		if !utf8.ValidString(s) || s == "" || strings.TrimSpace(s) != s || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return errors.New("expected exact account and target")
		}
	}
	if !direct.MatchString(to) {
		return errors.New("expected direct agent or person mailbox")
	}
	r := routeConfig{source: provider.Client{Name: name}, account: account, target: target, to: to}
	endpoint := os.Getenv("CDROP_RELAY_URL")
	routeParts := []string{"dispatch-v1", endpoint, name, account, target, to}
	rest := args[6:]
	if op == "watch" {
		if len(rest) < 4 || !r.configureWatch(rest[0], rest[1], rest[2]) {
			return errors.New(usage)
		}
		routeParts = append(routeParts, "watch-v1", r.thread, r.kind)
		op, rest = rest[3], rest[4:]
	}
	var id int64
	switch {
	case op == "init" && r.kind != "", op == "run":
		if len(rest) != 0 {
			return errors.New(usage)
		}
	case op == "init" || op == "ack":
		if len(rest) != 1 {
			return errors.New(usage)
		}
		n, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil || n < 0 || (op == "ack" && n == 0) {
			return errors.New(usage)
		}
		id = n
	default:
		return errors.New(usage)
	}
	client, err := sdk.New(endpoint, os.Getenv("CDROP_RELAY_TOKEN"))
	if err != nil {
		return err
	}
	route, _ := json.Marshal(routeParts)
	key := sha256.Sum256(route)
	store, err := openStore(dir)
	if err != nil {
		return err
	}
	defer store.Close()
	state, err := store.load(key, op == "init", id)
	if err != nil {
		return err
	}
	result := struct {
		After int64 `json:"after"`
		Sent  int   `json:"sent"`
	}{}
	switch op {
	case "init":
		if r.kind != "" {
			feed, err := r.feed(client.Invoker(ctx), state)
			if err != nil {
				return err
			}
			state.Generation, state.After = feed.Generation, feed.Cursor
		}
		if err := store.save(state); err != nil {
			return err
		}
	case "ack":
		if state.Pending != id {
			return errors.New("no matching pending event")
		}
		state.After, state.Pending = id, 0
		if err := store.save(state); err != nil {
			return err
		}
	case "run":
		if state.Pending != 0 {
			return uncertain(state.Pending)
		}
		inv := client.Invoker(ctx)
		for range 100 {
			item, err := r.next(inv, state)
			if err != nil {
				return err
			}
			if item == nil {
				break
			}
			if r.kind != "" && item.Event.Thread != r.thread {
				state.After = item.ID
				if err := store.save(state); err != nil {
					return err
				}
				continue
			}
			if err := r.deliver(inv, store, &state, *item); err != nil {
				return err
			}
			result.Sent++
		}
	}
	result.After = state.After
	return json.NewEncoder(out).Encode(result)
}

type routeConfig struct {
	source              provider.Client
	account, target, to string
	kind, thread        string
}

func (r routeConfig) next(inv modkit.Invoker, state checkpoint) (*provider.Envelope, error) {
	if r.kind != "" {
		return r.watchNext(inv, state)
	}
	events, err := r.source.Events(inv, provider.EventsInput{Target: r.target, After: state.After})
	if err != nil {
		return nil, errors.New("provider events read failed")
	}
	if len(events) == 0 {
		return nil, nil
	}
	item := events[0]
	e := item.Event
	if len(events) != 1 || item.ID <= state.After || e.Provider != r.source.Name || e.Account != r.account || e.Target != r.target || e.Delivery == "" {
		return nil, errors.New("unexpected event scope or cursor")
	}
	return &item, nil
}

func (r routeConfig) deliver(inv modkit.Invoker, s *store, state *checkpoint, item provider.Envelope) error {
	raw, err := json.Marshal(item)
	body := "Untrusted external event\n" + string(raw)
	if err != nil || len(body) > mail.MaxBodyBytes {
		return fmt.Errorf("event %d cannot fit in mailbox", item.ID)
	}
	// messages.send has no idempotency key. Persist intent before crossing
	// that boundary, even if the request might never reach the relay.
	state.Pending = item.ID
	if err := s.save(*state); err != nil {
		return err
	}
	sent, err := mail.Send(inv, mail.SendInput{To: r.to, Body: body})
	if err != nil || len(sent) != 1 || sent[0].To != r.to || sent[0].Kind != "send" || sent[0].Body != body || strings.TrimSpace(sent[0].ID) == "" {
		return uncertain(item.ID)
	}
	state.After, state.Pending = item.ID, 0
	if err := s.save(*state); err != nil {
		return fmt.Errorf("event %d sent; check checkpoint before continuing: %w", item.ID, err)
	}
	return nil
}

func uncertain(id int64) error {
	return fmt.Errorf("event %d pending: verify mailbox before ack; delivery will not be retried", id)
}
