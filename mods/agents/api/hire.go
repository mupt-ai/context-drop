package api

// HireAction is constructed by the trusted hires mod after reserving a tool step.
type HireAction struct {
	Owner   string `json:"owner"`
	Machine string `json:"machine"`
	Agent   string `json:"agent,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
}

const (
	HireStart = "agents.hireStart"
	HireRead  = "agents.hireRead"
	HireStop  = "agents.hireStop"
)
