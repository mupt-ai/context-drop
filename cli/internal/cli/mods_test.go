package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/modsserver"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

const greetMod = `import { mod, z } from "@contextdrop/mod"
export default mod({
  name: "greet",
  description: "Greets people, as a table",
  input: z.object({ who: z.array(z.string()).describe("names"), loud: z.boolean().default(false), times: z.number().default(1) }),
  run({ who, loud, times }) {
    return who.map(w => ({ name: w, greeting: (loud ? "HI " : "hi ") + w, times }))
  },
})`

// joinModOrg starts a server with mods on and joins this machine to it as laptop.
func joinModOrg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	token, _ := store.CreateOrg("acme")
	srv := orgserver.New(store, "", nil)
	mux := http.NewServeMux()
	srv.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	rt, err := modsserver.NewRuntime("")
	if err != nil {
		t.Fatal(err)
	}
	mdb, err := db.Open(filepath.Join(t.TempDir(), "mods.db"))
	if err != nil {
		_ = rt.Close()
		t.Fatal(err)
	}
	ms, err := modsserver.OpenStore(mdb)
	if err != nil {
		_ = mdb.Close()
		_ = rt.Close()
		t.Fatal(err)
	}
	const secret = "test-mods-secret"
	client, stop, err := modsserver.StartLoopback(ms, rt, hs.URL, secret, 20*time.Second, nil)
	if err != nil {
		_ = mdb.Close()
		_ = rt.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = stop(ctx)
		_ = mdb.Close()
	})
	srv.ModsSecret = secret
	srv.Mods = client
	if _, _, err := executeRoot(t, "join", "--server", hs.URL, "--name", "laptop", "--no-daemon", "--no-agents", token); err != nil {
		t.Fatal(err)
	}
}

func TestDeployThenCallAModLikeACommand(t *testing.T) {
	joinModOrg(t)
	file := filepath.Join(t.TempDir(), "greet.ts")
	os.WriteFile(file, []byte(greetMod), 0o600)
	out, _, err := executeRoot(t, "deploy", file)
	if err != nil || !strings.Contains(out, "Deployed greet (can: nothing)") {
		t.Fatalf("deploy: %q, %v", out, err)
	}
	out, _, err = executeRoot(t, "mods")
	if err != nil || !strings.Contains(out, "greet") || !strings.Contains(out, "Greets people") {
		t.Fatalf("mods: %q, %v", out, err)
	}
	// Flags are coerced to the input's types; a list of objects prints as a table.
	out, _, err = executeRoot(t, "call", "greet", "--who", "ada", "--who=bob", "--loud", "--times", "2")
	if err != nil || !strings.Contains(out, "NAME") || !strings.Contains(out, "HI bob") || !strings.Contains(out, "  2") {
		t.Fatalf("call: %q, %v", out, err)
	}
	if _, _, err := executeRoot(t, "call", "greet", "--nope", "x"); err == nil || !strings.Contains(err.Error(), "unknown flag --nope") {
		t.Fatalf("unknown flag: %v", err)
	}
	out, _, err = executeRoot(t, "call", "greet", "--json", `{"who":["cy"]}`, "--print-json")
	if err != nil || strings.TrimSpace(out) != `[{"name":"cy","greeting":"hi cy","times":1}]` {
		t.Fatalf("--json: %q, %v", out, err)
	}
	out, _, err = executeRoot(t, "greet", "--help")
	if err == nil {
		t.Fatalf("an unknown command should fail without the rewrite: %q", out)
	}
	root := NewRootCommand(BuildInfo{})
	if got := ModCallArgs(root, []string{"greet", "--who", "ada"}); strings.Join(got, " ") != "call greet --who ada" {
		t.Fatalf("rewrite = %v", got)
	}
	// `ask` is a command, as it is a built-in tool of the MCP server: no mod takes the name.
	if got := ModCallArgs(root, []string{"ask", "devbox/cc-1", "ready?"}); got[0] != "ask" {
		t.Fatalf("ask was rewritten: %v", got)
	}
	if !slices.Contains(builtinNames(), "ask") {
		t.Fatal("the MCP server has no built-in ask")
	}
	if got := ModCallArgs(root, []string{"list", "--json"}); got[0] != "list" {
		t.Fatalf("a built-in was rewritten: %v", got)
	}
}

