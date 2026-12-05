package chief

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/extensions"
)

// A chief keeps nothing on a server but what is in the database. Its conversation is a log there, one
// entry for each message to it, answer of the model, and result of a tool, appended as it happens. A
// turn loads the log, asks the model, runs the tools it calls, and appends each step; no process stays
// up between messages, and any server can take the chief's next turn, or carry on with one a server
// stopped in the middle of.

// maxSteps bounds the model's answers to one message.
const maxSteps = 40

// maxResult is the most of one tool result that goes in the conversation.
const maxResult = 160 << 10

// windowBytes is how much of the conversation the model is shown. Older turns are left out of what it
// sees, and cut from the log once it holds twice as much.
const windowBytes = 400 << 10

// convo is a chief's conversation as the log holds it.
type convo struct {
	msgs []msg
	seqs []int64
	last int64
}

func (r *runner) load() (*convo, error) {
	es, err := r.e.host.Entries(logName(r.name), r.org, 0)
	if err != nil {
		return nil, err
	}
	c := &convo{}
	for _, e := range es {
		var m msg
		if err := json.Unmarshal([]byte(e.Data), &m); err != nil {
			continue
		}
		c.msgs, c.seqs, c.last = append(c.msgs, m), append(c.seqs, e.Seq), e.Seq
	}
	return c, nil
}

// add appends a message to the log. It fails with extensions.ErrWritten when another server has written
// the place first, which means that server has the chief.
func (r *runner) add(c *convo, m msg) error {
	m.At = time.Now().UTC()
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := r.e.host.Append(logName(r.name), r.org, extensions.Entry{Seq: c.last + 1, ID: newID(), Data: string(data)}); err != nil {
		return err
	}
	c.last++
	c.msgs, c.seqs = append(c.msgs, m), append(c.seqs, c.last)
	return nil
}

func size(m msg) int {
	n := len(m.Text) + 64
	for _, c := range m.Calls {
		n += len(c.Args) + len(c.Name) + 32
	}
	return n
}

// window is the part of the conversation the model is shown: the newest turns that fit, starting at a
// message to the chief so no tool result is left without its call. cut is where it starts, and total how
// much the whole conversation is.
func window(msgs []msg) (view []msg, cut, total int) {
	for _, m := range msgs {
		total += size(m)
	}
	used := 0
	start := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		used += size(msgs[i])
		if used > windowBytes {
			break
		}
		start = i
	}
	for start < len(msgs) && msgs[start].Role != "user" {
		start++
	}
	if start == len(msgs) {
		// One turn is bigger than the window: show all of the last one.
		start = 0
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" {
				start = i
				break
			}
		}
	}
	return msgs[start:], start, total
}

// turn gives the model one message and runs what follows, until it has nothing more to say or do. It
// returns why the model could not answer, when it could not. A turn the server stopped in the middle of
// is carried on from the log: a tool call that was cut off is made again when it only reads, and is
// otherwise not made again, and the model is told.
func (r *runner) turn(ctx context.Context, j job, token string) (failed string, err error) {
	st, err := r.e.get(r.org, r.name)
	if err != nil {
		return "", err
	}
	c, err := r.load()
	if err != nil {
		return "", err
	}
	resumed := len(c.msgs)
	if !slices.ContainsFunc(c.msgs, func(m msg) bool { return m.Role == "user" && m.Job == j.ID }) {
		if err := r.add(c, msg{Role: "user", Job: j.ID, Text: j.Text}); err != nil {
			return "", err
		}
	}
	model, key, err := r.e.config(st)
	if err != nil {
		return err.Error(), nil
	}
	system, given := systemPrompt(r.org, st), st.tools()
	defs := toolsFor(given)
	for step := 0; step < maxSteps; step++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		last := c.msgs[len(c.msgs)-1]
		if last.Role == "assistant" && len(last.Calls) == 0 {
			return "", nil
		}
		ai := lastIndex(c.msgs, "assistant")
		if ai >= 0 && len(c.msgs[ai].Calls) > 0 {
			answered := map[string]bool{}
			for _, m := range c.msgs[ai+1:] {
				if m.Role == "tool" {
					answered[m.Call] = true
				}
			}
			var open []call
			for _, cl := range c.msgs[ai].Calls {
				if !answered[cl.ID] {
					open = append(open, cl)
				}
			}
			if len(open) > 0 {
				for _, cl := range open {
					res := r.runTool(ctx, c, ai < resumed, st, given, token, cl)
					if res == nil {
						return "", ctx.Err()
					}
					if err := r.add(c, *res); err != nil {
						return "", err
					}
				}
				continue
			}
		}
		view, cut, total := window(c.msgs)
		if cut > 0 && total > 2*windowBytes {
			if err := r.e.host.Trim(logName(r.name), r.org, c.seqs[cut]); err != nil {
				r.log().Warn("chief: its old conversation was not cut", "err", err)
			}
		}
		out, err := r.e.chat(ctx, model, key, system, view, defs)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return err.Error(), nil
		}
		if err := r.add(c, msg{Role: "assistant", Text: out.Text, Calls: out.Calls}); err != nil {
			return "", err
		}
	}
	return "", r.add(c, msg{Role: "assistant", Text: fmt.Sprintf("(stopped after %d steps without finishing)", maxSteps)})
}

