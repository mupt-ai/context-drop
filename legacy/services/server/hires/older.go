package hires

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// Before a hire had one memory for its org, each chat had a log of its own. What was said in them comes into that memory
// with the first turn in it: the server reads the old logs, and the worker writes them down ahead of the message, once
// however often it is given them (see services/hires/src/older.ts).

const (
	// olderBytes bounds what is brought in, latest first, and olderTextBytes one message of it.
	olderBytes     = 1 << 20
	olderTextBytes = 64 << 10
	// olderReads is how many old logs are read at once, and olderWait how long the turn waits for them all.
	olderReads = 8
	olderWait  = 2 * time.Minute
	// olderTries is how many turns wait for a log that cannot be read, before the others are brought in without it.
	olderTries = 5
)

// olderLine is something said in an old chat. What a message to the hire opens with says who sent it.
type olderLine struct {
	At time.Time `json:"at"`
	// In is the chat it was said in, by its reply address, and To whom the hire sent it, where it did.
	In   string `json:"in,omitempty"`
	You  bool   `json:"you,omitempty"`
	To   string `json:"to,omitempty"`
	Text string `json:"text"`
}

// olderChats is what a turn brings in. unread is set when a log could not be read: nothing is brought in then, and a
// later turn tries again.
type olderChats struct {
	lines  []olderLine
	unread bool
}

// older reads the org's old chats: the log from before scopes, unless one person read it alone, and those that are
// known to be a current member's. Of any other log nobody can tell whose it is, or it is an outsider's or a program's.
func (r *runner) older(ctx context.Context, st hire, token string) *olderChats {
	ctx, cancel := context.WithTimeout(ctx, olderWait)
	defer cancel()
	out := &olderChats{}
	failed := func(scope string, err error) {
		out.unread = true
		r.log().Warn("hire: an old chat could not be brought in", "scope", scope, "err", err)
	}
	type chat struct {
		reader job
		scope  string
	}
	var chats []chat
	if !st.Was.PrivateHistory {
		if head, err := r.e.host.Head(st.logName(), r.org); err != nil {
			failed("", err)
		} else if head > 0 {
			chats = append(chats, chat{})
		}
	}
	members, err := r.e.host.Members(r.org)
	if err != nil {
		failed("", err)
	}
	for _, id := range slices.Sorted(maps.Keys(members)) {
		reader := job{Requester: id, MemberSince: members[id]}
		for _, scope := range st.activityScopes(reader) {
			chats = append(chats, chat{reader, scope})
		}
	}
	var mu sync.Mutex
	var all sync.WaitGroup
	slot := make(chan struct{}, olderReads)
	for _, c := range chats {
		all.Go(func() {
			slot <- struct{}{}
			defer func() { <-slot }()
			entries, err := r.askLog(ctx, st, token, c.reader, c.scope, map[string]any{"said": olderBytes})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed(c.scope, err)
				return
			}
			out.lines = append(out.lines, olderLines(entries)...)
		})
	}
	all.Wait()
	if out.unread && st.OlderTries+1 < olderTries {
		out.lines = nil
		return out
	}
	out.unread = false
	slices.SortStableFunc(out.lines, func(a, b olderLine) int { return a.At.Compare(b.At) })
	left := olderBytes
	for i := len(out.lines) - 1; i >= 0; i-- {
		data, _ := json.Marshal(out.lines[i])
		if left -= len(data); left < 0 {
			out.lines = out.lines[i+1:]
			break
		}
	}
	return out
}

// olderLines is what was said in one old log: the messages to the hire, what it wrote, and what it sent.
func olderLines(entries []transcriptEntry) (out []olderLine) {
	in := ""
	var at time.Time
	for _, e := range entries {
		if !e.Time.IsZero() {
			at = e.Time
		}
		line := olderLine{At: at, You: e.Role != "user", Text: e.Text}
		switch {
		case e.Role == "user":
			in = chatOf(e.Text)
			line.Text = stripEnvelope(e.Text)
		case e.Role == "tool" && e.Name == sendTool && !e.Failed:
			var sent struct{ To, App, Text string }
			_ = json.Unmarshal([]byte(e.Input), &sent)
			line.To, line.Text = strings.TrimSpace(sent.App+" "+sent.To), sent.Text
		case e.Role != "assistant":
			continue
		}
		line.In = in
		if line.Text = strings.TrimSpace(line.Text); line.Text == "" {
			continue
		}
		if len(line.Text) > olderTextBytes {
			line.Text = strings.ToValidUTF8(line.Text[:olderTextBytes], "") + "…"
		}
		out = append(out, line)
	}
	return out
}

// chatOf is where a message to the hire is answered, as the server headed it.
func chatOf(text string) string {
	if head, _, ok := strings.Cut(text, "</message>\n"); ok && strings.HasPrefix(text, "<message ") {
		var d sdk.MessageDetails
		if xml.Unmarshal([]byte(head+"</message>"), &d) == nil {
			return cmp.Or(d.ReplyTo, d.Channel)
		}
	}
	if head, _, ok := strings.Cut(text, "</agent_report>\n"); ok && strings.HasPrefix(text, "<agent_report ") {
		var d struct {
			To string `xml:"report_to,attr"`
		}
		_ = xml.Unmarshal([]byte(head+"</agent_report>"), &d)
		return d.To
	}
	return ""
}

// broughtIn notes how it went. An older worker, which brings nothing in, does not confirm it.
func (c *hire) broughtIn(o *olderChats, confirmed bool) {
	switch {
	case o == nil:
	case o.unread:
		c.OlderTries++
	case confirmed || len(o.lines) == 0:
		c.BroughtIn, c.OlderTries = true, 0
	}
}
