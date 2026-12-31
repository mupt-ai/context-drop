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
	methods := map[string]modkit.Method{"history": bridge.ReadTool(b, "Read a Slack channel or thread by ID", history)}
	if p.reactions {
		methods["react"] = bridge.Tool(b, "Add an emoji to one Slack message", react)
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

func react(ctx context.Context, c bridge.Client, g bridge.Grant, in slack.Reaction) (api.Receipt, error) {
	if !channel.MatchString(in.Target) || !timestamp.MatchString(in.TS) || !emoji.MatchString(in.Emoji) {
		return api.Receipt{}, bridge.ErrProvider
	}
	var out struct {
		OK    bool
		Error string
	}
	if c.JSON(ctx, g.Access, "/reactions.add", map[string]string{"channel": in.Target, "timestamp": in.TS, "name": in.Emoji}, &out) != nil || (!out.OK && out.Error != "already_reacted") {
		return api.Receipt{}, bridge.ErrProvider
	}
	return api.Receipt{ID: in.TS}, nil
}
