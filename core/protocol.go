// Package core is a single-process, in-memory RPC and event relay.
package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
)

// Identity is supplied only by the host. Provider identities may handle calls
// and issue child calls, but cannot originate independent requests.
type Identity struct {
	Namespace string `json:"namespace"`
	ID        string `json:"id"`
	Provider  bool   `json:"provider,omitempty"`
}

// Access describes the original caller, every intermediary in order, and
// the actual destination. A policy must check the whole path.
type Access struct {
	Action string     `json:"action"`
	Name   string     `json:"name"`
	Caller Identity   `json:"caller"`
	Via    []Identity `json:"via,omitempty"`
	Owner  Identity   `json:"owner"`
}

// Method describes a callable endpoint or an event (input schema only).
type Method struct {
	Description string          `json:"description,omitempty"`
	Name        string          `json:"name"`
	Event       bool            `json:"event,omitempty"`
	Input       json.RawMessage `json:"input"`
	Output      json.RawMessage `json:"output,omitempty"`
}

type Request struct {
	ID     string          `json:"id,omitempty"`
	Op     string          `json:"op,omitempty"`
	Name   string          `json:"name,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	Method *Method         `json:"method,omitempty"`
	Parent string          `json:"parent,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

type Response struct {
	ID     string          `json:"id,omitempty"`
	Op     string          `json:"op"`
	Name   string          `json:"name,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	Access *Access         `json:"access,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

var (
	bad       = &Error{"invalid_request", "invalid request"}
	denied    = &Error{"denied", "operation not permitted"}
	gone      = &Error{"unavailable", "handler unavailable"}
	busy      = &Error{"busy", "capacity exceeded"}
	failure   = &Error{"internal", "operation failed"}
	conflict  = &Error{"conflict", "name already registered"}
	validName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,127}$`)
)

func public(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	switch {
	case errors.As(err, &e):
		return e
	case errors.Is(err, context.Canceled):
		return &Error{"canceled", "request canceled"}
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{"timeout", "deadline exceeded"}
	default:
		return failure
	}
}

func decode(b []byte, v any) bool {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(v) == nil && dec.Decode(new(any)) == io.EOF
}
