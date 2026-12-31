package cli

import (
	"context"
	"net/http"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// The org's console shows what its agents say to each other. A message between two agents on one
// machine is delivered here and never passes through the server, so once it is sent the CLI tells the
// org about it. Only when both agents are ones this machine shares: the org can already read a shared
// agent's transcript, where the message is, and never hears of the others.

// reportTimeout bounds telling the org, so a slow server never holds up a send that already happened.
const reportTimeout = 3 * time.Second

// sentTo is one agent a message went to on this machine: how it was delivered, or why it was not.
type sentTo struct {
	session agents.Session
	via     string
	at      time.Time // when it was handed over, so the org can tell when the agent takes it in
	err     error
}

// reportSent tells the org that agent from sent text (or asked it, with the answer) to others on this
// machine. It does nothing on a machine that is in no org, or for agents the machine does not share,
// and a failure to report is dropped: the message itself was delivered.
func reportSent(ctx context.Context, from agents.Session, kind, text, answer string, to []sentTo) {
	if len(to) == 0 {
		return
	}
	n, err := readNetwork()
	if err != nil || n.by(from) == "" {
		return
	}
	report := agentapi.SentReport{Agent: from.ID, Kind: kind, Text: text, Answer: answer}
	for _, t := range to {
		if n.by(t.session) == "" || t.session.ID == from.ID {
			continue
		}
		res := agentapi.SendResult{ID: t.session.ID, Delivered: t.err == nil, Via: t.via}
		if t.err != nil {
			res.Error = agentapi.AsError(t.err)
		} else if !t.at.IsZero() {
			res.At = t.at.UnixMilli()
		}
		report.To = append(report.To, res)
	}
	if len(report.To) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	_ = agentapi.Client{Membership: n.member, HTTP: &http.Client{Timeout: reportTimeout}}.ReportSent(ctx, report)
}
