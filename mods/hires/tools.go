package hires

import (
	"strconv"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	"contextdrop.dev/context-drop/mods/hires/api"
	mail "contextdrop.dev/context-drop/mods/messages/api"
)

// WithMail enables the typed private mailbox adapter in a distribution
// that installs messages. Standalone hires can still delegate to another hire.
func WithMail(d modkit.Definition, providers ...modkit.Definition) modkit.Definition {
	d.Requires[mail.Name] = "1.0.0"
	d.Permissions = append(d.Permissions, mail.SendMethod)
	installed := map[string]bool{mail.SendMethod: true}
	for _, def := range providers {
		for name := range def.Methods {
			method := def.Name + "." + name
			if ProviderTool(method) || MachineTool(method) || FeedMethod(method) {
				d.Requires[def.Name] = "*"
				d.Permissions = append(d.Permissions, method)
				installed[method] = true
			}
		}
	}
	d.Methods["subscribe"] = modkit.Handle("Follow one exact provider event stream from now on", subscribe(installed))
	d.Methods["unsubscribe"] = modkit.Handle("Stop future event delivery", unsubscribe)
	d.Methods["subscription"] = modkit.Handle("Inspect your hire subscription", byID[api.Subscription]("subscription"))
	d.Methods["claim"] = modkit.Handle("Lease the next queued turn or verified event", claim)
	d.Methods["setTools"] = modkit.Handle("Replace explicit sender and target grants", setTools(installed))
	return d
}

func setTools(installed map[string]bool) func(modkit.Context, api.SetToolsInput) ([]api.Grant, error) {
	return func(c modkit.Context, in api.SetToolsInput) ([]api.Grant, error) {
		if c.Invoker() != c.Caller() || len(in.Tools) > 16 || in.Tools == nil {
			return nil, invalid("expected up to 16 direct grants")
		}
		seen := map[api.Grant]bool{}
		for _, g := range in.Tools {
			if !strings.HasPrefix(g.Sender, "person:") || !principal.MatchString(g.Sender) || seen[g] {
				return nil, invalid("expected distinct grants to people")
			}
			seen[g] = true
			switch {
			case g.Method == api.SendMethod && uuid.MatchString(g.Target) && g.Target != in.ID:
			case installed[g.Method] && g.Method == mail.SendMethod && principal.MatchString(g.Target):
			case installed[g.Method] && MachineTool(g.Method):
				if _, ok := machineTarget(g.Method, g.Target); !ok || g.Sender != c.Caller().ID {
					return nil, invalid("expected owner and exact machine/harness or machine/agent")
				}
			case installed[g.Method] && ProviderTool(g.Method):
				if _, ok := providerInput(g.Method, g.Target, ""); !ok {
					return nil, invalid("expected exact account and destination")
				}
			default:
				return nil, invalid("unsupported method or target")
			}
		}
		return one[[]api.Grant](c, "setTools", args{"id": in.ID, "tools": in.Tools})
	}
}
func steer(c modkit.Context, in api.SteerInput) (api.Turn, error) {
	if in.Sequence < 1 || !validText(in.Text, 2048) {
		return api.Turn{}, invalid("expected head sequence and guidance up to 2048 bytes")
	}
	return one[api.Turn](c, "steer", args{"id": in.ID, "sequence": in.Sequence, "text": in.Text})
}
func activity(c modkit.Context, in api.ActivityInput) (api.Activity, error) {
	if in.Sequence < 1 {
		return api.Activity{}, invalid("expected positive sequence")
	}
	return one[api.Activity](c, "activity", args{"id": in.ID, "sequence": in.Sequence})
}
func tool(c modkit.Context, in api.ToolInput) (api.Observation, error) {
	var empty api.Observation
	if c.Invoker() != c.Caller() || !uuid.MatchString(in.Lease) || in.Step < 0 || in.Step >= 4 {
		return empty, invalid("expected direct leased tool step")
	}
	a := args{"id": in.ID, "lease": in.Lease, "step": in.Step, "method": in.Method, "target": in.Target}
	record := func(previous, status, receipt string) (api.Observation, error) {
		a["previous"], a["status"], a["receipt"] = previous, status, receipt
		_, err := one[bool](c, "recordTool", a)
		if err != nil {
			return empty, err
		}
		return api.Observation{Status: status}, nil
	}
	if in.Poll {
		if in.Method != api.SendMethod || in.Text != "" {
			return empty, invalid("expected a delegated turn")
		}
		step, err := one[api.Step](c, "pollTool", a)
		if err != nil {
			return empty, err
		}
		seq, err := strconv.ParseInt(step.Receipt, 10, 64)
		if err != nil || seq < 1 {
			return empty, invalid("invalid receipt")
		}
		turns, err := api.History(c, api.HistoryInput{ID: in.Target, After: seq - 1})
		if err != nil {
			return empty, err
		}
		if len(turns) == 0 || turns[0].Sequence != seq || turns[0].Sender != c.Caller().ID {
			return empty, &modkit.Error{Code: "denied", Message: "delegation unavailable"}
		}
		t := turns[0]
		if t.Status == "running" || t.Status == "queued" {
			return api.Observation{Status: "waiting"}, nil
		}
		out, err := record("waiting", t.Status, step.Receipt)
		if err == nil && t.Status == "completed" {
			out.Text = t.Reply
		}
		return out, err
	}
	if in.Method == agents.HireRead || in.Method == agents.HireStop || ProviderTool(in.Method) && !strings.HasSuffix(in.Method, ".reply_to") {
		if in.Text != "" {
			return empty, invalid("read tools do not accept text")
		}
	} else if !validText(in.Text, 8192) {
		return empty, invalid("expected tool text up to 8192 bytes")
	}
	owner, err := one[string](c, "reserveTool", a)
	if err != nil {
		return empty, err
	}
	if MachineTool(in.Method) {
		out, receipt, err := machineCall(c, in, owner)
		if err != nil {
			return empty, err
		}
		if _, err = record("uncertain", out.Status, receipt); err != nil {
			return empty, err
		}
		return out, nil
	}
	switch in.Method {
	case api.SendMethod:
		t, err := api.Send(c, api.SendInput{ID: in.Target, Text: in.Text})
		if err != nil {
			return empty, err
		}
		return record("uncertain", "waiting", strconv.FormatInt(t.Sequence, 10))
	case mail.SendMethod:
		sent, err := mail.Send(c, mail.SendInput{To: in.Target, Body: in.Text})
		if err != nil {
			return empty, err
		}
		if len(sent) == 1 && sent[0].To == in.Target {
			return record("uncertain", "sent", sent[0].ID)
		}
	}
	if ProviderTool(in.Method) {
		out, err := providerCall(c, in)
		if err != nil {
			return empty, err
		}
		receipt := ""
		if out.Status == "sent" {
			receipt = out.Text
		}
		if _, err = record("uncertain", out.Status, receipt); err != nil {
			return empty, err
		}
		return out, nil
	}
	return empty, invalid("unsupported tool")
}
