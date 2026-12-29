package orgserver

import (
	"errors"
	"testing"
)

func TestClaudeCloudUnsupported(t *testing.T) {
	provider := newClaudeCloud()
	ctx := t.Context()
	account := cloudAccount{Token: "mock-token", Organization: "mock-org", Environment: "mock-env"}
	request := cloudStart{Repo: "owner/repo", Ref: "main", Environment: account.Environment, Prompt: "test"}
	check := func(op string, err error) {
		t.Helper()
		if !errors.Is(err, errCloudUnsupported) {
			t.Errorf("%s returned %v, want errCloudUnsupported", op, err)
		}
	}
	check("validate", provider.Validate(ctx, account))
	started, err := provider.Start(ctx, account, request)
	check("start", err)
	read, err := provider.Read(ctx, account, "mock-session")
	check("read", err)
	if started != (cloudSession{}) || read != (cloudSession{}) {
		t.Error("unsupported Claude Cloud returned session data")
	}
	check("send", provider.Send(ctx, account, "mock-session", "test"))
	check("stop", provider.Stop(ctx, account, "mock-session"))
}
