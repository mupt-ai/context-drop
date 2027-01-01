package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/modkit"
)

type client struct {
	context.Context
	io.Writer
}

type relay interface {
	modkit.Invoker
	Discover() (json.RawMessage, error)
}

type direct struct {
	cmd      client
	endpoint string
}

func (d direct) Discover() (json.RawMessage, error) {
	return relayRequest(d.cmd, d.endpoint, nil)
}

func (d direct) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{"name": name, "input": input})
	if err != nil {
		return nil, err
	}
	return relayRequest(d.cmd, d.endpoint, body)
}

type relayMethod struct {
	Aliases     []string        `json:"aliases,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Input       json.RawMessage `json:"input"`
	Output      json.RawMessage `json:"output"`
	Event       bool            `json:"event"`
}

func relayRequest(cmd client, endpoint string, body []byte) (json.RawMessage, error) {
	if endpoint == "" {
		return nil, errors.New("set CDROP_RELAY_URL to select a relay")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !(u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, errors.New("CDROP_RELAY_URL requires HTTPS or a loopback IP")
	}
	token := os.Getenv("CDROP_RELAY_TOKEN")
	if token == "" {
		return nil, errors.New("set CDROP_RELAY_TOKEN for this relay")
	}
	verb, path := "GET", "discover"
	if body != nil {
		verb, path = "POST", "invoke"
	}
	req, err := http.NewRequestWithContext(cmd.Context, verb, u.JoinPath(path).String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Result json.RawMessage                 `json:"result"`
		Error  *struct{ Code, Message string } `json:"error"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out)
	if out.Error != nil {
		return nil, fmt.Errorf("%s: %s", out.Error.Code, out.Error.Message)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("relay: %s", resp.Status)
	}
	if err != nil || len(out.Result) == 0 {
		return nil, errors.New("invalid relay response")
	}
	return out.Result, nil
}

func relayCatalog(r relay) ([]relayMethod, error) {
	data, err := r.Discover()
	if err != nil {
		return nil, err
	}
	var list []relayMethod
	if err = json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	for i, m := range list {
		var metadata struct {
			Aliases []string `json:"x-cdrop-aliases"`
		}
		if json.Unmarshal(m.Input, &metadata) == nil {
			list[i].Aliases = append(m.Aliases, metadata.Aliases...)
		}
	}
	return list, nil
}

func listRelay(cmd client, asJSON bool) error {
	r, err := selectedRelay(cmd)
	if err != nil {
		return err
	}
	list, err := relayCatalog(r)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(cmd.Writer, list)
	}
	for _, m := range list {
		if !m.Event {
			label := m.Name
			if len(m.Aliases) > 0 {
				label += " (" + strings.Join(m.Aliases, ", ") + ")"
			}
			fmt.Fprintln(cmd.Writer, label, m.Description)
		}
	}
	return nil
}

func callRelay(cmd client, name string, args []string) error {
	// Keep the same authenticated relay for sending and polling. Cancelling
	// this context also interrupts a pending request on the pinned profile.
	ctx, cancel := context.WithCancelCause(cmd.Context)
	defer cancel(nil)
	cmd.Context = ctx
	r, err := selectedRelay(cmd)
	if err != nil {
		return err
	}
	list, err := relayCatalog(r)
	if err != nil {
		return err
	}
	m, args, err := resolve(list, name, args)
	// Older servers advertised a live mailbox operation under this isolated alias.
	if err == nil && name == "ask" && m.Name != "agents.ask" {
		return errors.New("isolated ask unavailable on this server")
	}
	if err != nil {
		return err
	}
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		return writeJSON(cmd.Writer, m)
	}
	if name == "send" && m.Name == "messages.send" && sendOptions(args) {
		return sendCommand(cmd, r, args, cancel)
	}
	input, raw, err := relayInput(m.Input, args)
	if err != nil {
		return err
	}
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	out, err := r.Invoke(m.Name, body)
	if err != nil {
		return err
	}
	return printOutput(cmd.Writer, out, raw)
}

// Canonical names win, including the two-word MOD METHOD form. Only
// advertised, unambiguous aliases may select a method.
func resolve(list []relayMethod, name string, args []string) (relayMethod, []string, error) {
	pair := ""
	if !strings.Contains(name, ".") && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		pair = name + "." + args[0]
	}
	for _, m := range list {
		if !m.Event && pair != "" && m.Name == pair {
			return m, args[1:], nil
		}
	}
	for _, m := range list {
		if !m.Event && m.Name == name {
			return m, args, nil
		}
	}
	var match relayMethod
	for _, m := range list {
		if m.Event || !slices.Contains(m.Aliases, name) {
			continue
		}
		if match.Name != "" {
			return relayMethod{}, nil, fmt.Errorf("ambiguous alias %q, use MOD.METHOD", name)
		}
		match = m
	}
	if match.Name != "" {
		return match, args, nil
	}
	if pair != "" {
		name = pair
	}
	return relayMethod{}, nil, fmt.Errorf("unknown relay method %q, see cdrop mods", name)
}

func relayInput(schema json.RawMessage, args []string) (any, bool, error) {
	if len(args) >= 2 && args[0] == "--json" {
		raw := len(args) == 3 && args[2] == "--print-json"
		if !json.Valid([]byte(args[1])) || len(args) > 2 && !raw {
			return nil, false, errors.New("use --json VALUE [--print-json]")
		}
		return json.RawMessage(args[1]), raw, nil
	}
	var fields inputSchema
	if err := json.Unmarshal(schema, &fields); err != nil {
		return nil, false, errors.New("pass the input with --json")
	}
	return modInput(fields, args)
}
