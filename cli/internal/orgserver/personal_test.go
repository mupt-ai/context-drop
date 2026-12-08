package orgserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// assistant is a personal agent as the server sees it: something holding a token that calls /mcp.
type assistant struct {
	t                     *testing.T
	base                  string
	token, refresh, appID string
}

// rpc posts one JSON-RPC call and returns the HTTP status and the call's result.
func (a *assistant) rpc(method string, params any) (int, map[string]any) {
	a.t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", a.base+"/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Result map[string]any `json:"result"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.Result
}

// tool calls a tool, and returns what it said and whether that was a refusal.
func (a *assistant) tool(name string, args map[string]any) (text string, refused bool) {
	a.t.Helper()
	code, res := a.rpc("tools/call", map[string]any{"name": name, "arguments": args})
	if code != http.StatusOK {
		a.t.Fatalf("%s: HTTP %d", name, code)
	}
	for _, c := range res["content"].([]any) {
		text += c.(map[string]any)["text"].(string)
	}
	refused, _ = res["isError"].(bool)
	return text, refused
}

func getJSON(t *testing.T, url string) map[string]any {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %v", url, resp.StatusCode, err)
	}
	return out
}

func postForm(t *testing.T, endpoint string, form url.Values) (int, map[string]any) {
	t.Helper()
	resp, err := http.PostForm(endpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

const appRedirect = "https://muse.example/callback"

// connect is an app that was given only the server's /mcp address signing a person in: it finds out
// how from the server's refusal, registers itself, and sends the person at browser b to approve it.
// The app asks for every scope the server names; access is what the person picks on the page.
func connect(t *testing.T, base string, b *browser, org, access string) *assistant {
	t.Helper()
	a := &assistant{t: t, base: base}
	resp, err := http.Post(base+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	hint := regexp.MustCompile(`resource_metadata="([^"]+)"`).FindStringSubmatch(resp.Header.Get("WWW-Authenticate"))
	if resp.StatusCode != http.StatusUnauthorized || hint == nil {
		t.Fatalf("a call without a token: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	resource := getJSON(t, hint[1])
	if resource["resource"] != base+"/mcp" {
		t.Fatalf("the resource is %v, not the address the app was given", resource["resource"])
	}
	issuer := resource["authorization_servers"].([]any)[0].(string)
	meta := getJSON(t, issuer+"/.well-known/oauth-authorization-server")

	reg, _ := json.Marshal(map[string]any{"client_name": "Muse", "redirect_uris": []string{appRedirect}})
	resp, err = http.Post(meta["registration_endpoint"].(string), "application/json", bytes.NewReader(reg))
	if err != nil {
		t.Fatal(err)
	}
	var client map[string]any
	json.NewDecoder(resp.Body).Decode(&client)
	resp.Body.Close()
	a.appID, _ = client["client_id"].(string)
	if resp.StatusCode != http.StatusCreated || a.appID == "" {
		t.Fatalf("registering: %d %v", resp.StatusCode, client)
	}

	// The app sends the person to the console, which shows them who is asking.
	verifier := "a-verifier-only-the-app-knows-0123456789-abcdefgh"
	sum := sha256.Sum256([]byte(verifier))
	ask := map[string]any{"client_id": a.appID, "redirect_uri": appRedirect, "response_type": "code", "state": "xyz",
		"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "code_challenge_method": "S256", "scope": "read:mine read send:mine send"}
	q := url.Values{}
	for k, v := range ask {
		q.Set(k, v.(string))
	}
	if !strings.HasPrefix(meta["authorization_endpoint"].(string), b.base+"/oauth/authorize") {
		t.Fatalf("people are sent to %v, not the console", meta["authorization_endpoint"])
	}
	var shown struct {
		App       string `json:"app"`
		ReturnsTo string `json:"returns_to"`
		Access    string `json:"access"`
	}
	// An app that asks for everything starts on messaging the person's own agents, never on anyone's.
	if code := b.call("GET", "oauth?"+q.Encode(), true, nil, &shown); code != http.StatusOK || shown.App != "Muse" || shown.ReturnsTo != "muse.example" || shown.Access != AccessSendMine {
		t.Fatalf("the approval page: %d %+v", code, shown)
	}
	// An app is only ever sent back where it registered.
	elsewhere := url.Values{}
	for k := range q {
		elsewhere.Set(k, q.Get(k))
	}
	elsewhere.Set("redirect_uri", "https://evil.example/callback")
	if code := b.call("GET", "oauth?"+elsewhere.Encode(), true, nil, nil); code != http.StatusBadRequest {
		t.Fatalf("a redirect the app never registered: %d", code)
	}
	ask["org"], ask["access"], ask["approve"] = org, access, true
	var decided struct {
		Redirect string `json:"redirect"`
	}
	if code := b.call("POST", "oauth", true, ask, &decided); code != http.StatusOK {
		t.Fatalf("approving: %d", code)
	}
	back, _ := url.Parse(decided.Redirect)
	if !strings.HasPrefix(decided.Redirect, appRedirect+"?") || back.Query().Get("state") != "xyz" || back.Query().Get("code") == "" {
		t.Fatalf("sent back to %s", decided.Redirect)
	}

	trade := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "client_id": {a.appID},
		"redirect_uri": {appRedirect}, "code_verifier": {"not the verifier"}}
	token := meta["token_endpoint"].(string)
	if code, out := postForm(t, token, trade); code != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("a code traded without its verifier: %d %v", code, out)
	}
	// That spent the code: someone who stole one cannot try verifiers against it.
	trade.Set("code_verifier", verifier)
	if code, _ := postForm(t, token, trade); code != http.StatusBadRequest {
		t.Fatalf("a code traded twice: %d", code)
	}
	if code := b.call("POST", "oauth", true, ask, &decided); code != http.StatusOK {
		t.Fatalf("approving again: %d", code)
	}
	back, _ = url.Parse(decided.Redirect)
	trade.Set("code", back.Query().Get("code"))
	code, out := postForm(t, token, trade)
	a.token, _ = out["access_token"].(string)
	a.refresh, _ = out["refresh_token"].(string)
	if code != http.StatusOK || a.token == "" || a.refresh == "" || out["scope"] != access {
		t.Fatalf("trading the code: %d %v", code, out)
	}
	return a
}

