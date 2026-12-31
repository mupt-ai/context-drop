package sdk

import "context"

// TriggerSpec declares an opt-in inbound message. ReadTool, when set,
// must be this extension's safe hire tool. Its repository scope applies.
type TriggerSpec struct {
	Fields []TriggerField `json:"fields,omitempty"`
	// Routed gates a provider's existing addressed delivery. Only those
	// routes may preserve an established on-by-default behavior.
	Routed    bool   `json:"routed,omitempty"`
	DefaultOn bool   `json:"default_on,omitempty"`
	Name      string `json:"name"`
	Label     string `json:"label"`
	ReadTool  string `json:"read_tool,omitempty"`
}

// TriggerHost is available to in-process providers. Authenticate the event
// and derive org from the connection before publishing. No recipient,
// requester, reply grant or source can be supplied by the event.
type TriggerHost interface {
	// An empty scope list confirms no listeners. On error preserve the last observation.
	TriggerScopes(ctx context.Context, org, name string) ([]string, error)
	PublishTrigger(ctx context.Context, org, name, resource, eventID, text string) error
}

// RoutedTriggerHost checks an already authorized route. It never establishes one.
type RoutedTriggerHost interface {
	RoutedTriggerEnabled(org, agent, name string) bool
}

// TriggerField describes a literal condition, an account or a hire's involvement.
type TriggerField struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	Kind  string `json:"kind,omitempty"`
}

type TriggerFacts struct {
	Values  map[string][]string
	Workers []string // full agent IDs with recorded work, never login names
}

type TriggerRecipient struct {
	Scopes []string
	Filter string
}

type triggerFactsKey struct{}

func WithTriggerFacts(ctx context.Context, facts TriggerFacts) context.Context {
	return context.WithValue(ctx, triggerFactsKey{}, &facts)
}
func TriggerFactsOf(ctx context.Context) *TriggerFacts {
	facts, _ := ctx.Value(triggerFactsKey{}).(*TriggerFacts)
	return facts
}
