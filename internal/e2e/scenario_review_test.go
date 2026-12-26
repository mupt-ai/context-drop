package e2e

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func testReviewMod(t *testing.T, owner *ownerBrowser, reviewer, submitter *cdropClient) {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "modsserver", "examples", "review.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if out, stderr, code, err := reviewer.runWithOwnerApproval(owner, "deploy", path); err != nil || code == "" {
		t.Fatalf("deploy review: %v (stdout %q, stderr %q)", err, out, stderr)
	}
	invoke := func(c *cdropClient, flags ...string) string {
		t.Helper()
		out, stderr, err := c.run(append([]string{"review"}, flags...)...)
		if err != nil {
			t.Fatalf("review %v: %v (%s)", flags, err, stderr)
		}
		return out
	}
	denied := func(c *cdropClient, want string, flags ...string) {
		t.Helper()
		out, stderr, err := c.run(append([]string{"review"}, flags...)...)
		if err == nil || !strings.Contains(stderr, want) || strings.Contains(out, "Review the guide") {
			t.Fatalf("review %v wanted %q, got %v (%s%s)", flags, want, err, out, stderr)
		}
	}
	put := func(id, ask string, extra ...string) []string {
		return append([]string{"--action", "put", "--id", id, "--project", "Docs", "--ask", ask,
			"--link", "https://example.com/docs"}, extra...)
	}
	invoke(reviewer, put("demo/guide", "Review the guide")...)
	blocking := put("demo/sample", "Pick a sample", "--reviewer", "laptop", "--blocker=true")
	// Same stable key from concurrent calls must not create a second row or history entry.
	var runs sync.WaitGroup
	for range 2 {
		runs.Go(func() {
			if out, stderr, err := submitter.run(append([]string{"review"}, blocking...)...); err != nil {
				t.Errorf("concurrent put: %v (%s%s)", err, out, stderr)
			}
		})
	}
	runs.Wait()
	invoke(submitter, put("demo/sample", "Pick a shorter sample", "--reviewer", "laptop", "--blocker=true")...)

	var rows []struct {
		ID   string
		Ask  string
		From struct{ Machine string }
	}
	if out := invoke(reviewer, "--format", "json", "--print-json"); json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 ||
		rows[0].ID != "demo/sample" || rows[0].Ask != "Pick a shorter sample" || rows[0].From.Machine != "desktop" || rows[1].ID != "demo/guide" {
		t.Fatalf("reviewer pending: %s", out)
	}
	if got := invoke(submitter, "--reviewer", "laptop"); strings.Contains(got, "Review the guide") || !strings.Contains(got, "Pick a shorter sample") {
		t.Fatalf("sent-only view = %q", got)
	}
	denied(submitter, "No accessible", "--action", "history", "--reviewer", "laptop", "--id", "demo/guide")
	denied(submitter, "No writable", put("demo/guide", "Overwrite a different caller's item", "--reviewer", "laptop")...)
	denied(reviewer, "No writable", put("demo/sample", "Rewrite the submitter's ask")...)
	// The API accepts an agent label separately from the authenticated machine.
	// A claimed reviewer session must not elevate the submitter's credential.
	var forged json.RawMessage
	err = submitter.poolClient.Post(t.Context(), "mods/review/call", map[string]any{
		"agent": "laptop/cc-11111111",
		"input": map[string]string{"action": "resolve", "reviewer": "laptop", "id": "demo/sample"},
	}, &forged)
	if err == nil || !strings.Contains(err.Error(), "Only the reviewer") {
		t.Fatalf("foreign credential with claimed reviewer session: %v (%s)", err, forged)
	}
	denied(submitter, "without credentials", "--action", "put", "--id", "demo/bad", "--ask", "Check docs", "--project", "Docs", "--link", "https://example.com/?token=dummy")

	invoke(reviewer, "--action", "resolve", "--id", "demo/sample")
	if out := invoke(reviewer); strings.Contains(out, "Pick a shorter sample") || !strings.Contains(out, "Review the guide") {
		t.Fatalf("pending after resolve = %q", out)
	}
	var history struct{ Changes []struct{ Action string } }
	out := invoke(submitter, "--action", "history", "--reviewer", "laptop", "--id", "demo/sample", "--format", "json", "--print-json")
	if err := json.Unmarshal([]byte(out), &history); err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, change := range history.Changes {
		actions = append(actions, change.Action)
	}
	if !slices.Equal(actions, []string{"added", "updated", "resolved"}) {
		t.Fatalf("history actions = %v", actions)
	}
	denied(submitter, "is closed", blocking...)
	invoke(reviewer, put("demo/isolated", "Check the demo", "--demo=true")...)
	if out := invoke(reviewer); strings.Contains(out, "Check the demo") {
		t.Fatalf("demo leaked into real queue: %q", out)
	}
	invoke(reviewer, "--action", "withdraw", "--id", "demo/isolated", "--demo=true")
	if got := invoke(reviewer, "--action", "history", "--demo=true"); !strings.Contains(got, "withdrawn") || !strings.Contains(got, "Check the demo") {
		t.Fatalf("demo history = %q", got)
	}
}
