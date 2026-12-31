package api

import "contextdrop.dev/context-drop/modkit"

type SubscribeInput struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Target   string `json:"target"`
	Kind     string `json:"kind"`
}
type Subscription struct {
	Status     string `json:"status"`
	Provider   string `json:"provider"`
	Target     string `json:"target"`
	Kind       string `json:"kind"`
	Generation string `json:"generation"`
	Cursor     int64  `json:"cursor"`
	Revision   string `json:"revision"`
}

func Subscribe(c modkit.Invoker, in SubscribeInput) (Subscription, error) {
	return modkit.Invoke[Subscription](c, "hires.subscribe", in)
}
func Unsubscribe(c modkit.Invoker, id string) (bool, error) {
	return modkit.Invoke[bool](c, "hires.unsubscribe", ByID{ID: id})
}
func GetSubscription(c modkit.Invoker, id string) (Subscription, error) {
	return modkit.Invoke[Subscription](c, "hires.subscription", ByID{ID: id})
}
