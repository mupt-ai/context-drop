package orgserver

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// A message is delivered once the agent's machine hands it to the agent's harness, but the agent
// takes it in only later: at its next tool call, or when its turn ends, which can be half an hour on.
// The server watches for that by asking the machine, every few seconds and then less often, whether the
// message is in the agent's transcript yet (a "seen" call). What it finds goes on the console's
// Messages page, and to the extension that delivered the message, such as Slack, which tells the person.
//
// Receipts live in the database, so any server sharing it may check one, and a restart loses none. A
// receipt keeps the message's text only until the agent takes it in or the server stops looking.

const receiptSchema = `
CREATE TABLE IF NOT EXISTS receipts (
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
	message TEXT NOT NULL,
	conv TEXT NOT NULL,
	chat TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS receipts_due ON receipts(state, check_at);
CREATE INDEX IF NOT EXISTS receipts_message ON receipts(org, ext, message)`

// What became of a receipt: still waiting (""), or one of these.
const (
	receiptRead  = extensions.ReceiptRead
	receiptEnded = extensions.ReceiptEnded
	// receiptUnknown is a machine that can't tell after all, or a message not taken in after
	// receiptWatched: the server stopped looking.
	receiptUnknown = "unknown"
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

// nextCheck is when to check a receipt sent at sent again, after a check at now. Checks fall on a grid
// counted from sent, so receipts sent at the same moment, such as one message's to each agent in a
// conversation, come due together, are checked in the same pass, and are found slow in the same pass:
// the extension hears of every slow agent at once, and tells the conversation once. Every step is a
// whole number of the first, so the grid holds as checks grow further apart.
func nextCheck(sent, now time.Time) time.Time {
	waited := max(now.Sub(sent), 0)
	step := checkAfter(waited)
	return sent.Add((waited/step + 1) * step)
}

// watch starts watching for agent to take in a message the server delivered, when its machine can
// tell (res.At is set). ext names the extension that delivered it, which hears what came of it; chat
// is the message's ID on the Messages page. It reports whether it is watching.
func (s *Server) watch(org, agent, body string, res pool.SendResult, ext string, w extensions.Watch, chat string) bool {
	if res.At == 0 || res.Error != nil {
		return false
	}
	now := time.Now()
	_, err := s.store.db.Exec(`INSERT INTO receipts (id, org, agent, body, delivered, sent, check_at, state, slow, ext, message, conv, chat)
		VALUES (?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?, ?, ?)`,
		newID(), org, agent, body, res.At, now.UnixMilli(), now.Add(receiptEvery).UnixMilli(), ext, w.Message, w.Conversation, chat)
	if err != nil {
		s.log.Warn("watching a message", "org", org, "err", err)
		return false
	}
	if ext != "" && w.Message != "" {
		s.alignReceipts(org, ext, w.Message, now)
	}
	return true
}

// alignReceipts has the receipts of one message an extension delivered to several agents count as sent
// when the first agent got it, and come due together. The agents get it one after another, or at once
// from several goroutines, a moment apart; aligned, they are checked in the same pass from then on
// (nextCheck), found slow in the same pass, and the conversation hears of them in one notice. Each
// delivery aligns after it is recorded, so the last one to finish sees them all. Only receipts sent
// lately count, so an agent handed the message much later still has its time to take it in.
func (s *Server) alignReceipts(org, ext, message string, now time.Time) {
	since := now.Add(-readSlow / 2).UnixMilli()
	const these = `org = ? AND ext = ? AND message = ? AND state = '' AND sent >= ?`
	if _, err := s.store.db.Exec(`UPDATE receipts SET
			sent = (SELECT min(sent) FROM receipts WHERE `+these+`),
			check_at = (SELECT min(check_at) FROM receipts WHERE `+these+`)
		WHERE `+these,
		org, ext, message, since, org, ext, message, since, org, ext, message, since); err != nil {
		s.log.Warn("watching a message", "org", org, "err", err)
	}
}

// receipt is one message the server is watching for an agent to take in.
type receipt struct {
	id, org, agent, body string
	delivered, sent      int64
	slow                 bool
	ext, message, conv   string
	chat                 string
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
	rows, err := s.store.db.QueryContext(ctx, `SELECT id, org, agent, body, delivered, sent, check_at, slow, ext, message, conv, chat
		FROM receipts WHERE state = '' AND check_at <= ? ORDER BY check_at, org, ext, message, sent, id LIMIT ?`, now.UnixMilli(), receiptBatch)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("receipts", "err", err)
		}
		return
	}
	var found []dueReceipt
	for rows.Next() {
		var d dueReceipt
		var slow int
		if rows.Scan(&d.id, &d.org, &d.agent, &d.body, &d.delivered, &d.sent, &d.next, &slow, &d.ext, &d.message, &d.conv, &d.chat) == nil {
			d.slow = slow != 0
			found = append(found, d)
		}
	}
	rows.Close()
	found = wholeGroups(found)
	byAgent := map[[2]string][]receipt{}
	var order [][2]string
	for _, r := range s.claimReceipts(ctx, found, now) {
		k := [2]string{r.org, r.agent}
		if byAgent[k] == nil {
			order = append(order, k)
		}
		byAgent[k] = append(byAgent[k], r)
	}
	if len(order) == 0 {
		return
	}
	var mu sync.Mutex
	heard := map[[2]string][]extensions.Receipt{} // by extension and org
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
			if w, ok := e.(extensions.Watcher); ok && e.Name() == k[0] {
				go w.Receipts(context.Background(), k[1], rs)
			}
		}
	}
}

