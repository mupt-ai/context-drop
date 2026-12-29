package orgserver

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

func newCodexCloud() cloudProvider { return codexCloud{} }

func (codexCloud) Validate(context.Context, cloudAccount) error {
	return errCloudUnsupported
}

func (codexCloud) Start(context.Context, cloudAccount, cloudStart) (cloudSession, error) {
	return cloudSession{}, errCloudUnsupported
}

func (codexCloud) Read(context.Context, cloudAccount, string) (cloudSession, error) {
	return cloudSession{}, errCloudUnsupported
}

func (codexCloud) Send(context.Context, cloudAccount, string, string) error {
	return errCloudUnsupported
}

func (codexCloud) Stop(context.Context, cloudAccount, string) error {
	return errCloudUnsupported
}
