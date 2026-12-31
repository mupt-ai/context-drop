package slack

import (
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// ── finding people and channels ─────────────────────────────────────────────

var (
	slackTimestamp = regexp.MustCompile(`^[0-9]{1,20}\.[0-9]{6}$`)
	userID         = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)
	channelID      = regexp.MustCompile(`^[CGD][A-Z0-9]{6,}$`)
)

// findUser resolves "@handle", "@email", or a user ID to a user ID and display name.
func (e *Ext) findUser(ctx context.Context, cl Client, org, who string) (id, name string, err error) {
	who = strings.TrimPrefix(strings.TrimSpace(who), "@")
	if who == "" {
		return "", "", agentapi.Errorf("bad_request", "name a Slack user: @handle, @email, or a user ID")
	}
	if userID.MatchString(who) {
		return who, e.userName(ctx, cl, org, who), nil
	}
	if strings.Contains(who, "@") {
		raw, err := cl.Get(ctx, "users.lookupByEmail", url.Values{"email": {who}})
		if err != nil {
			return "", "", err
		}
		var out struct{ User user }
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", "", err
		}
		return out.User.ID, out.User.display(), nil
	}
	if id, ok := e.cached(org, "handle", strings.ToLower(who)); ok {
		return id, e.userName(ctx, cl, org, id), nil
	}
	cursor := ""
	for {
		q := url.Values{"limit": {"200"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		raw, err := cl.Get(ctx, "users.list", q)
		if err != nil {
			return "", "", err
		}
		var page struct {
			Members  []user `json:"members"`
			Metadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return "", "", err
		}
		for _, u := range page.Members {
			if u.Deleted {
				continue
			}
			for _, n := range []string{u.Name, u.Profile.DisplayName, u.Profile.RealName} {
				if n != "" && strings.EqualFold(n, who) {
					e.remember(org, "handle", strings.ToLower(who), u.ID)
					e.remember(org, "user", u.ID, u.display())
					return u.ID, u.display(), nil
				}
			}
		}
		if cursor = page.Metadata.NextCursor; cursor == "" {
			return "", "", agentapi.Errorf("not_found", "no Slack user named %s", who)
		}
	}
}

type user struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
	Profile struct {
		DisplayName string `json:"display_name"`
		RealName    string `json:"real_name"`
	} `json:"profile"`
}

func (u user) display() string {
	for _, n := range []string{u.Profile.DisplayName, u.Profile.RealName, u.Name} {
		if n != "" {
			return n
		}
	}
	return u.ID
}

// userName is a user's display name, or their ID when it cannot be looked up.
func (e *Ext) userName(ctx context.Context, cl Client, org, id string) string {
	if n, ok := e.cached(org, "user", id); ok {
		return n
	}
	raw, err := cl.Get(ctx, "users.info", url.Values{"user": {id}})
	if err != nil {
		return id
	}
	var out struct{ User user }
	if json.Unmarshal(raw, &out) != nil {
		return id
	}
	e.remember(org, "user", id, out.User.display())
	return out.User.display()
}

