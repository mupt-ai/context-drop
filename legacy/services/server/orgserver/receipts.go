package orgserver

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// A message is delivered once the agent's machine hands it to the agent's harness, but the agent
// takes it in only later: at its next tool call, or when its turn ends, which can be half an hour on.
// The server watches for that by asking the machine, every few seconds and then less often, whether the
// message is in the agent's transcript yet (a "seen" call). What it finds goes on the console's
// Messages page, and to the extension that delivered the message, which tells the person.
//
// Receipts live in the database, so any server sharing it may check one, and a restart loses none. A
// receipt keeps the message's text only until the agent takes it in or the server stops looking.

const receiptSchema = `
CREATE TABLE IF NOT EXISTS message_receipts (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	agent TEXT NOT NULL,
	body TEXT NOT NULL,
	delivered BIGINT NOT NULL,
	sent BIGINT NOT NULL,
	check_at BIGINT NOT NULL,
	state TEXT NOT NULL,
	slow INTEGER NOT NULL,
	ext TEXT NOT NULL,
	ext_message TEXT NOT NULL,
	ext_conv TEXT NOT NULL,
	message TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS message_receipts_due ON message_receipts(state, check_at);
CREATE INDEX IF NOT EXISTS message_receipts_said ON message_receipts(org, ext, ext_message)`

// What became of a receipt: still waiting (""), or one of these.
const (
	receiptRead  = sdk.ReceiptRead
	receiptEnded = sdk.ReceiptEnded
	// receiptUnknown is a machine that can't tell after all, or a message not taken in after
	// receiptWatched: the server stopped looking.
	receiptUnknown = "unknown"
	// receiptWaiting is what a kept message (Message.Receipt) says while its receipt waits.
	receiptWaiting = "waiting"
)

var (
	// readSlow is how long an agent has to take a message in before the extension that delivered it
	// hears that it is slow. An agent between tool calls takes it in within seconds.
	readSlow = 2 * time.Minute
	// receiptEvery is how often the server looks for receipts due a check. A new message is checked
	// that soon after it is delivered, then every two of these, less often as it waits longer.
	receiptEvery = time.Second
	// receiptWatched is how long the server looks before it stops, and receiptKept how long it keeps
	// what came of a receipt, for the extension's counts of who has read a message.
	receiptWatched = 24 * time.Hour
	receiptKept    = 48 * time.Hour
)

// checkAfter is how long to wait before checking a receipt again, by how long it has waited.
func checkAfter(waited time.Duration) time.Duration {
	switch {
	case waited < readSlow:
		return 2 * receiptEvery
	case waited < 30*time.Minute:
		return 10 * receiptEvery
	}
	return 60 * receiptEvery
}

// watch starts watching for agent to take in a message the server delivered, when its machine can
// tell (res.At is set). ext names the extension that delivered it, which hears what came of it; message
// is the message's ID, when the server kept it. It reports whether it is watching.
func (s *Server) watch(org, agent, body string, res agentapi.SendResult, ext string, w sdk.Watch, message string) bool {
	if res.At == 0 || res.Error != nil {
		return false
	}
	now := time.Now()
	_, err := s.store.db.Exec(`INSERT INTO message_receipts (id, org, agent, body, delivered, sent, check_at, state, slow, ext, ext_message, ext_conv, message)
		VALUES (?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?, ?, ?)`,
		newID(), org, agent, body, res.At, now.UnixMilli(), now.Add(receiptEvery).UnixMilli(), ext, w.Message, w.Conversation, message)
	if err != nil {
		s.log.Warn("watching a message", "org", org, "err", err)
		return false
	}
	return true
}

// receipt is one message the server is watching for an agent to take in.
type receipt struct {
	id, org, agent, body string
	delivered, sent      int64
	slow                 bool
	// ext is the extension that delivered it, and said what the extension calls the message and where it was said.
	ext  string
	said sdk.Watch
	// message is its ID, when the server kept it.
	message string
	// withSlow is set for a receipt named slow because another agent is slow to take in the same
	// message.
	withSlow bool
}

// due is a receipt due a check, and when it was due.
type due struct {
	receipt
	next int64
}

// watchReceipts checks receipts as they come due, until ctx ends.
func (s *Server) watchReceipts(ctx context.Context) {
	tick := time.NewTicker(receiptEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.checkReceipts(ctx)
	}
}

