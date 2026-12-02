package agents

import (
	"context"
	"net/url"
	"sync"
	"time"
)

// Where Codex, Pi, and Muse Code say a session was forked from. Each writes it once, in the first
// line of the session's file, so nothing is cached: the daemon reads one short line a scan for a
// session that is not yet shared. OpenCode keeps it in the session's info, given by its service.

// lineageDepth bounds how far back a chain of forks is followed.
const lineageDepth = 16

// Ancestors reads Codex's own record of a fork. `codex fork` (and forking in the app) starts a new
// thread whose rollout begins with a session_meta naming the thread it came from, as forked_from_id.
// That thread may be a fork too, so the chain is followed back through each one's rollout.
func (codexProvider) Ancestors(env *Env, s Session) []Ancestor {
	if s.Subagent || s.Transcript == "" {
		return nil
	}
	var ancestors []Ancestor
	seen := map[string]bool{s.NativeID: true}
	for rollout := s.Transcript; rollout != "" && len(ancestors) < lineageDepth; {
		meta, err := readFirstJSONLine(rollout)
		if err != nil {
			break
		}
		payload := meta
		if p := obj(meta, "payload"); p != nil {
			payload = p
		}
		from := str(payload, "forked_from_id")
		if from == "" || seen[from] {
			break
		}
		seen[from] = true
		ancestors = append(ancestors, Ancestor{NativeID: from, Fork: true})
		rollout = codexRolloutPath(env.codexHome(), from)
	}
	return ancestors
}

// Ancestors reads Pi's own record of a fork. A session made with /fork, /clone, or `pi --fork` has
// the path of the session it came from in its header, the first line of its file, as parentSession.
// Each of those is a new conversation that begins with the other's history, so every link is a fork.
func (piProvider) Ancestors(_ *Env, s Session) []Ancestor {
	if s.Subagent || s.Transcript == "" {
		return nil
	}
	var ancestors []Ancestor
	seen := map[string]bool{s.Transcript: true}
	for file := s.Transcript; len(ancestors) < lineageDepth; {
		header, err := readFirstJSONLine(file)
		if err != nil {
			break
		}
		parent := str(header, "parentSession")
		if parent == "" || seen[parent] {
			break
		}
		seen[parent] = true
		// The parent's ID is in its own header; a parent whose file is gone ends the chain.
		parentHeader, err := readFirstJSONLine(parent)
		if err != nil || str(parentHeader, "id") == "" {
			break
		}
		ancestors = append(ancestors, Ancestor{NativeID: str(parentHeader, "id"), Fork: true})
		file = parent
	}
	return ancestors
}

// Ancestors reads Muse Code's own record of a fork. /fork makes a new session whose session.jsonl
// begins with a "session.fork.created" record naming the session it was cut from, as
// source_session_id.
func (museProvider) Ancestors(env *Env, s Session) []Ancestor {
	if s.Subagent || s.Transcript == "" {
		return nil
	}
	var ancestors []Ancestor
	seen := map[string]bool{s.NativeID: true}
	for file := s.Transcript; file != "" && len(ancestors) < lineageDepth; {
		first, err := readFirstJSONLine(file)
		if err != nil || str(first, "record_type") != "session.fork.created" {
			break
		}
		from := str(first, "payload", "source_session_id")
		if from == "" || seen[from] {
			break
		}
		seen[from] = true
		ancestors = append(ancestors, Ancestor{NativeID: from, Fork: true})
		file = env.museTranscript(from)
	}
	return ancestors
}

// openCodeForks remembers which session each OpenCode session was forked from ("" for none). The
// origin is fixed when the session is made, and Discover fills this from the session list it already
// asks for, so a scan costs no more requests unless a chain leads to a session not in that list.
var openCodeForks sync.Map // native ID -> native ID it was forked from, or ""

func openCodeRememberFork(oc openCodeSession) {
	from := ""
	if oc.Fork != nil {
		from = oc.Fork.SessionID
	}
	openCodeForks.Store(oc.ID, from)
}

// Ancestors reads OpenCode's own record of a fork. /fork (and `opencode run --fork`, and the
// session.fork API) makes a new session whose info names the one it was forked from, as
// fork.sessionID. A subagent's session is told apart by its parentID and has no fork.
func (p openCodeProvider) Ancestors(env *Env, s Session) []Ancestor {
	if s.Subagent {
		return nil
	}
	var ancestors []Ancestor
	seen := map[string]bool{s.NativeID: true}
	for id := s.NativeID; id != "" && len(ancestors) < lineageDepth; {
		from, ok := p.forkedFrom(env, id)
		if !ok || from == "" || seen[from] {
			break
		}
		seen[from] = true
		ancestors = append(ancestors, Ancestor{NativeID: from, Fork: true})
		id = from
	}
	return ancestors
}

// forkedFrom says which session id was forked from, asking OpenCode when it was not in the list.
func (p openCodeProvider) forkedFrom(env *Env, id string) (string, bool) {
	if from, ok := openCodeForks.Load(id); ok {
		return from.(string), true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var resp struct {
		Data openCodeSession `json:"data"`
	}
	if err := p.api(ctx, env, &resp, "GET", "/api/session/"+url.PathEscape(id), nil); err != nil || resp.Data.ID != id {
		return "", false
	}
	openCodeRememberFork(resp.Data)
	from, _ := openCodeForks.Load(id)
	return from.(string), true
}
