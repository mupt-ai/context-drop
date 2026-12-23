package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

var _ extensionapi.CommandHandler = (*Ext)(nil)

// continuationTTL is how long a declarative command's signed continuation token stays valid.
const continuationTTL = 30 * time.Minute

type cmdContinuation struct {
	Kind        string            `json:"kind"`
	Org         string            `json:"org"`
	Machine     string            `json:"machine,omitempty"`
	Exp         int64             `json:"exp"`
	Setup       *SetupRequest     `json:"setup,omitempty"`
	BotCreate   *BotsRequest      `json:"bot_create,omitempty"`
	NoOpen      bool              `json:"no_open,omitempty"`
	AppID       string            `json:"app_id,omitempty"`
	AppName     string            `json:"app_name,omitempty"`
	SettingsURL string            `json:"settings_url,omitempty"`
	Brought     bool              `json:"brought,omitempty"`
	Icon        bool              `json:"icon,omitempty"`
	Since       int64             `json:"since,omitempty"` // unix nano
	Action      string            `json:"action,omitempty"`
	What        string            `json:"what,omitempty"`
	DropApp     bool              `json:"drop_app,omitempty"`
	Members     map[string]int64  `json:"members,omitempty"` // user_id -> added_at unix nano
	Extra       map[string]string `json:"extra,omitempty"`
}

func (e *Ext) sealContinuation(c cmdContinuation) (string, error) {
	if c.Exp == 0 {
		c.Exp = time.Now().Add(continuationTTL).Unix()
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return e.seal(string(raw))
}

func (e *Ext) openContinuation(tok, org string) (cmdContinuation, error) {
	raw, err := e.unseal(tok)
	if err != nil {
		return cmdContinuation{}, pool.Errorf("bad_request", "continuation expired or invalid; run the command again")
	}
	var c cmdContinuation
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return cmdContinuation{}, pool.Errorf("bad_request", "invalid continuation")
	}
	if c.Org != org || time.Now().Unix() > c.Exp {
		return cmdContinuation{}, pool.Errorf("bad_request", "continuation expired; run the command again")
	}
	return c, nil
}

// oldHireFlag is a hire named by --hire or --persistent, as a machine that learned the command before
// `cdrop hire app` sends it.
func oldHireFlag(flags map[string]any) string {
	return firstNonEmpty(strings.TrimSpace(flagString(flags, "hire")), strings.TrimSpace(flagString(flags, "persistent")))
}

func flagString(flags map[string]any, key string) string {
	if flags == nil {
		return ""
	}
	v, ok := flags[key]
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprintf("%v", x)
	}
}

func flagBool(flags map[string]any, key string) bool {
	if flags == nil {
		return false
	}
	v, ok := flags[key]
	if !ok || v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		b, _ := strconv.ParseBool(x)
		return b
	default:
		return false
	}
}

func flagInt(flags map[string]any, key string, def int) int {
	if flags == nil {
		return def
	}
	v, ok := flags[key]
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(x); err == nil {
			return n
		}
	}
	return def
}

func textResp(lines ...string) extensionapi.CommandResponse {
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: strings.Join(lines, "\n")}},
		Done:  true,
	}
}

// HandleCommand implements extensionapi.CommandHandler for declarative `cdrop slack ...` CLI commands.
func (e *Ext) HandleCommand(ctx context.Context, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if req.Caller.Mod != "" {
		return extensionapi.CommandResponse{}, pool.Errorf("forbidden", "mods cannot run CLI commands")
	}
	org := req.Org
	if org == "" {
		org = req.Caller.Org
	}
	if req.Caller.Org == "" {
		req.Caller.Org = org
	}
	cmd := req.Command
	if len(cmd) > 0 && cmd[0] == Name {
		cmd = cmd[1:]
	}
	if len(cmd) == 0 {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "specify a slack subcommand (setup, status, access, connect, mode, read, disconnect, bots)")
	}
	switch cmd[0] {
	case "setup":
		return e.cmdSetup(ctx, org, req)
	case "status":
		return e.cmdStatus(ctx, org, req)
	case "access":
		return e.cmdAccess(ctx, org, cmd[1:], req)
	case "connect":
		return e.cmdConnect(ctx, org, req)
	case "mode":
		return e.cmdMode(ctx, org, req)
	case "read":
		return e.cmdRead(ctx, org, req)
	case "disconnect", "uninstall":
		return e.cmdDisconnect(ctx, org, req)
	case "install":
		return e.cmdInstall(ctx, org, req)
	case "allow":
		return e.cmdMembers(ctx, org, req.Caller, "add", req.Args)
	case "disallow":
		return e.cmdMembers(ctx, org, req.Caller, "remove", req.Args)
	case "restrict":
		return e.cmdRestrict(org, true)
	case "unrestrict":
		return e.cmdRestrict(org, false)
	case "manifest":
		return e.cmdManifest(req)
	case "bots":
		return e.cmdBots(ctx, org, cmd[1:], req)
	default:
		return extensionapi.CommandResponse{}, pool.Errorf("not_found", "unknown slack command %q", strings.Join(cmd, " "))
	}
}

