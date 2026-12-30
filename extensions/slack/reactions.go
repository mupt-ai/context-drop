package slack

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// reactSlack is the hire tool that adds a reaction. Nothing else has a hire react.
const reactSlack = "react_slack"

var (
	reactionTS = regexp.MustCompile(`^[0-9]{1,20}\.[0-9]{6}$`)
	emojiName  = regexp.MustCompile(`^[a-z0-9_+\-]{1,100}(::skin-tone-[2-6])?$`)
)

func (e *Ext) react(ctx context.Context, c sdk.Caller, args json.RawMessage) (string, error) {
	if !agentapi.IsAgentMachine(c.Machine) || c.Mod != "" {
		return "", agentapi.Errorf("forbidden", "only a hire may use this Slack tool")
	}
	var in struct{ Channel, TS, Emoji, As string }
	if err := json.Unmarshal(args, &in); err != nil {
		return "", agentapi.Errorf("bad_request", "invalid reaction arguments")
	}
	in.Emoji = strings.Trim(strings.TrimSpace(in.Emoji), ":")
	if !channelID.MatchString(in.Channel) || !reactionTS.MatchString(in.TS) || !emojiName.MatchString(in.Emoji) {
		return "", agentapi.Errorf("bad_request", "give a channel ID, exact Slack message timestamp, and emoji name")
	}
	cl, own, perr := e.reactionClient(c, in.As)
	if perr != nil {
		return "", perr
	}
	reach := sdk.Reach{Kind: Name, Tool: reactSlack, Channel: in.Channel}
	if err := e.host.MayReach(c.Org, c.Machine, reach); err != nil {
		// The hire's own bot can use channels it was invited to. Never open a DM or join a channel.
		if !own || !memberOf(ctx, cl, in.Channel) {
			return "", agentapi.Errorf("forbidden", "%v", err)
		}
		reach.Member = true
		if err := e.host.MayReach(c.Org, c.Machine, reach); err != nil {
			return "", agentapi.Errorf("forbidden", "%v", err)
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

// reactionClient honors the exact app on the incoming message, without letting
// the hire act as another agent's bot. With no explicit app it uses the usual bot.
func (e *Ext) reactionClient(c sdk.Caller, as string) (Client, bool, *agentapi.Error) {
	if as != "org" {
		id := c.ReplyTo
		if id == "" {
			id, _ = e.host.Address(c.Org, c.Machine)
		}
		if as == "" || as == "own" {
			if _, token, ok := e.botFor(c.Org, id); ok {
				return Client{Token: token, Base: e.API}, true, nil
			}
		} else if b, err := e.botNamed(c.Org, as); err == nil && b.AppID == as && b.Agent == id && id != "" && !b.Archived && b.TokenSealed != "" {
			if token, err := e.host.Unseal(b.TokenSealed); err == nil {
				return Client{Token: token, Base: e.API}, true, nil
			}
		}
		if as != "" {
			return Client{}, false, agentapi.Errorf("forbidden", "that installed Slack bot is not available to this hire")
		}
	}
	cl, _, perr := e.client(c.Org)
	return cl, false, perr
}
