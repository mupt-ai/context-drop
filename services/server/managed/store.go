package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"contextdrop.dev/context-drop/services/server/db"
)

// Each org's policy has a row, which every change to its ledger locks first, so changes to one org's
// ledger happen one at a time on every server sharing the database. A hold is a row under the org and
// the ID its caller gave it, which is how the same call is never held twice. usage is what each org has
// spent and holds open on each meter, by month.
const schema = `
CREATE TABLE IF NOT EXISTS managed_policies (
	org TEXT PRIMARY KEY,
	data TEXT NOT NULL,
	by_whom TEXT NOT NULL,
	at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS managed_usage (
	org TEXT NOT NULL,
	meter TEXT NOT NULL,
	period TEXT NOT NULL,
	spent BIGINT NOT NULL,
	held BIGINT NOT NULL,
	PRIMARY KEY (org, meter, period)
);
CREATE TABLE IF NOT EXISTS managed_holds (
	org TEXT NOT NULL,
	id TEXT NOT NULL,
	meter TEXT NOT NULL,
	period TEXT NOT NULL,
	amount BIGINT NOT NULL,
	cost BIGINT NOT NULL,
	state TEXT NOT NULL,
	ref TEXT NOT NULL,
	at BIGINT NOT NULL,
	PRIMARY KEY (org, id)
);
CREATE INDEX IF NOT EXISTS managed_holds_state ON managed_holds(state, at);
CREATE TABLE IF NOT EXISTS managed_sent (
	org TEXT NOT NULL,
	id TEXT NOT NULL,
	PRIMARY KEY (org, id)
)`

// A hold's states. An open hold is a call being made; a settled one cost what it says; a charged one is
// counted at its whole amount until a cost source says otherwise; a cancelled one was never made.
const (
	open      = "open"
	settled   = "settled"
	charged   = "charged"
	cancelled = "cancelled"
)

// Store is the managed policies and ledger, in the server's database.
type Store struct {
	db *db.DB
	// now is the clock, for tests.
	now func() time.Time
}

// Open makes the tables if they are not there yet.
func Open(d *db.DB) (*Store, error) {
	if err := d.Migrate(schema); err != nil {
		return nil, err
	}
	return &Store{db: d, now: time.Now}, nil
}

// Policy is the org's policy, and whether it has one.
func (s *Store) Policy(ctx context.Context, org string) (Policy, bool, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM managed_policies WHERE org = ?`, org).Scan(&data)
	if db.NoRows(err) {
		return Policy{}, false, nil
	}
	if err != nil {
		return Policy{}, false, err
	}
	var p Policy
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		return Policy{}, false, err
	}
	return p, true, nil
}

// SetPolicy gives an org its policy, for the operator named by. It waits for any change to the org's
// ledger, so a hold is checked against one policy or the other, never half of each.
func (s *Store) SetPolicy(ctx context.Context, org string, p Policy, by string) error {
	if org == "" {
		return errors.New("a policy is for an org")
	}
	if err := p.check(); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		_, err := tx.Exec(`INSERT INTO managed_policies VALUES (?, ?, ?, ?) ON CONFLICT (org) DO UPDATE SET data = excluded.data, by_whom = excluded.by_whom, at = excluded.at`,
			org, string(raw), by, s.now().UTC().Format(time.RFC3339Nano))
		return err
	})
}

// UpdatePolicy changes the org's policy as change says, for the operator named by, with its row locked
// throughout, so a change made at the same moment by someone else is kept, not written over. An org with
// no policy starts from none: everything off.
func (s *Store) UpdatePolicy(ctx context.Context, org string, change func(*Policy), by string) error {
	if org == "" {
		return errors.New("a policy is for an org")
	}
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		// A row to lock, for an org that has none yet: two first changes then wait for each other too.
		if _, err := tx.Exec(`INSERT INTO managed_policies VALUES (?, '{}', ?, ?) ON CONFLICT (org) DO NOTHING`,
			org, by, s.now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		p, _, err := locked(tx, org)
		if err != nil {
			return err
		}
		change(&p)
		if err := p.check(); err != nil {
			return err
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE managed_policies SET data = ?, by_whom = ?, at = ? WHERE org = ?`, string(raw), by, s.now().UTC().Format(time.RFC3339Nano), org)
		return err
	})
}

