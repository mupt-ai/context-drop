package sdk

import "context"

// TriggerSpec declares an opt-in inbound message. ReadTool, when set,
// must be this extension's safe hire tool. Its repository scope applies.
type TriggerSpec struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	ReadTool string `json:"read_tool,omitempty"`
}

// TriggerHost is available to in-process providers. Authenticate the event
// and derive org from the connection before publishing. No recipient,
// requester, reply grant or source can be supplied by the event.
type TriggerHost interface {
	// An empty scope list confirms no listeners. On error preserve the last observation.
	TriggerScopes(ctx context.Context, org, name string) ([]string, error)
	PublishTrigger(ctx context.Context, org, name, resource, eventID, text string) error
}
