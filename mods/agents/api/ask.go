package api

import "contextdrop.dev/context-drop/modkit"

const AskMethod = Name + ".ask"

type AskInput struct {
	Target      string `json:"target"`
	Question    string `json:"question"`
	SendContext bool   `json:"send-context"`
}
type Answer struct {
	Source    string `json:"source"`
	Truncated bool   `json:"truncated"`
	Answer    string `json:"answer"`
}

func Ask(ctx modkit.Invoker, in AskInput) (Answer, error) {
	return modkit.Invoke[Answer](ctx, AskMethod, in)
}