// locked reads the org's policy in tx and holds its row until tx ends. An org with no policy has no
// ledger: found is false.
func locked(tx *db.Tx, org string) (p Policy, found bool, err error) {
	var data string
	err = tx.QueryRow(`SELECT data FROM managed_policies WHERE org = ?`+tx.ForUpdate(), org).Scan(&data)
	if db.NoRows(err) {
		return Policy{}, false, nil
	}
	if err != nil {
		return Policy{}, false, err
	}
	return p, true, json.Unmarshal([]byte(data), &p)
}

// adjust changes what the org has spent and holds on a meter in a month.
func adjust(tx *db.Tx, org string, m Meter, period string, spent, held int64) error {
	if _, err := tx.Exec(`INSERT INTO managed_usage VALUES (?, ?, ?, 0, 0) ON CONFLICT (org, meter, period) DO NOTHING`, org, string(m), period); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE managed_usage SET spent = spent + ?, held = held + ? WHERE org = ? AND meter = ? AND period = ?`, spent, held, org, string(m), period)
	return err
}

// Hold holds amount on the org's meter for the call named id, before the call is made: millionths of a
// dollar for a model call, seconds for a computer. It is refused unless the org's policy is on, the org
// has fewer holds open on the meter than it may, and what it has spent and holds this month, with this,
// is within its cap. A call held already is refused with ErrDuplicate, whatever became of it: the
// caller must not make it again.
func (s *Store) Hold(ctx context.Context, org string, m Meter, id string, amount int64) error {
	_, err := s.hold(ctx, org, m, id, amount, false)
	return err
}

// HoldUpTo is Hold for a call whose cost is known only once it ends, such as a message's time on a
// computer: it holds most, or what is left of the org's cap this month where that is less, and returns
// what it held. It is refused, as Hold is, once nothing is left. The call may cost more than was held,
// and is settled at what it cost.
func (s *Store) HoldUpTo(ctx context.Context, org string, m Meter, id string, most int64) (int64, error) {
	return s.hold(ctx, org, m, id, most, true)
}

func (s *Store) hold(ctx context.Context, org string, m Meter, id string, amount int64, upTo bool) (int64, error) {
	switch {
	case !m.valid():
		return 0, fmt.Errorf("no meter named %q", m)
	case id == "":
		return 0, errors.New("a hold is named by its call")
	case amount <= 0:
		return 0, errors.New("a hold is for more than nothing")
	}
	err := s.db.InTx(ctx, func(tx *db.Tx) error {
		p, found, err := locked(tx, org)
		if err != nil {
			return err
		}
		if !found || !p.Enabled {
			return ErrNotEnabled
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM managed_holds WHERE org = ? AND id = ?`, org, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrDuplicate
		}
		capacity, most := p.limits(m)
		if err := tx.QueryRow(`SELECT COUNT(*) FROM managed_holds WHERE org = ? AND meter = ? AND state = ?`, org, string(m), open).Scan(&n); err != nil {
			return err
		}
		if n >= most {
			return fmt.Errorf("%w (%d of %d)", ErrBusy, n, most)
		}
		now := s.now()
		period := Period(now)
		var spent, held int64
		err = tx.QueryRow(`SELECT spent, held FROM managed_usage WHERE org = ? AND meter = ? AND period = ?`, org, string(m), period).Scan(&spent, &held)
		if err != nil && !db.NoRows(err) {
			return err
		}
		if left := capacity - spent - held; upTo && left > 0 && left < amount {
			amount = left
		}
		if spent+held+amount > capacity || amount > capacity {
			return fmt.Errorf("%w: %d spent and %d held of %d, and this call holds %d", ErrOverCap, spent, held, capacity, amount)
		}
		if _, err := tx.Exec(`INSERT INTO managed_holds VALUES (?, ?, ?, ?, ?, 0, ?, '', ?)`, org, id, string(m), period, amount, open, now.UnixMilli()); err != nil {
			if db.Duplicate(err) {
				return ErrDuplicate
			}
			return err
		}
		return adjust(tx, org, m, period, 0, amount)
	})
	if err != nil {
		return 0, err
	}
	return amount, nil
}

