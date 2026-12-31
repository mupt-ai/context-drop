// Package api provides typed permissions calls.
package api

import "contextdrop.dev/context-drop/modkit"

const (
	Name           = "permissions"
	DefineMethod   = Name + ".define"
	GrantMethod    = Name + ".grant"
	DelegateMethod = Name + ".delegate"
	RevokeMethod   = Name + ".revoke"
	ListMethod     = Name + ".list"
	CheckMethod    = Name + ".check"
)

// Scope identifies one exact relay operation.
type Scope struct {
	Action string `json:"action"`
	Name   string `json:"name"`
}
type Role struct {
	Name   string  `json:"name"`
	Scopes []Scope `json:"scopes"`
}
type GrantInput struct {
	Principal string `json:"principal"`
	Role      string `json:"role"`
	Delegable bool   `json:"delegable,omitempty"`
}
type DelegateInput struct {
	Principal string  `json:"principal"`
	Parent    string  `json:"parent"`
	Scopes    []Scope `json:"scopes"`
}
type Assignment struct {
	ID        string  `json:"id"`
	Principal string  `json:"principal"`
	Role      string  `json:"role"`
	Delegable bool    `json:"delegable,omitempty"`
	Parent    string  `json:"parent,omitempty"`
	Scopes    []Scope `json:"scopes,omitempty"`
}
type ByID struct {
	ID string `json:"id"`
}
type Directory struct {
	Owner  string       `json:"owner,omitempty"`
	Roles  []Role       `json:"roles"`
	Grants []Assignment `json:"grants"`
}

func Define(ctx modkit.Invoker, role Role) (Role, error) {
	return modkit.Invoke[Role](ctx, DefineMethod, role)
}
func Grant(ctx modkit.Invoker, in GrantInput) (Assignment, error) {
	return modkit.Invoke[Assignment](ctx, GrantMethod, in)
}
func Delegate(ctx modkit.Invoker, in DelegateInput) (Assignment, error) {
	return modkit.Invoke[Assignment](ctx, DelegateMethod, in)
}
func Revoke(ctx modkit.Invoker, id string) (bool, error) {
	return modkit.Invoke[bool](ctx, RevokeMethod, ByID{id})
}
func List(ctx modkit.Invoker) (Directory, error) {
	return modkit.Invoke[Directory](ctx, ListMethod, struct{}{})
}
func Check(ctx modkit.Invoker, scope Scope) (bool, error) {
	return modkit.Invoke[bool](ctx, CheckMethod, scope)
}