func (e *Ext) statusFor(ctx context.Context, org string, freshAppCheck bool) (Status, error) {
	st, err := e.get(org)
	if err != nil {
		return Status{}, err
	}
	if e.forgetGoneApp(ctx, org, freshAppCheck) != "" {
		st, _ = e.get(org)
	}
	out := Status{Configured: st.App != nil || e.onShared(org), BotsReady: st.BotConfig != nil, Members: e.members(org)}
	if st.App != nil {
		out.AppID, out.AppName = st.App.AppID, st.App.Name
	}
	if in, _, err := e.workspace(org); err == nil {
		out.Installed, out.Team, out.TeamID, out.BotUserID = true, in.TeamName, in.TeamID, in.BotUserID
		out.InstalledAt, out.InstalledAppID = in.InstalledAt, in.AppID
		out.Restricted = in.Restricted
		out.Mode = modeOf(in)
	} else if st.Policy != nil {
		out.Restricted, out.Mode = st.Policy.Restricted, modeOf(Workspace{Mode: st.Policy.Mode})
	}
	out.Classifier = e.Classify != nil
	return out, nil
}

// ── setup (form + approval + open-and-wait install) ─────────────────────────

func (e *Ext) cmdSetup(ctx context.Context, org string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if req.Continuation != "" {
		cont, err := e.openContinuation(req.Continuation, org)
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		switch cont.Kind {
		case "setup_install":
			return e.pollSetupInstall(ctx, org, cont)
		case "setup_approval":
			return e.pollSetupApproval(ctx, org, req.Caller, cont)
		case "setup_form":
			in := SetupRequest{}
			if cont.Setup != nil {
				in = *cont.Setup
			}
			if v := strings.TrimSpace(req.FormValues["name"]); v != "" {
				in.Name = v
			}
			if v := strings.TrimSpace(req.FormValues["refresh_token"]); v != "" {
				in.Refresh = v
			}
			if v := strings.TrimSpace(req.FormValues["client_id"]); v != "" {
				in.ClientID = v
			}
			if v := strings.TrimSpace(req.FormValues["client_secret"]); v != "" {
				in.ClientSecret = v
			}
			if v := strings.TrimSpace(req.FormValues["signing_secret"]); v != "" {
				in.SigningSecret = v
			}
			before, err := e.statusFor(ctx, org, false)
			if err != nil {
				return extensionapi.CommandResponse{}, err
			}
			return e.executeSetup(ctx, org, req.Caller, before, in, cont.NoOpen)
		default:
			return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "unknown setup continuation %q", cont.Kind)
		}
	}

	before, err := e.statusFor(ctx, org, true)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	in := SetupRequest{
		Refresh:       strings.TrimSpace(flagString(req.Flags, "refresh")),
		Name:          strings.TrimSpace(flagString(req.Flags, "name")),
		New:           flagBool(req.Flags, "new"),
		App:           strings.TrimSpace(flagString(req.Flags, "app")),
		ClientID:      strings.TrimSpace(flagString(req.Flags, "client-id")),
		ClientSecret:  strings.TrimSpace(flagString(req.Flags, "client-secret")),
		SigningSecret: strings.TrimSpace(flagString(req.Flags, "signing-secret")),
	}
	noOpen := flagBool(req.Flags, "no-open")

	keep := before.AppID != "" && !in.New && in.App == ""
	uninstalled := !before.Installed || before.InstalledAppID != before.AppID
	if keep && before.BotsReady && uninstalled && in.Refresh == "" {
		return e.startInstallWait(ctx, org, req.Caller, before, noOpen)
	}

	// Build form if required inputs are missing.
	var fields []extensionapi.Field
	if in.App != "" {
		if in.ClientID == "" {
			fields = append(fields, extensionapi.Field{Name: "client_id", Label: "Client ID"})
		}
		if in.ClientSecret == "" {
			fields = append(fields, extensionapi.Field{Name: "client_secret", Label: "Client Secret", Secret: true})
		}
		if in.SigningSecret == "" {
			fields = append(fields, extensionapi.Field{Name: "signing_secret", Label: "Signing Secret", Secret: true})
		}
	} else if !keep && in.Name == "" {
		fields = append(fields, extensionapi.Field{Name: "name", Label: "App Name", Value: DefaultAppName})
	}
	if in.Refresh == "" {
		fields = append(fields, extensionapi.Field{Name: "refresh_token", Label: "Refresh Token", Hint: "xoxe-…", Secret: true})
	}
	if len(fields) > 0 {
		contTok, err := e.sealContinuation(cmdContinuation{
			Kind:    "setup_form",
			Org:     org,
			Machine: req.Caller.Machine,
			Setup:   &in,
			NoOpen:  noOpen,
		})
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		note := "Generate an app configuration token at " + configTokensPage + " (under Your App Configuration Tokens) and copy its Refresh Token (xoxe-…)."
		if in.App != "" {
			note = fmt.Sprintf("App credentials come from https://api.slack.com/apps/%s/general (Basic Information). ", in.App) + note
		}
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{
				Kind:         extensionapi.StepForm,
				Title:        "Slack setup for " + org,
				Note:         note,
				URL:          configTokensPage,
				Open:         !noOpen && in.Refresh == "",
				Fields:       fields,
				Continuation: contTok,
			}},
		}, nil
	}

	return e.executeSetup(ctx, org, req.Caller, before, in, noOpen)
}

