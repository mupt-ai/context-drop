package hires

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/api"
)

type providerFixture struct {
	modkit.Context
	ctx   context.Context
	raw   json.RawMessage
	err   error
	calls int
}

func (f *providerFixture) Err() error { return f.ctx.Err() }
func (f *providerFixture) Invoke(string, json.RawMessage) (json.RawMessage, error) {
	f.calls++
	return f.raw, f.err
}

func TestProviderReadFeedback(t *testing.T) {
	read := api.ToolInput{Method: "slack.history", Target: "T/C"}
	post := api.ToolInput{Method: "slack.reply_to", Target: "T/C@1", Text: "hello"}
	oversized := json.RawMessage(`"` + strings.Repeat("private", 10000) + `"`)
	relayError := func(code string) error { return &modkit.Error{Code: code, Message: "private"} }
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		in   api.ToolInput
		raw  json.RawMessage
		err  error
		want string
	}{
		{read, nil, relayError("busy"), "Read temporarily unavailable."},
		{read, nil, relayError("unavailable"), "Read temporarily unavailable."},
		{read, nil, relayError("timeout"), "Read temporarily unavailable."},
		{read, oversized, nil, "Read exceeded 64 KiB."},
		{read, nil, relayError("denied"), ""},
		{read, nil, relayError("invalid_input"), ""},
		{read, nil, relayError("internal"), ""},
		{read, nil, context.Canceled, ""},
		{read, nil, errors.New("busy"), ""},
		{post, nil, relayError("timeout"), ""},
		{post, oversized, nil, ""},
		{post, json.RawMessage("{}"), nil, ""},
	} {
		f := &providerFixture{ctx: t.Context(), raw: tc.raw, err: tc.err}
		got, err := providerCall(f, tc.in)
		if f.calls != 1 {
			t.Fatal("unexpected calls", f.calls)
		}
		if tc.want == "" {
			if err == nil || got != (api.Observation{}) {
				t.Errorf("%s %v should be terminal", tc.in.Method, tc.err)
			}
		} else if err != nil || got != (api.Observation{Status: "read_failed", Text: tc.want}) {
			t.Errorf("unexpected feedback for %v: %v", tc.err, err)
		}
	}
	if _, err := providerCall(&providerFixture{ctx: canceled, err: relayError("busy")}, read); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
