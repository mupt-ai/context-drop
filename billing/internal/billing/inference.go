package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/billing/internal/db"
	"contextdrop.dev/billing/internal/identity"
)

var eventID = regexp.MustCompile(`^evt_[A-Za-z0-9_]+$`)

// Inference owns only the prepaid ledger. It never uses Team customers or prices.
type Inference struct {
	gatewayKey, signingKey string
	http                   *http.Client
	orgs                   identity.Orgs
	db                     *db.DB
	stripe                 *stripe
	secret                 string
	live                   bool
}

const packCents = 1000
const microsPerCent = 10000

var errInference = errors.New("inference payment or spend not authorized")

// Use the same migration lock as Team: multiple replicas start at once.
func (i *Inference) init() error {
	return i.db.Migrate(`CREATE TABLE IF NOT EXISTS inference_account (singleton INTEGER PRIMARY KEY,account TEXT NOT NULL,live INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS inference_wallets (org TEXT PRIMARY KEY, available BIGINT NOT NULL);
CREATE TABLE IF NOT EXISTS inference_checkouts (session TEXT PRIMARY KEY, org TEXT NOT NULL, intent TEXT UNIQUE);
CREATE TABLE IF NOT EXISTS inference_payments (intent TEXT PRIMARY KEY, org TEXT, reversed BIGINT NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS inference_calls (operation TEXT PRIMARY KEY, org TEXT NOT NULL, hire TEXT NOT NULL, kind TEXT NOT NULL, opened BIGINT NOT NULL, ceiling BIGINT NOT NULL, cost BIGINT, checked BIGINT NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS inference_open ON inference_calls(checked,operation) WHERE cost IS NULL;
CREATE INDEX IF NOT EXISTS inference_usage ON inference_calls(org);
CREATE TABLE IF NOT EXISTS inference_replies (operation TEXT PRIMARY KEY, expires BIGINT NOT NULL, sealed TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS inference_expiry ON inference_replies(expires);`)
}

// checkout is called after owner verification. Bind the org before returning
// the hosted URL; neither a return URL nor Stripe metadata identifies a wallet.
func (i *Inference) Checkout(ctx context.Context, org identity.Org, returnURL string) (string, error) {
	if !org.Valid() || i.secret == "" || i.stripe == nil || i.stripe.key == "" {
		return "", errInference
	}
	if !i.Ready(ctx) {
		return "", errInference
	}
	var session struct {
		ID, URL  string
		Livemode *bool
	}
	err := i.stripe.post(ctx, "/v1/checkout/sessions", form{
		"mode": "payment", "payment_method_types[0]": "card", "success_url": returnURL, "cancel_url": returnURL,
		"line_items[0][price_data][currency]": "usd", "line_items[0][price_data][unit_amount]": strconv.Itoa(packCents),
		"line_items[0][price_data][product_data][name]": "Context Drop prepaid credits", "line_items[0][quantity]": "1",
	}, &session)
	if err != nil {
		return "", err
	}
	if session.ID == "" || session.URL == "" || session.Livemode == nil || *session.Livemode != i.live {
		return "", errInference
	}
	if _, err = i.db.ExecContext(ctx, `INSERT INTO inference_checkouts(session,org) VALUES(?,?)`, session.ID, org.Key()); err != nil {
		return "", err
	}
	return session.URL, nil
}

