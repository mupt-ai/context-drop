package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/devin"
)

// Devin is a session on Devin's cloud, which Context Drop started through Devin's API. Nothing of it runs on
// this machine: this machine holds the key that reaches it and the list of sessions it started, so it lists,
// reads, messages, and stops them, and shares them with the org like any of its agents. Devin is not one
// of Kinds, which are the harnesses setup configures here. See docs/design/devin-cloud-sessions.md.
const Devin = "devin"

// AppDevinCloud is the App of a Devin session: it runs in Devin's cloud, not a terminal.
const AppDevinCloud = "devin-cloud"

// deliveryDevin is the Delivery of a Devin session.
const deliveryDevin = "devin api message"

type devinProvider struct{}

func (devinProvider) Kind() string { return Devin }

// devinRecord is one session this machine started on Devin.
type devinRecord struct {
	ID      string    `json:"session_id"`
	OrgID   string    `json:"org_id"`
	Name    string    `json:"name,omitempty"`
	URL     string    `json:"url,omitempty"`
	Started time.Time `json:"started"`
	// ReplyTo is the agent or person that started the session or last wrote to it, as an ID the org (or this
	// machine) reaches: Devin's answer is relayed there (DevinRelay). Pending is set while an answer is
	// awaited, from when it is asked until it has been relayed, and PendingSince is when.
	ReplyTo      string    `json:"reply_to,omitempty"`
	Pending      bool      `json:"pending,omitempty"`
	PendingSince time.Time `json:"pending_since,omitempty"`
}

func (e *Env) devinPath() string { return filepath.Join(e.ContextDropHome(), "devin-sessions.json") }

// devinRecords reads the sessions this machine started; none when it never started one.
func (e *Env) devinRecords() ([]devinRecord, error) {
	data, err := os.ReadFile(e.devinPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []devinRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("read %s: %w", e.devinPath(), err)
	}
	return records, nil
}

func (e *Env) rememberDevin(r devinRecord) error {
	var records []devinRecord
	return updateJSON(e.devinPath(), &records, func() (bool, error) {
		records = append(records, r)
		return true, nil
	})
}

// updateDevin changes the record of a session, if this machine has one.
func (e *Env) updateDevin(id string, change func(*devinRecord)) error {
	var records []devinRecord
	return updateJSON(e.devinPath(), &records, func() (bool, error) {
		for i := range records {
			if records[i].ID == id {
				change(&records[i])
				return true, nil
			}
		}
		return false, nil
	})
}

// expectDevinReply notes that replyTo is waiting for the session's answer, so the relay carries it there.
func (e *Env) expectDevinReply(id, replyTo string) error {
	if strings.TrimSpace(replyTo) == "" {
		return nil
	}
	return e.updateDevin(id, func(r *devinRecord) {
		r.ReplyTo, r.Pending, r.PendingSince = strings.TrimSpace(replyTo), true, time.Now()
	})
}

func (e *Env) forgetDevin(id string) error { return e.removeDevin(id, false) }

func (e *Env) removeDevin(id string, keepPending bool) error {
	var records []devinRecord
	return updateJSON(e.devinPath(), &records, func() (bool, error) {
		kept := records[:0]
		for _, r := range records {
			if r.ID != id || (keepPending && r.Pending) {
				kept = append(kept, r)
			}
		}
		changed := len(kept) != len(records)
		records = kept
		return changed, nil
	})
}

// devinBackend is how this machine reaches Devin: an API key when one is set up (cdrop devin login,
// DEVIN_API_KEY), and otherwise the Devin CLI's own login through its ACP relay.
func (e *Env) devinBackend() (devin.Backend, error) {
	creds, err := devin.LoadCredentials(e.ContextDropHome(), e.Getenv)
	if err == nil {
		return devin.New(creds), nil
	}
	if !errors.Is(err, devin.ErrNoCredentials) {
		return nil, err
	}
	if path, ok := e.DevinCLI(); ok {
		return &devin.CLI{Bin: path}, nil
	}
	return nil, devin.ErrNoCredentials
}

