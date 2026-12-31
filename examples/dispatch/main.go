// Command dispatch forwards one matching provider event to a native mailbox.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	provider "contextdrop.dev/context-drop/extensions/api"
	mail "contextdrop.dev/context-drop/mods/messages/api"
	"contextdrop.dev/context-drop/sdk"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 5 {
		return errors.New("usage: dispatch PROVIDER ACCOUNT TARGET RECIPIENT AFTER")
	}
	name, account, target, to := args[0], args[1], args[2], args[3]
	switch name {
	case "github", "slack", "linear":
	default:
		return errors.New("unknown provider")
	}
	after, err := strconv.ParseInt(args[4], 10, 64)
	if err != nil || after < 0 || account == "" || target == "" || !(strings.HasPrefix(to, "agent:") || strings.HasPrefix(to, "person:")) {
		return errors.New("expected account, target, direct recipient and non-negative cursor")
	}
	c, err := sdk.New(os.Getenv("CDROP_RELAY_URL"), os.Getenv("CDROP_RELAY_TOKEN"))
	if err != nil {
		return err
	}
	inv := c.Invoker(ctx)
	events, err := (provider.Client{Name: name}).Incoming(inv, after)
	if err != nil {
		return err
	}
	result := struct {
		After   int64  `json:"after"`
		Message string `json:"message,omitempty"`
	}{After: after}
	if len(events) > 0 {
		item := events[0]
		e := item.Event
		if item.ID <= after || e.Provider != name || e.Account != account {
			return errors.New("unexpected installation or cursor")
		}
		if e.Target == target {
			raw, err := json.Marshal(item)
			if err != nil {
				return err
			}
			body := "Untrusted external event\n" + string(raw)
			if len(body) > mail.MaxBodyBytes {
				return errors.New("event exceeds mailbox limit")
			}
			sent, err := mail.Send(inv, mail.SendInput{To: to, Body: body})
			if err != nil {
				return err
			}
			if len(sent) != 1 || sent[0].To != to || sent[0].ID == "" {
				return errors.New("unexpected mailbox receipt")
			}
			result.Message = sent[0].ID
		}
		result.After = item.ID
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
