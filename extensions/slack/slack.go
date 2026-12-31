// Package slack connects a Slack workspace to an organization.
package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
	slack "contextdrop.dev/context-drop/extensions/slack/api"
	"contextdrop.dev/context-drop/modkit"
)

func Mod(c extensions.Config) modkit.Definition { return bridge.Mod(slack.Name, c, provider{}) }
func Migrations() []string                      { return bridge.Migrations() }
func Statements() map[string]string             { return bridge.Statements() }

type provider struct{}

func (provider) Authorize(q url.Values) {
	q.Set("scope", "chat:write,channels:read,channels:history,app_mentions:read")
}
func (provider) Install(_ context.Context, _ bridge.Client, x bridge.Exchange, _ url.Values) (bridge.Grant, error) {
	if !x.OK || x.Bot == "" {
		return bridge.Grant{}, bridge.ErrProvider
	}
	return bridge.Grant{Account: x.Team.ID, Bot: x.Bot, Token: x.Token}, nil
}

func (provider) Read(ctx context.Context, c bridge.Client, g bridge.Grant, target string) (api.Item, error) {
	var out struct {
		OK      bool
		Channel struct{ ID, Name string }
	}
	if c.JSON(ctx, g.Access, "/conversations.info?channel="+url.QueryEscape(target), nil, &out) != nil || !out.OK || out.Channel.ID == "" {
		return api.Item{}, bridge.ErrProvider
	}
	return api.Item{ID: out.Channel.ID, Text: out.Channel.Name}, nil
}

func (provider) Send(ctx context.Context, c bridge.Client, g bridge.Grant, m api.Message) (api.Receipt, error) {
	args := map[string]string{"channel": m.Target, "text": m.Text}
	if m.Thread != "" {
		args["thread_ts"] = m.Thread
	}
	var out struct {
		OK bool
		TS string
	}
	if c.JSON(ctx, g.Access, "/chat.postMessage", args, &out) != nil || !out.OK || out.TS == "" {
		return api.Receipt{}, bridge.ErrProvider
	}
	return api.Receipt{ID: out.TS}, nil
}

func (provider) Event(secret string, h http.Header, raw []byte) (bridge.Event, error) {
	ts := h.Get("X-Slack-Request-Timestamp")
	t, err := strconv.ParseInt(ts, 10, 64)
	sig := h.Get("X-Slack-Signature")
	if err != nil || !bridge.Fresh(time.Unix(t, 0), 5*time.Minute) || !strings.HasPrefix(sig, "v0=") || !bridge.Verify(secret, sig[3:], append([]byte("v0:"+ts+":"), raw...)) {
		return bridge.Event{}, bridge.ErrProvider
	}
	var e struct {
		Type, Challenge string
		Team            string `json:"team_id"`
		ID              string `json:"event_id"`
		Event           struct {
			Type, User, Text, Channel, TS, Subtype string
			Thread                                 string `json:"thread_ts"`
			Bot                                    string `json:"bot_id"`
		}
	}
	if json.Unmarshal(raw, &e) != nil {
		return bridge.Event{}, bridge.ErrProvider
	}
	if e.Type == "url_verification" && e.Challenge != "" {
		return bridge.Event{Challenge: e.Challenge}, nil
	}
	v := e.Event
	if e.Type != "event_callback" || (v.Type != "message" && v.Type != "app_mention") || v.Bot != "" || v.Subtype != "" {
		return bridge.Event{Ignore: true}, nil
	}
	if v.Thread == "" {
		v.Thread = v.TS
	}
	if e.ID == "" || v.User == "" || v.Channel == "" {
		return bridge.Event{}, bridge.ErrProvider
	}
	return bridge.Event{Incoming: extensions.Incoming{Account: e.Team, Delivery: e.ID, Kind: v.Type, Sender: v.User, Text: v.Text, Target: v.Channel, Thread: v.Thread}}, nil
}