func lastIndex(msgs []msg, role string) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == role {
			return i
		}
	}
	return -1
}

// runTool makes one call, and returns what the model is told of it; nil when ctx ended before it had an
// answer, so the call is not recorded as made.
func (r *runner) runTool(ctx context.Context, c *convo, resumed bool, st chief, given []string, token string, cl call) *msg {
	res := &msg{Role: "tool", Call: cl.ID, Name: cl.Name}
	switch {
	case !slices.Contains(given, cl.Name):
		res.Text, res.Failed = "no such tool: "+cl.Name, true
	case resumed && !isSafe(cl.Name):
		res.Text, res.Failed = "This call was cut off when the server stopped, and may or may not have run. It was not run again; check before repeating it.", true
	default:
		out, err := r.e.call(ctx, "Bearer "+token, r.org, st, tool{Tool: cl.Name, Args: cl.Args})
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			res.Text, res.Failed = "refused: "+err.Error(), true
		} else {
			res.Text = out
		}
		// What a tool returns goes in the conversation, which the model reads whole each time.
		res.Text = shorten(res.Text)
	}
	return res
}

// transcript is the conversation as people read it.
func (c *convo) transcript() []agents.Message {
	var out []agents.Message
	results := map[string]msg{}
	for _, m := range c.msgs {
		if m.Role == "tool" {
			results[m.Call] = m
		}
	}
	for _, m := range c.msgs {
		switch m.Role {
		case "user":
			out = append(out, agents.Message{Role: "user", Text: m.Text, Time: m.At})
		case "assistant":
			if m.Text != "" {
				out = append(out, agents.Message{Role: "assistant", Text: m.Text, Time: m.At})
			}
			for _, cl := range m.Calls {
				t := &agents.Tool{Name: cl.Name, Input: string(cl.Args)}
				if res, ok := results[cl.ID]; ok {
					t.Result, t.Failed = res.Text, res.Failed
				}
				out = append(out, agents.Message{Role: "tool", Time: m.At, Tool: t})
			}
		}
	}
	return out
}

// closing is what ends a turn that did not finish so the conversation is one a model accepts again: a
// result for each call that has none, saying it was not run, and a note of why.
func closing(msgs []msg, why string) []msg {
	if len(msgs) == 0 {
		return nil
	}
	var out []msg
	if ai := lastIndex(msgs, "assistant"); ai >= 0 {
		answered := map[string]bool{}
		for _, m := range msgs[ai+1:] {
			if m.Role == "tool" {
				answered[m.Call] = true
			}
		}
		for _, cl := range msgs[ai].Calls {
			if !answered[cl.ID] {
				out = append(out, msg{Role: "tool", Call: cl.ID, Name: cl.Name, Failed: true, Text: "Not run: " + why})
			}
		}
	}
	if last := msgs[len(msgs)-1]; len(out) > 0 || last.Role != "assistant" || len(last.Calls) > 0 {
		out = append(out, msg{Role: "assistant", Text: "(stopped without an answer: " + why + ")"})
	}
	return out
}

// repair appends what closes a turn that did not finish.
func (r *runner) repair(why string) {
	c, err := r.load()
	if err != nil {
		return
	}
	for _, m := range closing(c.msgs, why) {
		if err := r.add(c, m); err != nil {
			r.log().Warn("chief: a turn that did not finish was not closed", "err", err)
			return
		}
	}
}

// shorten keeps the start and the end of a result bigger than maxResult, which is where tools put what the
// model reads on from (a note, or the cursor of a read), cutting only between characters.
func shorten(s string) string {
	if len(s) <= maxResult {
		return s
	}
	head, tail := maxResult/4, maxResult-maxResult/4
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	cut := len(s) - tail
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[:head] + "\n… (the middle is cut: more than the conversation keeps of one result)\n" + s[cut:]
}
