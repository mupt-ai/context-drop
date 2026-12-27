package slack

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"contextdrop.dev/context-drop/extensions/sdk"
)

// Summary says how the org is connected to Slack, and what is left to do, for the dashboard.
func (e *Ext) Summary(ctx context.Context, org string) sdk.Summary {
	out := sdk.Summary{Title: "Slack", Icon: "slack", Docs: "slack", Order: 1, FrontPicker: true}
	st, err := e.get(org)
	if err != nil {
		out.Detail = "Could not read the org's Slack state."
		return out
	}
	e.refreshAppSummary(org, st)
	in, _, werr := e.workspaceIn(st)
	if st.App != nil && st.App.AppID != "" {
		out.Link, out.LinkText, out.IconApp = SettingsURL(st.App.AppID), "Edit App", st.App.AppID
	}
	app := "" // the app the workspace has, as the dashboard names it
	// An owner installs the org's app from the dashboard, as `slack install` does.
	out.Connect = e.canInstall(org)
	if out.Connect && (werr == nil || st.App != nil) {
		out.ConnectLabel = "Install App"
	}
	switch {
	case werr != nil && !errors.Is(werr, ErrNotInstalled):
		// Installed, but the token can't be read: agents can't reach Slack, and installing again won't
		// help until the server has its key back.
		out.Detail = in.TeamName + " · the server can't read its Slack token (was CONTEXT_DROP_TOKEN_KEY changed?)"
		out.Connect = false
		return out
	case werr == nil && st.App == nil:
		out.Connected = true
		out.Detail = in.TeamName
		out.Setup = "cdrop slack setup"
		out.SetupNote = "Give the org its own Slack app: until then, replies on Slack don't reach agents."
		setupForm(&out)
	case werr == nil && st.App != nil && in.AppID != st.App.AppID:
		out.Connected = true
		out.Detail = fmt.Sprintf("%s · “%s” not installed yet", in.TeamName, st.App.Name)
		out.Setup = "cdrop slack setup"
		out.SetupNote = notInstalled(st.App.Name, in.TeamName)
	case werr == nil:
		out.Connected = true
		out.Detail = fmt.Sprintf("%s · “%s”", in.TeamName, st.App.Name)
		app = st.App.Name
	case st.App != nil:
		out.Detail = fmt.Sprintf("“%s” not installed yet", st.App.Name)
		out.Setup = "cdrop slack setup"
		out.SetupNote = notInstalled(st.App.Name, "")
	default:
		out.Setup = "cdrop slack setup"
		setupForm(&out)
	}
	if out.Connected {
		reach := "Anyone in the Workspace"
		if in.Restricted {
			out.Detail += " · linked people only"
			reach = "Linked People Only"
		} else {
			out.Detail += " · open to the workspace"
		}
		out.Facts = []sdk.Fact{{Label: "Workspace", Value: in.TeamName}}
		if app != "" {
			out.Facts = append(out.Facts, sdk.Fact{Label: "App", Value: app})
		}
		out.Facts = append(out.Facts, sdk.Fact{Label: "Who Reaches Agents", Value: reach})
		mode := modeLabel[modeOf(in)]
		if modeOf(in) == ModeAuto && e.Classify == nil {
			mode = "Queued (Auto Needs OPENAI_API_KEY)"
		}
		out.Facts = append(out.Facts, sdk.Fact{Label: "Messages to Agents", Value: mode})
		// This is the org's app: hires with installed bots of their own hear where their bots were
		// invited, whatever the mode. Other agents' bots overhear nothing.
		heard := "Heard by Hires When Relevant"
		hearingBot := func(b Bot) bool {
			return b.TokenSealed != "" && !b.Archived && b.Agent != "" && e.host.AsApp(org, b.Agent)
		}
		if on, _, off := e.overhearing(in, true, false); !on && e.Relevant != nil && slices.ContainsFunc(st.Bots, hearingBot) {
			heard = "Heard Where Agents' Bots Are Invited; Not Through the Org's App (" + off + ")"
		} else if !on {
			heard = "Not Heard (" + off + ")"
		}
		out.Facts = append(out.Facts, sdk.Fact{Label: "Channel Messages Nobody Tagged", Value: heard})
		out.Since, out.By = in.InstalledAt, in.InstalledBy
	}
	return out
}

// setupForm puts on a summary the form an owner fills in to give the org its own app from the dashboard:
// what `slack setup` asks at a terminal.
func setupForm(out *sdk.Summary) {
	connect := ExtensionManifest().Connect
	out.Form, out.FormNote, out.FormLink = connect.Form, connect.FormNote, connect.FormLink
}

// notInstalled says the org's own app is made but not in the workspace, or in none yet.
func notInstalled(app, team string) string {
	if team == "" {
		return fmt.Sprintf("“%s” isn't installed in a workspace yet.", app)
	}
	return fmt.Sprintf("“%s” isn't installed in %s yet.", app, team)
}

var modeLabel = map[string]string{ModeSend: "Queued", ModeAuto: "Questions Answered, Tasks Queued"}
