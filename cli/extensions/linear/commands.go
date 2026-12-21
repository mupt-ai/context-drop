package linear

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

func issueCommands() []extensionapi.CommandSpec {
	jsonFlag := extensionapi.FlagSpec{Name: "json", Type: "bool", Description: "print JSON"}
	team := extensionapi.FlagSpec{Name: "team", Type: "string", Description: "team key or name"}
	assignee := extensionapi.FlagSpec{Name: "assignee", Type: "string", Description: "name, email, me (the org's Linear connection), or none"}
	issue := []extensionapi.ArgSpec{{Name: "issue", Required: true, Description: "issue identifier like ENG-123"}}
	fields := []extensionapi.FlagSpec{
		{Name: "description", Type: "string", Description: "Markdown description"},
		assignee,
		{Name: "state", Type: "string", Description: "workflow state name (see cdrop linear teams)"},
		{Name: "priority", Type: "int", Description: "0 none, 1 urgent, 2 high, 3 medium, 4 low"},
		{Name: "labels", Type: "string_slice", Description: "replace labels with comma-separated names; --labels='' clears them"},
		{Name: "project", Type: "string", Description: "project name or none"},
		{Name: "parent", Type: "string", Description: "parent issue like ENG-100"},
		jsonFlag,
	}
	return []extensionapi.CommandSpec{
		{
			Name:  "issues",
			Use:   "issues [QUERY] [flags]",
			Short: "List or search issues, most recently updated first",
			Long:  "Search titles and descriptions, or omit QUERY to list issues. Filters combine.\nExample: cdrop linear issues 'deploy' --team ENG --state started -n 5",
			Args:  []extensionapi.ArgSpec{{Name: "query"}},
			Flags: []extensionapi.FlagSpec{
				team, assignee,
				{Name: "state", Type: "string", Description: "state name or type, like started"},
				{Name: "label", Type: "string", Description: "label name"},
				{Name: "project", Type: "string", Description: "project name"},
				{Name: "limit", Short: "n", Type: "int", Default: "25", Description: "maximum issues (up to 100)"},
				jsonFlag,
			},
		},
		{
			Name:  "issue",
			Use:   "issue ISSUE",
			Short: "Show issue details",
			Long:  "Example: cdrop linear issue ENG-123. For comments use cdrop linear read ENG-123.",
			Args:  issue,
			Flags: []extensionapi.FlagSpec{jsonFlag},
		},
		{
			Name:  "teams",
			Short: "List team keys, names and workflow states",
			Flags: []extensionapi.FlagSpec{jsonFlag},
		},
		{
			Name:  "create",
			Use:   "create --team TEAM --title TITLE [flags]",
			Short: "Create an issue",
			Long:  `Example: cdrop linear create --team ENG --title 'Fix deploy' --priority 2`,
			Flags: append([]extensionapi.FlagSpec{
				{Name: "team", Type: "string", Required: true, Description: team.Description},
				{Name: "title", Type: "string", Required: true, Description: "issue title"}}, fields...),
		},
		{
			Name:  "update",
			Use:   "update ISSUE [flags]",
			Short: "Change only the supplied issue fields",
			Long:  `Example: cdrop linear update ENG-123 --assignee sam@example.org --state 'In Progress' --labels Bug`,
			Args:  issue,
			Flags: append([]extensionapi.FlagSpec{{Name: "title", Type: "string", Description: "new title"}}, fields...),
		},
	}
}

func (e *Ext) commandIssues(ctx context.Context, c extensionapi.Caller, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	var resp extensionapi.CommandResponse
	// Keep omitted fields absent: priority zero and an empty description are edits.
	args := make(map[string]any)
	for k, v := range req.Flags {
		if k != "json" {
			args[k] = v
		}
	}
	tool := req.Command[0]
	switch tool {
	case "issue", "update":
		if len(req.Args) != 1 || strings.TrimSpace(strings.TrimPrefix(req.Args[0], Prefix)) == "" {
			return resp, pool.Errorf("bad_request", "give an issue identifier like ENG-123")
		}
		args["id"] = strings.TrimPrefix(req.Args[0], Prefix)
	case "issues":
		if len(req.Args) > 1 {
			return resp, pool.Errorf("bad_request", "quote the search query")
		}
		if len(req.Args) == 1 {
			args["query"] = req.Args[0]
		}
	default:
		if len(req.Args) != 0 {
			return resp, pool.Errorf("bad_request", "unexpected positional argument")
		}
	}
	if tool == "create" || tool == "update" {
		tool += "_issue"
		// The CLI encodes an explicitly empty string_slice as null.
		if labels, ok := args["labels"]; ok && labels == nil {
			args["labels"] = []string{}
		}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return resp, err
	}
	result, err := e.CallTool(ctx, c, tool, raw)
	if err != nil {
		return resp, err
	}
	step := extensionapi.CommandStep{Kind: extensionapi.StepJSON, JSON: json.RawMessage(result)}
	if !flagBool(req.Flags, "json") {
		text, err := issueText(tool, step.JSON)
		if err != nil {
			return resp, err
		}
		step = extensionapi.CommandStep{Kind: extensionapi.StepText, Text: text}
	}
	return extensionapi.CommandResponse{Done: true, Steps: []extensionapi.CommandStep{step}}, nil
}

func issueText(tool string, raw json.RawMessage) (string, error) {
	var lines []string
	switch tool {
	case "teams":
		var teams []Team
		if err := json.Unmarshal(raw, &teams); err != nil {
			return "", err
		}
		if len(teams) == 0 {
			return "No teams.", nil
		}
		for _, t := range teams {
			lines = append(lines, strings.TrimSpace(fmt.Sprintf("%s  %s  %s", t.Key, t.Name, strings.Join(t.States, ", "))))
		}
	case "issues":
		var issues []IssueInfo
		if err := json.Unmarshal(raw, &issues); err != nil {
			return "", err
		}
		if len(issues) == 0 {
			return "No matching issues.", nil
		}
		for _, i := range issues {
			lines = append(lines, fmt.Sprintf("%s  %s  %s  %s  %s", i.Identifier, i.Title, i.State, firstNonEmpty(i.Assignee, "Unassigned"), i.URL))
		}
	default:
		var i IssueInfo
		if err := json.Unmarshal(raw, &i); err != nil {
			return "", err
		}
		lines = []string{i.Identifier + "  " + i.Title, i.URL, "State: " + i.State, "Assignee: " + firstNonEmpty(i.Assignee, "Unassigned"), "Priority: " + firstNonEmpty(i.Priority, "None")}
		if i.Project != "" {
			lines = append(lines, "Project: "+i.Project)
		}
		if i.Parent != "" {
			lines = append(lines, "Parent: "+i.Parent)
		}
		if len(i.Labels) > 0 {
			lines = append(lines, "Labels: "+strings.Join(i.Labels, ", "))
		}
		if i.Description != "" {
			lines = append(lines, "", i.Description)
		}
	}
	return strings.Join(lines, "\n"), nil
}
