package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// Resolve before narrowing the index. MCP without an identifiable parent is
// still an agent, not a person. The launch environment covers early tool calls
// before the new session has appeared in the launch journal.
func taskContext(ctx context.Context, mcp bool) (context.Context, error) {
	if pool.Task(ctx) != "" {
		return ctx, nil
	}
	env, _, idx, err := discover(ctx)
	if err != nil {
		return ctx, err
	}
	return taskFromIndex(ctx, mcp, env, idx)
}

func taskFromIndex(ctx context.Context, mcp bool, env *agents.Env, idx agents.Index) (context.Context, error) {
	var err error
	var found []agents.Session
	if env.Processes != nil {
		found, err = agents.SelfCandidates(ctx, env, idx, selfPID())
		if err != nil {
			return ctx, err
		}
	}
	group := ""
	if env.Getenv != nil {
		group = env.Getenv("CDROP_TASK_GROUP")
	}
	if group != "" && !agents.ValidGroup(group) {
		return ctx, fmt.Errorf("invalid launch group")
	}
	if len(found) > 0 {
		for _, s := range found {
			if s.Group != found[0].Group {
				return ctx, fmt.Errorf("cannot identify caller across task groups")
			}
		}
		if found[0].Group == agents.UnknownGroup {
			return ctx, fmt.Errorf("cannot determine your task group; check launched.json")
		}
		if found[0].Group != "" {
			group = found[0].Group
		}
	}
	if len(found) == 0 && !mcp && group == "" {
		return ctx, nil
	}
	return pool.WithTask(ctx, pool.AgentScope(group)), nil
}

func taskCommand(cmd *cobra.Command, _ []string) error {
	ctx, err := taskContext(cmd.Context(), false)
	if err == nil {
		cmd.SetContext(ctx)
	}
	return err
}

func launchGroup(scope pool.TaskScope, group string, explicit bool) (string, error) {
	if explicit && !agents.ValidGroup(group) {
		return "", fmt.Errorf("--group requires 1-64 letters, digits, dots, underscores or dashes, starting with a letter or digit")
	}
	if scope != "" {
		if explicit {
			return "", fmt.Errorf("only a person can set --group; agents inherit their group")
		}
		group = strings.TrimPrefix(string(scope), "agent:")
	}
	return group, nil
}

func visibleSessions(ctx context.Context, sessions []agents.Session) []agents.Session {
	scope := pool.Task(ctx)
	if scope == "" {
		return sessions
	}
	return slices.DeleteFunc(sessions, func(s agents.Session) bool { return !scope.Allows(s.Group) })
}

func groupNotice(group, prompt string) string {
	notice := "[context-drop] Your task group is " + group + ". cdrop list shows teammates only."
	if prompt == "" {
		return notice
	}
	return notice + "\n" + prompt
}
