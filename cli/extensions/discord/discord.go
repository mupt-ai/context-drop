// Package discord connects a Context Drop org to one Discord guild through a shared bot.
package discord

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extension"
)

const (
	Name     = "discord"
	prefix   = Name + ":"
	postTool = "message_discord"
	callback = "/v1/discord/oauth"
)

func init() { extension.Register(Name, Build) }

func Build(_ context.Context, cfg extension.BuildContext) (extension.Extension, error) {
	e := &Ext{
		app:     strings.TrimSpace(cfg.Env("CONTEXT_DROP_DISCORD_CLIENT_ID")),
		secret:  strings.TrimSpace(cfg.Env("CONTEXT_DROP_DISCORD_CLIENT_SECRET")),
		token:   strings.TrimSpace(cfg.Env("CONTEXT_DROP_DISCORD_BOT_TOKEN")),
		api:     "https://discord.com/api/v10",
		gateway: "wss://gateway.discord.gg",
	}
	if e.app == "" && e.secret == "" && e.token == "" {
		return nil, nil
	}
	if !id(e.app) || e.secret == "" || e.token == "" || !cfg.HasTokenKey {
		return nil, errors.New("Discord needs CONTEXT_DROP_DISCORD_CLIENT_ID, CONTEXT_DROP_DISCORD_CLIENT_SECRET, CONTEXT_DROP_DISCORD_BOT_TOKEN and a token sealing key")
	}
	return e, nil
}

type Ext struct {
	host               extension.Host
	app, secret, token string
	api, gateway       string
}

// Snowflakes travel as canonical decimal strings, including in JSON.
func id(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n != 0 && s[0] != '0'
}

func (*Ext) Name() string            { return Name }
func (*Ext) Owns(target string) bool { return strings.HasPrefix(target, prefix) }
func (*Ext) Capabilities() []string  { return []string{Name} }

func (e *Ext) Register(mux *http.ServeMux, h extension.Host) error {
	e.host = h
	mux.HandleFunc("GET "+callback, func(w http.ResponseWriter, r *http.Request) {
		if !h.HandOff(w, r) {
			http.Error(w, "Start the Discord connection in the console.", http.StatusBadRequest)
		}
	})
	return nil
}

func (e *Ext) Manifest() extension.Manifest {
	return extension.Manifest{
		Name: Name, APIVersion: extension.ManifestAPIVersion, Version: "1.0.0", Title: "Discord",
		Description: "Post to approved Discord channels and receive mentions and replies.",
		Features:    append(extension.FeaturesOf(e), extension.FeatureSend),
		Targets:     []extension.TargetSpec{{Prefix: prefix, Example: "discord:123456789012345678", Description: "Discord text channel ID, optionally followed by /MESSAGE_ID to reply"}},
		SendWording: &extension.SendWording{
			Place: "Discord", Usage: "On Discord use discord:CHANNEL_ID or discord:CHANNEL_ID/MESSAGE_ID for a native reply",
			TargetHint: "Discord: discord:CHANNEL_ID or discord:CHANNEL_ID/MESSAGE_ID",
			ReplyHint:  "Direct Discord replies mentioning the bot", Format: "Discord Markdown (no pings)",
		},
		Tools: []extension.ToolSpec{{
			Name: postTool, Label: "Post", Audience: []extension.ToolAudience{extension.AudiencePersistent},
			DefaultDenied: true, Capability: Name,
			Description: "Post as the org's Discord bot. To answer a person, copy the full discord:CHANNEL_ID/MESSAGE_ID target from their message into to. Only tool calls are visible in Discord. Send short text or an expiring upload link.",
			InputSchema: json.RawMessage(`{"type":"object","required":["to","text"],"properties":{"to":{"type":"string","description":"discord:CHANNEL_ID or discord:CHANNEL_ID/MESSAGE_ID"},"text":{"type":"string","description":"Discord Markdown, without pings"}},"additionalProperties":false}`),
		}},
		Commands:     []extension.CommandSpec{{Name: "status", Short: "Show the connected Discord server and available send targets"}},
		Capabilities: []extension.CapabilitySpec{{Name: Name, Description: "Send messages to approved Discord channels"}},
		Summary:      &extension.SummaryDescriptor{Title: "Discord"},
		Connect:      &extension.ConnectDescriptor{Kind: "oauth", CallbackPath: callback},
		Needs:        []extension.Need{extension.NeedDeliver, extension.NeedState, extension.NeedRouting, extension.NeedAgentName},
	}
}

// All servers share the install and reply addresses. Never store Discord tokens,
// user messages or agent responses here.
type install struct {
	Guild, Name, By string
	Since           time.Time
	Channels, Users []string
	Routes          []route
}

func (st *install) ExtensionKey() string { return st.Guild }
func (st *install) enabled() bool        { return len(st.Channels) > 0 && len(st.Users) > 0 }

func (e *Ext) get(org string) (install, error) {
	var st install
	_, err := e.host.Get(Name, org, &st)
	return st, err
}

func (e *Ext) ownsGuild(org, guild string) bool {
	owner, ok, err := e.host.Owner(Name, guild)
	return err == nil && ok && owner == org
}

// HandleCommand deliberately omits the inbound user list and reply routes.
func (e *Ext) HandleCommand(_ context.Context, req extension.CommandRequest) (extension.CommandResponse, error) {
	var out extension.CommandResponse
	if req.Caller.Mod != "" {
		return out, extension.Errorf("forbidden", "mods cannot run CLI commands")
	}
	if len(req.Command) != 1 || req.Command[0] != "status" {
		return out, extension.Errorf("bad_request", "use cdrop discord status")
	}
	st, err := e.get(req.Org)
	if err != nil {
		return out, err
	}
	text := "Connect Discord in the console under Connections."
	if st.Guild != "" && e.ownsGuild(req.Org, st.Guild) {
		text = "Discord server " + st.Guild
		if !st.enabled() {
			text += "\nMessaging off. Set up Discord access in Connections."
		} else {
			for _, channel := range st.Channels {
				if e.host.MayReach(req.Org, req.Caller.Machine, extension.Reach{Kind: Name, Tool: postTool, Channel: channel}) == nil {
					text += "\n" + prefix + channel
				}
			}
		}
	}
	return extension.CommandResponse{Steps: []extension.CommandStep{{Kind: extension.StepText, Text: text}}, Done: true}, nil
}
