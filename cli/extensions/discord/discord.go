// Package discord connects a Context Drop org to trusted servers and agent bots.
package discord

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

const (
	Name     = "discord"
	prefix   = Name + ":"
	postTool = "message_discord"
	callback = "/v1/discord/oauth"
)

func init() { extensionapi.Register(Name, Build) }

func Build(_ context.Context, cfg extensionapi.BuildContext) (extensionapi.Extension, error) {
	e := &Ext{
		app:     strings.TrimSpace(cfg.Env("CONTEXT_DROP_DISCORD_CLIENT_ID")),
		secret:  strings.TrimSpace(cfg.Env("CONTEXT_DROP_DISCORD_CLIENT_SECRET")),
		token:   strings.TrimSpace(cfg.Env("CONTEXT_DROP_DISCORD_BOT_TOKEN")),
		api:     "https://discord.com/api/v10",
		gateway: "wss://gateway.discord.gg",
	}
	config := strings.TrimSpace(cfg.Env("CONTEXT_DROP_DISCORD_BOTS"))
	if e.app == "" && e.secret == "" && e.token == "" && config == "" {
		return nil, nil
	}
	if !id(e.app) || e.secret == "" || e.token == "" || !cfg.HasTokenKey {
		return nil, errors.New("Discord needs CONTEXT_DROP_DISCORD_CLIENT_ID, CONTEXT_DROP_DISCORD_CLIENT_SECRET, CONTEXT_DROP_DISCORD_BOT_TOKEN and a token sealing key")
	}
	if config != "" {
		var specs []struct{ Org, Agent, App, Token, OwnerMachine string }
		if json.Unmarshal([]byte(config), &specs) != nil || specs == nil {
			return nil, errors.New("CONTEXT_DROP_DISCORD_BOTS must be a JSON array of bot configurations")
		}
		seen := map[string]bool{e.app: true}
		for _, b := range specs {
			machine, session, ok := strings.Cut(b.Agent, "/")
			if b.Org == "" || !ok || machine == "" || session == "" || !id(b.App) || seen[b.App] || strings.TrimSpace(b.Token) == "" || e.bot(b.Org, b.Agent) != nil {
				return nil, errors.New("each Discord bot needs a unique app, token, org and full agent ID")
			}
			seen[b.App] = true
			e.bots = append(e.bots, &Ext{app: b.App, token: b.Token, org: b.Org, agent: b.Agent, ownerMachine: b.OwnerMachine})
		}
	}
	return e, nil
}

type Ext struct {
	host               extensionapi.Host
	app, secret, token string
	api, gateway       string
	ownerMachine       string
	org, agent         string // only set on a dedicated bot
	bots               []*Ext
	mu                 sync.Mutex
	verified           bool
}

// Snowflakes travel as canonical decimal strings, including in JSON.
func id(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n != 0 && s[0] != '0'
}

func (*Ext) Name() string            { return Name }
func (*Ext) Owns(target string) bool { return strings.HasPrefix(target, prefix) }
func (*Ext) Capabilities() []string  { return []string{Name} }

func (e *Ext) Register(mux *http.ServeMux, h extensionapi.Host) error {
	e.host = h
	registerManager(mux)
	mux.HandleFunc("GET /api/discord/access", h.Web(e.access))
	mux.HandleFunc("GET /api/discord/servers/{guild}/places", h.Web(e.access))
	for _, b := range e.bots {
		b.host, b.api, b.gateway = h, e.api, e.gateway
	}
	mux.HandleFunc("GET /discord/link", linkPage)
	mux.HandleFunc("GET "+callback, func(w http.ResponseWriter, r *http.Request) {
		if !h.HandOff(w, r) {
			http.Error(w, "Start the Discord connection in the console.", http.StatusBadRequest)
		}
	})
	return nil
}

