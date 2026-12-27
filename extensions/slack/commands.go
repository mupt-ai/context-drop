package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

var _ sdk.CommandHandler = (*Ext)(nil)

// continuationTTL is how long a command that waits, for an answer or for Slack, may be taken up again.
const continuationTTL = 30 * time.Minute

// continuation is what a command that waits needs when the CLI comes back to it. The CLI holds it sealed.
type continuation struct {
	Org    string `json:"org"`
	Exp    int64  `json:"exp"`
	NoOpen bool   `json:"no_open,omitempty"`
	// Setup and BotCreate are requests whose missing answers a form asks for.
	Setup     *SetupRequest `json:"setup,omitempty"`
	BotCreate *BotsRequest  `json:"bot_create,omitempty"`
	// Install is an app being approved in Slack.
	Install *waitingInstall `json:"install,omitempty"`
	// Members are the people linked when a sign-in started: user ID to when, in Unix nanoseconds.
	Members map[string]int64 `json:"members,omitempty"`
}

// waitingInstall is an install of the org's app that is done once it is newer than Since.
type waitingInstall struct {
	AppID   string    `json:"app_id"`
	AppName string    `json:"app_name"`
	Since   time.Time `json:"since"`
	// NeedsIcon says the app was made without a picture.
	NeedsIcon bool `json:"needs_icon,omitempty"`
}