// devinCLIDirs are where the Devin CLI's installers put it, looked in when it is not on PATH: the daemon
// runs with the PATH of the shell that set it up, which may predate installing Devin.
var devinCLIDirs = []string{".local/bin", "/opt/homebrew/bin", "/usr/local/bin"}

// DevinCLI finds the Devin CLI: CONTEXT_DROP_DEVIN_BIN, then PATH, then where its installers put it.
func (e *Env) DevinCLI() (string, bool) {
	bin := e.Bin("devin")
	if path, err := exec.LookPath(bin); err == nil {
		return path, true
	}
	if bin != "devin" {
		return "", false
	}
	for _, dir := range devinCLIDirs {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(e.Home, dir)
		}
		if path, err := exec.LookPath(filepath.Join(dir, "devin")); err == nil {
			return path, true
		}
	}
	return "", false
}

// devinListLag is how long a new session may be missing from Devin's list of sessions before it is taken
// as deleted.
const devinListLag = 10 * time.Minute

// devinStatus is a Devin session's state as Context Drop's statuses say it. A suspended session is idle: a
// message resumes it.
func devinStatus(s devin.Session) string {
	switch s.Status {
	case devin.StatusNew, devin.StatusClaimed, devin.StatusResuming:
		return StatusWorking
	case devin.StatusSuspended:
		return StatusIdle
	case devin.StatusRunning:
		switch s.StatusDetail {
		case devin.DetailWaitingForUser, devin.DetailFinished:
			return StatusIdle
		case devin.DetailWaitingForApproval:
			return StatusBlocked
		}
		return StatusWorking
	}
	return StatusUnknown
}

func devinSession(r devinRecord, d devin.Session) Session {
	s := Session{
		ID: MakeID(Devin, r.ID), Agent: Devin, NativeID: r.ID, Name: r.Name, Status: StatusUnknown,
		StartedAt: r.Started, Delivery: deliveryDevin, App: AppDevinCloud,
	}
	if d.ID != "" {
		s.Title, s.Status = d.Title, devinStatus(d)
		if t := devin.Time(d.CreatedAt); !t.IsZero() {
			s.StartedAt = t
		}
		s.UpdatedAt = devin.Time(d.UpdatedAt)
	}
	return s
}

// Discover lists the Devin sessions this machine started that have not ended, each with its status now. One
// that cannot be read stays listed, its status unknown, so it can still be messaged or stopped.
func (devinProvider) Discover(ctx context.Context, env *Env) ([]Session, error) {
	records, err := env.devinRecords()
	if err != nil || len(records) == 0 {
		return nil, err
	}
	backend, err := env.devinBackend()
	var found map[string]devin.Lookup
	if err == nil {
		ids := make([]string, len(records))
		for i, r := range records {
			ids[i] = r.ID
		}
		found, err = backend.Statuses(ctx, ids)
	}
	if err != nil {
		// Nothing could be read: the sessions stay listed, so they can still be messaged or stopped.
		var sessions []Session
		for _, r := range records {
			sessions = append(sessions, devinSession(r, devin.Session{}))
		}
		return sessions, err
	}
	var sessions []Session
	var errs []error
	for _, r := range records {
		l, ok := found[r.ID]
		switch {
		case !ok && time.Since(r.Started) < devinListLag:
			// Too new to be listed yet: it is taken as still working on its first prompt.
			sessions = append(sessions, devinSession(r, devin.Session{ID: r.ID, Status: devin.StatusNew}))
		case !ok:
			_ = env.forgetDevin(r.ID) // gone from Devin: nothing left to reach
		case l.Err != nil:
			sessions = append(sessions, devinSession(r, devin.Session{}))
			errs = append(errs, l.Err)
		case l.Session.Ended():
			if err := env.removeDevin(r.ID, true); err != nil {
				errs = append(errs, err)
			}
		default:
			sessions = append(sessions, devinSession(r, l.Session))
		}
	}
	return sessions, errors.Join(errs...)
}