func (e *Ext) Manifest() extensionapi.Manifest {
	return extensionapi.Manifest{
		Name: Name, APIVersion: extensionapi.ManifestAPIVersion, Version: "1.0.0", Title: "Discord",
		Description: "Post to approved Discord channels and receive mentions and replies.",
		Features:    append(extensionapi.FeaturesOf(e), extensionapi.FeatureSend),
		Targets:     []extensionapi.TargetSpec{{Prefix: prefix, Example: "discord:123456789012345678", Description: "Discord text channel ID, optionally followed by /MESSAGE_ID to reply"}},
		SendWording: &extensionapi.SendWording{
			Place: "Discord", Usage: "On Discord use discord:CHANNEL_ID or discord:CHANNEL_ID/MESSAGE_ID for a native reply",
			TargetHint: "Discord: discord:CHANNEL_ID or discord:CHANNEL_ID/MESSAGE_ID",
			ReplyHint:  "Direct Discord replies mentioning the bot", Format: "Discord Markdown (no pings)",
		},
		Tools: []extensionapi.ToolSpec{{
			Name: postTool, Label: "Post", Audience: []extensionapi.ToolAudience{extensionapi.AudienceHires},
			DefaultDenied: true, Sends: true, Capability: Name,
			Description: "Post as your configured Discord bot. To answer a person, copy the full discord:CHANNEL_ID/MESSAGE_ID target from their message into to. Only tool calls are visible in Discord. Send short text or an expiring upload link.",
			InputSchema: json.RawMessage(`{"type":"object","required":["to","text"],"properties":{"to":{"type":"string","description":"discord:CHANNEL_ID or discord:CHANNEL_ID/MESSAGE_ID"},"text":{"type":"string","description":"Discord Markdown, without pings"}},"additionalProperties":false}`),
		}},
		Commands:     []extensionapi.CommandSpec{{Name: "status", Short: "Show the connected Discord servers and available send targets"}},
		Capabilities: []extensionapi.CapabilitySpec{{Name: Name, Description: "Send messages to approved Discord channels"}},
		Summary:      &extensionapi.SummaryDescriptor{Title: "Discord"},
		Connect:      &extensionapi.ConnectDescriptor{Kind: "oauth", CallbackPath: callback},
		Needs:        []extensionapi.Need{extensionapi.NeedDeliver, extensionapi.NeedAddress, extensionapi.NeedState, extensionapi.NeedRouting, extensionapi.NeedAgentName},
	}
}

// State is shared by replicas. Never store tokens or message bodies here.
type state struct {
	Pending changes
	Guilds  []install
	Bots    []binding
}

type install struct {
	Guild, Name, By string
	Since           time.Time
	Revision        uint64
	Channels, Users []string
	Requests        []nomination
	Grants          []grant
	Routes          []route
}

type grant struct {
	Fixed           bool
	Agent, App      string
	Channels, Users []string
}

func (g *install) enabled() bool { return len(g.Channels) > 0 && len(g.Users) > 0 }

func (g *install) permits(app, agent, channel, person string) bool {
	for _, p := range g.Grants {
		if p.Agent == agent && p.App == app && slices.Contains(p.Channels, channel) && (person == "" || slices.Contains(p.Users, person)) {
			return true
		}
	}
	return false
}

func (s *state) keys() []string {
	var keys []string
	for _, g := range s.Guilds {
		keys = append(keys, g.Guild)
	}
	for _, b := range s.Bots {
		keys = append(keys, "app/"+b.App)
	}
	return keys
}

func (s *state) guild(id string) *install {
	for i := range s.Guilds {
		if s.Guilds[i].Guild == id {
			return &s.Guilds[i]
		}
	}
	return nil
}

func (s *state) channel(id string) *install {
	var found *install
	for i := range s.Guilds {
		if slices.Contains(s.Guilds[i].Channels, id) {
			if found != nil {
				return nil
			}
			found = &s.Guilds[i]
		}
	}
	return found
}

func (e *Ext) get(org string) (state, error) {
	var st state
	_, err := e.host.Get(Name, org, &st)
	return st, err
}

func (e *Ext) ownsGuild(org, guild string) bool {
	owner, ok, err := e.host.Owner(Name, guild)
	return err == nil && ok && owner == org
}

// HandleCommand deliberately omits the inbound user list and reply routes.
func (e *Ext) HandleCommand(_ context.Context, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	var out extensionapi.CommandResponse
	if req.Caller.Mod != "" {
		return out, extensionapi.Errorf("forbidden", "mods cannot run CLI commands")
	}
	if len(req.Command) != 1 || req.Command[0] != "status" {
		return out, extensionapi.Errorf("bad_request", "use cdrop discord status")
	}
	st, err := e.get(req.Org)
	if err != nil {
		return out, err
	}
	text := "Connect Discord in the console under Connections."
	var lines []string
	for _, g := range st.Guilds {
		if !e.ownsGuild(req.Org, g.Guild) {
			continue
		}
		lines = append(lines, "Discord server "+g.Guild)
		if !g.enabled() {
			lines = append(lines, "Messaging off. Set up Discord access in Connections.")
			continue
		}
		for _, p := range g.Grants {
			lines = append(lines, "Bot "+p.App+" → "+p.Agent)
		}
		for _, channel := range g.Channels {
			if _, err := e.sender(&st, &g, req.Caller, channel); err == nil {
				lines = append(lines, prefix+channel)
			}
		}
	}
	if len(lines) > 0 {
		text = strings.Join(lines, "\n")
	}
	return extensionapi.CommandResponse{Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: text}}, Done: true}, nil
}
