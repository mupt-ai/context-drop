package cloudagents

import "context"

// Claude Code's HTTP trigger runs a preset routine. Its token cannot select
// the repository, ref or environment, read the run, send follow-ups or stop it.
// Firing a routine to validate credentials would start real work.
// https://platform.claude.com/docs/en/api/claude-code/routines-fire
//
// The native CLI supports --cloud and follow-ups, but Context Drop cannot
// proxy users' personal subscription credentials. Keep account setup disabled.
// https://code.claude.com/docs/en/claude-code-on-the-web
// https://code.claude.com/docs/en/legal-and-compliance
type claudeCloud struct{}

func newClaudeCloud() Provider { return claudeCloud{} }

func (claudeCloud) Validate(context.Context, Account) error {
	return ErrUnsupported
}

func (claudeCloud) Start(context.Context, Account, StartRequest) (Session, error) {
	return Session{}, ErrUnsupported
}

func (claudeCloud) Read(context.Context, Account, string) (Session, error) {
	return Session{}, ErrUnsupported
}

func (claudeCloud) Send(context.Context, Account, string, string) error {
	return ErrUnsupported
}

func (claudeCloud) Stop(context.Context, Account, string) error {
	return ErrUnsupported
}
