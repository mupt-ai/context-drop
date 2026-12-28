package hires

import (
	"context"
	"errors"
	"slices"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
)

// An app messages a hire with an API key made for that hire alone, and reads the hire's answers as the messages to
// its key. The hire works on an app's message with the tools it was given, and only while it does, message_app
// answers that app in that conversation: where an answer goes is on the hire's record, and nothing the model writes
// names it. A key that is revoked refuses the hire's tools at once and stops its turn (see runTurn).

// appTool answers the app whose message a hire is working on.
const appTool = "message_app"

// errNotApp refuses to answer an app when the message being worked on is not from one.
var errNotApp = errors.New("message_app answers only the app whose message you are working on, and this message is not from an app")

// turnTools are the tools a hire has for one message: all it was given, and message_app only for an app's.
func (e *Ext) turnTools(ctx context.Context, org string, c hire, j job) []string {
	return slices.DeleteFunc(e.agentTools(ctx, org, c), func(t string) bool { return t == appTool && j.App == nil })
}

// appReply is message_app. The answer is kept only while the hire is still on the message j, for the server auth
// names, and its key still works.
func (e *Ext) appReply(ctx context.Context, auth, org string, ch hire, text string) (string, error) {
	j := ch.turnJob()
	if j == nil || j.App == nil {
		return "", errNotApp
	}
	var st orgState
	err := e.host.UpdateAsHost(ctx, Name, org, hireapi.Machine(ch.Name), auth, &st, func(held corehost.Held) error {
		c := st.Agents[ch.Name]
		if c == nil || c.id(org) != ch.id(org) || !c.hosts(auth) {
			return errNoAgent
		}
		e.bindPolicy(st, c)
		if now := c.turnJob(); now == nil || now.ID != j.ID || now.Tries != j.Tries || now.Scope != j.Scope || c.inputScope(*now) != j.Scope {
			return errNoAgent
		}
		return held.Answer(c.id(org), c.preferred(), j.OrgKey, *j.App, corehost.Answer{Text: text})
	})
	if err != nil {
		return "", err
	}
	return "Sent to the app.", nil
}

// closeApp tells an app that the hire is done with its message, or why it gave up. An app whose key was revoked
// hears no more.
func (c *hire) closeApp(held corehost.Held, org string, j job, failed string) error {
	if j.App == nil {
		return nil
	}
	err := held.Answer(c.id(org), c.preferred(), j.OrgKey, *j.App, corehost.Answer{Done: true, Error: failed})
	if errors.Is(err, corehost.ErrKeyRevoked) {
		return nil
	}
	return err
}

// KeyTo implements sdk.Keeper: whoever may change a hire makes and revokes programs' keys to it. On a server without
// sign-in, which has no people, that is a machine's session.
func (e *Ext) KeyTo(c sdk.WebCaller, agent string) error {
	cur, err := e.byID(c.Org, agent)
	switch {
	case errors.Is(err, errNoAgent):
		return pool.Errorf("not_found", "no hire here has that name")
	case err != nil:
		return err
	case !mayEdit(c, cur) && (c.UserID != "" || cur.CreatorEdits):
		return pool.Errorf("forbidden", "only whoever may change the hire %s makes or revokes keys to it", cur.preferred())
	case cur.ModelFrom == senderPlan:
		return pool.Errorf("bad_request", "each sender pays for the hire %s, so no app can message it", cur.preferred())
	}
	return nil
}

// KeyRevoked implements sdk.Keeper: the hire's turn, if it is for the key, looks again and stops.
func (e *Ext) KeyRevoked(org, agent string) {
	c, err := e.byID(org, agent)
	if err == nil {
		err = e.updateInbox(context.Background(), org, c.Name, func(*hire) error { return nil })
	}
	if err != nil && !errors.Is(err, errNoAgent) {
		e.host.Log().Warn("hire: a revoked key's message may go on", "org", org, "agent", agent, "err", err)
	}
}
