package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jackc/pgx/v5"
)

func machineRevocation(t *testing.T, origin, db string, request func(string, string, string, string, int) *http.Response) map[string]int {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	post := func(path, body string, out any) {
		t.Helper()
		r := request("POST", path, body, origin, 200)
		if err := json.NewDecoder(r.Body).Decode(out); err != nil {
			t.Fatal(path, err)
		}
	}
	bearer := func(token, path, body string, want int) *http.Response {
		t.Helper()
		method := "POST"
		if body == "" {
			method = "GET"
		}
		req, err := http.NewRequestWithContext(ctx, method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Body.Close() })
		if r.StatusCode != want {
			t.Fatalf("%s got %d want %d", path, r.StatusCode, want)
		}
		return r
	}
	type device struct {
		Credential string
		MachineID  string `json:"machine_id"`
	}
	enroll := func() device {
		t.Helper()
		var start struct{ Code, Poll string }
		post("/auth/device/start", `{"machine":"desktop"}`, &start)
		request("POST", "/auth/device/approve", fmt.Sprintf(`{"code":%q}`, start.Code), origin, 200)
		var d device
		post("/auth/device/poll", fmt.Sprintf(`{"poll":%q}`, start.Poll), &d)
		r := bearer(d.Credential, "/invoke", `{"name":"machines.register","input":{"name":"desktop"}}`, 200)
		var frame core.Response
		if err := json.NewDecoder(r.Body).Decode(&frame); err != nil || frame.Error != nil {
			t.Fatal(err, frame.Error)
		}
		return d
	}
	dial := func(token string) *websocket.Conn {
		t.Helper()
		headers := http.Header{"Authorization": {"Bearer " + token}}
		ws, _, err := websocket.Dial(ctx, origin+"/ws", &websocket.DialOptions{HTTPHeader: headers})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.CloseNow() })
		var hello core.Response
		if err := wsjson.Read(ctx, ws, &hello); err != nil || hello.Op != "connected" {
			t.Fatal(err, hello.Op)
		}
		return ws
	}
	connect := func(d device, managed bool) (string, *websocket.Conn) {
		t.Helper()
		body := `{"name":"agents.register","input":{"kind":"codex"}}`
		var work agents.Work
		var out any = &work
		if managed {
			var queued core.Response
			post("/invoke", fmt.Sprintf(`{"name":"agents.start","input":{"machine_id":%q,"launch":{"kind":"codex"}}}`, "machine:"+d.MachineID), &queued)
			if queued.Error != nil {
				t.Fatal(queued.Error)
			}
			body = `{"name":"agents.poll","input":{}}`
			out = &agents.PollResult{Work: &work}
		}
		r := bearer(d.Credential, "/invoke", body, 200)
		var frame core.Response
		if err := json.NewDecoder(r.Body).Decode(&frame); err != nil || frame.Error != nil {
			t.Fatal(err, frame.Error)
		}
		if err := json.Unmarshal(frame.Result, out); err != nil || work.Token == "" {
			t.Fatal("agent credential", err)
		}
		return work.Token, dial(work.Token)
	}
	// Same owner and label, distinct machine credentials.
	other := enroll()
	live, survivor := connect(other, false)
	afterRestart := map[string]int{live: 200, other.Credential: 200}
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	// Fail the first cleanup write after the parent commit, leaving the agent
	// bindings and their credentials untouched through restart.
	interrupt := func(table string) func() {
		t.Helper()
		var relation string
		if err := conn.QueryRow(ctx, "SELECT oid::regclass::text FROM pg_class WHERE relname=$1 AND relkind='r'", table).Scan(&relation); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `CREATE FUNCTION public.interrupt_cleanup() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'interrupted'; END $$;
 CREATE TRIGGER interrupt_cleanup BEFORE UPDATE ON `+relation+` FOR EACH STATEMENT EXECUTE FUNCTION public.interrupt_cleanup()`); err != nil {
			t.Fatal(err)
		}
		return func() {
			if _, err := conn.Exec(ctx, "DROP FUNCTION public.interrupt_cleanup() CASCADE"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct{ method, table string }{
		{"machines.revoke", ""}, {"auth.revoke", ""},
		{"machines.revoke", "credentials"}, {"auth.revoke", "agents"},
	} {
		method := tc.method
		d := enroll()
		machineWS := dial(d.Credential)
		token, ws := connect(d, false)
		second, ws2 := connect(d, true)
		id := d.MachineID
		var restore func()
		if tc.table != "" {
			restore = interrupt(tc.table)
		}
		var result core.Response
		body := fmt.Sprintf(`{"name":%q,"input":{"id":%q}}`, method, id)
		if restore == nil {
			post("/invoke", body, &result)
			if result.Error != nil {
				t.Fatal(method, result.Error)
			}
		} else {
			r := request("POST", "/invoke", body, origin, 503)
			if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
			restore()
			if result.Error == nil || result.Error.Code != "unavailable" {
				t.Fatal(method, "expected interrupted cleanup", result.Error)
			}
		}
		for _, conn := range []*websocket.Conn{machineWS, ws, ws2} {
			if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
				t.Fatal(method, "socket still open", err)
			}
		}
		for _, key := range []string{d.Credential, token, second} {
			afterRestart[key] = 401
			bearer(key, "/discover", "", 401)
		}
		if restore == nil {
			// Both entry points must allow retry after a lost cleanup response.
			post("/invoke", body, &result)
			if result.Error != nil {
				t.Fatal(method, "retry", result.Error)
			}
		}
		bearer(other.Credential, "/discover", "", 200)
		bearer(live, "/discover", "", 200)
		q := core.Request{Op: "invoke", ID: method, Name: "agents.list", Input: json.RawMessage("{}")}
		if err := wsjson.Write(ctx, survivor, q); err != nil {
			t.Fatal(err)
		}
		var reply core.Response
		if err := wsjson.Read(ctx, survivor, &reply); err != nil || reply.Error != nil || reply.ID != q.ID {
			t.Fatal(method, err, reply.Error)
		}
	}
	return afterRestart
}
