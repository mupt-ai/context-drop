package cli

import (
	"bytes"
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

	"github.com/spf13/cobra"
)

// The standalone relay is opt-in. Never send a joined machine credential to it.
type relayMethod struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Input       json.RawMessage `json:"input"`
	Output      json.RawMessage `json:"output"`
	Event       bool            `json:"event"`
}

func relayRequest(cmd *cobra.Command, endpoint string, body []byte) (json.RawMessage, error) {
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
	req, err := http.NewRequestWithContext(cmd.Context(), verb, u.JoinPath(path).String(), bytes.NewReader(body))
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

func relayCatalog(cmd *cobra.Command, endpoint string) ([]relayMethod, error) {
	data, err := relayRequest(cmd, endpoint, nil)
	if err != nil {
		return nil, err
	}
	var list []relayMethod
	err = json.Unmarshal(data, &list)
	return list, err
}

func listRelay(cmd *cobra.Command, endpoint string, asJSON bool) error {
	list, err := relayCatalog(cmd, endpoint)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(cmd.OutOrStdout(), list)
	}
	for _, m := range list {
		if !m.Event {
			fmt.Fprintln(cmd.OutOrStdout(), m.Name, m.Description)
		}
	}
	return nil
}

func callRelay(cmd *cobra.Command, endpoint, name string, args []string) error {
	list, err := relayCatalog(cmd, endpoint)
	if err != nil {
		return err
	}
	if !strings.Contains(name, ".") && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name += "." + args[0]
		args = args[1:]
	}
	for _, m := range list {
		if m.Event || m.Name != name {
			continue
		}
		if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
			return writeJSON(cmd.OutOrStdout(), m)
		}
		input, raw, err := relayInput(m.Input, args)
		if err != nil {
			return err
		}
		body, err := json.Marshal(map[string]any{"name": name, "input": input})
		if err != nil {
			return err
		}
		out, err := relayRequest(cmd, endpoint, body)
		if err != nil {
			return err
		}
		return printOutput(cmd.OutOrStdout(), out, raw)
	}
	return fmt.Errorf("unknown relay method %q, see cdrop mods", name)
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
