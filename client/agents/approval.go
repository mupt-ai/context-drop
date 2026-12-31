package agents

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
)

// Approval is a permission prompt an agent waits at, as its screen has it. The screen is what is read
// because a harness does not always record the call before it asks.
type Approval struct {
	// ID names what is asked: another question has another one, so an answer cannot land on it.
	ID string
	// Prompt is what the agent wants to do and the question, without the answers.
	Prompt string
}

// ErrNotAsking means the agent no longer asks that: someone answered it, or it moved on.
var ErrNotAsking = errors.New("the agent is not asking that any more")

var (
	// approvalMenu is a permission prompt with "yes, this once" selected, as Claude Code, Codex and
	// Antigravity draw it, so Enter allows just that. A prompt whose first answer does more, such as Claude
	// Code's "Yes, and auto-accept edits", is not one.
	approvalMenu   = regexp.MustCompile(`^\s*[❯›>]\s*1\.\s*Yes(,\s*(proceed|run\s*command)(\s*\(y\))?)?\s*$`)
	approvalFooter = regexp.MustCompile(`(?i)esc\s*to\s*cancel`)
	promptRule     = regexp.MustCompile(`^\s*─{10,}\s*$`)
	codexQuestion  = regexp.MustCompile(`(?m)^[ \t]*Would\s+you\s+like\s+to\s+run\s+the\s+following\s+command\?[ \t]*$`)
)

// Serialize screen checks and answers per session. A token survives polling,
// but never a daemon restart, a changed screen prompt or a decision.
type pendingPrompt struct {
	sync.Mutex
	pid                int
	fingerprint, token string
	expires            time.Time
}

const promptLifetime = 5 * time.Minute

var pendingPrompts sync.Map

func lockPrompt(id string) *pendingPrompt {
	for {
		v, loaded := pendingPrompts.LoadOrStore(id, &pendingPrompt{})
		state := v.(*pendingPrompt)
		state.Lock()
		if !loaded {
			time.AfterFunc(promptLifetime, func() { state.expire(id) })
		}
		if current, _ := pendingPrompts.Load(id); current == state {
			return state
		}
		state.Unlock()
	}
}

func (state *pendingPrompt) expire(id string) {
	state.Lock()
	defer state.Unlock()
	if left := time.Until(state.expires); left > 0 {
		time.AfterFunc(left, func() { state.expire(id) })
		return
	}
	pendingPrompts.CompareAndDelete(id, state)
}

// PendingApproval is the prompt s waits at, or nil when it asks nothing that can be answered from here.
func PendingApproval(ctx context.Context, env *Env, s Session) (*Approval, error) {
	state := lockPrompt(s.ID)
	defer state.Unlock()
	if s.Agent == agentapi.Pi && !s.Subagent {
		return s.piDecision, nil
	}
	a, term, err := promptOf(ctx, env, s)
	if term != nil {
		term.close()
	}
	if err != nil {
		return nil, err
	}
	if a == nil {
		if term == nil && state.fingerprint != "" {
			return nil, ErrNotAsking
		}
		state.fingerprint = ""
		return nil, nil
	}
	if state.pid != s.PID || state.fingerprint != a.ID || time.Now().After(state.expires) {
		state.pid = s.PID
		state.fingerprint = a.ID
		state.token = rand.Text()
		state.expires = time.Now().Add(promptLifetime)
	}
	if state.token == "" {
		return nil, ErrNotAsking
	}
	a.ID = state.token
	return a, nil
}

// ErrReasonNotSent means the prompt was denied and the reason for it could not be typed to the agent.
var ErrReasonNotSent = errors.New("it was denied, but the reason could not be typed to the agent; send it as a message")

// afterDenial is how long a denied agent is given to be ready for the reason.
var afterDenial = 1500 * time.Millisecond

