package agents

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/agents/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

type interruptedBind struct {
	context.Context
	calls []string
}

func (c *interruptedBind) Invoke(method string, b json.RawMessage) (json.RawMessage, error) {
	var stmt storage.Statement
	if method != storage.QueryMethod || json.Unmarshal(b, &stmt) != nil || strings.Contains(string(b), "fake-token") {
		return nil, errors.New("unexpected storage input")
	}
	c.calls = append(c.calls, stmt.Name)
	// Stop moved the row out of starting before the compare-and-set.
	return json.RawMessage("[]"), nil
}

func TestStopDuringIssue(t *testing.T) {
	ctx := &interruptedBind{Context: t.Context()}
	var revoked string
	cfg := Config{
		MachineOwner: func(modkit.Context, string) (string, error) { return "p", nil },
		Issue: func(_ context.Context, p, a string, ttl time.Duration) (string, string, error) {
			if p != "p" || a != "a" || ttl != 24*time.Hour {
				t.Fatal("wrong scope")
			}
			return "fake-token", "fake-id", nil
		},
		Revoke: func(_ context.Context, id string) error { revoked = id; return nil },
	}
	work, err := cfg.issue(ctx, row{Agent: api.Agent{ID: "agent:a", PersonID: "person:p", MachineID: "machine:m"}})
	if err != unavailable || work.Token != "" || revoked != "fake-id" || strings.Join(ctx.calls, ",") != "bind,fail" {
		t.Fatal("lost bind did not clean up", err, ctx.calls)
	}
}

func (*interruptedBind) Caller() modkit.Identity               { return modkit.Identity{} }
func (*interruptedBind) Self() modkit.Identity                 { return modkit.Identity{} }
func (*interruptedBind) Invoker() modkit.Identity              { return modkit.Identity{} }
func (*interruptedBind) Logger() *slog.Logger                  { return slog.Default() }
func (*interruptedBind) Publish(string, json.RawMessage) error { panic("unexpected publish") }

func TestLaunchBounds(t *testing.T) {
	for _, l := range []api.Launch{
		{Kind: "other"}, {Kind: "pi", Args: []string{"a\x00b"}}, {Kind: "pi", Args: make([]string, 513)},
		{Kind: "codex", Prompt: strings.Repeat("x", 64<<10)},
	} {
		if _, err := insert(nil, "person:p", "machine:m", "queued", l); err != invalid {
			t.Fatal("accepted invalid launch")
		}
	}
}

func TestTransientOwnerFailure(t *testing.T) {
	for _, tc := range []struct{ err, want error }{
		{&modkit.Error{Code: "unavailable"}, unavailable},
		{errors.New("unknown"), denied},
	} {
		c := Config{MachineOwner: func(modkit.Context, string) (string, error) { return "", tc.err }}
		if _, err := c.owner(nil, "machine:test"); err != tc.want {
			t.Fatal(err)
		}
	}
}

func TestMachineRevokedBeforeIssue(t *testing.T) {
	ctx := &interruptedBind{Context: t.Context()}
	cfg := Config{
		MachineOwner: func(modkit.Context, string) (string, error) { return "", denied },
		Issue: func(context.Context, string, string, time.Duration) (string, string, error) {
			t.Fatal("issued a credential after machine revocation")
			return "", "", nil
		},
	}
	work, err := cfg.issue(ctx, row{Agent: api.Agent{ID: "agent:a", PersonID: "person:p", MachineID: "machine:m"}})
	if err != unavailable || work.Token != "" || strings.Join(ctx.calls, ",") != "fail" {
		t.Fatal("stale registration was not failed", err, ctx.calls)
	}
}