// hold is a hold as the ledger has it.
type hold struct {
	meter         Meter
	period, state string
	amount, cost  int64
	ref           string
}

func find(tx *db.Tx, org, id string) (hold, error) {
	var h hold
	var m string
	err := tx.QueryRow(`SELECT meter, period, state, amount, cost, ref FROM managed_holds WHERE org = ? AND id = ?`, org, id).
		Scan(&m, &h.period, &h.state, &h.amount, &h.cost, &h.ref)
	if db.NoRows(err) {
		return h, ErrNoHold
	}
	h.meter = Meter(m)
	return h, err
}

// change runs fn on the org's hold id with the org's ledger locked.
func (s *Store) change(ctx context.Context, org, id string, fn func(tx *db.Tx, h hold) error) error {
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		if _, found, err := locked(tx, org); err != nil {
			return err
		} else if !found {
			return ErrNoHold
		}
		h, err := find(tx, org, id)
		if err != nil {
			return err
		}
		return fn(tx, h)
	})
}

func setState(tx *db.Tx, org, id, state string, cost int64, ref string) error {
	_, err := tx.Exec(`UPDATE managed_holds SET state = ?, cost = ?, ref = ? WHERE org = ? AND id = ?`, state, cost, ref, org, id)
	return err
}

// Settle records what the call held as id cost, which may be more than it held: a call that ran over is
// counted at what it cost, and the org's next holds are refused sooner. ref is the provider's name for the
// call, kept for reconciling. A hold charged in full is put right; one settled already is left as it is
// when the cost is the same, and refused with ErrConflict when not. Settling is recorded whatever the
// org's policy now says: what was spent was spent.
func (s *Store) Settle(ctx context.Context, org string, m Meter, id string, cost int64, ref string) error {
	if !m.valid() {
		return fmt.Errorf("no meter named %q", m)
	}
	if cost < 0 || cost > m.most() {
		// One call costing more than a month's most is a wrong report; refused, the hold stays as it was.
		return fmt.Errorf("a %s call costs between 0 and %d", m, m.most())
	}
	return s.change(ctx, org, id, func(tx *db.Tx, h hold) error {
		if h.meter != m {
			return fmt.Errorf("%w: it is a %s hold", ErrConflict, h.meter)
		}
		ref = firstOf(ref, h.ref)
		switch h.state {
		case open:
			if err := adjust(tx, org, m, h.period, cost, -h.amount); err != nil {
				return err
			}
		case charged:
			if err := adjust(tx, org, m, h.period, cost-h.amount, 0); err != nil {
				return err
			}
		case settled:
			if h.cost == cost {
				return nil
			}
			return fmt.Errorf("%w: at %d, not %d", ErrConflict, h.cost, cost)
		default:
			return fmt.Errorf("%w: it was never made", ErrConflict)
		}
		return setState(tx, org, id, settled, cost, ref)
	})
}

