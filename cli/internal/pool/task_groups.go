package pool

import (
	"context"

	"contextdrop.dev/context-drop/internal/agents"
)

// TaskScope is a coordination hint, not a credential. Empty means a person
// (or legacy client); "agent:" is an agent outside all groups.
type TaskScope string

const TaskHeader = "X-Cdrop-Task-Scope"

func AgentScope(group string) TaskScope { return TaskScope("agent:" + group) }

func (s TaskScope) Allows(group string) bool {
	return s == "" || (group != agents.UnknownGroup && s == AgentScope(group))
}

type taskKey struct{}

func WithTask(ctx context.Context, s TaskScope) context.Context {
	return context.WithValue(ctx, taskKey{}, s)
}

func Task(ctx context.Context) TaskScope { s, _ := ctx.Value(taskKey{}).(TaskScope); return s }