// dueReceipt is a receipt due a check, and when it was due.
type dueReceipt struct {
	receipt
	next int64
}

// receiptBatch is the most receipts one pass checks.
const receiptBatch = 500

// wholeGroups leaves out of a full batch the receipts of its last message, which the limit may have cut
// in two: they all come due in the next pass, so the message's agents are still judged together. A
// batch that is one message's receipts and nothing else is kept as it is, or it would never be checked.
func wholeGroups(found []dueReceipt) []dueReceipt {
	if len(found) < receiptBatch {
		return found
	}
	last := found[len(found)-1]
	cut := len(found)
	for cut > 0 && sameMessage(found[cut-1], last) {
		cut--
	}
	if cut == 0 {
		return found
	}
	return found[:cut]
}

// sameMessage reports whether two due receipts are for one message, sent and due together.
func sameMessage(a, b dueReceipt) bool {
	return a.ext != "" && a.message != "" && a.org == b.org && a.ext == b.ext && a.message == b.message && a.sent == b.sent && a.next == b.next
}

// claimReceipts claims receipts due a check before they are checked, so servers sharing the database
// don't check one twice, and returns those this server claimed. The receipts of one message, which come
// due together (alignReceipts), are claimed together: one server checks them all in one pass, finds
// every agent slow to take the message in at once, and the conversation hears of them in one notice.
// Whoever claims the group's first receipt by ID claims the rest; a server that loses it leaves them all.
func (s *Server) claimReceipts(ctx context.Context, found []dueReceipt, now time.Time) []receipt {
	type key struct {
		org, ext, message, id string
		sent, next            int64
	}
	groups := map[key][]dueReceipt{}
	var order []key
	for _, d := range found {
		k := key{org: d.org, ext: d.ext, message: d.message, sent: d.sent, next: d.next}
		if d.ext == "" || d.message == "" {
			k = key{id: d.id}
		}
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], d)
	}
	claim := func(d dueReceipt) bool {
		next := nextCheck(time.UnixMilli(d.sent), now).UnixMilli()
		res, err := s.store.db.ExecContext(ctx, `UPDATE receipts SET check_at = ? WHERE id = ? AND check_at = ? AND state = ''`, next, d.id, d.next)
		if err != nil {
			return false
		}
		n, _ := res.RowsAffected()
		return n == 1
	}
	var out []receipt
	for _, k := range order {
		group := groups[k]
		slices.SortFunc(group, func(a, b dueReceipt) int { return strings.Compare(a.id, b.id) })
		if !claim(group[0]) {
			continue
		}
		out = append(out, group[0].receipt)
		for _, d := range group[1:] {
			if claim(d) {
				out = append(out, d.receipt)
			}
		}
	}
	return out
}

// told is a receipt an extension hears about.
type told struct {
	ext string
	extensions.Receipt
}