// Transcript reads the session's messages: the person's (and Context Drop's) as user messages, Devin's as
// replies.
func (devinProvider) Transcript(ctx context.Context, env *Env, s Session) ([]Message, error) {
	backend, err := env.devinBackend()
	if err != nil {
		return nil, err
	}
	items, err := backend.Messages(ctx, s.NativeID)
	if err != nil {
		return nil, err
	}
	var msgs []Message
	for _, m := range items {
		role := "assistant"
		if m.Source == "user" {
			role = "user"
		}
		msgs = appendMessage(msgs, role, m.Text, devin.Time(m.CreatedAt))
	}
	return msgs, nil
}

// Send posts the message to the session, which Devin resumes if it was suspended.
func (devinProvider) Send(ctx context.Context, env *Env, s Session, text string, opts SendOptions) error {
	backend, err := env.devinBackend()
	if err != nil {
		return err
	}
	if err := backend.Send(ctx, s.NativeID, text); err != nil {
		return err
	}
	// Whoever wrote to it gets its answer, as an agent that sends to another gets the other's reply.
	if err := env.expectDevinReply(s.NativeID, opts.ReplyTo); err != nil {
		// A retry would send the same prompt twice.
		slog.Warn("Devin accepted the message but its answer may not be relayed; read the session directly", "session", s.ID, "err", err)
	}
	return nil
}

// devinBriefing is the prompt of a session started for an agent, with what that agent cannot say to a session
// with no Context Drop on its machine: that its answer is carried back, so it need only give one.
func devinBriefing(prompt, replyTo string) string {
	if strings.TrimSpace(replyTo) == "" {
		return prompt
	}
	return prompt + "\n\n[context-drop] You were started by the agent " + strings.TrimSpace(replyTo) + ", not a person. Whatever you say when you " +
		"finish a turn is carried back to it as a message, so end each turn with the result: what you did, what you found, and any link."
}

// launchDevin starts a session on Devin's cloud with the prompt, which a Devin session cannot start without,
// and remembers it here. There is no pane: it is registered as soon as Devin answers.
func launchDevin(ctx context.Context, env *Env, opts LaunchOptions) (LaunchResult, error) {
	res := LaunchResult{Mux: AppDevinCloud, Status: LaunchStarted}
	if strings.TrimSpace(opts.Prompt) == "" {
		return res, fmt.Errorf("a Devin session starts with a prompt: pass --prompt")
	}
	if len(opts.Args) > 0 {
		return res, fmt.Errorf("devin takes no agent arguments")
	}
	backend, err := env.devinBackend()
	if err != nil {
		return res, err
	}
	name := cleanTitle(opts.Name)
	d, err := backend.Create(ctx, devin.CreateRequest{Prompt: devinBriefing(opts.Prompt, opts.StartedBy.ID), Title: name, Tags: []string{"context-drop"}})
	if d.ID == "" {
		return res, err
	}
	// A session that exists is remembered even when its prompt may not have gone, so it can be read,
	// messaged, and stopped.
	r := devinRecord{ID: d.ID, OrgID: d.OrgID, Name: name, URL: d.URL, Started: time.Now()}
	if replyTo := strings.TrimSpace(opts.StartedBy.ID); replyTo != "" && err == nil {
		r.ReplyTo, r.Pending, r.PendingSince = replyTo, true, r.Started
	}
	if rerr := env.rememberDevin(r); rerr != nil {
		return res, errors.Join(err, fmt.Errorf("started Devin session %s (%s), but could not remember it: %w", d.ID, d.URL, rerr))
	}
	if err != nil {
		return res, err
	}
	res.Session, res.Registered, res.Status = devinSession(r, d), true, LaunchRegistered
	res.Command = d.URL
	return res, nil
}

// stopDevin ends the session as far as this machine's way of reaching Devin can, and forgets it.
func stopDevin(ctx context.Context, env *Env, s Session) (string, error) {
	backend, err := env.devinBackend()
	if err != nil {
		return "", err
	}
	did, err := backend.Stop(ctx, s.NativeID)
	if err != nil {
		return "", err
	}
	if err := env.forgetDevin(s.NativeID); err != nil {
		return "", err
	}
	return did, nil
}
