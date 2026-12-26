package slack

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

const reactSlack = "react_slack"

var (
	reactionTS = regexp.MustCompile(`^[0-9]{1,20}\.[0-9]{6}$`)
	emojiName  = regexp.MustCompile(`^[a-z0-9_+\-]{1,100}(::skin-tone-[2-6])?$`)
)

func (e *Ext) react(ctx context.Context, c extensionapi.Caller, args json.RawMessage) (string, error) {
	if !pool.IsAgentMachine(c.Machine) || c.Mod != "" {
		return "", pool.Errorf("forbidden", "only a hire may use this Slack tool")
	}
	var in struct{ Channel, TS, Emoji, As string }
	if err := json.Unmarshal(args, &in); err != nil {
		return "", pool.Errorf("bad_request", "invalid reaction arguments")
	}
	in.Emoji = strings.Trim(strings.TrimSpace(in.Emoji), ":")
	if !channelID.MatchString(in.Channel) || !reactionTS.MatchString(in.TS) || !emojiName.MatchString(in.Emoji) {
		return "", pool.Errorf("bad_request", "give a channel ID, exact Slack message timestamp, and emoji name")
	}
	if in.As != "" && in.As != "org" && in.As != "own" {
		return "", pool.Errorf("bad_request", "as must be own or org")
	}
	var cl Client
	_, token, installed := e.botOfMachine(c.Org, c.Machine)
	hasBot := in.As != "org" && installed
	if in.As == "own" && !installed {
		return "", pool.Errorf("not_found", "this hire has no installed Slack bot")
	}
	if hasBot {
		cl = Client{Token: token, Base: e.API}
	} else {
		var perr *pool.Error
		cl, _, perr = e.client(c.Org)
		if perr != nil {
			return "", perr
		}
	}
	reach := extensionapi.Reach{Kind: Name, Tool: reactSlack, Channel: in.Channel}
	if err := e.shost.MayReach(ctx, c.Org, c.Machine, reach); err != nil {
		// The hire's own bot can use channels it was invited to. Never open a DM or join a channel.
		if !hasBot || strings.HasPrefix(in.Channel, "D") || !memberOf(ctx, cl, in.Channel) {
			return "", pool.Errorf("forbidden", "%v", err)
		}
		reach.Member = true
		if err := e.shost.MayReach(ctx, c.Org, c.Machine, reach); err != nil {
			return "", pool.Errorf("forbidden", "%v", err)
		}
	}
	_, err := cl.Call(ctx, "reactions.add", map[string]any{"channel": in.Channel, "timestamp": in.TS, "name": in.Emoji})
	if err != nil {
		var se *Error
		if errors.As(err, &se) && se.Code == "already_reacted" {
			return "already reacted", nil
		}
		return "", asPoolError(err)
	}
	return "reaction added", nil
}