func (i *Inference) Webhook(ctx context.Context, body []byte, signature string, now time.Time) error {
	if i.secret == "" || !verify([]byte(i.secret), signature, body, now) {
		return errInference
	}
	type stripeEvent struct {
		ID, Type, Account string
		Livemode          *bool
		Data              struct {
			Object struct {
				ID, Mode, Currency string
				Status             string `json:"payment_status"`
				Intent             string `json:"payment_intent"`
				Total              int64  `json:"amount_total"`
				Refunded           int64  `json:"amount_refunded"`
			}
		}
	}
	var signed, e stripeEvent
	if json.Unmarshal(body, &signed) != nil || !eventID.MatchString(signed.ID) || signed.Account != "" || signed.Livemode == nil || *signed.Livemode != i.live {
		return errInference
	}
	// The endpoint secret authenticates delivery. Require the event to belong to the pinned account too.
	if err := i.stripe.get(ctx, "/v1/events/"+signed.ID, &e); err != nil {
		return err
	}
	if e.ID != signed.ID || e.Type != signed.Type || e.Account != "" || e.Livemode == nil || *e.Livemode != i.live {
		return errInference
	}
	o := e.Data.Object
	var reversal int64
	switch e.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		if o.Mode != "payment" || o.Status != "paid" || o.Currency != "usd" || o.Total != packCents {
			return nil
		}
	case "charge.refunded":
		if o.Refunded <= 0 {
			return errInference
		}
		reversal = min(packCents, o.Refunded)
	case "charge.dispute.created":
		reversal = packCents // quarantine the pack until manual review, even on a partial dispute
	default:
		return nil
	}
	if o.ID == "" || o.Intent == "" {
		return errInference
	}
	return i.db.InTx(ctx, func(tx *db.Tx) error {
		var org string
		if reversal == 0 {
			var intent sql.NullString
			err := tx.QueryRow(`SELECT org,intent FROM inference_checkouts WHERE session=?`+tx.ForUpdate(), o.ID).Scan(&org, &intent)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if intent.Valid {
				if intent.String != o.Intent {
					return errInference
				}
				return nil
			}
		}
		if _, err := tx.Exec(`INSERT INTO inference_payments(intent) VALUES(?) ON CONFLICT DO NOTHING`, o.Intent); err != nil {
			return err
		}
		var owner sql.NullString
		var reversed int64
		if err := tx.QueryRow(`SELECT org,reversed FROM inference_payments WHERE intent=?`+tx.ForUpdate(), o.Intent).Scan(&owner, &reversed); err != nil {
			return err
		}
		delta := packCents - reversed
		if reversal > 0 {
			if reversal <= reversed {
				return nil
			}
			if _, err := tx.Exec(`UPDATE inference_payments SET reversed=? WHERE intent=?`, reversal, o.Intent); err != nil {
				return err
			}
			if !owner.Valid {
				return nil
			}
			org, delta = owner.String, reversed-reversal
		} else {
			if owner.Valid {
				return errInference
			}
			if _, err := tx.Exec(`UPDATE inference_checkouts SET intent=? WHERE session=?`, o.Intent, o.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE inference_payments SET org=? WHERE intent=?`, org, o.Intent); err != nil {
				return err
			}
		}
		// A clawback after spend may put a wallet in debt. Never truncate it to zero.
		_, err := tx.Exec(`INSERT INTO inference_wallets(org,available) VALUES(?,?) ON CONFLICT(org) DO UPDATE SET available=inference_wallets.available+excluded.available`, org, delta*microsPerCent)
		return err
	})
}

// Only a successful commit permits one dispatch. The trusted caller supplies
// a stable operation across retries and the authorized hire identity.
func (i *Inference) reserve(ctx context.Context, org identity.Org, g grant, operation, kind string) error {
	ceiling := int64(holdMicros)
	if kind == "computer" {
		ceiling = computerCost(2400)
	} else if kind != "inference" {
		return errInference
	}
	if !org.Valid() || g.Org != org.Key() || g.Hire == "" || operation == "" {
		return errInference
	}
	return i.db.InTx(ctx, func(tx *db.Tx) error {
		if kind == "inference" {
			var id string
			if err := tx.QueryRow(`SELECT operation FROM inference_calls WHERE operation=? AND org=? AND hire=? AND kind='computer' AND cost IS NULL`+tx.ForUpdate(), g.Hold, g.Org, g.Hire).Scan(&id); err != nil {
				return err
			}
		}
		// Always lock the operation before its wallet, just as settlement does.
		// A duplicate waiting on the winning operation must not hold the wallet.
		claim, err := tx.Exec(`INSERT INTO inference_calls(operation,org,hire,kind,opened,ceiling) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, operation, org.Key(), g.Hire, kind, time.Now().Unix(), ceiling)
		if err != nil {
			return err
		}
		if n, err := claim.RowsAffected(); err != nil || n != 1 {
			return errInference
		}
		required := ceiling
		if kind == "computer" {
			required += holdMicros
		}
		r, err := tx.Exec(`UPDATE inference_wallets SET available=available-? WHERE org=? AND available>=?`, ceiling, org.Key(), required)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			return errInference
		}
		return nil
	})
}

