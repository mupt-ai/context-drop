// Package devintest stands in for Devin in tests: API is Devin's v3 session API for one org, and ServeACP
// is `devin acp --cloud`, the Devin CLI's ACP relay. In both, Devin answers each message it is sent with
// "done: " and the message, and then waits for the user again.
package devintest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// OrgID is the Devin org the fakes hold sessions for.
const OrgID = "org-test"

// FailPrompt, in a prompt sent through ServeACP, makes the prompt fail after its session was made.
const FailPrompt = "[fail this prompt]"

// Answer is what Devin says to a message.
func Answer(text string) string { return "done: " + text }

// API is Devin's v3 session API as its OpenAPI spec describes it, for the org OrgID.
type API struct {
	URL string
	// NoEventIDs leaves event_id out of the messages it lists, as a message without one would come.
	NoEventIDs bool

	mu       sync.Mutex
	sessions map[string]map[string]any
	messages map[string][]map[string]any
	auth     []string
	n        int
	maxACU   int
}

// NewAPI serves an API until the test ends.
func NewAPI(t testing.TB) *API {
	a := &API{sessions: map[string]map[string]any{}, messages: map[string][]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(srv.Close)
	a.URL = srv.URL
	return a
}

// Env is the environment that points Context Drop at the API with the key "cog_secret".
func (a *API) Env() map[string]string {
	return map[string]string{"DEVIN_API_KEY": "cog_secret", "DEVIN_ORG_ID": OrgID, "DEVIN_API_URL": a.URL}
}

// Said is the text of every message in a session, in order.
func (a *API) Said(id string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, m := range a.messages[id] {
		out = append(out, m["message"].(string))
	}
	return out
}

// Status is a session's status and status_detail; both empty when Devin does not have it.
func (a *API) Status(id string) (status, detail string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[id]
	if s == nil {
		return "", ""
	}
	detail, _ = s["status_detail"].(string)
	return s["status"].(string), detail
}

// SetStatus changes a session's status and status_detail.
func (a *API) SetStatus(id, status, detail string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessions[id]["status"], a.sessions[id]["status_detail"] = status, detail
}

// Forget deletes a session, as Devin does one that was deleted.
func (a *API) Forget(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, id)
}

// Calls is how many requests the API has had.
func (a *API) Calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.auth)
}

// Auth is the Authorization header of every request, in order.
func (a *API) Auth() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.auth...)
}

func (a *API) say(id, source, text string) {
	a.n++
	m := map[string]any{"event_id": fmt.Sprintf("e%d", a.n), "source": source, "message": text, "created_at": time.Now().Unix()}
	if a.NoEventIDs {
		delete(m, "event_id")
	}
	a.messages[id] = append(a.messages[id], m)
}

// MaxACU reports the limit sent on the most recent create request.
func (a *API) MaxACU() int { a.mu.Lock(); defer a.mu.Unlock(); return a.maxACU }

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.auth = append(a.auth, r.Header.Get("Authorization"))
	path, ok := strings.CutPrefix(r.URL.Path, "/v3/organizations/"+OrgID+"/sessions")
	if !ok {
		http.Error(w, `{"detail":"not found"}`, http.StatusNotFound)
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.Method == http.MethodPost && path == "":
		limit, _ := body["max_acu_limit"].(float64)
		a.maxACU = int(limit)
		id := fmt.Sprintf("devin-%d", len(a.sessions)+1)
		now := time.Now().Unix()
		s := map[string]any{"session_id": id, "url": "https://app.devin.ai/sessions/" + id, "status": "running", "status_detail": "waiting_for_user",
			"title": body["title"], "tags": body["tags"], "org_id": OrgID, "created_at": now, "updated_at": now, "acus_consumed": 0, "pull_requests": []any{}}
		a.sessions[id] = s
		prompt := body["prompt"].(string)
		a.say(id, "user", prompt)
		a.say(id, "devin", Answer(prompt))
		reply(s)
	case r.Method == http.MethodGet && path == "":
		reply(map[string]any{"items": []any{}, "has_next_page": false})
	case len(parts) == 1 && a.sessions[parts[0]] == nil:
		http.Error(w, `{"detail":"Session not found"}`, http.StatusNotFound)
	case r.Method == http.MethodGet && len(parts) == 1:
		reply(a.sessions[parts[0]])
	case r.Method == http.MethodDelete && len(parts) == 1:
		a.sessions[parts[0]]["status"] = "exit"
		reply(a.sessions[parts[0]])
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "messages":
		all := a.messages[parts[0]]
		// One message a page, so reading a transcript follows the cursor.
		start := 0
		if after := r.URL.Query().Get("after"); after != "" {
			fmt.Sscanf(after, "%d", &start)
		}
		reply(map[string]any{"items": all[start:min(start+1, len(all))], "has_next_page": start+1 < len(all), "end_cursor": fmt.Sprint(start + 1)})
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "messages":
		text := body["message"].(string)
		a.say(parts[0], "user", text)
		a.say(parts[0], "devin", Answer(text))
		reply(a.sessions[parts[0]])
	default:
		http.Error(w, `{"detail":"not found"}`, http.StatusNotFound)
	}
}

// acpEnv, set to a folder, makes a test binary that calls ServeACPIfAsked from its TestMain the Devin CLI.
const acpEnv = "CONTEXT_DROP_FAKE_DEVIN_ACP"

// ACP is the Devin CLI as this test binary run again: what CLI needs to run it, and the folder its sessions
// are kept in, so that separate runs share them as separate runs share Devin's cloud.
type ACP struct {
	Bin string
	// Env is what the binary must be run with to be the Devin CLI.
	Env []string
	Dir string
}

