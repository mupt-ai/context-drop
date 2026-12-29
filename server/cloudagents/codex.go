package cloudagents

import "context"

// Codex Cloud documents task management through ChatGPT apps. Codex access
// tokens cover local CLI and app-server automation. Until OpenAI documents
// a server-side task interface for the user's Cloud account, reject setup
// and every operation. The Agents API bills separately.
//
// https://learn.chatgpt.com/docs/cloud
// https://learn.chatgpt.com/docs/enterprise/access-tokens
// https://developers.openai.com/api/docs/guides/agents-api/overview
type codexCloud struct{}

func newCodexCloud() Provider { return codexCloud{} }

func (codexCloud) Validate(context.Context, Account) error {
	return ErrUnsupported
}

func (codexCloud) Start(context.Context, Account, StartRequest) (Session, error) {
	return Session{}, ErrUnsupported
}

func (codexCloud) Read(context.Context, Account, string) (Session, error) {
	return Session{}, ErrUnsupported
}

func (codexCloud) Send(context.Context, Account, string, string) error {
	return ErrUnsupported
}

func (codexCloud) Stop(context.Context, Account, string) error {
	return ErrUnsupported
}