// Decide allows or denies the prompt named id, if s still waits at it. A reason for a denial is typed to
// the agent as what to do instead: a message queued for Codex would wait until someone typed to it.
func Decide(ctx context.Context, env *Env, s Session, id string, allow bool, reason string) error {
	state := lockPrompt(s.ID)
	defer state.Unlock()
	if s.Agent == agentapi.Pi {
		if s.Subagent || s.piDecision == nil || id == "" || id != s.piDecision.ID {
			return ErrNotAsking
		}
		return piFrame(ctx, s, map[string]any{"type": "decision", "id": id, "session": s.NativeID, "allow": allow, "reason": reason})
	}
	a, term, err := promptOf(ctx, env, s)
	if term != nil {
		defer term.close()
	}
	if err != nil {
		return err
	}
	if term == nil {
		return ErrNotAsking
	}
	if a == nil || state.pid != s.PID || a.ID != state.fingerprint {
		state.fingerprint = ""
		return ErrNotAsking
	}
	if id == "" || state.token != id || time.Now().After(state.expires) {
		return ErrNotAsking
	}
	// Consume before the terminal write, whose outcome can be uncertain.
	state.token = ""
	if allow {
		return term.press(ctx, "enter")
	}
	if err := term.press(ctx, "escape"); err != nil {
		return err
	}
	if reason = pasted(reason); reason == "" {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(afterDenial):
	}
	if tellInstead(ctx, env, s, reason) != nil {
		return ErrReasonNotSent
	}
	return nil
}

// tellInstead types what to do instead to an agent that was just denied. It reads the screen on a terminal
// opened afresh, which shows all of it: typed into a prompt still up, the Enter would answer that one.
func tellInstead(ctx context.Context, env *Env, s Session, reason string) error {
	var screen string
	term, err := terminalOf(ctx, env, s)
	if err == nil {
		defer term.close()
		screen, err = term.screen(ctx)
	}
	clear := err == nil && !approvalFooter.MatchString(lastLines(screen, 3))
	// Claude Code's box may hold a suggestion or someone's draft, which look the same. Neither is typed over:
	// the reason goes over its socket, which answers no prompt, as it does when the screen cannot be read.
	if s.Agent == agentapi.Claude && !(clear && emptyInput.MatchString(lastLines(screen, inputLines))) {
		_, err := (claudeProvider{}).Send(ctx, env, s, reason, SendOptions{})
		return err
	}
	if !clear {
		return errors.Join(err, ErrNotAsking)
	}
	return submit(ctx, term, reason)
}

// promptOf reads the prompt off s's screen, and returns the terminal it was read from.
func promptOf(ctx context.Context, env *Env, s Session) (*Approval, terminal, error) {
	if s.Subagent || s.Agent != agentapi.Claude && s.Agent != agentapi.Codex && s.Agent != agentapi.Antigravity {
		return nil, nil, nil
	}
	term, err := terminalOf(ctx, env, s)
	if errors.Is(err, errNoTerminal) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	screen, err := term.screen(ctx)
	if err != nil {
		return nil, term, err
	}
	if strings.TrimSpace(screen) == "" || screen == "[redacted]" {
		return nil, term, errors.New("screen unavailable")
	}
	a := readPrompt(screen)
	// An incomplete or unsupported menu isn't evidence that the agent
	// resumed. Keep its token but withhold actions until a complete read.
	if a == nil && approvalFooter.MatchString(lastLines(strings.TrimSpace(screen), 3)) {
		return nil, term, ErrNotAsking
	}
	return a, term, nil
}

// readPrompt is the permission prompt at the end of a screen, or nil.
func readPrompt(screen string) *Approval {
	lines := strings.Split(strings.TrimRight(screen, " \t\n"), "\n")
	footer := -1
	for i := len(lines) - 1; i >= max(0, len(lines)-3) && footer < 0; i-- {
		if approvalFooter.MatchString(lines[i]) {
			footer = i
		}
	}
	menu := footer - 1
	for menu >= 0 && !approvalMenu.MatchString(lines[menu]) {
		menu--
	}
	// The answers are a few lines: a menu further from the footer than that is not this prompt's.
	if menu < 0 || footer-menu > 10 {
		return nil
	}
	// Only Codex's proceed menu uses a question as the boundary. Text
	// inside a Claude heredoc can itself contain a Codex question.
	var prompt string
	if strings.Contains(lines[menu], "proceed") {
		body := strings.Join(lines[:menu], "\n")
		matches := codexQuestion.FindAllStringIndex(body, -1)
		if len(matches) != 1 {
			return nil
		}
		prompt = body[matches[0][0]:]
	} else {
		start := menu
		for start > 0 && !promptRule.MatchString(lines[start-1]) {
			start--
		}
		if start == 0 {
			return nil
		}
		prompt = strings.Join(lines[start:menu], "\n")
	}
	prompt = strings.TrimRight(prompt, "\n")
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(prompt))
	return &Approval{ID: hex.EncodeToString(sum[:]), Prompt: prompt}
}