func (e *Ext) executeSetup(ctx context.Context, org string, caller extensionapi.Caller, before Status, in SetupRequest, noOpen bool) (extensionapi.CommandResponse, error) {
	plan, perr := e.planSetup(org, in)
	if perr != nil {
		return extensionapi.CommandResponse{}, perr
	}
	ch, err := e.shost.CheckApproval(ctx, caller, Name+".connect", plan.subject)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if ch != nil {
		contTok, err := e.sealContinuation(cmdContinuation{
			Kind:    "setup_approval",
			Org:     org,
			Machine: caller.Machine,
			Setup:   &in,
			NoOpen:  noOpen,
			Action:  Name + ".connect",
			What:    plan.subject,
			Since:   before.InstalledAt.UnixNano(),
		})
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{
				Kind:         extensionapi.StepOpenAndWait,
				Label:        fmt.Sprintf("Approve on the console (code %s)", ch.Code),
				URL:          ch.URL,
				Open:         !noOpen,
				Continuation: contTok,
				PollSeconds:  2,
				TimeoutSec:   600,
			}},
		}, nil
	}
	res, perr := e.setUp(ctx, org, caller.Machine, plan)
	if perr != nil {
		return extensionapi.CommandResponse{}, perr
	}
	if res.Kept {
		installed := before.Installed && before.InstalledAppID == res.AppID
		if installed {
			return textResp(fmt.Sprintf("Slack is set up for org %s: its app %q, and a configuration token the server renews.", org, res.Name)), nil
		}
		before.AppID, before.AppName = res.AppID, res.Name
		return e.startInstallWait(ctx, org, caller, before, noOpen)
	}
	verb := "Created"
	if in.App != "" {
		verb = "Connected"
	}
	contTok, err := e.sealContinuation(cmdContinuation{
		Kind:        "setup_install",
		Org:         org,
		Machine:     caller.Machine,
		AppID:       res.AppID,
		AppName:     res.Name,
		SettingsURL: res.SettingsURL,
		Brought:     in.App != "",
		Icon:        res.Icon,
		Since:       before.InstalledAt.UnixNano(),
		NoOpen:      noOpen,
	})
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{
			{Kind: extensionapi.StepText, Text: fmt.Sprintf("%s the Slack app %q. Approve installing it in your browser:", verb, res.Name)},
			{
				Kind:         extensionapi.StepOpenAndWait,
				Label:        "Approve installing " + res.Name + " in Slack",
				URL:          res.InstallURL,
				Open:         !noOpen,
				Continuation: contTok,
				PollSeconds:  2,
				TimeoutSec:   600,
			},
		},
	}, nil
}