// then answers a command with a last step that comes back with c.
func (e *Ext) then(c continuation, steps ...sdk.CommandStep) (sdk.CommandResponse, error) {
	if c.Exp == 0 { // a poll goes on under the deadline the command started with
		c.Exp = time.Now().Add(continuationTTL).Unix()
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	last := &steps[len(steps)-1]
	last.Continuation, err = e.host.Seal(string(raw))
	if last.Kind == sdk.StepOpenAndWait {
		last.PollSeconds, last.TimeoutSec = 2, 600
	}
	return sdk.CommandResponse{Steps: steps}, err
}

// continued is what then sealed into req, or nil for a command run anew.
func (e *Ext) continued(req sdk.CommandRequest) (*continuation, error) {
	if req.Continuation == "" {
		return nil, nil
	}
	var c continuation
	raw, err := e.host.Unseal(req.Continuation)
	if err != nil || json.Unmarshal([]byte(raw), &c) != nil || c.Org != req.Org || time.Now().Unix() > c.Exp {
		return nil, pool.Errorf("bad_request", "continuation expired or invalid; run the command again")
	}
	return &c, nil
}

func flagBool(req sdk.CommandRequest, name string) bool {
	on, _ := strconv.ParseBool(req.Flag(name))
	return on
}

func broughtFlags(req sdk.CommandRequest) BroughtApp {
	return BroughtApp{App: req.Flag("app"), ClientID: req.Flag("client-id"), ClientSecret: req.Flag("client-secret"), SigningSecret: req.Flag("signing-secret")}
}

// HandleCommand implements sdk.CommandHandler for declarative `cdrop slack ...` CLI commands.
func (e *Ext) HandleCommand(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	switch cmd := strings.Join(req.Command, " "); cmd {
	case "setup":
		return e.cmdSetup(ctx, req)
	case "install":
		return e.cmdInstall(ctx, req)
	case "status":
		return e.cmdStatus(ctx, req)
	case "access":
		return e.cmdAccess(ctx, req.Org)
	case "access open":
		return e.cmdRestrict(req.Org, false)
	case "access restricted":
		return e.cmdRestrict(req.Org, true)
	case "access allow":
		return e.eachPerson(ctx, req, func(m Member) (string, error) {
			return "linked", e.addMember(m)
		})
	case "access remove":
		return e.eachPerson(ctx, req, func(m Member) (string, error) {
			was, err := e.removeMember(m.Org, m.UserID)
			if err == nil && !was {
				err = pool.Errorf("not_found", "%s is not linked to this org", m.Name)
			}
			return "unlinked", err
		})
	case "connect":
		return e.cmdConnect(req)
	case "mode":
		return e.cmdMode(req)
	case "read":
		return e.cmdRead(ctx, req)
	case "disconnect":
		return e.cmdDisconnect(ctx, req)
	case "bots list":
		return e.cmdBotsList(req.Org)
	case "bots create":
		return e.cmdBotsCreate(ctx, req)
	case "bots install":
		return e.cmdBot(ctx, req, BotsRequest{Op: "install"}, "")
	case "bots rename":
		return e.cmdBot(ctx, req, BotsRequest{Op: "rename"}, "Renamed")
	case "bots restart":
		return e.cmdBot(ctx, req, BotsRequest{Op: "restart", Agent: req.Flag("agent")}, "Restarted")
	case "bots archive":
		return e.cmdBot(ctx, req, BotsRequest{Op: "archive"}, "Archived")
	case "bots delete":
		return e.cmdBot(ctx, req, BotsRequest{Op: "delete", DeleteApp: flagBool(req, "delete-app")}, "Deleted")
	default:
		return sdk.CommandResponse{}, pool.Errorf("not_found", "unknown slack command %q", cmd)
	}
}

// ── setup: a form, then an install approved in Slack ────────────────────────

func (e *Ext) cmdSetup(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	cont, err := e.continued(req)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	if cont != nil && cont.Install != nil {
		return e.pollInstall(req.Org, *cont)
	}
	before, err := e.statusFor(ctx, req.Org, cont == nil)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	if cont != nil && cont.Setup != nil {
		in := *cont.Setup
		in.Name = cmp.Or(strings.TrimSpace(req.FormValues["name"]), in.Name)
		in.Refresh = cmp.Or(strings.TrimSpace(req.FormValues["refresh_token"]), in.Refresh)
		in.BroughtApp = in.BroughtApp.filled(req.FormValues)
		return e.runSetup(ctx, req.Caller, before, in, cont.NoOpen)
	}

	in := SetupRequest{Refresh: req.Flag("refresh"), Name: req.Flag("name"), New: flagBool(req, "new"), BroughtApp: broughtFlags(req)}
	noOpen := flagBool(req, "no-open")
	keep := before.AppID != "" && !in.New && in.App == ""
	if keep && before.BotsReady && in.Refresh == "" && before.InstalledAppID != before.AppID {
		return e.installApp(ctx, req.Caller, before, noOpen)
	}
	fields := in.BroughtApp.missing()
	if !keep && in.App == "" && in.Name == "" {
		fields = append(fields, sdk.Field{Name: "name", Label: "App Name", Value: DefaultAppName})
	}
	if in.Refresh == "" {
		fields = append(fields, sdk.Field{Name: "refresh_token", Label: "Refresh Token", Hint: "xoxe-…", Secret: true})
	}
	if len(fields) == 0 {
		return e.runSetup(ctx, req.Caller, before, in, noOpen)
	}
	var notes []string
	if in.App != "" {
		notes = append(notes, "App credentials come from "+SettingsURL(in.App)+" (Basic Information).")
	}
	if in.Refresh == "" {
		notes = append(notes, "Generate an app configuration token at "+configTokensPage+" (under Your App Configuration Tokens) and copy its Refresh Token (xoxe-…).")
	}
	return e.then(continuation{Org: req.Org, Setup: &in, NoOpen: noOpen}, sdk.CommandStep{
		Kind:   sdk.StepForm,
		Title:  "Slack setup for " + req.Org,
		Note:   strings.Join(notes, " "),
		URL:    configTokensPage,
		Open:   !noOpen && in.Refresh == "",
		Fields: fields,
	})
}

// runSetup does a setup that has all it needs, once an owner approves it, and then installs the app.
func (e *Ext) runSetup(ctx context.Context, caller sdk.Caller, before Status, in SetupRequest, noOpen bool) (sdk.CommandResponse, error) {
	plan, perr := e.planSetup(caller.Org, in)
	if perr != nil {
		return sdk.CommandResponse{}, perr
	}
	if err := sdk.CheckApproval(ctx, e.host, caller, Name+".connect", plan.subject); err != nil {
		return sdk.CommandResponse{}, err
	}
	res, perr := e.setUp(ctx, caller.Org, caller.Machine, plan)
	if perr != nil {
		return sdk.CommandResponse{}, perr
	}
	if res.Kept {
		if before.InstalledAppID == res.AppID {
			return sdk.TextResponse(fmt.Sprintf("Slack is set up for org %s: its app %q, and a configuration token the server renews.", caller.Org, res.Name)), nil
		}
		before.AppID, before.AppName = res.AppID, res.Name
		return e.installApp(ctx, caller, before, noOpen)
	}
	verb := "Created"
	if in.App != "" {
		verb = "Connected"
	}
	return e.waitForInstall(caller.Org, noOpen, res.InstallURL,
		waitingInstall{AppID: res.AppID, AppName: res.Name, Since: before.InstalledAt, NeedsIcon: in.App == "" && !res.Icon},
		sdk.CommandStep{Kind: sdk.StepText, Text: fmt.Sprintf("%s the Slack app %q. Approve installing it in your browser:", verb, res.Name)})
}

// installApp installs the app the org has already, once an owner approves it.
func (e *Ext) installApp(ctx context.Context, caller sdk.Caller, st Status, noOpen bool) (sdk.CommandResponse, error) {
	if err := sdk.CheckApproval(ctx, e.host, caller, Name+".connect", "install"); err != nil {
		return sdk.CommandResponse{}, err
	}
	link, perr := e.installURL(caller.Org, caller.Machine)
	if perr != nil {
		return sdk.CommandResponse{}, perr
	}
	return e.waitForInstall(caller.Org, noOpen, link, waitingInstall{AppID: st.AppID, AppName: st.AppName, Since: st.InstalledAt})
}

func (e *Ext) waitForInstall(org string, noOpen bool, link string, in waitingInstall, before ...sdk.CommandStep) (sdk.CommandResponse, error) {
	return e.then(continuation{Org: org, Install: &in}, append(before, sdk.CommandStep{
		Kind:  sdk.StepOpenAndWait,
		Label: fmt.Sprintf("Approve installing the org's Slack app %q in your browser (expires in 30 minutes)", in.AppName),
		URL:   link,
		Open:  !noOpen,
	})...)
}

// pollInstall says the app is installed, or has the CLI go on waiting.
func (e *Ext) pollInstall(org string, cont continuation) (sdk.CommandResponse, error) {
	want := cont.Install
	in, _, err := e.workspace(org)
	if err != nil && !errors.Is(err, ErrNotInstalled) {
		return sdk.CommandResponse{}, err
	}
	if err != nil || in.AppID != want.AppID || !in.InstalledAt.After(want.Since) {
		return e.then(cont, sdk.CommandStep{Kind: sdk.StepOpenAndWait, Label: "Waiting for Slack install approval…"})
	}
	lines := []string{fmt.Sprintf("Connected org %s to the Slack workspace %s as %q. Anyone there can now answer agents.", org, in.TeamName, want.AppName)}
	if want.NeedsIcon {
		lines = append(lines, fmt.Sprintf("Give the app a picture with Change Icon on the console's Slack page, or at %s → Display Information → App icon", SettingsURL(want.AppID)))
	}
	return sdk.TextResponse(lines...), nil
}

// cmdInstall installs the org's app again, as to grant it scopes it was made without.
func (e *Ext) cmdInstall(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	if err := sdk.CheckApproval(ctx, e.host, req.Caller, Name+".connect", "install"); err != nil {
		return sdk.CommandResponse{}, err
	}
	link, perr := e.installURL(req.Org, req.Caller.Machine)
	if perr != nil {
		return sdk.CommandResponse{}, perr
	}
	return sdk.StepResponse(sdk.CommandStep{
		Kind:  sdk.StepLink,
		Label: fmt.Sprintf("Connect org %s to Slack (expires in 30 minutes)", req.Org),
		URL:   link,
		Open:  true,
	}), nil
}

// ── status and access ───────────────────────────────────────────────────────

func (e *Ext) cmdStatus(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	org := req.Org
	st, err := e.statusFor(ctx, org, false)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	if flagBool(req, "json") {
		raw, _ := json.MarshalIndent(st, "", "  ")
		return sdk.StepResponse(sdk.CommandStep{Kind: sdk.StepJSON, JSON: raw}), nil
	}
	switch {
	case !st.Configured:
		return sdk.TextResponse(fmt.Sprintf("Org %s has no Slack app yet. Run `cdrop slack setup`.", org)), nil
	case !st.Installed:
		return sdk.TextResponse(fmt.Sprintf("Org %s is not connected to Slack. Run `cdrop slack setup`.", org)), nil
	}
	lines := []string{fmt.Sprintf("Org %s is connected to Slack workspace %s (%s).", org, st.Team, st.TeamID)}
	if st.InstalledAppID != st.AppID {
		lines = append(lines, fmt.Sprintf("Its app %q (%s) is not installed yet; run `cdrop slack setup`.", st.AppName, st.AppID))
	} else {
		lines = append(lines, fmt.Sprintf("Its app is %q (%s); give it a picture at %s.", st.AppName, st.AppID, SettingsURL(st.AppID)))
	}
	lines = append(lines, modeLine(st.Mode, st.Classifier))
	return accessSteps(lines, st.Restricted, st.Members), nil
}

func (e *Ext) cmdAccess(ctx context.Context, org string) (sdk.CommandResponse, error) {
	st, err := e.statusFor(ctx, org, false)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	if !st.Installed {
		return sdk.TextResponse(fmt.Sprintf("Org %s is not connected to Slack; `cdrop slack status` says what is left.", org)), nil
	}
	return accessSteps(nil, st.Restricted, st.Members), nil
}

func accessSteps(prefix []string, restricted bool, linked []Member) sdk.CommandResponse {
	lines := slices.Clone(prefix)
	if restricted {
		lines = append(lines, "Only linked people can reach agents (`cdrop slack access open` opens it to the whole workspace).")
	} else {
		lines = append(lines, "Anyone in the workspace can reach agents (`cdrop slack access restricted` limits it to linked people).")
	}
	if len(linked) == 0 {
		if restricted {
			lines = append(lines, "Nobody is linked yet, so no one can answer agents. Run `cdrop slack access allow @person`.")
		}
		return sdk.TextResponse(lines...)
	}
	rows := make([][]string, 0, len(linked))
	for _, p := range linked {
		rows = append(rows, []string{p.Name, p.UserID, p.AddedBy, p.AddedAt.Format("Jan 2 2006")})
	}
	return sdk.StepResponse(
		sdk.CommandStep{Kind: sdk.StepText, Text: strings.Join(lines, "\n")},
		sdk.CommandStep{Kind: sdk.StepTable, Table: &sdk.TableData{Columns: []string{"PERSON", "SLACK ID", "ADDED BY", "ADDED"}, Rows: rows}},
	)
}

func (e *Ext) cmdRestrict(org string, on bool) (sdk.CommandResponse, error) {
	if err := e.setRestricted(org, on); err != nil {
		return sdk.CommandResponse{}, pool.Errorf("not_found", "%v", err)
	}
	if on {
		return sdk.TextResponse(fmt.Sprintf("Org %s: only linked people reach agents now.", org)), nil
	}
	return sdk.TextResponse(fmt.Sprintf("Org %s: anyone in the Slack workspace can reach agents.", org)), nil
}

// eachPerson does something to each Slack user the command names, and says what it did.
func (e *Ext) eachPerson(ctx context.Context, req sdk.CommandRequest, do func(Member) (did string, err error)) (sdk.CommandResponse, error) {
	if len(req.Args) == 0 {
		return sdk.CommandResponse{}, pool.Errorf("bad_request", "name at least one Slack user: @handle, @email, or a user ID")
	}
	cl, _, perr := e.client(req.Org)
	if perr != nil {
		return sdk.CommandResponse{}, perr
	}
	var lines []string
	for _, who := range req.Args {
		id, name, err := e.findUser(ctx, cl, req.Org, who)
		if err != nil {
			return sdk.CommandResponse{}, asPoolError(err)
		}
		did, err := do(Member{Org: req.Org, UserID: id, Name: name, AddedBy: req.Caller.Machine})
		if err != nil {
			return sdk.CommandResponse{}, err
		}
		lines = append(lines, fmt.Sprintf("%s %s (%s)", did, name, id))
	}
	return sdk.TextResponse(lines...), nil
}

// ── connect: a person signs in with Slack ───────────────────────────────────

func (e *Ext) cmdConnect(req sdk.CommandRequest) (sdk.CommandResponse, error) {
	org, machine := req.Org, req.Caller.Machine
	cont, err := e.continued(req)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	if cont != nil {
		for _, p := range e.members(org) {
			if p.AddedBy == machine && p.AddedAt.UnixNano() != cont.Members[p.UserID] {
				return sdk.TextResponse(fmt.Sprintf("Linked %s (%s) to org %s.", p.Name, p.UserID, org)), nil
			}
		}
		return e.then(*cont, sdk.CommandStep{Kind: sdk.StepOpenAndWait, Label: "Waiting for Slack sign-in…"})
	}
	if _, _, err := e.workspace(org); err != nil {
		return sdk.CommandResponse{}, pool.Errorf("not_found", "%v", err)
	}
	state, err := e.state("connect", org, machine, time.Now().Add(connectTTL))
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	linked := map[string]int64{}
	for _, p := range e.members(org) {
		linked[p.UserID] = p.AddedAt.UnixNano()
	}
	return e.then(continuation{Org: org, Members: linked}, sdk.CommandStep{
		Kind:  sdk.StepOpenAndWait,
		Label: fmt.Sprintf("Sign in with Slack to link your account to org %s", org),
		URL:   e.publicURL() + "/v1/slack/link?state=" + url.QueryEscape(state),
		Open:  !flagBool(req, "no-open"),
	})
}

// ── mode, read, disconnect ──────────────────────────────────────────────────

func (e *Ext) cmdMode(req sdk.CommandRequest) (sdk.CommandResponse, error) {
	if len(req.Args) != 1 {
		return sdk.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack mode send|auto")
	}
	mode := strings.TrimSpace(req.Args[0])
	if !ValidMode(mode) {
		return sdk.CommandResponse{}, pool.Errorf("bad_request", "mode %q is not send or auto", mode)
	}
	if err := e.setMode(req.Org, mode); err != nil {
		return sdk.CommandResponse{}, pool.Errorf("not_found", "%v", err)
	}
	return sdk.TextResponse(fmt.Sprintf("Org %s: %s", req.Org, modeLine(mode, e.Classify != nil))), nil
}

func (e *Ext) cmdRead(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	if len(req.Args) != 1 {
		return sdk.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack read TARGET")
	}
	limit, _ := strconv.Atoi(req.Flag("limit"))
	in := ReadRequest{Target: req.Args[0], Limit: cmp.Or(limit, 20), Oldest: req.Flag("oldest")}
	res, perr := e.readForCaller(ctx, req.Caller, in)
	if perr != nil {
		return sdk.CommandResponse{}, perr
	}
	if flagBool(req, "json") {
		raw, _ := json.MarshalIndent(res, "", "  ")
		return sdk.StepResponse(sdk.CommandStep{Kind: sdk.StepJSON, JSON: raw}), nil
	}
	var b strings.Builder
	for _, msg := range res.Messages {
		who := cmp.Or(msg.Name, msg.User, "bot")
		if msg.Bot {
			who += " (app)"
		}
		when := ""
		if f, err := strconv.ParseFloat(msg.TS, 64); err == nil {
			when = " · " + time.Unix(int64(f), 0).Format("Jan 2 15:04")
		}
		thread := ""
		if msg.Replies > 0 {
			thread = fmt.Sprintf(" · %d replies", msg.Replies)
		}
		fmt.Fprintf(&b, "── %s%s%s · %s\n%s\n", who, when, thread, msg.Ref, msg.Text)
	}
	return sdk.TextResponse(strings.TrimRight(b.String(), "\n")), nil
}

func (e *Ext) cmdDisconnect(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	// Forgetting the org's own app is a different change from disconnecting: an approval for one is not
	// one for the other.
	dropApp, what := flagBool(req, "app"), ""
	if dropApp {
		what = "app"
	}
	if err := sdk.CheckApproval(ctx, e.host, req.Caller, Name+".disconnect", what); err != nil {
		return sdk.CommandResponse{}, err
	}
	if err := e.uninstall(req.Org, dropApp); err != nil {
		return sdk.CommandResponse{}, err
	}
	e.host.Connection(nil, req.Org, req.Caller.Machine, "Slack", "", false)
	return sdk.TextResponse(fmt.Sprintf("Org %s is disconnected from Slack. Remove the app in Slack too to revoke its token.", req.Org)), nil
}

// ── bots ────────────────────────────────────────────────────────────────────

func (e *Ext) cmdBotsList(org string) (sdk.CommandResponse, error) {
	st, err := e.get(org)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	var steps []sdk.CommandStep
	if st.BotConfig == nil {
		steps = append(steps, sdk.CommandStep{Kind: sdk.StepText, Text: errNoBotConfig.Error()})
	}
	rows := make([][]string, 0, len(st.Bots))
	for _, b := range st.Bots {
		v := e.view(org, b, false)
		state := "installed"
		switch {
		case v.Archived:
			state = "archived"
		case !v.Installed:
			state = "not installed"
		case v.Outdated:
			state = "approve again: cdrop slack bots install " + v.Name
		}
		rows = append(rows, []string{v.Name, v.AppID, orNone(v.Agent), state})
	}
	return sdk.StepResponse(append(steps, sdk.CommandStep{
		Kind:  sdk.StepTable,
		Table: &sdk.TableData{Columns: []string{"NAME", "APP", "AGENT", "STATE"}, Rows: rows},
	})...), nil
}

func (e *Ext) cmdBotsCreate(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	cont, err := e.continued(req)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	in, noOpen := BotsRequest{Op: "create", Agent: req.Flag("agent"), BroughtApp: broughtFlags(req)}, flagBool(req, "no-open")
	switch {
	case cont != nil && cont.BotCreate != nil:
		in, noOpen = *cont.BotCreate, cont.NoOpen
		in.BroughtApp = in.BroughtApp.filled(req.FormValues)
	case len(req.Args) == 0:
		return sdk.CommandResponse{}, pool.Errorf("bad_request", "name the bot: `cdrop slack bots create NAME`")
	default:
		in.Name = req.Args[0]
	}
	if fields := in.BroughtApp.missing(); len(fields) > 0 {
		return e.then(continuation{Org: req.Org, BotCreate: &in, NoOpen: noOpen}, sdk.CommandStep{
			Kind:   sdk.StepForm,
			Title:  "App credentials for " + in.App,
			Note:   "From " + SettingsURL(in.App) + " (App Credentials)",
			Fields: fields,
		})
	}
	v, err := e.runBots(ctx, req.Caller, in)
	if err != nil {
		return sdk.CommandResponse{}, botError(err)
	}
	made := fmt.Sprintf("Made the Slack app %q (%s) for %s.", v.Name, v.AppID, orNone(v.Agent))
	if v.Managed != "" {
		made += "\nManaged install: " + v.Managed
	}
	steps := []sdk.CommandStep{{Kind: sdk.StepText, Text: made}}
	if !v.Installed && v.InstallURL != "" {
		steps = append(steps, sdk.CommandStep{
			Kind:  sdk.StepLink,
			Label: "Approve installing it in Slack (expires in 30 minutes)",
			URL:   v.InstallURL,
			Open:  !noOpen,
		})
	}
	return sdk.StepResponse(append(steps, sdk.CommandStep{
		Kind: sdk.StepText,
		Text: fmt.Sprintf("Give it a picture at %s → Display Information → App icon", v.SettingsURL),
	})...), nil
}

// cmdBot does one operation on the bot the command names first, and says it did.
func (e *Ext) cmdBot(ctx context.Context, req sdk.CommandRequest, in BotsRequest, did string) (sdk.CommandResponse, error) {
	switch {
	case in.Op == "rename" && len(req.Args) == 2:
		in.NewName = req.Args[1]
	case in.Op == "rename":
		return sdk.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack bots rename NAME NEW")
	case len(req.Args) != 1:
		return sdk.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack bots %s NAME", in.Op)
	}
	in.Name = req.Args[0]
	v, err := e.runBots(ctx, req.Caller, in)
	if err != nil {
		return sdk.CommandResponse{}, botError(err)
	}
	if in.Op == "install" {
		return sdk.StepResponse(sdk.CommandStep{
			Kind:  sdk.StepLink,
			Label: fmt.Sprintf("Install bot %q in Slack", v.Name),
			URL:   v.InstallURL,
			Open:  !flagBool(req, "no-open"),
		}), nil
	}
	return sdk.TextResponse(fmt.Sprintf("%s %s.", did, in.Name)), nil
}

func modeLine(mode string, classifier bool) string {
	switch mode {
	case ModeAuto:
		if !classifier {
			return "Messages to agents are in auto mode, but the server has no OPENAI_API_KEY, so every one is queued (`slack mode`)."
		}
		return "Questions to agents are answered right away by a copy of the agent; anything else is queued for the agent. Hires without a bot of their own hear what is their business in the channels they were given (`slack mode`)."
	}
	return "Messages to agents are queued as their next prompt (`slack mode` can answer questions right away instead)."
}

func orNone(s string) string {
	if s == "" {
		return "(no agent)"
	}
	return s
}