// NewACP is the Devin CLI with no sessions yet. The test binary's TestMain must call ServeACPIfAsked.
func NewACP(t testing.TB) ACP {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	return ACP{Bin: exe, Env: []string{acpEnv + "=" + dir}, Dir: dir}
}

// ACPSession is a session the Devin CLI has, as it keeps it.
type ACPSession struct {
	Msgs      [][2]string `json:"msgs"` // source, text
	Updated   time.Time   `json:"updated"`
	Cancelled bool        `json:"cancelled"`
}

// Sessions is every session the Devin CLI has.
func (a ACP) Sessions() map[string]*ACPSession { return loadACP(a.Dir) }

func loadACP(dir string) map[string]*ACPSession {
	s := map[string]*ACPSession{}
	if data, err := os.ReadFile(filepath.Join(dir, "sessions.json")); err == nil {
		_ = json.Unmarshal(data, &s)
	}
	return s
}

// ServeACPIfAsked is for a test binary's TestMain: run as the Devin CLI (NewACP), it speaks the parts of ACP
// Context Drop uses on stdin and stdout and returns true once stdin closes, and TestMain must then return.
// Otherwise it returns false at once.
func ServeACPIfAsked() bool {
	dir := os.Getenv(acpEnv)
	if dir == "" {
		return false
	}
	serveACP(dir)
	return true
}

func serveACP(dir string) {
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		data, _ := json.Marshal(v)
		out.Write(append(data, '\n'))
		out.Flush()
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var req acpRequest
		_ = json.Unmarshal(sc.Bytes(), &req)
		// Several runs at once read the sessions, as several clients read Devin's cloud, so the file is replaced
		// whole and never read half written. (A run may be killed at any point, so it holds no lock.)
		sessions := loadACP(dir)
		save := func() {
			data, _ := json.Marshal(sessions)
			tmp := filepath.Join(dir, fmt.Sprintf("sessions.%d.json", os.Getpid()))
			if os.WriteFile(tmp, data, 0o600) == nil {
				_ = os.Rename(tmp, filepath.Join(dir, "sessions.json"))
			}
		}
		acpHandle(req, sessions, save, send)
	}
}

type acpRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
		Cursor    string `json:"cursor"`
		Prompt    []struct {
			Text string `json:"text"`
		} `json:"prompt"`
	} `json:"params"`
}

// acpHandle answers one request, saving what it changes before it answers: the client may stop the CLI
// as soon as it has its answer.
func acpHandle(req acpRequest, sessions map[string]*ACPSession, save func(), send func(any)) {
	reply := func(result any) {
		send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
	fail := func(code int, msg string) {
		send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": msg}})
	}
	update := func(id, kind, text string, n int) {
		send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": id,
			"update": map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text},
				"_meta": map[string]any{"cognition.ai/eventId": fmt.Sprintf("event-%d", n), "cognition.ai/createdAtMs": time.Now().UnixMilli(),
					"cognition.ai/sender": map[string]any{"name": "test-user"}}}}})
	}
	id := req.Params.SessionID
	switch req.Method {
	case "initialize":
		reply(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}})
	case "session/new":
		id = fmt.Sprintf("devin-%d", len(sessions)+1)
		sessions[id] = &ACPSession{Updated: time.Now().UTC()}
		save()
		reply(map[string]any{"sessionId": id, "_meta": map[string]any{"cognition.ai/orgId": OrgID}})
	case "session/load":
		s := sessions[id]
		if s == nil {
			fail(-32602, "no such session")
			return
		}
		for i, m := range s.Msgs {
			kind := "agent_message_chunk"
			if m[0] == "user" {
				kind = "user_message_chunk"
			}
			update(id, kind, m[1], i)
		}
		reply(map[string]any{})
	case "session/prompt":
		s := sessions[id]
		if s == nil {
			fail(-32602, "no such session")
			return
		}
		text := req.Params.Prompt[0].Text
		if strings.Contains(text, FailPrompt) {
			fail(-32603, "the prompt could not be sent")
			return
		}
		s.Msgs = append(s.Msgs, [2]string{"user", text}, [2]string{"devin", Answer(text)})
		save()
		update(id, "user_message_chunk", text, len(s.Msgs)-2)
		update(id, "agent_message_chunk", Answer(text), len(s.Msgs)-1)
		reply(map[string]any{"stopReason": "end_turn"})
	case "session/cancel":
		if s := sessions[id]; s != nil {
			if os.Getenv("FAKE_ACP_IGNORE_CANCEL") != "" {
				return
			}
			s.Cancelled = true
			s.Updated = s.Updated.Add(time.Second)
			save()
		}
	case "session/list":
		if os.Getenv("FAKE_ACP_EMPTY_LIST") != "" {
			reply(map[string]any{"sessions": []any{}})
			return
		}
		// One session a page, in order of their IDs, so a list is read by following its cursor.
		ids := slices.Sorted(maps.Keys(sessions))
		at, _ := strconv.Atoi(req.Params.Cursor)
		page := map[string]any{}
		if at+1 < len(ids) {
			page["nextCursor"] = strconv.Itoa(at + 1)
		}
		var list []any
		for _, sid := range ids[min(at, len(ids)):min(at+1, len(ids))] {
			enum := "blocked"

			list = append(list, map[string]any{"sessionId": sid, "title": "t-" + sid, "updatedAt": sessions[sid].Updated.Format(time.RFC3339Nano),
				"_meta": map[string]any{"cognition.ai/sessionStatus": "running", "cognition.ai/statusEnum": enum, "cognition.ai/isArchived": false}})
		}
		page["sessions"] = list
		reply(page)
	default:
		fail(-32601, "Method not found: "+req.Method)
	}
}