func (e *Ext) startInstallWait(ctx context.Context, org string, caller extensionapi.Caller, before Status, noOpen bool) (extensionapi.CommandResponse, error) {
	ch, err := e.shost.CheckApproval(ctx, caller, Name+".connect", "install")
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if ch != nil {
		contTok, err := e.sealContinuation(cmdContinuation{
			Kind:    "setup_approval",
			Org:     org,
			Machine: caller.Machine,
			NoOpen:  noOpen,
			Action:  Name + ".connect",
			What:    "install",
			AppID:   before.AppID,
			AppName: before.AppName,
			Since:   before.InstalledAt.UnixNano(),
		})
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{
				Kind:         extensionapi.StepOpenAndWait,
				Label:        fmt.Sprintf("Approve on the console (code %s)", ch.Code),
				URL:          ch.URL,
				Open:         !noOpen,
				Continuation: contTok,
				PollSeconds:  2,
				TimeoutSec:   600,
			}},
		}, nil
	}
	link, perr := e.installURL(org, caller.Machine)
	if perr != nil {
		return extensionapi.CommandResponse{}, perr
	}
	contTok, err := e.sealContinuation(cmdContinuation{
		Kind:        "setup_install",
		Org:         org,
		Machine:     caller.Machine,
		AppID:       before.AppID,
		AppName:     before.AppName,
		SettingsURL: SettingsURL(before.AppID),
		Since:       before.InstalledAt.UnixNano(),
		NoOpen:      noOpen,
	})
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{{
			Kind:         extensionapi.StepOpenAndWait,
			Label:        fmt.Sprintf("Approve installing the org's Slack app %q in your browser (expires in 30 minutes)", before.AppName),
			URL:          link,
			Open:         !noOpen,
			Continuation: contTok,
			PollSeconds:  2,
			TimeoutSec:   600,
		}},
	}, nil
}

func (e *Ext) pollSetupApproval(ctx context.Context, org string, caller extensionapi.Caller, cont cmdContinuation) (extensionapi.CommandResponse, error) {
	ch, err := e.shost.CheckApproval(ctx, caller, cont.Action, cont.What)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if ch != nil {
		contTok, err := e.sealContinuation(cont)
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{
				Kind:         extensionapi.StepOpenAndWait,
				Label:        fmt.Sprintf("Waiting for owner approval (code %s)", ch.Code),
				URL:          ch.URL,
				Continuation: contTok,
				PollSeconds:  2,
				TimeoutSec:   600,
			}},
		}, nil
	}
	before, err := e.statusFor(ctx, org, false)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if cont.Setup == nil {
		return e.startInstallWait(ctx, org, caller, before, cont.NoOpen)
	}
	return e.executeSetup(ctx, org, caller, before, *cont.Setup, cont.NoOpen)
}

func (e *Ext) pollSetupInstall(ctx context.Context, org string, cont cmdContinuation) (extensionapi.CommandResponse, error) {
	st, err := e.statusFor(ctx, org, false)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	since := time.Unix(0, cont.Since)
	if st.Installed && st.InstalledAppID == cont.AppID && st.InstalledAt.After(since) {
		lines := []string{
			fmt.Sprintf("Connected org %s to the Slack workspace %s as %q. Anyone there can now answer agents.", org, st.Team, cont.AppName),
		}
		if !cont.Brought && !cont.Icon && cont.SettingsURL != "" {
			lines = append(lines, fmt.Sprintf("Give the app a picture with Change Icon on the console's Slack page, or at %s → Display Information → App icon", cont.SettingsURL))
		}
		return textResp(lines...), nil
	}
	contTok, err := e.sealContinuation(cont)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{{
			Kind:         extensionapi.StepOpenAndWait,
			Label:        "Waiting for Slack install approval…",
			Continuation: contTok,
			PollSeconds:  2,
			TimeoutSec:   600,
		}},
	}, nil
}

// ── status ──────────────────────────────────────────────────────────────────

func (e *Ext) cmdStatus(ctx context.Context, org string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	st, err := e.statusFor(ctx, org, false)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if flagBool(req.Flags, "json") {
		raw, _ := json.MarshalIndent(st, "", "  ")
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepJSON, JSON: raw}},
			Done:  true,
		}, nil
	}
	switch {
	case !st.Configured:
		return textResp(fmt.Sprintf("Org %s has no Slack app yet. Run `cdrop slack setup`.", org)), nil
	case !st.Installed:
		how := "cdrop slack setup"
		if st.AppID == "" {
			how = "cdrop slack install"
		}
		return textResp(fmt.Sprintf("Org %s is not connected to Slack. Run `%s`.", org, how)), nil
	}
	lines := []string{fmt.Sprintf("Org %s is connected to Slack workspace %s (%s).", org, st.Team, st.TeamID)}
	if st.AppID != "" && st.InstalledAppID != st.AppID {
		lines = append(lines, fmt.Sprintf("Its app %q (%s) is not installed yet; run `cdrop slack setup`.", st.AppName, st.AppID))
	} else if st.AppID != "" {
		lines = append(lines, fmt.Sprintf("Its app is %q (%s); give it a picture at https://api.slack.com/apps/%s/general.", st.AppName, st.AppID, st.AppID))
	}
	lines = append(lines, modeLine(st.Mode, st.Classifier))
	return accessSteps(lines, st.Restricted, st.Members), nil
}