// Only an authoritative, final all-attempt receipt may release a hold.
// EOF, timeout, disconnect and missing usage are not zero-cost receipts.
func (i *Inference) settle(ctx context.Context, org identity.Org, operation string, cost *int64, sealed string) error {
	if cost == nil || *cost < 0 {
		return errInference
	}
	return i.db.InTx(ctx, func(tx *db.Tx) error {
		var ceiling int64
		var paid sql.NullInt64
		if err := tx.QueryRow(`SELECT ceiling,cost FROM inference_calls WHERE org=? AND operation=?`+tx.ForUpdate(), org.Key(), operation).Scan(&ceiling, &paid); err != nil {
			return err
		}
		if *cost > ceiling || paid.Valid && paid.Int64 != *cost {
			return errInference
		}
		// The reconciler can observe the receipt before dispatch returns.
		// Accept its matching completion even if we already settled.
		if sealed != "" {
			_, err := tx.Exec(`INSERT INTO inference_replies(operation,expires,sealed) VALUES(?,?,?) ON CONFLICT DO NOTHING`, operation, time.Now().Add(30*time.Minute).Unix(), sealed)
			if err != nil {
				return err
			}
		}
		if paid.Valid {
			return nil
		}
		if _, err := tx.Exec(`UPDATE inference_calls SET cost=? WHERE operation=?`, *cost, operation); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE inference_wallets SET available=available+? WHERE org=?`, ceiling-*cost, org.Key())
		return err
	})
}

func NewInference(ctx context.Context, d *db.DB, orgs identity.Orgs, account, key, secret, gatewayKey, signingKey string) (*Inference, error) {
	if !strings.HasPrefix(account, "acct_") || !strings.HasPrefix(secret, "whsec_") || gatewayKey == "" || len(signingKey) < 32 || orgs == nil || (!strings.HasPrefix(key, "sk_live_") && !strings.HasPrefix(key, "sk_test_")) {
		return nil, errInference
	}
	c := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	i := &Inference{db: d, orgs: orgs, stripe: newStripe("", key, c), secret: secret, live: strings.HasPrefix(key, "sk_live_"), gatewayKey: gatewayKey, signingKey: signingKey, http: c}
	var a struct{ ID string }
	if err := i.stripe.get(ctx, "/v1/account", &a); err != nil || a.ID != account {
		return nil, errInference
	}
	if err := i.init(); err != nil {
		return nil, err
	}
	mode := 0
	if i.live {
		mode = 1
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO inference_account VALUES (1,?,?) ON CONFLICT DO NOTHING`, account, mode); err != nil {
		return nil, err
	}
	var pinned string
	var live int
	if err := d.QueryRowContext(ctx, `SELECT account,live FROM inference_account WHERE singleton=1`).Scan(&pinned, &live); err != nil || pinned != account || live != mode {
		return nil, errInference
	}
	return i, nil
}

func (i *Inference) Balance(ctx context.Context, o identity.Org) (int64, error) {
	var balance int64
	err := i.db.QueryRowContext(ctx, `SELECT available FROM inference_wallets WHERE org=?`, o.Key()).Scan(&balance)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return balance, err
}

// The existing paid E2B rate, rounded up once per turn to a microdollar.
func computerCost(seconds int64) int64 { return (seconds*20*microsPerCent + 3599) / 3600 }

func (i *Inference) Computer(ctx context.Context, token, action string, seconds *int64) error {
	g, org, err := i.authorize(ctx, token)
	if err != nil {
		return err
	}
	if g.Hire == "probe" {
		if action != "check" || seconds != nil || !i.Ready(ctx) {
			return errInference
		}
		return nil
	}
	switch action {
	case "hold":
		if seconds != nil || !i.Ready(ctx) {
			return errInference
		}
		return i.reserve(ctx, org, g, g.Hold, "computer")
	case "settle":
		if seconds == nil || *seconds < 0 || *seconds > 2400 {
			return errInference
		}
		cost := computerCost(*seconds)
		return i.settle(ctx, org, g.Hold, &cost, "")
	}
	return errInference
}

type Spending struct {
	Computer  int64 `json:"computer"`
	Inference int64 `json:"inference"`
	Held      int64 `json:"held"`
}

func (i *Inference) Spending(ctx context.Context, o identity.Org) (Spending, error) {
	var s Spending
	err := i.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN kind='computer' THEN cost END),0),COALESCE(SUM(CASE WHEN kind='inference' THEN cost END),0),COALESCE(SUM(CASE WHEN cost IS NULL THEN ceiling END),0) FROM inference_calls WHERE org=?`, o.Key()).Scan(&s.Computer, &s.Inference, &s.Held)
	return s, err
}
