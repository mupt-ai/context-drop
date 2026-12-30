package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"contextdrop.dev/context-drop/core/pool"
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
	approvalMenu   = regexp.MustCompile(`^\s*[❯›>]\s*1\.\s*Yes(,\s*(proceed|run\s*command)\b.*)?\s*$`)
	approvalFooter = regexp.MustCompile(`(?i)esc\s*to\s*cancel`)
	// promptStart is where a prompt begins: under a rule across the screen, or at Codex's question.
	promptStart = regexp.MustCompile(`^\s*(─{10,}|Would you like to)`)
)

const (
	// promptFooter is how near the end of the screen a prompt's last line is: below it there is no input box,
	// so text that only looks like a prompt, further up, is not taken for one.
	promptFooter = 3
	// promptLines is the most of a prompt that is told.
	promptLines = 40
)

// PendingApproval is the prompt s waits at, or nil when it asks nothing that can be answered from here.
func PendingApproval(ctx context.Context, env *Env, s Session) (*Approval, error) {
	if s.Agent == pool.Pi && !s.Subagent {
		return s.piDecision, nil
	}
	a, term, err := promptOf(ctx, env, s)
	if term != nil {
		term.close()
	}
	return a, err
}

// ErrReasonNotSent means the prompt was denied and the reason for it could not be typed to the agent.
var ErrReasonNotSent = errors.New("it was denied, but the reason could not be typed to the agent; send it as a message")

// afterDenial is how long a denied agent is given to be ready for the reason.
var afterDenial = 1500 * time.Millisecond

// Decide allows or denies the prompt named id, if s still waits at it. A reason for a denial is typed to
// the agent as what to do instead: a message queued for Codex would wait until someone typed to it.
func Decide(ctx context.Context, env *Env, s Session, id string, allow bool, reason string) error {
	if s.Agent == pool.Pi {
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
	if a == nil || a.ID != id {
		return ErrNotAsking
	}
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
	clear := err == nil && readPrompt(screen) == nil
	// Claude Code's box may hold a suggestion or someone's draft, which look the same. Neither is typed over:
	// the reason goes over its socket, which answers no prompt, as it does when the screen cannot be read.
	if s.Agent == pool.Claude && !(clear && emptyInput.MatchString(lastLines(screen, inputLines))) {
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
	if s.Subagent || s.Agent != pool.Claude && s.Agent != pool.Codex && s.Agent != pool.Antigravity {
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
	return readPrompt(screen), term, nil
}

// readPrompt is the permission prompt at the end of a screen, or nil.
func readPrompt(screen string) *Approval {
	lines := slices.DeleteFunc(strings.Split(screen, "\n"), func(l string) bool { return strings.TrimSpace(l) == "" })
	footer := -1
	for i := len(lines) - 1; i >= max(0, len(lines)-promptFooter) && footer < 0; i-- {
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
	start := menu
	for start > 0 && menu-start < promptLines && !promptStart.MatchString(lines[start-1]) {
		start--
	}
	if start > 0 && strings.Contains(lines[start-1], "Would you like to") {
		start--
	}
	told := make([]string, 0, menu-start)
	for _, l := range lines[start:menu] {
		if strings.Trim(l, " \t─╌") != "" {
			told = append(told, strings.TrimRight(l, " \t"))
		}
	}
	prompt := strings.Join(told, "\n")
	// Spacing and rules change with the width of the screen; the words do not.
	sum := sha256.Sum256([]byte(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r >= 0x2500 && r <= 0x257f {
			return -1
		}
		return r
	}, prompt)))
	return &Approval{ID: hex.EncodeToString(sum[:8]), Prompt: prompt}
}
