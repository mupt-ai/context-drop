package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func (e *Env) forgetDevin(id string) error {
	var records []devinRecord
	return updateJSON(e.devinPath(), &records, func() (bool, error) {
		kept := records[:0]
		for _, r := range records {
			if r.ID != id {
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
	bin := e.Bin("devin")
	if path, lookErr := exec.LookPath(bin); lookErr == nil {
		return &devin.CLI{Bin: path}, nil
	}
	return nil, devin.ErrNoCredentials
}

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
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(records))
	for i, r := range records {
		ids[i] = r.ID
	}
	found, err := backend.Statuses(ctx, ids)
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
		case !ok:
			_ = env.forgetDevin(r.ID) // gone from Devin: nothing left to reach
		case l.Err != nil:
			sessions = append(sessions, devinSession(r, devin.Session{}))
			errs = append(errs, l.Err)
		case !l.Session.Ended():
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
func (devinProvider) Send(ctx context.Context, env *Env, s Session, text string, _ SendOptions) error {
	backend, err := env.devinBackend()
	if err != nil {
		return err
	}
	return backend.Send(ctx, s.NativeID, text)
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
	d, err := backend.Create(ctx, devin.CreateRequest{Prompt: opts.Prompt, Title: opts.Name, Tags: []string{"context-drop"}})
	if err != nil {
		return res, err
	}
	r := devinRecord{ID: d.ID, OrgID: d.OrgID, Name: opts.Name, URL: d.URL, Started: time.Now()}
	if err := env.rememberDevin(r); err != nil {
		return res, fmt.Errorf("started Devin session %s (%s), but could not remember it: %w", d.ID, d.URL, err)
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