// checkAgent asks an agent's machine whether the agent has taken in its receipts' messages, records
// what it says, and returns what the extensions that delivered them should hear. How long a message
// has waited is counted to now, when the pass began, not to when the machine answered: agents checked
// in the same pass are judged at the same moment, however long each machine took.
func (s *Server) checkAgent(ctx context.Context, now time.Time, org, agent string, rs []receipt) []told {
	machine, session, ok := pool.SplitID(agent)
	if !ok {
		return nil
	}
	in := pool.LocalSeen{ID: session}
	for _, r := range rs {
		in.Messages = append(in.Messages, pool.SeenMessage{Text: r.body, At: r.delivered})
	}
	// A machine that does not answer soon is asked again later; the other receipts wait on this pass.
	raw, perr := s.callFor(ctx, 10*time.Second, org, machine, "seen", in)
	var seen pool.SeenResult
	if perr == nil {
		if err := json.Unmarshal(raw, &seen); err != nil {
			perr = pool.AsError(err)
		}
	}
	var out []told
	status := ""
	for i, r := range rs {
		waited := now.Sub(time.UnixMilli(r.sent))
		switch {
		case perr == nil && i < len(seen.At) && seen.At[i] > 0:
			out = append(out, s.settle(r, receiptRead, seen.At[i])...)
		case perr != nil && perr.Code == "not_found":
			// The agent ended, or its machine stopped sharing it.
			out = append(out, s.settle(r, receiptEnded, 0)...)
		case perr != nil && perr.Code == "unsupported", waited > receiptWatched:
			s.settle(r, receiptUnknown, 0)
		case !r.slow && r.ext != "" && waited > readSlow:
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
	res, err := s.store.db.Exec(`UPDATE receipts SET state = ?, body = '' WHERE id = ? AND state = ''`, state, r.id)
	if err != nil {
		s.log.Warn("receipts", "err", err)
		return nil
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil // another server settled it
	}
	if r.chat != "" {
		shown := state
		if state == receiptUnknown {
			shown = "" // delivered, and nothing more is known
		}
		if _, err := s.store.db.Exec(`UPDATE chat_messages SET receipt = ?, read_at = ? WHERE org = ? AND id = ?`, shown, at, r.org, r.chat); err != nil {
			s.log.Warn("receipts", "err", err)
		}
		s.store.changed.Store(true)
	}
	if r.ext == "" || state == receiptUnknown {
		return nil
	}
	x := told{ext: r.ext, Receipt: extensions.Receipt{Watch: extensions.Watch{Message: r.message, Conversation: r.conv}, Agent: r.agent, State: state}}
	if err := s.store.db.QueryRow(`SELECT COALESCE(sum(CASE WHEN state = '' THEN 1 ELSE 0 END), 0), COALESCE(sum(CASE WHEN state = ? THEN 1 ELSE 0 END), 0)
		FROM receipts WHERE org = ? AND ext = ? AND message = ?`, receiptRead, r.org, r.ext, r.message).Scan(&x.Waiting, &x.Read); err != nil {
		s.log.Warn("receipts", "err", err)
	}
	return []told{x}
}

// markSlow marks a receipt slow, and returns what its extension should hear: nothing when the agent was
// already said to be slow in that conversation and has not taken in any of the messages since.
func (s *Server) markSlow(r receipt, status string) (told, bool) {
	res, err := s.store.db.Exec(`UPDATE receipts SET slow = 1 WHERE id = ? AND slow = 0 AND state = ''`, r.id)
	if err != nil {
		return told{}, false
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return told{}, false
	}
	var before int
	if err := s.store.db.QueryRow(`SELECT count(*) FROM receipts WHERE org = ? AND agent = ? AND ext = ? AND conv = ? AND state = '' AND slow = 1 AND id <> ?`,
		r.org, r.agent, r.ext, r.conv, r.id).Scan(&before); err != nil || before > 0 {
		return told{}, false
	}
	return told{ext: r.ext, Receipt: extensions.Receipt{Watch: extensions.Watch{Message: r.message, Conversation: r.conv}, Agent: r.agent,
		State: extensions.ReceiptSlow, Status: status}}, true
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
	_, err := s.db.Exec(`DELETE FROM receipts WHERE sent < ?`, time.Now().Add(-receiptKept).UnixMilli())
	return err
}
