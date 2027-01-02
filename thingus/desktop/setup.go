package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// The distribution bundles cdrop built from the same checkout. A plain
// development build can manage an existing installation without a bundle.
//
//go:embed payload
var bundle embed.FS

func hasBundle() bool {
	_, err := fs.Stat(bundle, "payload/cdrop")
	return err == nil
}

var errInstall = errors.New("Could not install cdrop. Check the account and available space, then refresh.")

func installCLI(ctx context.Context) error {
	binary, err := bundle.Open("payload/cdrop")
	if err != nil {
		return errMissing
	}
	defer binary.Close()
	if runtime.GOOS == "windows" {
		// The payload is the Linux build for Ubuntu. Do not change the
		// distribution, its default account, or an existing installation.
		const install = `set -eu
[ "$(id -u)" != 0 ]
[ -n "$HOME" ]
umask 077
dir="$HOME/.local/bin"
mkdir -p "$dir"
tmp=$(mktemp "$dir/.thingus.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
chmod 700 "$tmp"
ln -T "$tmp" "$dir/cdrop"`
		cmd := wsl(ctx, "/bin/sh", "-c", install)
		cmd.Stdin = binary
		if cmd.Run() != nil {
			return errInstall
		}
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return errInstall
	}
	return installIn(filepath.Join(home, ".local", "bin"), binary)
}

// Publish a complete executable in a single operation. If another installer
// won the race, leave its file alone, including when it is a symbolic link.
func installIn(dir string, binary io.Reader) error {
	if os.MkdirAll(dir, 0755) != nil {
		return errInstall
	}
	f, err := os.CreateTemp(dir, ".thingus-*")
	if err != nil {
		return errInstall
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, binary)
	if closeErr := f.Close(); n == 0 || err != nil || closeErr != nil {
		return errInstall
	}
	if os.Chmod(f.Name(), 0700) != nil || os.Link(f.Name(), filepath.Join(dir, "cdrop")) != nil {
		return errInstall
	}
	return nil
}

// Only forward the short-lived approval prompt to the local window. The
// command owns the approval exchange, membership file and service setup.
type approval struct {
	URL  string `json:"url"`
	Code string `json:"code"`
}

var errSetup = errors.New("Setup did not finish. Refresh to check whether the computer joined or the service needs attention.")

func joinWorkspace(ctx context.Context, accept string, show func(approval)) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	proc, err := cli(ctx, "setup", "--join", "--yes", "--no-agents", "--share-none", "--accept", accept, "--json")
	if err != nil {
		return err
	}
	stdout, err := proc.StdoutPipe()
	if err != nil || proc.Start() != nil {
		return errSetup
	}
	done := readSetup(stdout, show)
	if !done {
		stop()
	}
	if proc.Wait() != nil || !done {
		return errSetup
	}
	return nil
}

func readSetup(stdout io.Reader, show func(approval)) bool {
	decoder := json.NewDecoder(stdout)
	done := false
	for {
		var message struct {
			Event string `json:"event"`
			approval
		}
		if err := decoder.Decode(&message); err != nil {
			return err == io.EOF && done
		}
		switch message.Event {
		case "approval":
			u, err := url.Parse(message.URL)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || message.Code == "" {
				return false
			}
			show(message.approval)
		case "done":
			done = true
		}
	}
}

// Stream approval even if Ubuntu cannot open a browser on the Windows host.
func (p *panel) connect(w http.ResponseWriter, r *http.Request, accept string) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	fail := func(err error) { enc.Encode(map[string]string{"error": err.Error()}) }
	if accept != "org" && accept != "mine" && accept != "none" {
		fail(errStale)
		return
	}
	if !p.mu.TryLock() {
		fail(errors.New("Another step is still running."))
		return
	}
	defer p.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 11*time.Minute)
	defer cancel()
	if p.windows {
		if p.account == "" {
			fail(errUbuntu)
			return
		}
		ctx = context.WithValue(ctx, ubuntuUser{}, p.account)
	}
	if _, err := p.run.shares(ctx); !errors.Is(err, errJoin) {
		fail(errStale)
		return
	}
	err := p.join(ctx, accept, func(a approval) {
		if enc.Encode(a) != nil || http.NewResponseController(w).Flush() != nil {
			cancel()
		}
	})
	if err != nil {
		fail(err)
		return
	}
	enc.Encode(map[string]string{"value": "Connected. Choose what to share below."})
}

// Give a chosen coding app the normal Context Drop integration, separately
// from joining or sharing a session. Never treat an empty plan as success.
func (cmd command) connectApp(ctx context.Context, target string) (string, error) {
	switch target {
	case "codex", "claude", "agy":
	default:
		return "", errStale
	}
	var result struct {
		Agents []struct{ Harness, Status string }
		Failed []string
	}
	if err := cmd.read(ctx, &result, "setup", "agents", "--agents", target, "--yes"); err != nil {
		return "", errors.New("Setup may have finished only some steps. Check that this coding tool is installed for this account, then retry.")
	}
	if len(result.Failed) > 0 {
		return "", errSetup
	}
	for _, entry := range result.Agents {
		if entry.Harness == target && (entry.Status == "added" || entry.Status == "already") {
			return "Tools configured. Restart the coding app, open your project, then refresh Sessions.", nil
		}
	}
	return "", errors.New("No settings found for that coding app. Install and open it first.")
}
