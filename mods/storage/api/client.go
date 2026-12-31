// Package api is the typed client for private mod storage.
package api

import (
	"encoding/json"

	"contextdrop.dev/context-drop/modkit"
)

const (
	Name              = "storage"
	GetMethod         = Name + ".get"
	SetMethod         = Name + ".set"
	CASMethod         = Name + ".cas"
	ListMethod        = Name + ".list"
	DeleteMethod      = Name + ".delete"
	QueryMethod       = Name + ".query"
	TransactionMethod = Name + ".transaction"
)

func Get[T any](ctx modkit.Invoker, key string) (Record[T], error) {
	return modkit.Invoke[Record[T]](ctx, GetMethod, Lookup{Key: key})
}

func Set[T any](ctx modkit.Invoker, key string, value T) (string, error) {
	return modkit.Invoke[string](ctx, SetMethod, Write[T]{Key: key, Value: value})
}

// CAS replaces a value if its revision matches, or inserts if expected is empty.
func CAS[T any](ctx modkit.Invoker, key string, value T, expected string) (bool, error) {
	return modkit.Invoke[bool](ctx, CASMethod, Swap[T]{Key: key, Value: value, Expected: expected})
}

func List(ctx modkit.Invoker, prefix string) ([]string, error) {
	return modkit.Invoke[[]string](ctx, ListMethod, ListInput{Prefix: prefix})
}

func Delete(ctx modkit.Invoker, key string) (bool, error) {
	return modkit.Invoke[bool](ctx, DeleteMethod, Lookup{Key: key})
}

func Query[Row any](ctx modkit.Invoker, name string, args any) ([]Row, error) {
	b, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return modkit.Invoke[[]Row](ctx, QueryMethod, Statement{Name: name, Args: b})
}

// Transaction returns one set of JSON rows per statement in input order.
// A batch may contain statements with different result types.
func Transaction(ctx modkit.Invoker, statements ...Statement) ([][]json.RawMessage, error) {
	return modkit.Invoke[[][]json.RawMessage](ctx, TransactionMethod, Batch{Statements: statements})
}