func TestAnAssistantConnectsAsAPersonAndSeesTheirOrg(t *testing.T) {
	l := newLab(t)
	sendEvery = 10 * time.Millisecond
	ctx := context.Background()
	lead := agent("laptop", "cc-00000001", "/work/app", "main", "", time.Now().UTC().Format(time.RFC3339Nano))
	lead.Name, lead.Status = "lead", "working"
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{lead}}
	// Ada's devbox takes messages only from her; Bob's from anyone in the org.
	devbox := &fakeMachine{name: "devbox", agents: []pool.Agent{agent("devbox", "cx-00000002", "/work/api", "main", "", "")}, answers: "deployed"}
	devbox.entries = []pool.Entry{{Type: "user", Text: "wait for word", Time: "2026-11-17T10:00:00Z"}, {Type: "assistant", Text: "waiting", Time: "2026-11-17T10:00:01Z"}}
	l.add(l.invite(l.ada), laptop, pool.AcceptOrg)
	l.add(l.invite(l.ada), devbox, pool.AcceptMine)
	bobbox := l.add(l.invite(l.bob), &fakeMachine{name: "bobbox"}, pool.AcceptOrg)
	waitFor(t, "the agents", func() bool { a, _ := bobbox.List(ctx, pool.Selector{}); return len(a) == 2 })

	muse := connect(t, l.srv.URL, l.ada, "lab", AccessRead)
	if _, res := muse.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"}); res["protocolVersion"] != "2025-06-18" || !strings.Contains(res["instructions"].(string), "read-only") {
		t.Fatalf("initialize: %v", res)
	}
	if list, refused := muse.tool("list_agents", nil); refused || !strings.Contains(list, "laptop/cc-00000001 · claude · working · active now · /work/app · lead") || !strings.Contains(list, "devbox/cx-00000002") {
		t.Fatalf("list_agents:\n%s", list)
	}
	if read, refused := muse.tool("read_agent", map[string]any{"id": "laptop/cc-00000001"}); refused || !strings.Contains(read, "tests pass") || !strings.Contains(read, "cursor: 2026-11-17T12:00:00Z") {
		t.Fatalf("read_agent:\n%s", read)
	}
	if answer, refused := muse.tool("ask_agent", map[string]any{"id": "laptop/cc-00000001", "question": "is it done?"}); refused || answer != "a copy of cc-00000001 says: is it done?" {
		t.Fatalf("ask_agent: %s", answer)
	}

	// Approved to read, it reads and nothing more, until Ada says otherwise in the console.
	deploy := map[string]any{"id": "devbox/cx-00000002", "text": "run the deploy"}
	if said, refused := muse.tool("send_to_agent", deploy); !refused || !strings.Contains(said, "read-only") || len(devbox.sent) != 0 {
		t.Fatalf("a read-only assistant messaging an agent: %q, delivered %d", said, len(devbox.sent))
	}
	mine := l.state(l.ada).PersonalAgents
	if len(mine) != 1 || mine[0].Name != "Muse" || mine[0].By != "Ada Lovelace" || mine[0].Access != AccessRead || !mine[0].Mine {
		t.Fatalf("Ada's console lists %+v", mine)
	}
	// Bob, a member, sees no assistant of Ada's, and cannot change one.
	if theirs := l.state(l.bob).PersonalAgents; len(theirs) != 0 {
		t.Fatalf("Bob's console lists %+v", theirs)
	}
	setAccess := func(b *browser, id, access string) int {
		return b.call("POST", "personal/"+id+"?org=lab", true, map[string]string{"access": access}, nil)
	}
	if code := setAccess(l.bob, mine[0].ID, AccessSend); code != http.StatusNotFound {
		t.Fatalf("Bob letting Ada's assistant message agents: %d", code)
	}
	if code := setAccess(l.ada, mine[0].ID, AccessSendMine); code != http.StatusNoContent {
		t.Fatalf("Ada letting it message her agents: %d", code)
	}

	// The message arrives from Ada, so her devbox takes it, and the agent's reply comes back.
	reply, refused := muse.tool("send_to_agent", deploy)
	if refused || !strings.Contains(reply, "deployed") || strings.Contains(reply, "waiting") {
		t.Fatalf("send_to_agent:\n%s", reply)
	}
	if len(devbox.sent) != 1 || devbox.sent[0].From != "Ada Lovelace via Muse" || devbox.sent[0].Origin.Person != "Ada Lovelace" || devbox.sent[0].ReplyTo != "" {
		t.Fatalf("devbox got %+v", devbox.sent)
	}
	// Bob's assistant may message anyone, but it is not Ada's: her devbox refuses it.
	bobs := connect(t, l.srv.URL, l.bob, "lab", AccessSend)
	if said, refused := bobs.tool("send_to_agent", deploy); !refused || said != "devbox only accepts messages from the person who added it" || len(devbox.sent) != 1 {
		t.Fatalf("Bob's assistant messaging Ada's devbox: %q, delivered %d", said, len(devbox.sent))
	}
	// Ada, an owner, sees Bob's assistant too. She can give it less, and only Bob can give it more.
	var bobsID string
	for _, p := range l.state(l.ada).PersonalAgents {
		if p.By == "Bob" {
			bobsID = p.ID
		}
	}
	if code := setAccess(l.ada, bobsID, AccessRead); code != http.StatusNoContent {
		t.Fatalf("an owner lowering Bob's assistant: %d", code)
	}
	if code := setAccess(l.ada, bobsID, AccessSend); code != http.StatusForbidden {
		t.Fatalf("an owner raising Bob's assistant: %d", code)
	}
	if said, refused := bobs.tool("send_to_agent", map[string]any{"id": "laptop/cc-00000001", "text": "hello"}); !refused || !strings.Contains(said, "read-only") || len(laptop.sent) != 0 {
		t.Fatalf("Bob's assistant after Ada lowered it: %q, delivered %d", said, len(laptop.sent))
	}

	// An hour on, the app trades its refresh token for the next pair; the old access token is done.
	old := muse.token
	code, out := postForm(t, l.srv.URL+"/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {muse.refresh}, "client_id": {muse.appID}})
	if code != http.StatusOK || out["scope"] != AccessSendMine {
		t.Fatalf("refreshing: %d %v", code, out)
	}
	muse.token = out["access_token"].(string)
	if code, _ := muse.rpc("ping", nil); code != http.StatusOK {
		t.Fatalf("the refreshed token: %d", code)
	}
	muse.token = old
	if code, _ := muse.rpc("ping", nil); code != http.StatusUnauthorized {
		t.Fatalf("the token it replaced: %d", code)
	}

	// Leaving the org takes a person's assistants with them, and their refresh tokens.
	if code := l.bob.call("POST", "leave?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("Bob leaving: %d", code)
	}
	if code, _ := bobs.rpc("ping", nil); code != http.StatusUnauthorized {
		t.Fatalf("Bob's assistant after he left: %d", code)
	}
	if code, _ := postForm(t, l.srv.URL+"/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {bobs.refresh}, "client_id": {bobs.appID}}); code != http.StatusBadRequest {
		t.Fatalf("refreshing after he left: %d", code)
	}

	// The log says who connected what and who messaged whom, not what was said.
	var page struct {
		Events []Event `json:"events"`
	}
	l.ada.call("GET", "activity?org=lab", true, nil, &page)
	var got []string
	for _, e := range page.Events {
		if strings.HasPrefix(e.Event, "personal.") || e.Event == evMessage {
			got = append(got, strings.Join([]string{e.Event, e.Actor, e.Target, e.Detail}, "|"))
		}
	}
	want := []string{
		"personal.changed|Ada Lovelace|Muse|read",
		"message|Bob via Muse|devbox/cx-00000002|send: forbidden",
		"personal.added|Bob|Muse|send",
		"message|Ada Lovelace via Muse|devbox/cx-00000002|send",
		"personal.changed|Ada Lovelace|Muse|send:mine",
		"message|Ada Lovelace via Muse|laptop/cc-00000001|ask",
		"personal.added|Ada Lovelace|Muse|read",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the activity log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestALinkLetsAnAssistantThatBrowsesSeeTheOrg(t *testing.T) {
	// A server without accounts: the console is opened from a machine, and a link speaks for it.
	o := newOrg(t)
	ctx := context.Background()
	local := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "")}}
	laptop := o.join(local)
	waitFor(t, "the agent", func() bool { a, _ := laptop.List(ctx, pool.Selector{}); return len(a) == 1 })
	b := o.console(laptop)

	var link struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	// It may message the agents on its own machine, which is the one the console was opened from.
	if code := b.call("POST", "personal", true, map[string]any{"name": "Instinct", "access": AccessSendMine}, &link); code != http.StatusCreated {
		t.Fatalf("making a link: %d", code)
	}
	// The link opens a page, and carries its token where the browser never sends it.
	page, token, found := strings.Cut(link.URL, "#")
	if !found || page != o.srv.URL+"/agent" || !strings.HasPrefix(token, "cdp_") {
		t.Fatalf("the link is %s", link.URL)
	}
	resp, err := http.Get(page)
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	script := regexp.MustCompile(`<script src="(/[a-z.]+)"`).FindSubmatch(html)
	if resp.StatusCode != http.StatusOK || script == nil {
		t.Fatalf("the page: %d\n%s", resp.StatusCode, html)
	}
	if resp, err := http.Get(o.srv.URL + string(script[1])); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the page's script %s: %v %v", script[1], resp, err)
	}

	instinct := &assistant{t: t, base: o.srv.URL, token: token}
	_, res := instinct.rpc("initialize", nil)
	if meta, _ := res["_meta"].(map[string]any); meta["org"] != "acme" || meta["for"] != "laptop" || meta["access"] != AccessSendMine {
		t.Fatalf("the page is told %v", res["_meta"])
	}
	if said, refused := instinct.tool("send_to_agent", map[string]any{"id": "laptop/cc-00000001", "text": "ship it", "wait_seconds": 0}); refused || !strings.HasPrefix(said, "Delivered to laptop/cc-00000001.") {
		t.Fatalf("send_to_agent: %s", said)
	}
	if len(local.sent) != 1 || local.sent[0].From != "Instinct@laptop" || local.sent[0].Origin.Machine != "laptop" {
		t.Fatalf("laptop got %+v", local.sent)
	}

	// Removing it in the console ends the link.
	if code := b.call("DELETE", "personal/"+link.ID, true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("removing the link: %d", code)
	}
	if code, _ := instinct.rpc("ping", nil); code != http.StatusUnauthorized {
		t.Fatalf("a removed link: %d", code)
	}
}