func TestModCallerDistinguishesCodexThreadsOnOneProcess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CONTEXT_DROP_HOME", home)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/acme/mods":
			io.WriteString(w, `[{"name":"land-caller","input":{"type":"object"}}]`)
		case "/v1/acme/mods/land-caller/call":
			var request struct{ Agent string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"output": request.Agent})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	if err := pool.SaveMembership(home, pool.Membership{Server: srv.URL, Org: "acme", Machine: "laptop", Credential: "test"}); err != nil {
		t.Fatal(err)
	}
	const a, b, unrelated = "01912345-0000-7000-8000-000000000001", "01912345-0000-7000-8000-000000000002", "01912345-0000-7000-8000-000000000003"
	withSessions(t)
	sessions := []agents.Session{
		{Agent: agents.Codex, NativeID: a, PID: 42},
		{Agent: agents.Codex, NativeID: b, PID: 42},
		{Agent: agents.Codex, NativeID: unrelated, PID: 43},
	}
	allProviders = func() []agents.Provider { return []agents.Provider{listedProvider{slices.Clone(sessions)}} }
	baseEnv, basePID := newEnv, selfPID
	t.Cleanup(func() { newEnv, selfPID = baseEnv, basePID })
	selfPID = func() int { return 500 }
	newEnv = func() (*agents.Env, error) {
		env, err := baseEnv()
		env.Getenv = os.Getenv
		env.Processes = func(context.Context) (map[int]agents.Process, error) {
			return map[int]agents.Process{
				500: {PID: 500, PPID: 42},
				42:  {PID: 42, PPID: 1, Command: "codex app-server --managed-daemon"},
				43:  {PID: 43, PPID: 1, Command: "codex app-server"},
			}, nil
		}
		return env, err
	}
	want := func(thread string) string { return agents.MakeID(agents.Codex, thread) }
	t.Run("CLI", func(t *testing.T) {
		t.Setenv("CODEX_THREAD_ID", a)
		out, _, err := executeRoot(t, "call", "land-caller")
		if err != nil || strings.TrimSpace(out) != want(a) {
			t.Fatalf("CLI mod caller = %q, %v; want %s", out, err, want(a))
		}
	})
	t.Run("MCP", func(t *testing.T) {
		t.Setenv("CODEX_THREAD_ID", "") // Codex starts its MCP server without a thread in the environment.
		var in, out bytes.Buffer
		for i, thread := range []string{a, b, unrelated, ""} {
			fmt.Fprintf(&in, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"land-caller","arguments":{},"_meta":{"threadId":%q}}}`+"\n", i+1, thread)
		}
		cmd := newMCPCommand()
		cmd.SetIn(&in)
		cmd.SetOut(&out)
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantByID := map[int]string{1: want(a), 2: want(b), 3: "", 4: ""}
		for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
			var reply struct {
				ID     int
				Result struct {
					Content []struct{ Text string }
					IsError bool
				}
			}
			if err := json.Unmarshal([]byte(line), &reply); err != nil {
				t.Fatal(err)
			}
			if len(reply.Result.Content) != 1 || reply.Result.Content[0].Text != wantByID[reply.ID] || reply.Result.IsError {
				t.Errorf("MCP mod caller in %s; want %s", line, wantByID[reply.ID])
			}
			delete(wantByID, reply.ID)
		}
		if len(wantByID) > 0 {
			t.Fatalf("missing MCP replies: %v", wantByID)
		}
	})
}

func TestMCPServesBuiltinsAndMods(t *testing.T) {
	joinModOrg(t)
	m, _ := membership()
	c := pool.Client{Membership: m}
	if err := c.Post(context.Background(), "mods/deploy", map[string]any{"source": greetMod}, nil); err != nil {
		t.Fatal(err)
	}
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"greet","arguments":{"who":["ada"]}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"mods"}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	srv := &mcpServer{client: c, out: &out}
	if err := srv.serve(context.Background(), strings.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(out.String(), "\n") < 4 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	byID := map[string]json.RawMessage{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		json.Unmarshal([]byte(line), &msg)
		byID[string(msg.ID)] = msg.Result
	}
	if !strings.Contains(string(byID["1"]), `"listChanged":true`) {
		t.Fatalf("initialize = %s", byID["1"])
	}
	for _, tool := range []string{`"name":"list"`, `"name":"read"`, `"name":"send"`, `"name":"start"`, `"name":"stop"`, `"name":"machines"`,
		`"name":"mods"`, `"name":"upload"`, `"name":"greet"`, `"description":"Org mod (by laptop; can use nothing of the org's): Greets people, as a table"`} {
		if !strings.Contains(string(byID["2"]), tool) {
			t.Fatalf("tools/list lacks %s: %s", tool, byID["2"])
		}
	}
	if !strings.Contains(string(byID["3"]), `hi ada`) {
		t.Fatalf("tools/call = %s", byID["3"])
	}
	if mods := string(byID["4"]); !strings.Contains(mods, `greet`) || !strings.Contains(mods, `Greets people`) || !strings.Contains(mods, `author`) {
		t.Fatalf("mods = %s", mods)
	}
}

// Muse Code's rules name one tool each, so a mod deployed after setup had none and Muse Code asked
// before every call. The MCP server adds a rule for each tool it lists, where setup allowed Context
// Drop's tools, and uninstall takes them out again.
func TestMCPAllowsModsInMuseCode(t *testing.T) {
	joinModOrg(t)
	home := t.TempDir()
	oldHome, oldGet := userHome, getenv
	t.Cleanup(func() { userHome, getenv = oldHome, oldGet })
	userHome = func() (string, error) { return home, nil }
	getenv = func(string) string { return "" }
	policy := musePolicy(home)

	m, _ := membership()
	c := pool.Client{Membership: m}
	// Muse Code calls a tool mcp__<server>__<tool> with every "-" made "_".
	source := strings.Replace(greetMod, `"greet"`, `"greet-all"`, 1)
	if !strings.Contains(source, `"greet-all"`) {
		t.Fatal("greetMod no longer names itself \"greet\"")
	}
	if err := c.Post(context.Background(), "mods/deploy", map[string]any{"source": source}, nil); err != nil {
		t.Fatal(err)
	}
	srv := &mcpServer{client: c, out: io.Discard}

	// Setup allowed nothing here (--no-reply, or no Muse Code): listing the tools changes nothing.
	srv.tools(context.Background())
	if _, err := os.Stat(policy); err == nil {
		t.Fatalf("%s was written with no permission from setup", policy)
	}
	mine := `{"effect":"allow","durability":"local_persistent","rule":{"kind":"tool_action","tool_name":"mcp__linear__get_issue"},"reason":null}`
	os.MkdirAll(filepath.Dir(policy), 0o755)
	os.WriteFile(policy, []byte(`{"schema_version":2,"rules":[`+mine+`]}`), 0o600)
	srv.tools(context.Background())
	if got, _ := os.ReadFile(policy); strings.Contains(string(got), "context_drop") {
		t.Fatalf("policy changed with no permission from setup:\n%s", got)
	}

	// Setup allowed Context Drop's tools, in a version that had only `list`: the mod joins it, once,
	// and so do the tools this version has that that one did not.
	if err := museAllowTools(policy, []string{"list"}); err != nil {
		t.Fatal(err)
	}
	srv.tools(context.Background())
	srv.tools(context.Background())
	allowed := museAllowed(policy)
	if !allowed["mcp__context_drop__greet_all"] || !allowed["mcp__linear__get_issue"] || !museAllows(policy) {
		t.Fatalf("allowed = %v, want the mod and every built-in tool beside the rules already there", allowed)
	}
	got, _ := os.ReadFile(policy)
	if n := strings.Count(string(got), "mcp__context_drop__greet_all"); n != 1 {
		t.Fatalf("the mod is allowed %d times after two listings", n)
	}

	// uninstall takes the mod's rule out with the others.
	if err := museDisallow(policy); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(policy); strings.Contains(string(got), "context_drop") || !strings.Contains(string(got), "mcp__linear__get_issue") {
		t.Fatalf("after uninstall:\n%s", got)
	}
}
