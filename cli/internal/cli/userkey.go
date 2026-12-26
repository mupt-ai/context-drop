package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/clikit"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// Some things only a person should do: answer an agent's permission prompt, or read what agents send them.
// Setup lets agents run every cdrop command without asking, so this machine's credential is not enough for
// them: they take a key that the person holds, from env or typed at a terminal, and never from a flag, which
// a process list and a transcript would show.
func userKey(cmd *cobra.Command, env, what string) (string, error) {
	if key := strings.TrimSpace(os.Getenv(env)); key != "" {
		return key, nil
	}
	if clikit.StdinIsTerminal(cmd) {
		key, err := clikit.ReadSecret(cmd, bufio.NewReader(cmd.InOrStdin()), what+": ")
		if err != nil || key != "" {
			return key, err
		}
	}
	return "", fmt.Errorf("this takes %s: set %s, or run it in a terminal and type it. Don't set it where your agents run, or they can use it too", what, env)
}

// userServer is the server a person's key is for: the org's, when this machine is in one.
func userServer() (string, error) {
	m, isJoined, err := joined()
	if err != nil {
		return "", err
	}
	if isJoined {
		return strings.TrimRight(m.Server, "/"), nil
	}
	return pool.DefaultServer, nil
}

// userDo calls the server with a person's key.
func userDo(ctx context.Context, method, url, key string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// The key goes to this server and nowhere it points.
	client := &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var failed struct {
			Error *pool.Error `json:"error"`
		}
		if json.Unmarshal(raw, &failed) == nil && failed.Error != nil && failed.Error.Message != "" {
			return failed.Error
		}
		return fmt.Errorf("the server answered %s", resp.Status)
	}
	return json.Unmarshal(raw, out)
}
