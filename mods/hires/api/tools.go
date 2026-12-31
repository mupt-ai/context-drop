package api

import "contextdrop.dev/context-drop/modkit"

// Grant is a single sender, method and literal resource. There are no wildcards.
type Grant struct {
	Sender string `json:"sender"`
	Method string `json:"method"`
	Target string `json:"target"`
}
type SetToolsInput struct {
	ID    string  `json:"id"`
	Tools []Grant `json:"tools"`
}
type SteerInput struct {
	ID       string `json:"id"`
	Sequence int64  `json:"sequence"`
	Text     string `json:"text"`
}
type ActivityInput struct {
	ID       string `json:"id"`
	Sequence int64  `json:"sequence"`
}
type Activity struct {
	Turn  Turn   `json:"turn"`
	Steps []Step `json:"steps"`
}
type Step struct {
	Method  string `json:"method"`
	Target  string `json:"target"`
	Status  string `json:"status"`
	Receipt string `json:"receipt,omitempty"`
}
type ToolInput struct {
	ID     string `json:"id"`
	Lease  string `json:"lease"`
	Step   int    `json:"step"`
	Method string `json:"method"`
	Target string `json:"target"`
	Text   string `json:"text,omitempty"`
	Poll   bool   `json:"poll,omitempty"`
}
type Observation struct {
	Status string `json:"status"`
	Text   string `json:"text,omitempty"`
}

func SetTools(c modkit.Invoker, in SetToolsInput) ([]Grant, error) {
	return modkit.Invoke[[]Grant](c, "hires.setTools", in)
}
func Tools(c modkit.Invoker, id string) ([]Grant, error) {
	return modkit.Invoke[[]Grant](c, "hires.tools", ByID{ID: id})
}
func Steer(c modkit.Invoker, in SteerInput) (Turn, error) {
	return modkit.Invoke[Turn](c, "hires.steer", in)
}
func GetActivity(c modkit.Invoker, in ActivityInput) (Activity, error) {
	return modkit.Invoke[Activity](c, "hires.activity", in)
}
func Tool(c modkit.Invoker, in ToolInput) (Observation, error) {
	return modkit.Invoke[Observation](c, "hires.tool", in)
}
