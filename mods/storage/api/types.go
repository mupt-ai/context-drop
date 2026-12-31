package api

import "encoding/json"

// Record has an empty revision only when the key is absent.
type Record[T any] struct {
	Value    T      `json:"value"`
	Revision string `json:"revision"`
}

type Lookup struct {
	Key string `json:"key"`
}

type Write[T any] struct {
	Key   string `json:"key"`
	Value T      `json:"value"`
}

type Swap[T any] struct {
	Key      string `json:"key"`
	Value    T      `json:"value"`
	Expected string `json:"expected"`
}

type ListInput struct {
	Prefix string `json:"prefix,omitempty"`
}

// Statement names a query registered by the caller's distribution.
type Statement struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type Batch struct {
	Statements []Statement `json:"statements"`
}