// ── access & members ────────────────────────────────────────────────────────

func (e *Ext) cmdAccess(ctx context.Context, org string, sub []string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if len(sub) == 0 {
		st, err := e.statusFor(ctx, org, false)
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		if !st.Installed {
			return textResp(fmt.Sprintf("Org %s is not connected to Slack; `cdrop slack status` says what is left.", org)), nil
		}
		return accessSteps(nil, st.Restricted, st.Members), nil
	}
	switch sub[0] {
	case "open":
		return e.cmdRestrict(org, false)
	case "restricted":
		return e.cmdRestrict(org, true)
	case "allow":
		return e.cmdMembers(ctx, org, req.Caller, "add", req.Args)
	case "remove":
		return e.cmdMembers(ctx, org, req.Caller, "remove", req.Args)
	default:
		return extensionapi.CommandResponse{}, pool.Errorf("not_found", "unknown slack access subcommand %q", sub[0])
	}
}

func accessSteps(prefix []string, restricted bool, linked []Member) extensionapi.CommandResponse {
	lines := append([]string(nil), prefix...)
	if restricted {
		lines = append(lines, "Only linked people can reach agents (`cdrop slack access open` opens it to the whole workspace).")
	} else {
		lines = append(lines, "Anyone in the workspace can reach agents (`cdrop slack access restricted` limits it to linked people).")
	}
	if len(linked) == 0 {
		if restricted {
			lines = append(lines, "Nobody is linked yet, so no one can answer agents. Run `cdrop slack access allow @person`.")
		}
		return textResp(lines...)
	}
	rows := make([][]string, 0, len(linked))
	for _, p := range linked {
		rows = append(rows, []string{p.Name, p.UserID, p.AddedBy, p.AddedAt.Format("Jan 2 2006")})
	}
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{
			{Kind: extensionapi.StepText, Text: strings.Join(lines, "\n")},
			{Kind: extensionapi.StepTable, Table: &extensionapi.TableData{
				Columns: []string{"PERSON", "SLACK ID", "ADDED BY", "ADDED"},
				Rows:    rows,
			}},
		},
		Done: true,
	}
}

func (e *Ext) cmdRestrict(org string, on bool) (extensionapi.CommandResponse, error) {
	if err := e.setRestricted(org, on); err != nil {
		return extensionapi.CommandResponse{}, pool.Errorf("not_found", "%v", err)
	}
	if on {
		return textResp(fmt.Sprintf("Org %s: only linked people reach agents now.", org)), nil
	}
	return textResp(fmt.Sprintf("Org %s: anyone in the Slack workspace can reach agents.", org)), nil
}

func (e *Ext) cmdMembers(ctx context.Context, org string, caller extensionapi.Caller, op string, args []string) (extensionapi.CommandResponse, error) {
	if len(args) == 0 {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "name at least one Slack user: @handle, @email, or a user ID")
	}
	cl, _, perr := e.client(org)
	if perr != nil {
		return extensionapi.CommandResponse{}, perr
	}
	var lines []string
	for _, who := range args {
		id, name, err := e.findUser(ctx, cl, org, who)
		if err != nil {
			return extensionapi.CommandResponse{}, asPoolError(err)
		}
		switch op {
		case "add":
			m := Member{Org: org, UserID: id, Name: name, AddedBy: caller.Machine}
			if err := e.addMember(m); err != nil {
				return extensionapi.CommandResponse{}, err
			}
			lines = append(lines, fmt.Sprintf("linked %s (%s)", name, id))
		case "remove":
			ok, err := e.removeMember(org, id)
			if err != nil {
				return extensionapi.CommandResponse{}, err
			}
			if !ok {
				return extensionapi.CommandResponse{}, pool.Errorf("not_found", "%s is not linked to this org", name)
			}
			lines = append(lines, fmt.Sprintf("unlinked %s (%s)", name, id))
		}
	}
	return textResp(lines...), nil
}

// ── connect (open-and-wait user sign-in) ────────────────────────────────────