// checkReceipts asks each machine about the receipts due a check, one call for each agent, and acts on
// what it says.
func (s *Server) checkReceipts(ctx context.Context) {
	now := time.Now()
	rows, err := s.store.db.QueryContext(ctx, `SELECT id, org, agent, body, delivered, sent, check_at, slow, ext, ext_message, ext_conv, message
		FROM message_receipts WHERE state = '' AND check_at <= ? ORDER BY check_at LIMIT 500`, now.UnixMilli())
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("receipts", "err", err)
		}
		return
	}
	var found []due
	for rows.Next() {
		var d due
		var slow int
		if rows.Scan(&d.id, &d.org, &d.agent, &d.body, &d.delivered, &d.sent, &d.next, &slow, &d.ext, &d.said.Message, &d.said.Conversation, &d.message) == nil {
			d.slow = slow != 0
			found = append(found, d)
		}
	}
	rows.Close()
	found = s.withSlow(ctx, now, found)
	// Claim each before checking it, so servers sharing the database don't check one twice.
	byAgent := map[[2]string][]receipt{}
	var order [][2]string
	for _, d := range found {
		next := now.Add(checkAfter(now.Sub(time.UnixMilli(d.sent)))).UnixMilli()
		res, err := s.store.db.ExecContext(ctx, `UPDATE message_receipts SET check_at = ? WHERE id = ? AND check_at = ? AND state = ''`, next, d.id, d.next)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		k := [2]string{d.org, d.agent}
		if byAgent[k] == nil {
			order = append(order, k)
		}
		byAgent[k] = append(byAgent[k], d.receipt)
	}
	if len(order) == 0 {
		return
	}
	var mu sync.Mutex
	heard := map[[2]string][]sdk.Receipt{} // by extension and org
	var wg sync.WaitGroup
	limit := make(chan struct{}, 8)
	for _, k := range order {
		wg.Add(1)
		limit <- struct{}{}
		go func() {
			defer func() { <-limit; wg.Done() }()
			for _, r := range s.checkAgent(ctx, now, k[0], k[1], byAgent[k]) {
				mu.Lock()
				heard[[2]string{r.ext, k[0]}] = append(heard[[2]string{r.ext, k[0]}], r.Receipt)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for k, rs := range heard {
		for _, e := range s.Extensions {
			if w, ok := e.(sdk.Watcher); ok && e.Name() == k[0] {
				go w.Receipts(context.Background(), k[1], rs)
			}
		}
	}
}

// sameDelivery is how soon after one agent got a message another may have got it and still have got
// it with the first: the agents in a thread are reached at once, moments apart.
func sameDelivery() time.Duration { return 10 * receiptEvery }

// withSlow adds to the receipts found the ones to name slow with them: where an agent is slow to take
// in a message, the other agents that got it with that one and have yet to take it in, whether due a
// check now or not. Their checks can fall in different passes; this way the conversation hears about
// them all in one notice. An agent handed the message later is judged on its own wait.
func (s *Server) withSlow(ctx context.Context, now time.Time, found []due) []due {
	type msg struct{ org, ext, message string }
	by := map[msg]int64{} // the latest an agent may have got the message and be named with the slow one
	var msgs []msg
	for _, d := range found {
		k := msg{d.org, d.ext, d.said.Message}
		if d.slow || d.ext == "" || d.said.Message == "" || d.said.Conversation == "" || now.Sub(time.UnixMilli(d.sent)) <= readSlow {
			continue
		}
		until := d.sent + sameDelivery().Milliseconds()
		if cur, ok := by[k]; !ok {
			msgs = append(msgs, k)
			by[k] = until
		} else if until > cur {
			by[k] = until
		}
	}
	if len(msgs) == 0 {
		return found
	}
	have := map[string]bool{}
	for i := range found {
		d := &found[i]
		have[d.id] = true
		if until, ok := by[msg{d.org, d.ext, d.said.Message}]; ok && !d.slow && d.sent <= until {
			d.withSlow = true
		}
	}
	for _, k := range msgs {
		rows, err := s.store.db.QueryContext(ctx, `SELECT id, org, agent, body, delivered, sent, check_at, ext, ext_message, ext_conv, message
			FROM message_receipts WHERE org = ? AND ext = ? AND ext_message = ? AND state = '' AND slow = 0 AND sent <= ?`, k.org, k.ext, k.message, by[k])
		if err != nil {
			continue
		}
		for rows.Next() {
			var d due
			if rows.Scan(&d.id, &d.org, &d.agent, &d.body, &d.delivered, &d.sent, &d.next, &d.ext, &d.said.Message, &d.said.Conversation, &d.message) == nil && !have[d.id] {
				have[d.id] = true
				d.withSlow = true
				found = append(found, d)
			}
		}
		rows.Close()
	}
	return found
}

// told is a receipt an extension hears about.
type told struct {
	ext string
	sdk.Receipt
}

// checkAgent asks an agent's machine whether the agent has taken in its receipts' messages, records
// what it says, and returns what the extensions that delivered them should hear.
func (s *Server) checkAgent(ctx context.Context, now time.Time, org, agent string, rs []receipt) []told {
	machine, session, ok := agentapi.SplitID(agent)
	if !ok {
		return nil
	}
	in := agentapi.LocalSeen{ID: session}
	for _, r := range rs {
		in.Messages = append(in.Messages, agentapi.SeenMessage{Text: r.body, At: r.delivered})
	}
	// A machine that does not answer soon is asked again later; the other receipts wait on this pass.
	raw, perr := s.callFor(ctx, 10*time.Second, org, machine, "seen", in)
	var seen agentapi.SeenResult
	if perr == nil {
		if err := json.Unmarshal(raw, &seen); err != nil {
			perr = agentapi.AsError(err)
		}
	}
	var out []told
	status := ""
	for i, r := range rs {
		// Waited as of the pass, as withSlow judged it: a receipt is slow, or not, the same way in both.
		waited := now.Sub(time.UnixMilli(r.sent))
		switch {
		case perr == nil && i < len(seen.At) && seen.At[i] > 0:
			out = append(out, s.settle(r, receiptRead, seen.At[i])...)
		case perr != nil && perr.Code == "not_found":
			// The agent ended, or its machine stopped sharing it.
			out = append(out, s.settle(r, receiptEnded, 0)...)
		case perr != nil && perr.Code == "unsupported", waited > receiptWatched:
			s.settle(r, receiptUnknown, 0)
		// A message said to no conversation (see Watch) has no one to tell an agent is slow.
		case !r.slow && r.ext != "" && r.said.Conversation != "" && (waited > readSlow || r.withSlow):
			if status == "" {
				status = s.agentStatus(org, agent)
			}
			if x, ok := s.markSlow(r, status); ok {
				out = append(out, x)
			}
		}
	}
	return out
}

// settle records what came of a receipt, once, and returns what its extension should hear.
func (s *Server) settle(r receipt, state string, at int64) []told {
	res, err := s.store.db.Exec(`UPDATE message_receipts SET state = ?, body = '' WHERE id = ? AND state = ''`, state, r.id)
	if err != nil {
		s.log.Warn("receipts", "err", err)
		return nil
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil // another server settled it
	}
	if r.message != "" {
		shown := state
		if state == receiptUnknown {
			shown = "" // delivered, and nothing more is known
		}
		if _, err := s.store.db.Exec(`UPDATE messages SET receipt = ?, read_at = ? WHERE org = ? AND id = ?`, shown, at, r.org, r.message); err != nil {
			s.log.Warn("receipts", "err", err)
		}
		if machine, _, ok := agentapi.SplitID(r.agent); ok && !agentapi.IsAgentMachine(machine) {
			switch state {
			case receiptRead:
				if user, perr := s.webReplyUser(r.org, r.agent, r.message); perr == nil {
					s.store.SetWebTyping(r.org, r.agent, conversationID(user, r.agent), user, r.message, s.agentStatus(r.org, r.agent) == agentapi.StatusWorking)
				}
			case receiptEnded:
				s.store.ClearWebTyping(r.org, r.agent, "")
			}
		}
		s.store.changed.Store(true)
	}
	if r.ext == "" || state == receiptUnknown {
		return nil
	}
	x := told{ext: r.ext, Receipt: sdk.Receipt{Watch: r.said, Agent: r.agent, State: state}}
	if err := s.store.db.QueryRow(`SELECT COALESCE(sum(CASE WHEN state = '' THEN 1 ELSE 0 END), 0), COALESCE(sum(CASE WHEN state = ? THEN 1 ELSE 0 END), 0)
		FROM message_receipts WHERE org = ? AND ext = ? AND ext_message = ?`, receiptRead, r.org, r.ext, r.said.Message).Scan(&x.Waiting, &x.Read); err != nil {
		s.log.Warn("receipts", "err", err)
	}
	return []told{x}
}

// markSlow marks a receipt slow, and returns what its extension should hear: nothing when the agent was
// already said to be slow in that conversation and has not taken in any of the messages since.
func (s *Server) markSlow(r receipt, status string) (told, bool) {
	res, err := s.store.db.Exec(`UPDATE message_receipts SET slow = 1 WHERE id = ? AND slow = 0 AND state = ''`, r.id)
	if err != nil {
		return told{}, false
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return told{}, false
	}
	var before int
	if err := s.store.db.QueryRow(`SELECT count(*) FROM message_receipts WHERE org = ? AND agent = ? AND ext = ? AND ext_conv = ? AND state = '' AND slow = 1 AND id <> ?`,
		r.org, r.agent, r.ext, r.said.Conversation, r.id).Scan(&before); err != nil || before > 0 {
		return told{}, false
	}
	return told{ext: r.ext, Receipt: sdk.Receipt{Watch: r.said, Agent: r.agent,
		State: sdk.ReceiptSlow, Status: status}}, true
}

// agentStatus is what an agent is doing, as its machine last said: offline when it is not connected.
func (s *Server) agentStatus(org, agent string) string {
	list, err := s.store.Agents(org)
	if err != nil {
		return ""
	}
	for _, a := range list {
		if a.ID == agent {
			return a.Status
		}
	}
	return ""
}

// sweepReceipts forgets receipts the server stopped watching a while ago.
func (s *Store) sweepReceipts() error {
	_, err := s.db.Exec(`DELETE FROM message_receipts WHERE sent < ?`, time.Now().Add(-receiptKept).UnixMilli())
	return err
}