// Charge counts an open hold at its whole amount, for a call whose cost is not known: its answer was cut
// off, or nothing reported what it cost. ref, if known, is the provider's name for it, which Reconcile asks
// a cost source about. A hold settled or charged already is left as it is.
func (s *Store) Charge(ctx context.Context, org, id, ref string) error {
	return s.change(ctx, org, id, func(tx *db.Tx, h hold) error {
		switch h.state {
		case open:
			if err := adjust(tx, org, h.meter, h.period, h.amount, -h.amount); err != nil {
				return err
			}
			return setState(tx, org, id, charged, h.amount, firstOf(ref, h.ref))
		case charged:
			if ref != "" && h.ref == "" {
				return setState(tx, org, id, charged, h.cost, ref)
			}
			return nil
		case settled:
			return nil
		}
		return fmt.Errorf("%w: it was never made", ErrConflict)
	})
}

// Cancel gives back an open hold whose call was never made: nothing was sent. A call that may have
// been sent is charged, not cancelled.
func (s *Store) Cancel(ctx context.Context, org, id string) error {
	return s.change(ctx, org, id, func(tx *db.Tx, h hold) error {
		switch h.state {
		case cancelled:
			return nil
		case open:
			if err := adjust(tx, org, h.meter, h.period, 0, -h.amount); err != nil {
				return err
			}
			return setState(tx, org, id, cancelled, 0, h.ref)
		}
		return ErrNotOpen
	})
}

