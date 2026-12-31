package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

var (
	_ sdk.Manifested  = (*Ext)(nil)
	_ sdk.ToolHandler = (*Ext)(nil)
)

var slackRefPattern = regexp.MustCompile(`^slack:([^/]+)(?:/(.+))?$`)

// botClient holds a hire's own installed Slack bot client and identity.
type botClient struct {
	cl        Client
	appID     string
	botUserID string
}

// readBot returns the installed, active bot for c: exact agent ID when ReplyTo is set,
// otherwise the machine's bot.
func (e *Ext) readBot(c sdk.Caller) (Bot, string, bool) {
	if c.ReplyTo != "" {
		return e.botFor(c.Org, c.ReplyTo)
	}
	return e.botOfMachine(c.Org, c.Machine)
}

// readForCaller executes a Slack read on behalf of c, including hire bot fallback.
func (e *Ext) readForCaller(ctx context.Context, c sdk.Caller, in ReadRequest) (ReadResult, *agentapi.Error) {
	cl, inst, perr := e.client(c.Org)
	var bot *botClient
	if b, tok, ok := e.readBot(c); ok {
		bot = &botClient{cl: Client{Token: tok, Base: e.API}, appID: b.AppID, botUserID: b.BotUserID}
		if perr != nil {
			cl, inst, perr = bot.cl, Workspace{BotUserID: b.BotUserID}, nil
		}
	}
	if perr != nil {
		return ReadResult{}, perr
	}
	out, err := e.read(ctx, cl, inst, c, in, bot)
	if err != nil {
		return ReadResult{}, asPoolError(err)
	}
	return out, nil
}

// CallTool implements sdk.ToolHandler for both agent MCP tools (slack_read) and
// hire tools (read_slack, react_slack).
func (e *Ext) CallTool(ctx context.Context, c sdk.Caller, tool string, args json.RawMessage) (string, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	switch tool {
	case "slack_read":
		if !c.May(Name) {
			return "", agentapi.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, Name)
		}
		var in ReadRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return "", agentapi.Errorf("bad_request", "invalid arguments for slack_read: %v", err)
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

	case reactSlack:
		return e.react(ctx, c, args)

	case "read_slack":
		var in struct {
			Channel string `json:"channel"`
			Thread  string `json:"thread"`
			Limit   int    `json:"limit"`
			Before  string `json:"before"`
			Query   string `json:"query"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", agentapi.Errorf("bad_request", "invalid arguments for read_slack: %v", err)
		}
		target, err := parseHireSlackTarget(in.Channel, in.Thread)
		if err != nil {
			return "", agentapi.Errorf("bad_request", "%v", err)
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 30
		}
		if in.Before != "" && !slackTimestamp.MatchString(in.Before) {
			return "", agentapi.Errorf("bad_request", "before must be a Slack timestamp")
		}
		limit = min(limit, 200)
		res, perr := e.readForCaller(ctx, c, ReadRequest{Target: target, Limit: limit, before: in.Before})
		if perr != nil {
			return "", perr
		}
		// Filter only the requested window from this authorized conversation.
		if len(res.Messages) > limit {
			res.Messages = res.Messages[len(res.Messages)-limit:]
		}
		if query := strings.ToLower(strings.TrimSpace(in.Query)); query != "" {
			res.Messages = slices.DeleteFunc(res.Messages, func(m ReadMessage) bool {
				return !strings.Contains(strings.ToLower(m.Text), query)
			})
			if len(res.Messages) == 0 {
				return "channel " + res.Channel + "\n(no matches in the requested window)", nil
			}
		}
		return formatHireSlackLines(res), nil

	default:
		return "", agentapi.Errorf("not_found", "slack has no tool %q", tool)
	}
}

// handleHireToolMethod handles hire tools when called via HandleMethod /
// RemoteBinding.CallTool (POST /call/{method}).
func (e *Ext) handleHireToolMethod(w http.ResponseWriter, r *http.Request, c sdk.Caller, tool string) {
	var raw json.RawMessage
	if !sdk.Decode(w, r, &raw) {
		return
	}
	text, err := e.CallTool(r.Context(), c, tool, raw)
	if err != nil {
		sdk.Fail(w, asPoolError(err))
		return
	}
	sdk.WriteJSON(w, http.StatusOK, text)
}

// parseHireSlackTarget is where a hire reads, as it names it.
func parseHireSlackTarget(to, thread string) (string, error) {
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

const hireToolBudget = 24_000

// formatHireSlackLines mirrors hires.slackLines for read_slack results.
func formatHireSlackLines(res ReadResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "channel %s\n", res.Channel)
	if len(res.Messages) == 0 {
		b.WriteString("\n(no messages)")
	}
	for _, m := range res.Messages {
		who := cmp.Or(m.Name, m.User, "someone")
		if m.Bot {
			who = cmp.Or(m.Name, "app") + " (app)"
		} else if m.User != "" {
			who += " (" + m.User + ")"
		}
		replies := ""
		if m.Replies > 0 {
			replies = fmt.Sprintf(" [%d replies in thread %s]", m.Replies, cmp.Or(m.ThreadTS, m.TS))
		}
		fmt.Fprintf(&b, "\nts %s · %s%s\n%s\n", m.TS, who, replies, m.Text)
	}
	s := b.String()
	if len(s) > hireToolBudget {
		return "… (earlier part cut)\n" + s[len(s)-hireToolBudget:]
	}
	return s
}
