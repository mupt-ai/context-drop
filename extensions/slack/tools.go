package slack

import (
	"context"
	"net/url"
	"regexp"

	"contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
	slack "contextdrop.dev/context-drop/extensions/slack/api"
	"contextdrop.dev/context-drop/modkit"
)

var (
	channel   = regexp.MustCompile(`^[CDG][A-Z0-9]{0,31}$`)
	timestamp = regexp.MustCompile(`^[0-9]{1,16}(\.[0-9]{1,6})?$`)
	emoji     = regexp.MustCompile(`^[a-z0-9_+\-]{1,100}(::skin-tone-[2-6])?$`)
)

func (p provider) Tools(b *bridge.Bridge) map[string]modkit.Method {
	methods := map[string]modkit.Method{
		"history": bridge.ReadTool(b, "Read a Slack channel or thread by ID", history),
		"thread":  bridge.ReadTool(b, "Read a page of Slack replies by channel ID and root timestamp", thread),
	}
	if p.reactions {
		methods["reactions"] = bridge.ReadTool(b, "Read emoji counts for one Slack message", reactions)
		methods["react"] = bridge.Tool(b, "Add an emoji to one Slack message", react)
		methods["unreact"] = bridge.Tool(b, "Remove the connected bot's emoji from one Slack message", unreact)
	}
	return methods
}

func history(ctx context.Context, c bridge.Client, g bridge.Grant, in slack.HistoryInput) (slack.History, error) {
	if !channel.MatchString(in.Target) || len(in.Cursor) > 1024 {
		return slack.History{}, bridge.ErrProvider
	}
	q := url.Values{"channel": {in.Target}, "limit": {"15"}}
	path := "/conversations.history"
	if in.Thread != "" {
		if !timestamp.MatchString(in.Thread) {
			return slack.History{}, bridge.ErrProvider
		}
		path = "/conversations.replies"
		q.Set("ts", in.Thread)
	}
	if in.Cursor != "" {
		q.Set("cursor", in.Cursor)
	}
	var out struct {
		OK       bool
		Messages []struct {
			TS, Text, User string
			Thread         string `json:"thread_ts"`
		}
		Metadata struct {
			Cursor string `json:"next_cursor"`
		} `json:"response_metadata"`
	}
	if c.JSON(ctx, g.Access, path+"?"+q.Encode(), nil, &out) != nil || !out.OK {
		return slack.History{}, bridge.ErrProvider
	}
	res := slack.History{Messages: []slack.Message{}, Cursor: out.Metadata.Cursor}
	for _, m := range out.Messages {
		res.Messages = append(res.Messages, slack.Message{ID: m.TS, Text: m.Text, User: m.User, Thread: m.Thread})
	}
	return res, nil
}

// A thread-only grant must never fall back to channel history, including
// when a cursor is reused against another thread.
func thread(ctx context.Context, c bridge.Client, g bridge.Grant, in slack.ThreadInput) (slack.History, error) {
	if in.Thread == "" {
		return slack.History{}, bridge.ErrProvider
	}
	page, err := history(ctx, c, g, slack.HistoryInput(in))
	if err != nil {
		return slack.History{}, err
	}
	for _, m := range page.Messages {
		if !timestamp.MatchString(m.ID) || (m.Thread != in.Thread && !(m.Thread == "" && m.ID == in.Thread)) {
			return slack.History{}, bridge.ErrProvider
		}
	}
	return page, nil
}

func reactions(ctx context.Context, c bridge.Client, g bridge.Grant, in slack.MessageTarget) ([]slack.ReactionCount, error) {
	if !channel.MatchString(in.Target) || !timestamp.MatchString(in.TS) {
		return nil, bridge.ErrProvider
	}
	q := url.Values{"channel": {in.Target}, "timestamp": {in.TS}}
	var out struct {
		OK            bool
		Type, Channel string
		Message       struct {
			TS        string
			Reactions []struct {
				Name  string
				Count int
			}
		}
	}
	if c.JSON(ctx, g.Access, "/reactions.get?"+q.Encode(), nil, &out) != nil || !out.OK || out.Type != "message" || out.Channel != in.Target || out.Message.TS != in.TS {
		return nil, bridge.ErrProvider
	}
	counts := make([]slack.ReactionCount, 0, len(out.Message.Reactions))
	for _, r := range out.Message.Reactions {
		counts = append(counts, slack.ReactionCount{Emoji: r.Name, Count: r.Count})
	}
	return counts, nil
}

func react(ctx context.Context, c bridge.Client, g bridge.Grant, in slack.ReactionInput) (api.Receipt, error) {
	return changeReaction(ctx, c, g, in, "/reactions.add", "already_reacted")
}

func unreact(ctx context.Context, c bridge.Client, g bridge.Grant, in slack.ReactionInput) (api.Receipt, error) {
	return changeReaction(ctx, c, g, in, "/reactions.remove", "no_reaction")
}

func changeReaction(ctx context.Context, c bridge.Client, g bridge.Grant, in slack.ReactionInput, path, unchanged string) (api.Receipt, error) {
	if !channel.MatchString(in.Target) || !timestamp.MatchString(in.TS) || !emoji.MatchString(in.Emoji) {
		return api.Receipt{}, bridge.ErrProvider
	}
	var out struct {
		OK    bool
		Error string
	}
	if c.JSON(ctx, g.Access, path, map[string]string{"channel": in.Target, "timestamp": in.TS, "name": in.Emoji}, &out) != nil || (!out.OK && out.Error != unchanged) {
		return api.Receipt{}, bridge.ErrProvider
	}
	return api.Receipt{ID: in.TS}, nil
}
