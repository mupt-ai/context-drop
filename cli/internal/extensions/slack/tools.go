package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

var (
	_ extensions.Manifested  = (*Ext)(nil)
	_ extensions.ToolHandler = (*Ext)(nil)
)

var slackRefPattern = regexp.MustCompile(`^slack:([^/]+)(?:/(.+))?$`)

// readForCaller executes a Slack read on behalf of c, including persistent-agent bot fallback.
func (e *Ext) readForCaller(ctx context.Context, c extensions.Caller, in pool.SlackReadRequest) (pool.SlackReadResult, *pool.Error) {
	cl, inst, perr := e.client(c.Org)
	var bot *Client
	if b, tok, ok := e.botOfMachine(c.Org, c.Machine); ok {
		bot = &Client{Token: tok, Base: e.API}
		if perr != nil {
			cl, inst, perr = *bot, Workspace{BotUserID: b.BotUserID}, nil
		}
	}
	if perr != nil {
		return pool.SlackReadResult{}, perr
	}
	out, err := e.read(ctx, cl, inst, c, in, bot)
	if err != nil {
		return pool.SlackReadResult{}, asPoolError(err)
	}
	return out, nil
}

// CallTool implements extensions.ToolHandler for both agent MCP tools (slack_read) and
// persistent-agent tools (message_slack, read_slack).
func (e *Ext) CallTool(ctx context.Context, c extensions.Caller, tool string, args json.RawMessage) (string, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	switch tool {
	case "slack_read", "read":
		if !c.May(Name) {
			return "", pool.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, Name)
		}
		var in pool.SlackReadRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid arguments for slack_read: %v", err)
		}
		res, perr := e.readForCaller(ctx, c, in)
		if perr != nil {
			return "", perr
		}
		b, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return "", err
		}
		return string(b), nil

	case "message_slack":
		var in struct {
			To      string `json:"to"`
			Text    string `json:"text"`
			Thread  string `json:"thread"`
			Agent   string `json:"agent,omitempty"`
			ReplyTo string `json:"reply_to,omitempty"`
			From    string `json:"from,omitempty"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid arguments for message_slack: %v", err)
		}
		target, err := parsePersistentSlackTarget(in.To, in.Thread)
		if err != nil {
			return "", pool.Errorf("bad_request", "%v", err)
		}
		replyTo := c.ReplyTo
		if replyTo == "" {
			replyTo = in.ReplyTo
		}
		if replyTo == "" && in.Agent != "" {
			if strings.Contains(in.Agent, "/") {
				replyTo = in.Agent
			} else if c.Machine != "" {
				replyTo = c.Machine + "/" + in.Agent
			}
		}
		if replyTo == "" && pool.IsAgentMachine(c.Machine) {
			if resolved, perr := e.shost.Address(ctx, c.Org, c.Machine); perr == nil && resolved != "" {
				replyTo = resolved
			}
		}
		from := in.From
		if from == "" {
			if replyTo != "" {
				from = e.shost.AgentName(ctx, c.Org, replyTo)
			} else if c.Machine != "" {
				from = c.Machine
			} else {
				from = Name
			}
		}
		res, perr := e.Send(ctx, c, target, in.Text, from, replyTo)
		if perr != nil {
			return "", perr
		}
		return formatPersistentSent(res), nil

	case "read_slack":
		var in struct {
			Channel string `json:"channel"`
			Thread  string `json:"thread"`
			Limit   int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid arguments for read_slack: %v", err)
		}
		target, err := parsePersistentSlackTarget(in.Channel, in.Thread)
		if err != nil {
			return "", pool.Errorf("bad_request", "%v", err)
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 30
		}
		res, perr := e.readForCaller(ctx, c, pool.SlackReadRequest{Target: target, Limit: limit})
		if perr != nil {
			return "", perr
		}
		return formatPersistentSlackLines(res), nil

	default:
		return "", pool.Errorf("not_found", "slack has no tool %q", tool)
	}
}

// handlePersistentToolMethod handles message_slack and read_slack when called via HandleMethod /
// RemoteBinding.CallTool (POST /call/{method}).
func (e *Ext) handlePersistentToolMethod(w http.ResponseWriter, r *http.Request, c extensions.Caller, tool string) {
	var raw json.RawMessage
	if !extensions.Decode(w, r, &raw) {
		return
	}
	text, err := e.CallTool(r.Context(), c, tool, raw)
	if err != nil {
		extensions.Fail(w, asPoolError(err))
		return
	}
	extensions.WriteJSON(w, http.StatusOK, text)
}

// parsePersistentSlackTarget mirrors persistent.slackTarget for message_slack and read_slack.
func parsePersistentSlackTarget(to, thread string) (string, error) {
	to, thread = strings.TrimSpace(to), strings.TrimSpace(thread)
	switch {
	case strings.HasPrefix(to, "slack:"):
		return to, nil
	case channelID.MatchString(to) && thread != "":
		return "slack:" + to + "/" + thread, nil
	case channelID.MatchString(to):
		return "slack:" + to, nil
	case thread != "":
		return "", fmt.Errorf("a thread needs the channel's ID (like C0123ABCD or D0123ABCD), not %s", to)
	case userID.MatchString(to):
		return "@" + to, nil
	case strings.HasPrefix(to, "#"), strings.HasPrefix(to, "@"):
		return to, nil
	}
	return "", fmt.Errorf("%s is not a Slack channel ID, user ID, #channel, or @person", to)
}

// formatPersistentSent mirrors persistent.sent for message_slack results.
func formatPersistentSent(r pool.SendResult) string {
	if m := slackRefPattern.FindStringSubmatch(r.ID); m != nil {
		if strings.HasPrefix(m[1], "D") && m[2] != "" && m[2] == r.TS {
			return "sent to channel " + m[1] + ", at the top of the DM"
		}
		if m[2] != "" {
			return "sent to channel " + m[1] + ", thread " + m[2]
		}
		return "sent to channel " + m[1]
	}
	return "sent to " + r.ID
}

const persistentToolBudget = 24_000

// formatPersistentSlackLines mirrors persistent.slackLines for read_slack results.
func formatPersistentSlackLines(res pool.SlackReadResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "channel %s\n", res.Channel)
	if len(res.Messages) == 0 {
		b.WriteString("\n(no messages)")
	}
	for _, m := range res.Messages {
		who := firstNonEmpty(m.Name, m.User, "someone")
		if m.Bot {
			who = firstNonEmpty(m.Name, "app") + " (app)"
		} else if m.User != "" {
			who += " (" + m.User + ")"
		}
		replies := ""
		if m.Replies > 0 {
			replies = fmt.Sprintf(" [%d replies in thread %s]", m.Replies, firstNonEmpty(m.ThreadTS, m.TS))
		}
		fmt.Fprintf(&b, "\nts %s · %s%s\n%s\n", m.TS, who, replies, m.Text)
	}
	s := b.String()
	if len(s) > persistentToolBudget {
		return "… (earlier part cut)\n" + s[len(s)-persistentToolBudget:]
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
