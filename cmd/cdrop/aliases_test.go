package main

import (
	"bytes"
	"encoding/json"
	"testing"
)

type aliasRelay struct{}

func (aliasRelay) Discover() (json.RawMessage, error) {
	return json.RawMessage(`[
 {"name":"people.get","input":{"x-cdrop-aliases":["lookup","duplicate"]}},
 {"name":"people.list","aliases":["duplicate","people.get","people"]},
 {"name":"people.created","event":true,"aliases":["lookup","created"]}
 ]`), nil
}
func (aliasRelay) Invoke(string, json.RawMessage) (json.RawMessage, error) {
	panic("unexpected invocation")
}

func TestCatalogAliases(t *testing.T) {
	list, err := relayCatalog(aliasRelay{})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"people", "get", "42"}, {"people.get", "42"}, {"lookup", "42"}} {
		m, rest, err := resolve(list, args[0], args[1:])
		if err != nil || m.Name != "people.get" || len(rest) != 1 || rest[0] != "42" {
			t.Fatal(m, rest, err)
		}
	}
	for _, name := range []string{"duplicate", "created", "missing"} {
		if _, _, err := resolve(list, name, nil); err == nil {
			t.Fatal(name)
		}
	}
	var out bytes.Buffer
	if err := run(t.Context(), &out, []string{"--help"}); err != nil || !bytes.Contains(out.Bytes(), []byte("login SERVER")) {
		t.Fatal(out.String(), err)
	}
}

func TestDiscoveredPositionals(t *testing.T) {
	v, _, err := relayInput([]byte(`{"properties":{"to":{"type":"string"},"body":{"type":"string"}},"x-cdrop-positionals":["to","body"]}`), []string{"agent:one", "please", "review"})
	if err != nil {
		t.Fatal(err)
	}
	fields := v.(map[string]any)
	if fields["to"] != "agent:one" || fields["body"] != "please review" {
		t.Fatal(fields)
	}
}