func TestEachAccessLevelLetsAnAssistantDoThatMuchAndNoMore(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	// Ada added laptop; Bob added bobbox, which has two agents. Both take messages from anyone in the org.
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "")}}
	bobbox := &fakeMachine{name: "bobbox", agents: []pool.Agent{agent("bobbox", "cc-00000001", "/work/api", "main", "", ""), agent("bobbox", "cc-00000002", "/work/api", "main", "", "")}}
	adas := l.add(l.invite(l.ada), laptop, pool.AcceptOrg)
	bobs := l.add(l.invite(l.bob), bobbox, pool.AcceptOrg)
	waitFor(t, "the agents", func() bool { a, _ := adas.List(ctx, pool.Selector{}); return len(a) == 3 })
	// One conversation has an agent of Ada's in it, and one is between Bob's agents.
	for _, m := range []struct {
		from     daemon
		to, text string
	}{{adas, "bobbox/cc-00000001", "from an agent of Ada's"}, {bobs, "bobbox/cc-00000002", "between Bob's agents"}} {
		if _, err := m.from.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: m.to}, Text: m.text, Agent: "cc-00000001"}); err != nil {
			t.Fatal(err)
		}
	}
	laptop.sent, bobbox.sent = nil, nil

	for _, level := range []struct {
		access                 string
		readsOthers            bool // reads agents on machines Ada did not add
		sendsMine, sendsOthers bool
	}{
		{AccessReadMine, false, false, false},
		{AccessRead, true, false, false},
		{AccessSendMine, true, true, false},
		{AccessSend, true, true, true},
	} {
		t.Run(level.access, func(t *testing.T) {
			var link struct {
				URL string `json:"url"`
			}
			if code := l.ada.call("POST", "personal?org=lab", true, map[string]string{"name": "Helper", "access": level.access}, &link); code != http.StatusCreated {
				t.Fatalf("making a link: %d", code)
			}
			_, token, _ := strings.Cut(link.URL, "#")
			a := &assistant{t: t, base: l.srv.URL, token: token}
			const mine, others = "laptop/cc-00000001", "bobbox/cc-00000001"

			list, _ := a.tool("list_agents", nil)
			if !strings.Contains(list, mine) || strings.Contains(list, others) != level.readsOthers {
				t.Errorf("list_agents:\n%s", list)
			}
			messages, _ := a.tool("agent_messages", nil)
			if !strings.Contains(messages, "from an agent of Ada's") || strings.Contains(messages, "between Bob's agents") != level.readsOthers {
				t.Errorf("agent_messages:\n%s", messages)
			}
			for _, tool := range []struct {
				name string
				args map[string]any
			}{{"read_agent", map[string]any{}}, {"ask_agent", map[string]any{"question": "how is it going?"}}} {
				tool.args["id"] = mine
				if said, refused := a.tool(tool.name, tool.args); refused {
					t.Errorf("%s on Ada's own agent: %s", tool.name, said)
				}
				tool.args["id"] = others
				if said, refused := a.tool(tool.name, tool.args); refused == level.readsOthers {
					t.Errorf("%s on Bob's agent: refused %v: %s", tool.name, refused, said)
				}
			}
			// A read level that stops at Ada's machines never reaches Bob's with a question either.
			if !level.readsOthers && len(bobbox.asked) != 0 {
				t.Errorf("bobbox was asked %+v", bobbox.asked)
			}
			for _, to := range []struct {
				machine *fakeMachine
				id      string
				sends   bool
			}{{laptop, mine, level.sendsMine}, {bobbox, others, level.sendsOthers}} {
				before := len(to.machine.sent)
				said, refused := a.tool("send_to_agent", map[string]any{"id": to.id, "text": "ship it", "wait_seconds": 0})
				if refused == to.sends || (len(to.machine.sent) > before) != to.sends {
					t.Errorf("send_to_agent %s: refused %v, delivered %d: %s", to.id, refused, len(to.machine.sent)-before, said)
				}
			}
		})
	}
}

