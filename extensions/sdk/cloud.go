package sdk

import "context"

// CloudHost is an optional local capability. The host checks the linked person's
// current membership and session ownership on every operation.
type CloudHost interface {
	CloudStart(ctx context.Context, org, person, repo, prompt string) (id, consoleURL string, err error)
	CloudSteer(ctx context.Context, org, person, id, text string) error
	CloudStatus(ctx context.Context, org, person, id string) (CloudStatus, error)
}

// CloudStatus contains only the signals needed to notify a thread.
type CloudStatus struct {
	DecisionID, PRURL string
	Green, Ended      bool
}
