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
)

func machineRevocation(t *testing.T, origin string, request func(string, string, string, string, int) *http.Response) {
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
		headers := http.Header{"Authorization": {"Bearer " + work.Token}}
		ws, _, err := websocket.Dial(ctx, origin+"/ws", &websocket.DialOptions{HTTPHeader: headers})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.CloseNow() })
		var hello core.Response
		if err := wsjson.Read(ctx, ws, &hello); err != nil || hello.Op != "connected" {
			t.Fatal(err, hello.Op)
		}
		return work.Token, ws
	}
	// Same owner and label, distinct machine credentials.
	other := enroll()
	live, survivor := connect(other, false)
	for _, method := range []string{"machines.revoke", "auth.revoke"} {
		d := enroll()
		token, ws := connect(d, false)
		second, ws2 := connect(d, true)
		id := d.MachineID
		var result core.Response
		post("/invoke", fmt.Sprintf(`{"name":%q,"input":{"id":%q}}`, method, id), &result)
		if result.Error != nil {
			t.Fatal(method, result.Error)
		}
		for _, key := range []string{d.Credential, token, second} {
			bearer(key, "/discover", "", 401)
		}
		for _, conn := range []*websocket.Conn{ws, ws2} {
			if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
				t.Fatal(method, "agent socket still open", err)
			}
		}
		// Both entry points must allow retry after a lost cleanup response.
		post("/invoke", fmt.Sprintf(`{"name":%q,"input":{"id":%q}}`, method, id), &result)
		if result.Error != nil {
			t.Fatal(method, "retry", result.Error)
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
}