func TestOnATailnetALinkWorksOnlyFromItsPersonsDevices(t *testing.T) {
	f := newTailnet(t)
	f.set(adaLaptop)
	f.set(adaDevbox)
	f.set(bobLaptop)
	f.start(adaLaptop, "lab", "ada-laptop")
	var link struct {
		URL string `json:"url"`
	}
	if code := f.console(adaLaptop).call("POST", "personal?org=lab", true, map[string]string{"name": "Helper", "access": AccessRead}, &link); code != http.StatusCreated {
		t.Fatalf("making a link: %d", code)
	}
	_, token, _ := strings.Cut(link.URL, "#")
	ping := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}
	for _, from := range []struct {
		who  string
		c    *http.Client
		want int
	}{
		{"the device it was made on", onDevice(adaLaptop), http.StatusOK},
		{"another device of Ada's", onDevice(adaDevbox), http.StatusOK},
		{"someone else's device", onDevice(bobLaptop), http.StatusUnauthorized},
		{"off the tailnet", nil, http.StatusUnauthorized},
	} {
		if code, _ := f.post(from.c, "/mcp", token, ping, nil); code != from.want {
			t.Errorf("the link's token from %s: %d, want %d", from.who, code, from.want)
		}
	}
}

func TestAMachineLeavingTakesItsOwnAssistantsAndLeavesTheirPersons(t *testing.T) {
	st, err := OpenStore(testDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	token, err := st.CreateOrg("lab")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.Join(token, "box"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddPerson("lab", "u1"); err != nil {
		t.Fatal(err)
	}
	_, forMachine, err := st.addPersonal("lab", "", "box", "Muse", "", AccessRead)
	if err != nil {
		t.Fatal(err)
	}
	_, forPerson, err := st.addPersonal("lab", "u1", "box", "Claude", "", AccessRead)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Leave("lab", "box"); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.personalFor(forMachine.Token); ok {
		t.Fatal("an assistant for a machine outlived it")
	}
	if _, ok := st.personalFor(forPerson.Token); !ok {
		t.Fatal("an assistant for a person who is still in the org went with the machine they approved it from")
	}
}

// A refresh token that was traded in works once more for an app that never got the answer, and gets it
// fresh tokens; doing so neither renews the moment it has nor keeps the tokens it replaces, so replays cannot
// chain.
func TestARefreshTokenTradedInTwiceGetsNewTokensWithoutRenewingItsGrace(t *testing.T) {
	l := newLab(t)
	muse := connect(t, l.srv.URL, l.ada, "lab", AccessRead)
	trade := func(refresh string) (int, map[string]any) {
		return postForm(t, l.srv.URL+"/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {muse.appID}})
	}
	ping := func(token string) int { muse.token = token; code, _ := muse.rpc("ping", nil); return code }
	tokens := func(out map[string]any) (access, refresh string) {
		access, _ = out["access_token"].(string)
		refresh, _ = out["refresh_token"].(string)
		return
	}

	first, out := trade(muse.refresh)
	if first != http.StatusOK {
		t.Fatalf("the first trade: %d %v", first, out)
	}
	t1, r1 := tokens(out)
	// The answer never arrived, so the app trades the same token again.
	code, out := trade(muse.refresh)
	if code != http.StatusOK {
		t.Fatalf("trading it again inside the grace: %d %v", code, out)
	}
	t2, r2 := tokens(out)
	if t2 == t1 || r2 == r1 {
		t.Fatal("the second trade handed out the first trade's tokens")
	}
	if got := ping(t2); got != http.StatusOK {
		t.Fatalf("the latest access token: %d", got)
	}
	if got := ping(t1); got != http.StatusUnauthorized {
		t.Fatalf("the access token it replaced: %d", got)
	}
	// The refresh token it replaced is gone: it is not given a grace of its own.
	if code, _ := trade(r1); code != http.StatusBadRequest {
		t.Fatalf("the refresh token it replaced: %d", code)
	}
	// The moment the first token had was not renewed: once it ends, the token is done, and the latest stays good.
	if _, err := l.server.store.db.Exec(`UPDATE personal_agents SET old_refresh_until = 1 WHERE client_id = ?`, muse.appID); err != nil {
		t.Fatal(err)
	}
	if code, _ := trade(muse.refresh); code != http.StatusBadRequest {
		t.Fatalf("the first token after its grace: %d", code)
	}
	if code, _ := trade(r2); code != http.StatusOK {
		t.Fatalf("the latest refresh token: %d", code)
	}
}

// Everything that changes what a backup holds marks the store changed, or the next snapshot is skipped and a
// restore brings back a removed assistant, a higher access than it was left with, or a refresh token already
// traded in.
func TestChangingAPersonalAgentMarksTheStoreForItsNextSnapshot(t *testing.T) {
	l := newLab(t)
	muse := connect(t, l.srv.URL, l.ada, "lab", AccessRead)
	store := l.server.store
	changes := func(what string, change func()) {
		t.Helper()
		store.changed.Store(false)
		change()
		if !store.changed.Load() {
			t.Fatalf("%s did not mark the store changed", what)
		}
	}
	listed, err := store.PersonalAgents("lab")
	if err != nil || len(listed) != 1 {
		t.Fatalf("assistants: %v %v", listed, err)
	}
	id := listed[0].ID

	changes("a refresh", func() {
		if code, _ := postForm(t, l.srv.URL+"/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {muse.refresh}, "client_id": {muse.appID}}); code != http.StatusOK {
			t.Fatalf("refreshing: %d", code)
		}
	})
	changes("lowering access", func() {
		if err := store.setPersonalAccess("lab", id, AccessReadMine); err != nil {
			t.Fatal(err)
		}
	})
	// A sweep that finds nothing to drop writes nothing, so it does not cost a snapshot.
	store.changed.Store(false)
	if err := store.sweepPersonal(); err != nil || store.changed.Load() {
		t.Fatalf("a sweep that dropped nothing: changed=%v err=%v", store.changed.Load(), err)
	}
	changes("removing it", func() {
		if err := store.removePersonal("lab", id); err != nil {
			t.Fatal(err)
		}
	})
}
