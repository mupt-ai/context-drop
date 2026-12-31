// Command triage simulates one issue webhook and a routed response.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/sdk"
)

type issue struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type message struct {
	ID     string `json:"id"`
	Parent string `json:"parent_id"`
	From   string `json:"from"`
	To     string `json:"to"`
	Body   string `json:"body"`
}

func main() {
	text := "Docs: how do I list installed methods?"
	if len(os.Args) > 1 {
		text = strings.Join(os.Args[1:], " ")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := run(ctx, os.Getenv("CDROP_RELAY_URL"), issue{"issue/17", text}); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, endpoint string, fixture issue) error {
	bot, err := sdk.New(endpoint, "bot")
	if err != nil {
		return err
	}
	catalog, err := bot.Discover(ctx)
	if err != nil {
		return err
	}
	for _, required := range []string{"messages.ask", "messages.reply", "messages.inbox", "messages.read", "routing.post"} {
		if !slices.ContainsFunc(catalog, func(m sdk.Method) bool { return m.Name == required && !m.Event }) {
			return fmt.Errorf("method unavailable: %s", required)
		}
	}
	sub, err := bot.Subscribe(ctx, "mock.issue")
	if err != nil {
		return err
	}
	defer sub.Close()
	if err := bot.Publish(ctx, "mock.issue", fixture); err != nil {
		return err
	}
	event, err := sub.Next(ctx)
	if err != nil {
		return err
	}
	var in issue
	if err := json.Unmarshal(event.Input, &in); err != nil {
		return err
	}
	if event.Access.Caller.ID != "agent:bot" || in != fixture {
		return errors.New("unexpected issue event")
	}

	team := "runtime"
	if strings.Contains(strings.ToLower(in.Text), "docs") {
		team = "docs"
	}
	agent, err := sdk.New(endpoint, team)
	if err != nil {
		return err
	}
	questions, err := sdk.Call[[]message](ctx, bot, "messages.ask", map[string]string{"to": "agent:" + team, "body": in.Text})
	if err != nil {
		return err
	}
	if len(questions) != 1 || questions[0].ID == "" {
		return errors.New("expected one routed question")
	}
	q, err := consume(ctx, agent, "agent:bot", "agent:"+team, questions[0].ID, "")
	if err != nil {
		return err
	}
	body := "Please include the relay status and steps to reproduce."
	if team == "docs" {
		body = "Run cdrop mods --json to list methods and schemas."
	}
	reply, err := sdk.Call[message](ctx, agent, "messages.reply", map[string]string{"id": q.ID, "body": body})
	if err != nil {
		return err
	}
	answer, err := consume(ctx, bot, "agent:"+team, "agent:bot", reply.ID, q.ID)
	if err != nil {
		return err
	}
	receipt, err := sdk.Call[struct {
		ID string `json:"id"`
	}](ctx, bot, "routing.post", map[string]string{"target": in.ID, "text": answer.Body})
	if err != nil {
		return err
	}
	fmt.Printf("%s via %s (%s): %s\n", in.ID, answer.From, receipt.ID, answer.Body)
	return nil
}

// Match both endpoints and the exact thread before recording a read receipt.
func consume(ctx context.Context, c *sdk.Client, from, to, id, parent string) (message, error) {
	inbox, err := sdk.Call[[]message](ctx, c, "messages.inbox", struct{}{})
	if err != nil {
		return message{}, err
	}
	for _, m := range inbox {
		if m.From == from && m.To == to && m.ID == id && m.Parent == parent {
			return sdk.Call[message](ctx, c, "messages.read", map[string]string{"id": id})
		}
	}
	return message{}, errors.New("message missing from demo inbox")
}
