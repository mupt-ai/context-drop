package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	relaycli "contextdrop.dev/context-drop/core/cli"
	messages "contextdrop.dev/context-drop/mods/messages/api"
)

// Leave existing schema-driven invocations (notably --json INPUT) alone.
func sendOptions(args []string) bool {
	for i, arg := range args {
		key, _, _ := strings.Cut(arg, "=")
		if key == "--wait" || key == "--timeout" || arg == "--json" && i == len(args)-1 {
			return true
		}
	}
	return false
}

func sendCommand(cmd client, r relay, args []string, cancel context.CancelCauseFunc) error {
	f := flag.NewFlagSet("send", flag.ContinueOnError)
	var in messages.SendInput
	var raw, wait bool
	var timeout time.Duration
	for i, arg := range args {
		if arg == "--json" && i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
			return errors.New("use positional input and trailing --json for send --wait")
		}
	}
	f.StringVar(&in.To, "to", "", "")
	f.StringVar(&in.Body, "body", "", "")
	f.BoolVar(&raw, "json", false, "")
	f.BoolVar(&raw, "print-json", false, "")
	f.BoolVar(&wait, "wait", false, "")
	f.DurationVar(&timeout, "timeout", 30*time.Minute, "")
	words, tail, err := commandArgs(f, args)
	if err != nil {
		return err
	}
	var timed bool
	f.Visit(func(option *flag.Flag) {
		if option.Name == "timeout" {
			timed = true
		}
	})
	words = append(words, tail...)
	if in.To == "" && len(words) > 0 {
		in.To, words = words[0], words[1:]
	}
	if in.Body == "" {
		in.Body = strings.Join(words, " ")
	} else if len(words) > 0 {
		return errors.New("unexpected arguments with --body")
	}
	if strings.TrimSpace(in.To) == "" || strings.TrimSpace(in.Body) == "" {
		return errors.New("send requires an address and message")
	}
	if timed && (!wait || timeout <= 0) {
		return errors.New("use --wait with a positive --timeout")
	}
	sent, err := messages.Send(r, in)
	if err != nil {
		return err
	}
	if !wait {
		return relaycli.WriteJSON(cmd.Writer, sent)
	}
	timer := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	replies, err := waitReplies(cmd.Context, r, sent)
	if err != nil {
		if cause := context.Cause(cmd.Context); cause != nil {
			err = cause
		}
		return fmt.Errorf("message sent, waiting for reply: %w", err)
	}
	if raw {
		return relaycli.WriteJSON(cmd.Writer, replies)
	}
	for _, m := range replies {
		text := m.Body
		if len(sent) > 1 {
			text = m.From + ": " + text
		}
		if _, err := fmt.Fprintln(cmd.Writer, text); err != nil {
			return err
		}
	}
	return nil
}

// List is read-only, unlike inbox. Copies are committed together in cursor
// order, so replies must follow the last copy. Never print unrelated mail.
func waitReplies(ctx context.Context, r relay, sent []messages.Message) ([]messages.Message, error) {
	if len(sent) == 0 {
		return nil, errors.New("missing send receipt")
	}
	pending := make(map[string]messages.Message, len(sent))
	for _, m := range sent {
		if m.ID == "" || m.To == "" || m.From == "" {
			return nil, errors.New("invalid send receipt")
		}
		pending[m.ID] = m
	}
	in := messages.ListInput{After: sent[len(sent)-1].ID, Limit: new(messages.MaxPageSize)}
	var replies []messages.Message
	for {
		page, err := messages.List(r, in)
		if err != nil {
			return nil, err
		}
		for _, m := range page {
			if m.ID == "" || m.ID == in.After {
				return nil, errors.New("invalid message cursor")
			}
			in.After = m.ID
			parent, ok := pending[m.ParentID]
			if !ok || m.Kind != "reply" || m.From != parent.To || m.To != parent.From {
				continue
			}
			replies = append(replies, m)
			delete(pending, m.ParentID)
			if len(pending) == 0 {
				return replies, nil
			}
		}
		if len(page) < *in.Limit {
			if err := pollDelay(ctx); err != nil {
				return nil, err
			}
		}
	}
}