// findChannel resolves "#name" or a channel ID to a channel ID.
func (e *Ext) findChannel(ctx context.Context, cl Client, org, name string) (string, error) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "#")
	if channelID.MatchString(name) {
		return name, nil
	}
	if id, ok := e.cached(org, "channel", name); ok {
		return id, nil
	}
	cursor := ""
	for {
		q := url.Values{"limit": {"1000"}, "exclude_archived": {"true"}, "types": {"public_channel,private_channel"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		raw, err := cl.Get(ctx, "conversations.list", q)
		if err != nil {
			return "", err
		}
		var page struct {
			Channels []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"channels"`
			Metadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return "", err
		}
		for _, ch := range page.Channels {
			e.remember(org, "channel", ch.Name, ch.ID)
			if ch.Name == name {
				return ch.ID, nil
			}
		}
		if cursor = page.Metadata.NextCursor; cursor == "" {
			return "", agentapi.Errorf("not_found", "no Slack channel #%s the app can see (invite it, or check the name)", name)
		}
	}
}

// dmWith reports whether a DM is with person, by the account they linked.
func (e *Ext) dmWith(ctx context.Context, cl Client, org, channel, person string) bool {
	if person == "" {
		return false
	}
	peer := dmPeer(ctx, cl, channel)
	return peer != "" && e.host.LinkedPerson(org, "@"+peer) == person
}

func dmPeer(ctx context.Context, cl Client, channel string) string {
	raw, err := cl.Get(ctx, "conversations.info", url.Values{"channel": {channel}})
	var out struct {
		Channel struct {
			User string `json:"user"`
		} `json:"channel"`
	}
	if err != nil || json.Unmarshal(raw, &out) != nil {
		return ""
	}
	return out.Channel.User
}

// reachOf is a conversation as an extension that limits where machines reach is told of it.
func reachOf(conv conversation, read bool) sdk.Reach {
	tool := "send_to_slack"
	if read {
		tool = "read_slack"
	}
	return sdk.Reach{Kind: Name, Tool: tool, Channel: conv.channel, User: conv.user, Read: read}
}

// conversation is a resolved Slack target.
type conversation struct {
	channel string
	thread  string // the thread's root ts, if the target is a thread
	dm      bool
	user    string // the person, for a DM opened by naming them
}

// resolve turns a send or read target into a conversation: "#channel", "@person" (their DM with the
// app), a channel ID, or "slack:CHANNEL[/TS]".
func (e *Ext) resolve(ctx context.Context, cl Client, org, target string) (conversation, error) {
	return e.resolveFor(ctx, cl, org, target, "")
}

// resolveFor is resolve for the bot app, "" for the org's app: each has a DM of its own with a person.
func (e *Ext) resolveFor(ctx context.Context, cl Client, org, target, app string) (conversation, error) {
	target = strings.TrimSpace(target)
	switch {
	case strings.HasPrefix(target, "slack:"):
		ch, ts, _ := strings.Cut(strings.TrimPrefix(target, "slack:"), "/")
		if !channelID.MatchString(ch) {
			return conversation{}, agentapi.Errorf("bad_request", "%q is not a Slack thread like slack:C0123ABCD/1700000000.000100", target)
		}
		return conversation{channel: ch, thread: ts, dm: strings.HasPrefix(ch, "D")}, nil
	case strings.HasPrefix(target, "@"):
		id, _, err := e.findUser(ctx, cl, org, target)
		if err != nil {
			return conversation{}, err
		}
		if ch, ok := e.cached(org, "dm"+app, id); ok {
			return conversation{channel: ch, dm: true, user: id}, nil
		}
		raw, err := cl.Call(ctx, "conversations.open", map[string]any{"users": id})
		if err != nil {
			return conversation{}, err
		}
		var out struct {
			Channel struct {
				ID string `json:"id"`
			} `json:"channel"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return conversation{}, err
		}
		e.remember(org, "dm"+app, id, out.Channel.ID)
		return conversation{channel: out.Channel.ID, dm: true, user: id}, nil
	default:
		ch, err := e.findChannel(ctx, cl, org, target)
		return conversation{channel: ch, dm: strings.HasPrefix(ch, "D")}, err
	}
}

// icons are the pictures agents post under, one per harness, named <kind>.png.
//
//go:embed icons/*.png
var icons embed.FS

// iconVersion changes when the icons do, since Slack caches a picture by its URL.
const iconVersion = "1"

// agentIcon is the picture an agent posts under: its harness's, so people see at a glance which kind of
// agent wrote, or its machine's photo for a harness with no picture here. It is "" for no agent.
func (e *Ext) agentIcon(ctx context.Context, org, agent string) string {
	machine, session, ok := agentapi.SplitID(agent)
	if !ok {
		return ""
	}
	if icon := e.iconURL(agentapi.KindOf(session)); icon != "" {
		return icon
	}
	return e.host.MachinePhoto(org, machine)
}

// iconURL is where Slack fetches the picture for an agent kind, or "" when there is none or Slack
// could not reach this server.
func (e *Ext) iconURL(kind string) string {
	base := e.publicURL()
	if kind == "" || !strings.HasPrefix(base, "https://") {
		return ""
	}
	if _, err := icons.Open("icons/" + kind + ".png"); err != nil {
		return ""
	}
	return base + "/v1/slack/icons/" + kind + ".png?v=" + iconVersion
}

// maxUsername is the longest name Slack shows a message under.
const maxUsername = 80

// agentUsername is the name an agent posts under through the org's app: its name and the machine it runs
// on, "fix login (laptop)", so two agents of the same name on different machines can be told apart. An
// agent with no name goes by its harness and session. A hire's address already names it, so
// it gets no machine.
func agentUsername(name, agent string) string {
	machine, session, ok := agentapi.SplitID(agent)
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		name = strings.TrimSpace(agentapi.KindOf(session) + " " + session)
	}
	if ok && !agentapi.IsAgentMachine(machine) && !strings.HasSuffix(name, "("+machine+")") {
		suffix := " (" + machine + ")"
		if r := []rune(name); len(r)+len([]rune(suffix)) > maxUsername {
			name = strings.TrimSpace(string(r[:max(0, maxUsername-len([]rune(suffix)))]))
		}
		name += suffix
	}
	if r := []rune(name); len(r) > maxUsername {
		name = string(r[:maxUsername])
	}
	return name
}