func (e *Ext) cmdConnect(_ context.Context, org string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if req.Continuation != "" {
		cont, err := e.openContinuation(req.Continuation, org)
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		for _, p := range e.members(org) {
			prev := cont.Members[p.UserID]
			if p.AddedBy == cont.Machine && (prev == 0 || p.AddedAt.UnixNano() != prev) {
				return textResp(fmt.Sprintf("Linked %s (%s) to org %s.", p.Name, p.UserID, org)), nil
			}
		}
		contTok, err := e.sealContinuation(cont)
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{
				Kind:         extensionapi.StepOpenAndWait,
				Label:        "Waiting for Slack sign-in…",
				Continuation: contTok,
				PollSeconds:  2,
				TimeoutSec:   600,
			}},
		}, nil
	}
	if _, _, err := e.workspace(org); err != nil {
		return extensionapi.CommandResponse{}, pool.Errorf("not_found", "%v", err)
	}
	state, err := e.state("connect", org, req.Caller.Machine, time.Now().Add(connectTTL))
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	before := map[string]int64{}
	for _, p := range e.members(org) {
		before[p.UserID] = p.AddedAt.UnixNano()
	}
	contTok, err := e.sealContinuation(cmdContinuation{
		Kind:    "connect_wait",
		Org:     org,
		Machine: req.Caller.Machine,
		Members: before,
	})
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	link := e.publicURL() + "/v1/slack/link?state=" + url.QueryEscape(state)
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{{
			Kind:         extensionapi.StepOpenAndWait,
			Label:        fmt.Sprintf("Sign in with Slack to link your account to org %s", org),
			URL:          link,
			Open:         !flagBool(req.Flags, "no-open"),
			Continuation: contTok,
			PollSeconds:  2,
			TimeoutSec:   600,
		}},
	}, nil
}

// ── mode, read, disconnect, install, manifest ───────────────────────────────

func (e *Ext) cmdMode(_ context.Context, org string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if len(req.Args) != 1 {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack mode send|auto")
	}
	mode := strings.TrimSpace(req.Args[0])
	if !ValidMode(mode) {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "mode %q is not send or auto", mode)
	}
	if err := e.setMode(org, mode); err != nil {
		return extensionapi.CommandResponse{}, pool.Errorf("not_found", "%v", err)
	}
	return textResp(fmt.Sprintf("Org %s: %s", org, modeLine(mode, e.Classify != nil))), nil
}

func (e *Ext) cmdRead(ctx context.Context, org string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if len(req.Args) != 1 {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack read TARGET")
	}
	in := ReadRequest{
		Target: req.Args[0],
		Limit:  flagInt(req.Flags, "limit", 20),
		Oldest: flagString(req.Flags, "oldest"),
	}
	res, perr := e.readForCaller(ctx, req.Caller, in)
	if perr != nil {
		return extensionapi.CommandResponse{}, perr
	}
	if flagBool(req.Flags, "json") {
		raw, _ := json.MarshalIndent(res, "", "  ")
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepJSON, JSON: raw}},
			Done:  true,
		}, nil
	}
	var b strings.Builder
	for _, msg := range res.Messages {
		who := msg.Name
		if who == "" {
			who = msg.User
		}
		if who == "" {
			who = "bot"
		}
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
	return textResp(strings.TrimRight(b.String(), "\n")), nil
}

func (e *Ext) cmdDisconnect(ctx context.Context, org string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	dropApp := flagBool(req.Flags, "app")
	if req.Continuation != "" {
		cont, err := e.openContinuation(req.Continuation, org)
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		dropApp = cont.DropApp
	}
	binding := ""
	if dropApp {
		binding = "app"
	}
	ch, err := e.shost.CheckApproval(ctx, req.Caller, Name+".disconnect", binding)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if ch != nil {
		contTok, err := e.sealContinuation(cmdContinuation{
			Kind:    "disconnect_approval",
			Org:     org,
			Machine: req.Caller.Machine,
			DropApp: dropApp,
		})
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{
				Kind:         extensionapi.StepOpenAndWait,
				Label:        fmt.Sprintf("Approve on the console (code %s)", ch.Code),
				URL:          ch.URL,
				Open:         true,
				Continuation: contTok,
				PollSeconds:  2,
				TimeoutSec:   600,
			}},
		}, nil
	}
	if err := e.uninstall(org, dropApp); err != nil {
		return extensionapi.CommandResponse{}, err
	}
	e.shost.Connection(ctx, nil, org, req.Caller.Machine, "Slack", "", false)
	return textResp(fmt.Sprintf("Org %s is disconnected from Slack. Remove the app in Slack too to revoke its token.", org)), nil
}

