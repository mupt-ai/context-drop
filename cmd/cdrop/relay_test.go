package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStandaloneRelay(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer relay-test" {
			t.Error("unexpected credentials")
		}
		switch r.URL.Path {
		case "/discover":
			_, _ = w.Write([]byte(`{"result":[{"name":"math.double","input":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}}]}`))
		case "/invoke":
			var req struct {
				Name  string
				Input struct{ N int }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name != "math.double" || req.Input.N != 21 {
				t.Error("wrong method or argument", err, req)
			}
			_, _ = w.Write([]byte(`{"result":42}`))
		default:
			t.Error("unexpected route", r.URL.Path)
		}
	}))
	defer server.Close()
	t.Setenv("CDROP_RELAY_TOKEN", "relay-test")
	t.Setenv("CDROP_RELAY_URL", server.URL)
	for _, args := range [][]string{{"math", "double", "21"}, {"call", "math.double", "--n", "21"}, {"math", "double", "--json", `{"n":21}`}} {
		var out bytes.Buffer
		if err := run(t.Context(), &out, args); err != nil || out.String() != "42\n" {
			t.Fatal(args, out.String(), err)
		}
	}
}

func TestRelayRefusesPlainHTTPAndRedirects(t *testing.T) {
	cmd := client{t.Context(), io.Discard}
	t.Setenv("CDROP_RELAY_TOKEN", "relay-test")
	if _, err := relayRequest(cmd, "http://outside.invalid", nil); err == nil {
		t.Fatal("accepted plaintext remote")
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/discover" {
			t.Error("followed redirect")
		}
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer redirect.Close()
	if _, err := relayRequest(cmd, redirect.URL, nil); err == nil {
		t.Fatal("redirect succeeded")
	}
}

func TestNullableFlags(t *testing.T) {
	schema := json.RawMessage(`{"properties":{"count":{"type":["integer","null"]},"name":{"type":["null","string"]}}}`)
	got, _, err := relayInput(schema, []string{"--count", "4", "--name="})
	b, _ := json.Marshal(got)
	if err != nil || string(b) != `{"count":4,"name":""}` {
		t.Fatal(string(b), err)
	}
	union := json.RawMessage(`{"properties":{"value":{"type":["integer","string"]}}}`)
	if _, _, err := relayInput(union, []string{"--value", "4"}); err == nil {
		t.Fatal("ambiguous union should require JSON")
	}
	if _, _, err := relayInput(union, []string{"--json", `{"value":"4"}`}); err != nil {
		t.Fatal(err)
	}
}