// customized says whether a post sets the name or picture it shows, which needs chat:write.customize.
func customized(args map[string]any) bool {
	_, named := args["username"]
	_, pictured := args["icon_url"]
	return named || pictured
}

// postMessage posts args. An install from before the app asked for chat:write.customize may be refused a
// name or picture of the post's own: then the post goes under the app's, rather than not at all.
func postMessage(ctx context.Context, cl Client, args map[string]any) (json.RawMessage, error) {
	raw, err := cl.Call(ctx, "chat.postMessage", args)
	var se *Error
	if errors.As(err, &se) && se.Code == "missing_scope" && customized(args) {
		delete(args, "username")
		delete(args, "icon_url")
		raw, err = cl.Call(ctx, "chat.postMessage", args)
	}
	return raw, err
}

// posted is where Slack put a message.
type posted struct {
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

// post posts args as postMessage does, first joining a public channel the app is not in yet.
func post(ctx context.Context, cl Client, args map[string]any) (at posted, err error) {
	raw, err := postMessage(ctx, cl, args)
	channel, _ := args["channel"].(string)
	var se *Error
	if errors.As(err, &se) && se.Code == "not_in_channel" && strings.HasPrefix(channel, "C") {
		if _, jerr := cl.Call(ctx, "conversations.join", map[string]any{"channel": channel}); jerr == nil {
			raw, err = postMessage(ctx, cl, args)
		}
	}
	if err != nil {
		return at, err
	}
	return at, json.Unmarshal(raw, &at)
}

func handleIcon(w http.ResponseWriter, r *http.Request) {
	b, err := icons.ReadFile("icons/" + r.PathValue("name"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(b)
}

// replyLine tells an agent how to answer a person's message at to. A message at the top of a DM is
// answered at the top, as a person would; a thread under it is there for the agent to choose.
func replyLine(to string, topOfDM bool, ev event) string {
	line := "Reply to them with: cdrop send " + to + ` "..."`
	if topOfDM {
		line += " (or cdrop send " + ref(ev.Channel, ev.TS) + ` "..." to answer in a thread under their message)`
	}
	return line
}

func ref(channel, ts string) string {
	if ts == "" {
		return "slack:" + channel
	}
	return "slack:" + channel + "/" + ts
}

// ── send and read ───────────────────────────────────────────────────────────

// AppTarget implements sdk.AppTargeter: normalizes a bare person name, channel name, or Slack ID
// into a Slack-owned send target when the caller explicitly chooses app: "slack".
func (e *Ext) AppTarget(target string, isPerson bool) string {
	target = strings.TrimSpace(target)
	if target == "" || e.Owns(target) {
		return target
	}
	if isPerson || userID.MatchString(target) {
		return "@" + strings.TrimPrefix(target, "@")
	}
	if ch, _, _ := strings.Cut(target, "/"); channelID.MatchString(ch) {
		return "slack:" + target
	}
	return "#" + strings.ToLower(strings.TrimPrefix(target, "#"))
}

// Send posts a message for people. When an agent sends, replies in the thread it starts (or
// continues), and in a DM it opens, are routed back to that agent.
func (e *Ext) Send(ctx context.Context, c sdk.Caller, target, text, from, replyTo string) (agentapi.SendResult, *agentapi.Error) {
	if b, tok, ok := e.botFor(c.Org, replyTo); ok {
		return e.sendAsBot(ctx, c.Org, c.Recipient, b, tok, target, text, replyTo)
	}
	cl, inst, perr := e.client(c.Org)
	if perr != nil {
		return agentapi.SendResult{}, perr
	}
	conv, err := e.resolve(ctx, cl, c.Org, target)
	if err != nil {
		return agentapi.SendResult{}, asPoolError(err)
	}
	if err := e.host.MayReach(c.Org, c.Machine, reachOf(conv, false)); err != nil {
		return agentapi.SendResult{}, agentapi.Errorf("forbidden", "%v", err)
	}
	said := text
	args := map[string]any{"channel": conv.channel, "text": text, "unfurl_links": false, "unfurl_media": false}
	if e.host.AsApp(c.Org, replyTo) {
		// An explicit hire send uses the app's name and picture without a footer.
	} else {
		if replyTo != "" {
			text += "\n\n_— agent `" + replyTo + "`; reply in this thread to answer_"
		} else {
			text += "\n\n_— " + from + "_"
		}
		// Each sender posts under its own name, so several agents in one DM or thread can be told apart.
		// An agent's name is the one it has as it posts, so it follows what the agent is doing, with the
		// machine it is on. Without the chat:write.customize scope the footer still names the sender.
		args["text"], args["username"] = text, from
		if replyTo != "" {
			args["username"] = agentUsername(from, replyTo)
		}
		if icon := e.agentIcon(ctx, c.Org, replyTo); icon != "" {
			args["icon_url"] = icon
		}
	}
	if conv.thread != "" {
		args["thread_ts"] = conv.thread
	}
	at, err := post(ctx, cl, args)
	if err != nil {
		return agentapi.SendResult{}, asPoolError(err)
	}
	e.clearTypingSend(ctx, c.Org, "", cl, conv.channel, conv.thread, conv.dm, replyTo)
	root := cmp.Or(conv.thread, at.TS)
	if replyTo != "" {
		if err := e.route(c.Org, at.Channel, root, replyTo); err != nil {
			e.host.Log().Warn("slack route", "err", err)
		}
		if conv.dm {
			if err := e.route(c.Org, at.Channel, "", replyTo); err != nil {
				e.host.Log().Warn("slack route", "err", err)
			}
		}
		e.rememberParent(ctx, cl, c.Org, inst.TeamID, inst.AppID, replyTo, conv, at, said)
		e.echo(ctx, c.Org, at.Channel, conv.thread, at.TS, replyTo, said, "")
	}
	return agentapi.SendResult{ID: ref(at.Channel, root), Delivered: true, Via: Name, TS: at.TS}, nil
}

type message struct {
	TS         string `json:"ts"`
	User       string `json:"user"`
	BotID      string `json:"bot_id"`
	Text       string `json:"text"`
	ThreadTS   string `json:"thread_ts"`
	ReplyCount int    `json:"reply_count"`
}

// ReadRequest pulls messages from a Slack conversation.
type ReadRequest struct {
	// Target is "#channel", "@person" (their DM with the app), a channel ID, or "slack:CHANNEL/TS" for a thread.
	Target string `json:"target"`
	Limit  int    `json:"limit,omitempty"`
	// Oldest keeps messages after this Slack timestamp.
	Oldest string `json:"oldest,omitempty"`
	before string // exclusive upper bound supplied by read_slack
}

// ReadMessage is one message read from Slack.
type ReadMessage struct {
	TS       string `json:"ts"`
	User     string `json:"user,omitempty"`
	Name     string `json:"name,omitempty"`
	Bot      bool   `json:"bot,omitempty"`
	Text     string `json:"text"`
	ThreadTS string `json:"thread_ts,omitempty"`
	Replies  int    `json:"replies,omitempty"`
	// Ref is the message's thread as a send target, "slack:CHANNEL/TS".
	Ref string `json:"ref"`
}

// ReadResult is what a Slack read returns, oldest message first.
type ReadResult struct {
	Channel  string        `json:"channel"`
	Messages []ReadMessage `json:"messages"`
}

func (e *Ext) handleRead(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	if !sdk.Allowed(w, c, Name) {
		return
	}
	var in ReadRequest
	if !sdk.Decode(w, r, &in) {
		return
	}
	out, perr := e.readForCaller(r.Context(), c, in)
	if perr != nil {
		sdk.Fail(w, perr)
		return
	}
	sdk.WriteJSON(w, http.StatusOK, out)
}

// notYourDM is why a hire may not read a DM now.
func notYourDM(c sdk.Caller) *agentapi.Error {
	if c.Several {
		return agentapi.Errorf("forbidden", "a hire reads a DM only while the messages it works on are all from the person it is with, and you have others' too: ask them for what you need")
	}
	return agentapi.Errorf("forbidden", "a hire reads a DM only on a message from the person it is with")
}

// read reads a conversation with cl, or, for a channel or hire DM owned by the caller's agent's
// own bot, with bot: the bot finds private channels it was invited to, reads its own DMs with the
// requesting org person, and reads where the org's app is not.
func (e *Ext) read(ctx context.Context, cl Client, inst Workspace, c sdk.Caller, in ReadRequest, bot *botClient) (ReadResult, error) {
	org := c.Org
	target := strings.TrimSpace(in.Target)
	isHire := agentapi.IsAgentMachine(c.Machine)
	var (
		conv   conversation
		err    error
		member bool
	)
	if isHire && strings.HasPrefix(target, "@") {
		if c.Requester == "" {
			return ReadResult{}, notYourDM(c)
		}
		dmCl, dmApp, dmBotUser := cl, "", inst.BotUserID
		if bot != nil {
			dmCl, dmApp, dmBotUser = bot.cl, bot.appID, bot.botUserID
		}
		uid, _, uerr := e.findUser(ctx, dmCl, org, target)
		if uerr != nil {
			return ReadResult{}, uerr
		}
		if e.host.LinkedPerson(org, "@"+uid) != c.Requester {
			return ReadResult{}, notYourDM(c)
		}
		conv, err = e.resolveFor(ctx, dmCl, org, "@"+uid, dmApp)
		if err != nil {
			return ReadResult{}, err
		}
		if !e.dmWith(ctx, dmCl, org, conv.channel, c.Requester) {
			return ReadResult{}, notYourDM(c)
		}
		cl, inst.BotUserID = dmCl, dmBotUser
	} else {
		conv, err = e.resolve(ctx, cl, org, target)
		// Only a channel: a non-hire caller's DM stays on the org's app.
		if bot != nil && (err != nil || !conv.dm) && !strings.HasPrefix(target, "@") {
			if bc, berr := e.resolve(ctx, bot.cl, org, target); berr == nil && !bc.dm && memberOf(ctx, bot.cl, bc.channel) {
				conv, err, cl, inst.BotUserID, member = bc, nil, bot.cl, bot.botUserID, true
			}
		}
		if err != nil {
			return ReadResult{}, err
		}
		if conv.dm && isHire {
			switch {
			case bot != nil && e.dmWith(ctx, bot.cl, org, conv.channel, c.Requester):
				cl, inst.BotUserID = bot.cl, bot.botUserID
			case (bot == nil || cl.Token != bot.cl.Token) && e.dmWith(ctx, cl, org, conv.channel, c.Requester):
			default:
				return ReadResult{}, notYourDM(c)
			}
		}
	}
	reach := reachOf(conv, true)
	reach.Member = member
	if err := e.host.MayReach(org, c.Machine, reach); err != nil {
		return ReadResult{}, agentapi.Errorf("forbidden", "%v", err)
	}
	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := url.Values{"channel": {conv.channel}, "limit": {strconv.Itoa(limit)}}
	if in.Oldest != "" {
		q.Set("oldest", in.Oldest)
	}
	if in.before != "" {
		q.Set("latest", in.before)
		q.Set("inclusive", "false")
	}
	method := "conversations.history"
	if conv.thread != "" {
		method = "conversations.replies"
		q.Set("ts", conv.thread)
	}
	raw, err := cl.Get(ctx, method, q)
	if err != nil {
		return ReadResult{}, err
	}
	var page struct {
		Messages []message `json:"messages"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return ReadResult{}, err
	}
	msgs := make([]ReadMessage, 0, len(page.Messages))
	for _, m := range page.Messages {
		root := m.ThreadTS
		if root == "" {
			root = m.TS
		}
		sm := ReadMessage{TS: m.TS, User: m.User, Text: m.Text, ThreadTS: m.ThreadTS, Replies: m.ReplyCount, Ref: ref(conv.channel, root),
			Bot: m.BotID != "" || (m.User != "" && m.User == inst.BotUserID)}
		if m.User != "" {
			sm.Name = e.userName(ctx, cl, org, m.User)
		}
		msgs = append(msgs, sm)
	}
	sort.Slice(msgs, func(i, j int) bool { return tsValue(msgs[i].TS) < tsValue(msgs[j].TS) })
	return ReadResult{Channel: conv.channel, Messages: msgs}, nil
}

func tsValue(ts string) float64 {
	f, _ := strconv.ParseFloat(ts, 64)
	return f
}

// methods are the Web API method families a mod may call. Anything that administers the workspace or
// the app's own install is left out.
var methods = []string{"chat.", "conversations.", "reactions.", "pins.", "bookmarks.", "users.info", "users.list", "users.lookupByEmail", "users.profile.get", "team.info", "files.info", "files.list"}

// MethodAllowed reports whether a mod may call a Web API method.
func MethodAllowed(m string) bool {
	if m == "chat.delete" || strings.HasPrefix(m, "conversations.kick") || m == "conversations.archive" || m == "conversations.rename" {
		return false
	}
	for _, p := range methods {
		if strings.HasSuffix(p, ".") && strings.HasPrefix(m, p) || m == p {
			return true
		}
	}
	return false
}

// handleAPI calls one Slack Web API method with the org's bot token, for mods and tools.
func (e *Ext) handleAPI(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	if !sdk.Allowed(w, c, Name) {
		return
	}
	var in struct {
		Method string         `json:"method"`
		Args   map[string]any `json:"args"`
	}
	if !sdk.Decode(w, r, &in) {
		return
	}
	if !MethodAllowed(in.Method) {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("Slack method %q is not available (allowed: %s)", in.Method, strings.Join(methods, ", ")))
		return
	}
	cl, _, perr := e.client(c.Org)
	if perr != nil {
		sdk.Fail(w, perr)
		return
	}
	if in.Args == nil {
		in.Args = map[string]any{}
	}
	raw, err := cl.Call(r.Context(), in.Method, in.Args)
	if err != nil {
		sdk.Fail(w, asPoolError(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}
