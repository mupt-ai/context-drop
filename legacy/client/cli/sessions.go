package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/client/agents"
	"github.com/spf13/cobra"
)

// Seams for tests.
var (
	newEnv       = agents.NewEnv
	allProviders = agents.Providers
)

func discover(ctx context.Context) (*agents.Env, []agents.Provider, agents.Index, error) {
	env, err := newEnv()
	if err != nil {
		return nil, nil, agents.Index{}, err
	}
	providers := allProviders()
	return env, providers, agents.Discover(ctx, env, providers), nil
}

func printWarnings(w io.Writer, idx agents.Index) {
	for _, warning := range idx.Warnings {
		sayWarning(w, "%s", warning)
	}
}

func printSessions(cmd *cobra.Command, sessions []agents.Session, hidden int, asJSON bool) error {
	// On a machine in an org, NETWORK says which of its agents the org can reach, and why.
	var net *network
	if _, isJoined, _ := joined(); isJoined {
		net, _ = readNetwork()
	}
	if asJSON {
		sayHidden(cmd.ErrOrStderr(), hidden, "idle")
		if net == nil {
			return writeJSONList(cmd.OutOrStdout(), sessions)
		}
		// Network is why the org can reach the session: "added", "folder", or "all"; "" when it cannot.
		type listed struct {
			agents.Session
			Network string `json:"network"`
		}
		out := []listed{}
		for _, s := range sessions {
			out = append(out, listed{s, net.by(s)})
		}
		return writeJSON(cmd.OutOrStdout(), out)
	}
	if len(sessions) == 0 {
		if hidden > 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "No agent sessions are working or blocked.")
		} else {
			fmt.Fprintln(cmd.OutOrStdout(), "No live agent sessions.")
		}
		sayHidden(cmd.ErrOrStderr(), hidden, "idle")
		return nil
	}
	columns := []string{"ID", "KIND", "STATUS", "ACTIVE", "CWD", "NAME", "WHERE"}
	if net != nil {
		columns = append(columns, "NETWORK")
	}
	t := newTable(cmd.OutOrStdout(), columns...)
	for _, s := range sessions {
		id := s.ID
		if s.Subagent {
			id = "└ " + id
		}
		row := []string{id, s.Agent, s.Status, ago(s.UpdatedAt), shortPath(s.Cwd), label(s), where(s)}
		if net != nil {
			row = append(row, cmp.Or(net.by(s), "-"))
		}
		t.row(row...)
	}
	if err := t.flush(); err != nil {
		return err
	}
	sayHidden(cmd.ErrOrStderr(), hidden, "idle")
	return nil
}

// priorMatches counts messages in the receiving transcript that already look
// like text, so --wait does not mistake an earlier identical prompt for this one.
func priorMatches(ctx context.Context, env *agents.Env, providers []agents.Provider, idx agents.Index, target agents.Session, text string, since time.Time) int {
	recipient := agents.Receiver(idx, target)
	p, err := agents.ProviderFor(providers, recipient.Agent)
	if err != nil {
		return 0
	}
	msgs, err := p.Transcript(ctx, env, recipient)
	if err != nil {
		return 0
	}
	return agents.SentMatches(msgs, text, since)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// writeJSONList is writeJSON for a list, which is [] and not null when it holds nothing.
func writeJSONList[T any](w io.Writer, list []T) error {
	if list == nil {
		list = []T{}
	}
	return writeJSON(w, list)
}

// where is the WHERE column: the pane a session runs in, or the app hosting it.
func where(s agents.Session) string {
	if s.Location != nil {
		return s.Location.String()
	}
	if s.App != "" {
		return agents.AppLabel(s.App)
	}
	return "-"
}

func label(s agents.Session) string {
	parts := []string{}
	if s.Name != "" {
		parts = append(parts, s.Name)
	}
	if s.Title != "" && s.Title != s.Name {
		parts = append(parts, s.Title)
	}
	return truncateRunes(strings.Join(strings.Fields(strings.Join(parts, " — ")), " "), 70)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

func shortPath(p string) string {
	if home, err := userHome(); err == nil && home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// withFiles lists local files under a message so the recipient can read them
// in place. Every file must exist; paths are made absolute.
func withFiles(text string, files []string) (string, error) {
	if len(files) == 0 {
		return text, nil
	}
	var b strings.Builder
	b.WriteString(text)
	b.WriteString("\n\nFiles (on this machine; read them in place):")
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", fmt.Errorf("--file %s: %w", f, err)
		}
		if info.IsDir() {
			fmt.Fprintf(&b, "\n- %s/ (directory)", abs)
		} else {
			fmt.Fprintf(&b, "\n- %s (%d bytes)", abs, info.Size())
		}
	}
	return b.String(), nil
}

// searchWords is `list`'s search: one word per argument word, with a leading ~ standing for the home
// directory as CWD prints it.
func searchWords(args []string) []string {
	words := strings.Fields(strings.Join(args, " "))
	home, _ := userHome()
	for i, w := range words {
		if home != "" && (w == "~" || strings.HasPrefix(w, "~/")) {
			words[i] = home + w[1:]
		}
	}
	return words
}
