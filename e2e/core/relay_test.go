// Package core_test exercises the standalone relay through its public protocol.
package core_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestStandaloneRelay(t *testing.T) {
	dir := harness.Build(t, "contextdrop.dev/context-drop/core/cmd/context-drop-relay")
	clientToken, providerToken := rand.Text(), rand.Text()
	endpoint, _ := harness.Start(t, filepath.Join(dir, "context-drop-relay"), []string{
		"RELAY_CLIENT_TOKEN=" + clientToken, "RELAY_PROVIDER_TOKEN=" + providerToken,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint+"/discover", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous discovery: %s", res.Status)
	}

	read := func(c *websocket.Conn, op string) core.Response {
		t.Helper()
		var reply core.Response
		if err := wsjson.Read(ctx, c, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Op != op || reply.Error != nil {
			t.Fatalf("expected %s, got %+v", op, reply)
		}
		return reply
	}
	write := func(c *websocket.Conn, q core.Request) {
		t.Helper()
		if err := wsjson.Write(ctx, c, q); err != nil {
			t.Fatal(err)
		}
	}
	connect := func(token string) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(endpoint, "http")+"/ws", &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.CloseNow() })
		read(c, "connected")
		return c
	}
	client, provider := connect(clientToken), connect(providerToken)
	discover := func() []core.Method {
		t.Helper()
		write(client, core.Request{ID: "list", Op: "discover"})
		var methods []core.Method
		if err := json.Unmarshal(read(client, "result").Result, &methods); err != nil {
			t.Fatal(err)
		}
		return methods
	}
	if got := discover(); len(got) != 0 {
		t.Fatalf("unexpected initial methods: %v", got)
	}
	schema := json.RawMessage(`{"type":"string"}`)
	write(provider, core.Request{ID: "register", Op: "register", Method: &core.Method{Name: "echo", Input: schema, Output: schema}})
	read(provider, "result")
	if got := discover(); len(got) != 1 || got[0].Name != "echo" {
		t.Fatalf("discovery: %v", got)
	}
	input := json.RawMessage(`"hello"`)
	write(client, core.Request{ID: "request", Op: "invoke", Name: "echo", Input: input})
	forwarded := read(provider, "invoke")
	if forwarded.ID == "" || forwarded.Name != "echo" || forwarded.Access == nil || forwarded.Access.Caller.ID != "client" || string(forwarded.Input) != string(input) {
		t.Fatalf("forwarded request: %+v", forwarded)
	}
	write(provider, core.Request{ID: forwarded.ID, Op: "result", Result: forwarded.Input})
	if got := read(client, "result"); got.ID != "request" || string(got.Result) != string(input) {
		t.Fatalf("reply: %+v", got)
	}
}