// Expire charges every hold still open that was made before before: whoever held it went away without
// settling it, so the call may have been made. It returns how many it charged.
func (s *Store) Expire(ctx context.Context, before time.Time) (int, error) {
	stale, err := s.holds(ctx, `SELECT org, id, meter, ref FROM managed_holds WHERE state = ? AND at < ?`, open, before.UnixMilli())
	if err != nil {
		return 0, err
	}
	n := 0
	for _, h := range stale {
		if err := s.Charge(ctx, h.Org, h.ID, ""); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// CostSource says what a call cost, from the provider's own records: known is false while it has no
// record of the call. It is asked as the org, so it finds only that org's calls.
type CostSource interface {
	Cost(ctx context.Context, org string, m Meter, ref string) (cost int64, known bool, err error)
}

// Reconcile settles the holds charged in full that name the provider's call, at what source says they
// cost. A hold it has no record of stays charged. It returns how many it settled, and the first error.
func (s *Store) Reconcile(ctx context.Context, source CostSource) (int, error) {
	pending, err := s.holds(ctx, `SELECT org, id, meter, ref FROM managed_holds WHERE state = ? AND ref <> ''`, charged)
	if err != nil {
		return 0, err
	}
	n := 0
	var first error
	for _, h := range pending {
		cost, known, err := source.Cost(ctx, h.Org, h.Meter, h.Ref)
		if err == nil && known {
			err = s.Settle(ctx, h.Org, h.Meter, h.ID, cost, h.Ref)
		}
		if err != nil {
			first = errors.Join(first, fmt.Errorf("%s hold %s: %w", h.Org, h.ID, err))
			continue
		}
		if known {
			n++
		}
	}
	return n, first
}

// Held is a hold as Expire and Reconcile list them.
type Held struct {
	Org, ID, Ref string
	Meter        Meter
}

func (s *Store) holds(ctx context.Context, q string, args ...any) ([]Held, error) {
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Held
	for rows.Next() {
		var h Held
		var m string
		if err := rows.Scan(&h.Org, &h.ID, &m, &h.Ref); err != nil {
			return nil, err
		}
		h.Meter = Meter(m)
		out = append(out, h)
	}
	return out, rows.Err()
}

// Use is what an org has spent and holds on a meter in a month, against what it may.
type Use struct {
	Spent int64 `json:"spent"`
	Held  int64 `json:"held"`
	Cap   int64 `json:"cap"`
	// Open is how many holds are open now, and MaxOpen how many may be.
	Open    int `json:"open"`
	MaxOpen int `json:"max_open"`
	// Charged is how many holds are counted in full until their cost is known.
	Charged int `json:"charged"`
}

// Usage is what the org has spent and holds on each meter in the month period, under its policy p.
func (s *Store) Usage(ctx context.Context, org, period string, p Policy) (map[Meter]Use, error) {
	out := map[Meter]Use{}
	for _, m := range []Meter{Model, Sandbox} {
		var u Use
		u.Cap, u.MaxOpen = p.limits(m)
		err := s.db.QueryRowContext(ctx, `SELECT spent, held FROM managed_usage WHERE org = ? AND meter = ? AND period = ?`, org, string(m), period).Scan(&u.Spent, &u.Held)
		if err != nil && !db.NoRows(err) {
			return nil, err
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM managed_holds WHERE org = ? AND meter = ? AND state = ?`, org, string(m), open).Scan(&u.Open); err != nil {
			return nil, err
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM managed_holds WHERE org = ? AND meter = ? AND period = ? AND state = ?`, org, string(m), period, charged).Scan(&u.Charged); err != nil {
			return nil, err
		}
		out[m] = u
	}
	return out, nil
}

func firstOf(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// Spent is a hold settled at more than nothing, for passing on to whoever bills the org for it: At is
// when it was held, which is the month it is counted in.
type Spent struct {
	Org, ID string
	Cost    int64
	At      time.Time
}

// Unsent is up to n holds on m settled at more than nothing and not yet marked sent, the oldest first:
// every org's, or only org's when it is given. A hold charged in full, whose cost is not known, is never
// among them.
func (s *Store) Unsent(ctx context.Context, m Meter, org string, n int) ([]Spent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.org, h.id, h.cost, h.at FROM managed_holds h
		WHERE h.meter = ? AND h.state = ? AND h.cost > 0 AND (? = '' OR h.org = ?)
		AND NOT EXISTS (SELECT 1 FROM managed_sent x WHERE x.org = h.org AND x.id = h.id)
		ORDER BY h.at LIMIT ?`, string(m), settled, org, org, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Spent
	for rows.Next() {
		var sp Spent
		var at int64
		if err := rows.Scan(&sp.Org, &sp.ID, &sp.Cost, &at); err != nil {
			return nil, err
		}
		sp.At = time.UnixMilli(at).UTC()
		out = append(out, sp)
	}
	return out, rows.Err()
}

// Sent marks a settled hold as passed on, so Unsent lists it no more.
func (s *Store) Sent(ctx context.Context, org, id string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO managed_sent VALUES (?, ?) ON CONFLICT (org, id) DO NOTHING`, org, id)
	return err
}

// ForgetOrg takes away everything the ledger keeps for org, in tx, the transaction that deletes it: an
// org made later under its name starts with nothing. It returns the holds on m settled at more than
// nothing and not yet sent, which whoever bills for them must still send. It locks the org's ledger
// first, as every change to it does, so no hold is settled between what it reads and what it deletes.
func ForgetOrg(tx *db.Tx, org string, m Meter) ([]Spent, error) {
	if _, found, err := locked(tx, org); err != nil || !found {
		return nil, err // with no policy, the org has never held anything
	}
	rows, err := tx.Query(`SELECT h.org, h.id, h.cost, h.at FROM managed_holds h
		WHERE h.org = ? AND h.meter = ? AND h.state = ? AND h.cost > 0
		AND NOT EXISTS (SELECT 1 FROM managed_sent x WHERE x.org = h.org AND x.id = h.id)
		ORDER BY h.at`, org, string(m), settled)
	if err != nil {
		return nil, err
	}
	var out []Spent
	for rows.Next() {
		var sp Spent
		var at int64
		if err := rows.Scan(&sp.Org, &sp.ID, &sp.Cost, &at); err != nil {
			rows.Close()
			return nil, err
		}
		sp.At = time.UnixMilli(at).UTC()
		out = append(out, sp)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, table := range []string{"managed_policies", "managed_usage", "managed_holds", "managed_sent"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE org = ?`, org); err != nil {
			return nil, err
		}
	}
	return out, nil
}