func (e *Ext) cmdInstall(ctx context.Context, org string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	link, perr := e.installURL(org, req.Caller.Machine)
	if perr != nil {
		return extensionapi.CommandResponse{}, perr
	}
	ch, err := e.shost.CheckApproval(ctx, req.Caller, Name+".connect", "install")
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if ch != nil {
		contTok, err := e.sealContinuation(cmdContinuation{
			Kind:    "install_approval",
			Org:     org,
			Machine: req.Caller.Machine,
		})
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{
				Kind:         extensionapi.StepOpenAndWait,
				Label:        fmt.Sprintf("Approve on the console (code %s)", ch.Code),
				URL:          ch.URL,
				Open:         true,
				Continuation: contTok,
				PollSeconds:  2,
				TimeoutSec:   600,
			}},
		}, nil
	}
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{{
			Kind:  extensionapi.StepLink,
			Label: fmt.Sprintf("Connect org %s to Slack (expires in 30 minutes)", org),
			URL:   link,
			Open:  true,
		}},
		Done: true,
	}, nil
}

func (e *Ext) cmdManifest(req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	server := strings.TrimRight(flagString(req.Flags, "server"), "/")
	if server == "" {
		server = e.publicURL()
	}
	name := flagString(req.Flags, "name")
	if name == "" {
		name = DefaultAppName
	}
	raw, err := json.MarshalIndent(Manifest(name, server, server+"/v1/slack/events"), "", "  ")
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepJSON, JSON: raw}},
		Done:  true,
	}, nil
}

// ── bots ────────────────────────────────────────────────────────────────────

