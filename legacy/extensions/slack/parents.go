package slack

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Save only what this hire actually posted, never its private conversation.
// A thread belongs to one Slack app and one incarnation of the hire. DMs
// additionally require a known peer, even when history cannot be read.
type parentKey struct {
	Team, App, Agent, Channel, TS, Peer string
}

type parentPost struct {
	Thread string `json:",omitempty"`
	Key    parentKey
	Sealed string
	At     time.Time
}

const (
	maxParents     = 64
	parentLifetime = 7 * 24 * time.Hour
	maxParentBytes = 4096
)

func (e *Ext) rememberParent(ctx context.Context, cl Client, org, team, app, agent string, conv conversation, at posted, text string) {
	if !hireAgent(agent) || team == "" || at.Channel == "" || at.Channel != conv.channel || at.TS == "" || text == "" {
		return
	}
	key := parentKey{Team: team, App: app, Agent: agent, Channel: at.Channel, TS: at.TS}
	if conv.dm {
		key.Peer = conv.user
		if key.Peer == "" {
			key.Peer, _ = e.cached(org, "peer/"+team+"/"+app, at.Channel)
		}
		if key.Peer == "" {
			key.Peer = dmPeer(ctx, cl, at.Channel)
		}
		if key.Peer == "" {
			return
		}
	}
	if len(text) > maxParentBytes {
		text = text[:maxParentBytes-len("…")]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
		text += "…"
	}
	sealed, err := e.host.Seal(text)
	if err != nil {
		e.host.Log().Warn("seal thread parent", "err", err)
		return
	}
	now := time.Now().UTC()
	if err = e.update(org, func(st *state) error {
		// A busy thread must not evict the roots used to quote parents.
		posts := &st.Parents
		if conv.thread != "" {
			posts = &st.Replies
		}
		*posts = slices.DeleteFunc(*posts, func(p parentPost) bool { return p.Key == key || now.Sub(p.At) > parentLifetime })
		*posts = append(*posts, parentPost{Thread: conv.thread, Key: key, Sealed: sealed, At: now})
		*posts = (*posts)[max(0, len(*posts)-maxParents):]
		return nil
	}); err != nil {
		e.host.Log().Warn("save thread parent", "err", err)
	}
}

func (e *Ext) parent(org string, key parentKey) string {
	if key.Team == "" || key.TS == "" || !hireAgent(key.Agent) || (strings.HasPrefix(key.Channel, "D") && key.Peer == "") {
		return ""
	}
	st, err := e.get(org)
	if err != nil {
		return ""
	}
	for _, p := range st.Parents {
		if p.Key == key && time.Since(p.At) <= parentLifetime {
			if text, err := e.host.Unseal(p.Sealed); err == nil {
				return text
			}
		}
	}
	return ""
}
