package sdk_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/sdk"
)

func apps(t *testing.T, db string) *sdk.Client {
	t.Helper()
	packages := []string{"../../examples/mockrelay", "../../cmd/cdrop"}
	dir := harness.Build(t, packages...)
	// Compile an external SDK consumer with its own module and no private imports.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	src, err := os.ReadFile("../../examples/triage/main.go")
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf("module fixture.test/triage\n\ngo 1.27.4\nrequire contextdrop.dev/context-drop v0.0.0\nreplace contextdrop.dev/context-drop => %q\nreplace contextdrop.dev/context-drop/core => %q\n", root, filepath.Join(root, "core"))
	for name, b := range map[string][]byte{"main.go": src, "go.mod": []byte(manifest)} {
		if err := os.WriteFile(filepath.Join(external, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-mod=mod", "-o", filepath.Join(dir, "triage"), ".")
	build.Dir = external
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	endpoint, _ := harness.Start(t, filepath.Join(dir, "mockrelay"), []string{"DATABASE_URL=" + db})
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CDROP_RELAY_URL=" + endpoint}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		return string(out)
	}
	bot := client(t, endpoint, "bot")
	other := client(t, endpoint, "logic")
	_, err = other.Invoke(ctx, "mock.outbox", struct{}{})
	code(t, err, "denied")
	_, err = other.Invoke(ctx, "routing.post", map[string]string{"target": "pr/42", "text": "unauthorized"})
	code(t, err, "denied")
	catalog, err := bot.Discover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cli := exec.CommandContext(ctx, filepath.Join(dir, "cdrop"), "mods", "--json")
	cli.Env = []string{"CDROP_RELAY_URL=" + endpoint, "CDROP_RELAY_TOKEN=bot"}
	data, err := cli.Output()
	if err != nil {
		t.Fatal(err)
	}
	var methods []sdk.Method
	if err := json.Unmarshal(data, &methods); err != nil {
		t.Fatal(err)
	}
	for i, m := range methods {
		if m.Event && string(m.Output) == "null" {
			methods[i].Output = nil
		}
	}
	normalized := func(ms []sdk.Method) any {
		b, err := json.Marshal(ms)
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if !reflect.DeepEqual(normalized(catalog), normalized(methods)) {
		t.Fatal("CLI and SDK discovery differ")
	}
	code(t, bot.Publish(ctx, "mock.issue", false), "invalid_input")
	type post struct{ Target, Text string }
	outbox := func(n int) []post {
		t.Helper()
		posts, err := sdk.Call[[]post](ctx, bot, "mock.outbox", struct{}{})
		if err != nil || len(posts) != n {
			t.Fatalf("expected %d posts, got %+v: %v", n, posts, err)
		}
		return posts
	}
	run("python3", "../../examples/prbot/main.py")
	review := outbox(1)[0]
	if review.Target != "pr/42" || !strings.Contains(review.Text, "logic: Use <") || !strings.Contains(review.Text, "tests: Add a test") {
		t.Fatalf("review %+v", review)
	}
	for i, tc := range []struct{ input, agent, answer string }{
		{"Docs help", "agent:docs", "cdrop mods"},
		{"Relay stopped", "agent:runtime", "steps to reproduce"},
	} {
		out := run(filepath.Join(dir, "triage"), tc.input)
		answer := outbox(i + 2)[i+1]
		if !strings.Contains(out, tc.agent) || answer.Target != "issue/17" || !strings.Contains(answer.Text, tc.answer) {
			t.Fatalf("route %q: %s %+v", tc.input, out, answer)
		}
	}
	for _, id := range []string{"bot", "logic", "tests", "docs", "runtime"} {
		inbox, err := sdk.Call[[]any](ctx, client(t, endpoint, id), "messages.inbox", struct{}{})
		if err != nil || len(inbox) != 0 {
			t.Fatalf("%s unread %d: %v", id, len(inbox), err)
		}
	}
	return bot
}