func (e *Ext) cmdBots(ctx context.Context, org string, sub []string, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if len(sub) == 0 {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "specify a bots subcommand (create, list, install, rename, restart, archive, delete)")
	}
	switch sub[0] {
	case "list":
		st, err := e.get(org)
		if err != nil {
			return extensionapi.CommandResponse{}, err
		}
		var steps []extensionapi.CommandStep
		if st.BotConfig == nil {
			steps = append(steps, extensionapi.CommandStep{
				Kind: extensionapi.StepText,
				Text: "Agents get their own Slack bots only with the org's own Slack app: run `cdrop slack setup`, which makes it and shows where to get the token Slack asks for.",
			})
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
		steps = append(steps, extensionapi.CommandStep{
			Kind: extensionapi.StepTable,
			Table: &extensionapi.TableData{
				Columns: []string{"NAME", "APP", "AGENT", "STATE"},
				Rows:    rows,
			},
		})
		return extensionapi.CommandResponse{Steps: steps, Done: true}, nil

	case "create":
		var in BotsRequest
		noOpen := flagBool(req.Flags, "no-open")
		if req.Continuation != "" {
			cont, err := e.openContinuation(req.Continuation, org)
			if err != nil {
				return extensionapi.CommandResponse{}, err
			}
			if cont.BotCreate != nil {
				in = *cont.BotCreate
			}
			noOpen = cont.NoOpen
			if v := strings.TrimSpace(req.FormValues["client_id"]); v != "" {
				in.ClientID = v
			}
			if v := strings.TrimSpace(req.FormValues["client_secret"]); v != "" {
				in.ClientSecret = v
			}
			if v := strings.TrimSpace(req.FormValues["signing_secret"]); v != "" {
				in.SigningSecret = v
			}
		} else {
			if old := oldHireFlag(req.Flags); old != "" {
				return extensionapi.CommandResponse{}, errOldHire(old)
			}
			name := ""
			if len(req.Args) >= 1 {
				name = req.Args[0]
			}
			if name == "" {
				return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "name the bot: `cdrop slack bots create NAME`")
			}
			in = BotsRequest{
				Op:            "create",
				Name:          name,
				Agent:         flagString(req.Flags, "agent"),
				App:           strings.TrimSpace(flagString(req.Flags, "app")),
				ClientID:      strings.TrimSpace(flagString(req.Flags, "client-id")),
				ClientSecret:  strings.TrimSpace(flagString(req.Flags, "client-secret")),
				SigningSecret: strings.TrimSpace(flagString(req.Flags, "signing-secret")),
			}
		}
		if in.App != "" && (in.ClientID == "" || in.ClientSecret == "" || in.SigningSecret == "") {
			var fields []extensionapi.Field
			if in.ClientID == "" {
				fields = append(fields, extensionapi.Field{Name: "client_id", Label: "Client ID"})
			}
			if in.ClientSecret == "" {
				fields = append(fields, extensionapi.Field{Name: "client_secret", Label: "Client Secret", Secret: true})
			}
			if in.SigningSecret == "" {
				fields = append(fields, extensionapi.Field{Name: "signing_secret", Label: "Signing Secret", Secret: true})
			}
			contTok, err := e.sealContinuation(cmdContinuation{
				Kind:      "bots_create_form",
				Org:       org,
				Machine:   req.Caller.Machine,
				BotCreate: &in,
				NoOpen:    noOpen,
			})
			if err != nil {
				return extensionapi.CommandResponse{}, err
			}
			return extensionapi.CommandResponse{
				Steps: []extensionapi.CommandStep{{
					Kind:         extensionapi.StepForm,
					Title:        "App credentials for " + in.App,
					Note:         fmt.Sprintf("From https://api.slack.com/apps/%s/general (App Credentials)", in.App),
					Fields:       fields,
					Continuation: contTok,
				}},
			}, nil
		}
		var v BotView
		err := e.renewing(ctx, org, func() (err error) {
			v, err = e.createBot(ctx, req.Caller, in)
			return err
		})
		if err != nil {
			return extensionapi.CommandResponse{}, mapBotErr(err)
		}
		lines := []string{fmt.Sprintf("Made the Slack app %q (%s) for %s.", v.Name, v.AppID, orNone(v.Agent))}
		if v.Managed != "" {
			lines = append(lines, "Managed install: "+v.Managed)
		}
		steps := []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: strings.Join(lines, "\n")}}
		if !v.Installed && v.InstallURL != "" {
			steps = append(steps, extensionapi.CommandStep{
				Kind:  extensionapi.StepLink,
				Label: "Approve installing it in Slack (expires in 30 minutes)",
				URL:   v.InstallURL,
				Open:  !noOpen,
			})
		}
		steps = append(steps, extensionapi.CommandStep{
			Kind: extensionapi.StepText,
			Text: fmt.Sprintf("Give it a picture at %s → Display Information → App icon", v.SettingsURL),
		})
		return extensionapi.CommandResponse{Steps: steps, Done: true}, nil

	case "install":
		if len(req.Args) != 1 {
			return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack bots install NAME")
		}
		v, err := e.botView(org, req.Args[0])
		if err != nil {
			return extensionapi.CommandResponse{}, mapBotErr(err)
		}
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{
				Kind:  extensionapi.StepLink,
				Label: fmt.Sprintf("Install bot %q in Slack", v.Name),
				URL:   v.InstallURL,
				Open:  !flagBool(req.Flags, "no-open"),
			}},
			Done: true,
		}, nil

	case "rename":
		if len(req.Args) != 2 {
			return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack bots rename NAME NEW")
		}
		if err := e.renewing(ctx, org, func() error { return e.renameBot(ctx, org, req.Args[0], req.Args[1]) }); err != nil {
			return extensionapi.CommandResponse{}, mapBotErr(err)
		}
		return textResp(fmt.Sprintf("Renamed %s.", req.Args[0])), nil

	case "restart":
		if len(req.Args) != 1 {
			return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack bots restart NAME")
		}
		if old := oldHireFlag(req.Flags); old != "" {
			return extensionapi.CommandResponse{}, errOldHire(old)
		}
		if err := e.restartBot(ctx, req.Caller, BotsRequest{
			Name:  req.Args[0],
			Agent: flagString(req.Flags, "agent"),
		}); err != nil {
			return extensionapi.CommandResponse{}, mapBotErr(err)
		}
		return textResp(fmt.Sprintf("Restarted %s.", req.Args[0])), nil

	case "archive":
		if len(req.Args) != 1 {
			return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack bots archive NAME")
		}
		if err := e.withBot(org, req.Args[0], func(b *Bot) error { b.Archived = true; return nil }); err != nil {
			return extensionapi.CommandResponse{}, mapBotErr(err)
		}
		return textResp(fmt.Sprintf("Archived %s.", req.Args[0])), nil

	case "delete":
		if len(req.Args) != 1 {
			return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "usage: cdrop slack bots delete NAME")
		}
		dropApp := flagBool(req.Flags, "delete-app")
		if err := e.renewing(ctx, org, func() error { return e.deleteBot(ctx, org, req.Args[0], dropApp) }); err != nil {
			return extensionapi.CommandResponse{}, mapBotErr(err)
		}
		return textResp(fmt.Sprintf("Deleted %s.", req.Args[0])), nil

	default:
		return extensionapi.CommandResponse{}, pool.Errorf("not_found", "unknown slack bots subcommand %q", sub[0])
	}
}

func mapBotErr(err error) error {
	var pe *pool.Error
	if errors.As(err, &pe) {
		return pe
	}
	var se *Error
	if errors.As(err, &se) {
		return pool.Errorf("slack", "%v", err)
	}
	return pool.Errorf("bad_request", "%v", err)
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
