package orgserver

import "testing"

func TestCodexCloudUnsupported(t *testing.T) {
	ctx := t.Context()
	provider := newCodexCloud()
	account := cloudAccount{Token: "fake-token", Organization: "example", Environment: "default"}
	request := cloudStart{Repo: "example/project", Ref: "main", Environment: "test", Prompt: "test"}

	check := func(operation string, err error) {
		t.Helper()
		if err != errCloudUnsupported {
			t.Errorf("%s should return errCloudUnsupported", operation)
		}
	}
	check("validate", provider.Validate(ctx, account))
	started, err := provider.Start(ctx, account, request)
	check("start", err)
	read, err := provider.Read(ctx, account, "task-id")
	check("read", err)
	if started != (cloudSession{}) || read != (cloudSession{}) {
		t.Error("unsupported operations must return empty sessions")
	}
	check("send", provider.Send(ctx, account, "task-id", "follow up"))
	check("stop", provider.Stop(ctx, account, "task-id"))
}
