package hires

import (
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// transcriptEntries is how many of its latest entries a hire's conversation is read back as, and paidEntries how many
// of each message its reader paid for.
const (
	transcriptEntries = 400
	paidEntries       = 30
	maxCachedScopes   = 64
)

// transcriptEntry is one entry of a hire's conversation as the worker reads it from the log: something said, or
// (role "tool") one tool call, or (role "compacted") the point where the conversation was compacted.
type transcriptEntry struct {
	source, messageID string
	Role              string    `json:"role"`
	Text              string    `json:"text"`
	Time              time.Time `json:"time"`
	Name              string    `json:"name"`
	Input             string    `json:"input"`
	Result            string    `json:"result"`
	Failed            bool      `json:"failed"`
	// Own is set by the worker on what belongs to the reader it was asked for.
	Own bool `json:"own"`
}

// entriesOf is a hire's conversation as a read returns it. Source and message ID metadata are included only for
// hire Activity reads so ordinary reads never change shape.
func entriesOf(log []transcriptEntry, activity bool) []agentapi.Entry {
	entries := make([]agentapi.Entry, len(log))
	for i, m := range log {
		e := agentapi.Entry{Type: m.Role, Text: m.Text}
		if activity {
			e.From, e.MessageID = m.source, m.messageID
		}
		if !m.Time.IsZero() {
			e.Time = m.Time.UTC().Format(time.RFC3339Nano)
		}
		switch m.Role {
		case "tool":
			e.Text, e.Name, e.Input, e.Result, e.Failed = "", m.Name, m.Input, m.Result, m.Failed
		case "compacted":
			e.Text, e.Summary = "", m.Text
		}
		entries[i] = e
	}
	return entries
}

// transcriptFor is what origin may read of the hire's conversations: the one from before scopes, which everyone who
// may read the hire reads; their own part of the org's; a conversation of their own, if they have one; and, for a person in the
// console, the messages their subscription paid for (and, in activity mode, the conversations they had before the
// org's shared memory).
func (r *runner) transcriptFor(ctx context.Context, token string, origin *agentapi.Origin, activity bool) ([]transcriptEntry, error) {
	st, err := r.get()
	if err != nil {
		return nil, err
	}
	shared, err := r.transcriptOf(ctx, st, token, job{}, "", transcriptEntries)
	if err != nil {
		return nil, err
	}
	reader, known, err := r.reader(origin)
	if err != nil || !known {
		return shared, err
	}
	person := origin.Human && origin.APIKey == "" && origin.Machine == ""
	if person && !activity {
		reader.Address = "console" // of the org's memory, only what was said there
	}
	scopes := []string{st.inputScope(reader), st.ownScope(reader)}
	if person && activity {
		scopes = append(scopes, st.activityScopes(reader)...)
	}
	out, seen := slices.Clone(shared), map[string]bool{}
	read := func(scope string, limit int) error {
		if seen[scope] || !slices.Contains(st.Scopes, scope) {
			return nil
		}
		seen[scope] = true
		more, err := r.transcriptOf(ctx, st, token, reader, scope, limit)
		out = append(out, more...)
		return err
	}
	for _, scope := range scopes {
		if err := read(scope, transcriptEntries); err != nil {
			return nil, err
		}
	}
	if person {
		for _, scope := range st.paidScopes(reader.Requester, reader.MemberSince) {
			if err := read(scope, paidEntries); err != nil {
				return nil, err
			}
		}
	}
	slices.SortStableFunc(out, func(a, b transcriptEntry) int { return a.Time.Compare(b.Time) })
	return out, nil
}

// reader is who origin reads as, in the shape of a message from them, whose scope is the one they read. known is
// false for a reader with no conversation of their own.
func (r *runner) reader(origin *agentapi.Origin) (reader job, known bool, err error) {
	if origin == nil {
		return job{}, false, nil
	}
	switch {
	case origin.APIKey != "":
		epoch, err := r.e.host.KeySince(r.org, origin.Owner, origin.APIKey)
		return job{OrgKey: origin.APIKey, KeyOwner: origin.Owner, MemberSince: epoch}, err == nil && epoch != "", err
	case origin.Machine != "":
		if !strings.HasPrefix(origin.Sender, "machine/"+origin.Machine+"/") {
			return job{}, false, nil
		}
		reader = job{Requester: origin.Owner, Sender: origin.Sender}
	default:
		reader = job{Requester: origin.Owner}
	}
	if reader.Requester == "" {
		return reader, reader.Sender != "", nil
	}
	_, since, ok, err := r.e.host.Member(r.org, reader.Requester)
	switch {
	case err != nil:
		return job{}, false, err
	case ok && since != "":
		reader.MemberSince = since
	case reader.Sender != "":
		reader.Requester = "" // the machine's person left the org: it reads as the machine alone
	default:
		return job{}, false, nil
	}
	return reader, true, nil
}

// heard is one of the hire's conversations as the worker last read it, and the place in its log it was read at.
type heard struct {
	key  string
	seq  int64
	msgs []transcriptEntry
}

// transcriptOf is one of the hire's conversations as reader may read it: scope's, or with no scope the one from before
// scopes, which is empty for a hire that was one person's (see wasPersonal).
// A worker with no copy of the log, as after it scaled to nothing, is sent the whole log and runs it, which takes
// seconds for a long conversation. So the runner keeps what each reader last read of a scope with the log's place it was
// read at, and asks the worker again only once the log has moved on; reads that come at once wait for one and share it.
func (r *runner) transcriptOf(ctx context.Context, st hire, token string, reader job, scope string, limit int) ([]transcriptEntry, error) {
	if scope == "" && st.Was.PrivateHistory {
		return nil, nil
	}
	select {
	case r.reading <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.reading }()
	name := st.scopedLog(scope)
	key := fmt.Sprintf("%s/%s/%d", name, hostOf(token), limit)
	cacheKey := scope
	if scope == orgScope {
		cacheKey = strings.Join([]string{scope, reader.Requester, reader.MemberSince, reader.Sender, reader.Address}, "\x00")
	}
	// The place is taken before the worker reads: it reads at least that far, so a transcript is never kept as
	// newer than it is. A place that could not be taken keeps nothing, and the worker is asked.
	head, headErr := r.e.host.Head(name, r.org)
	var cached *heard
	if scope == "" {
		cached = r.heard
	} else if r.heardScopes != nil {
		cached = r.heardScopes[cacheKey]
	}
	if headErr == nil && cached != nil && cached.key == key && cached.seq == head {
		return cached.msgs, nil
	}
	msgs, err := r.readLog(ctx, st, token, reader, scope, limit)
	if err == nil && headErr == nil {
		h := &heard{key: key, seq: head, msgs: msgs}
		if scope == "" {
			r.heard = h
		} else {
			if r.heardScopes == nil || len(r.heardScopes) >= maxCachedScopes {
				r.heardScopes = map[string]*heard{}
			}
			r.heardScopes[cacheKey] = h
		}
	}
	return msgs, err
}

// warm reads a conversation ahead of whoever opens the hire next: reader's scope as reader, or, for no reader, the
// one from before scopes, with the hire as it is now.
func (r *runner) warm(ctx context.Context, st hire, reader job) {
	var err error
	if st.Name == "" {
		st, err = r.get()
	}
	if err == nil {
		_, err = r.transcriptOf(ctx, st, r.curToken(), reader, reader.Scope, transcriptEntries)
	}
	if err != nil && ctx.Err() == nil {
		r.log().Debug("hire: its conversation was not read ahead", "err", err)
	}
}

// readLog is what the worker reads of a conversation, from its log: all of it, or of the org's, which holds everyone's,
// only what is reader's own.
func (r *runner) readLog(ctx context.Context, st hire, token string, reader job, scope string, limit int) ([]transcriptEntry, error) {
	ask := map[string]any{"limit": limit}
	if scope == orgScope {
		ask["own"] = sentBy{Person: reader.Requester, Since: reader.MemberSince, Sender: reader.Sender, To: reader.Address}
	}
	entries, err := r.askLog(ctx, st, token, reader, scope, ask)
	if err != nil {
		return nil, err
	}
	if scope == orgScope {
		// A worker that does not know whose is whose marks nothing.
		entries = slices.DeleteFunc(entries, func(m transcriptEntry) bool { return !m.Own })
	}
	// The provider or callback envelope belongs to model input, never the activity log or live events.
	source := ""
	for i, m := range entries {
		if m.Role == "user" {
			source = ""
			if head, body, ok := strings.Cut(m.Text, "</message>\n"); ok && strings.HasPrefix(m.Text, "<message ") {
				var d sdk.MessageDetails
				if xml.Unmarshal([]byte(head+"</message>"), &d) == nil {
					source = d.Source
					if d.Source == "web" && d.ReplyTo == "web:"+d.ID && d.ID != "" {
						entries[i].messageID = d.ID
					}
				}
				entries[i].Text = body
			} else {
				entries[i].Text = stripEnvelope(m.Text)
			}
		}
		entries[i].source = source
	}
	// A compaction comes with no time. It takes that of what came before it, to keep its place among other conversations.
	for i := 1; i < len(entries); i++ {
		if entries[i].Time.IsZero() {
			entries[i].Time = entries[i-1].Time
		}
	}
	return entries, nil
}

// askLog has the worker read one of the hire's logs as reader, with what ask says to give of it.
func (r *runner) askLog(ctx context.Context, st hire, token string, reader job, scope string, ask map[string]any) ([]transcriptEntry, error) {
	model, err := r.e.modelOf(st)
	if err != nil {
		return nil, agentapi.Errorf("failed", "%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	req := map[string]any{"org": r.org, "agent": st.workerKey(), "api": r.e.api(), "token": token, "model": workerModel(model)}
	maps.Copy(req, ask)
	if scope != "" {
		req["scope"] = scope
	}
	if reader.OrgKey != "" {
		req["reader"], req["reader_since"], req["reader_source"] = reader.KeyOwner, reader.MemberSince, orgKeySource+reader.OrgKey
	} else if reader.Requester != "" || reader.Sender != "" {
		req["reader"], req["reader_since"], req["reader_source"] = reader.Requester, reader.MemberSince, reader.Sender
	}
	var res struct {
		Entries []transcriptEntry `json:"entries"`
	}
	if err := r.e.worker(ctx, "read", req, &res); err != nil {
		return nil, err
	}
	return res.Entries, nil
}

// stripEnvelope removes a leading server-generated <message> or <agent_report> envelope from user entries.
func stripEnvelope(text string) string {
	switch {
	case strings.HasPrefix(text, "<message "):
		if _, body, ok := strings.Cut(text, "</message>\n"); ok {
			return body
		}
	case strings.HasPrefix(text, "<agent_report "):
		if _, body, ok := strings.Cut(text, "</agent_report>\n"); ok {
			return body
		}
	}
	return text
}
