package cloudagents

import (
	"errors"
	"testing"
)

func TestClaudeCloudUnsupported(t *testing.T) {
	provider := newClaudeCloud()
	ctx := t.Context()
	account := Account{Token: "mock-token", Organization: "mock-org", Environment: "mock-env"}
	request := StartRequest{Repo: "owner/repo", Ref: "main", Environment: account.Environment, Prompt: "test"}
	check := func(op string, err error) {
		t.Helper()
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s returned %v, want ErrUnsupported", op, err)
		}
	}
	check("validate", provider.Validate(ctx, account))
	started, err := provider.Start(ctx, account, request)
	check("start", err)
	read, err := provider.Read(ctx, account, "mock-session")
	check("read", err)
	if started != (Session{}) || read != (Session{}) {
		t.Error("unsupported Claude Cloud returned session data")
	}
	check("send", provider.Send(ctx, account, "mock-session", "test"))
	check("stop", provider.Stop(ctx, account, "mock-session"))
}
