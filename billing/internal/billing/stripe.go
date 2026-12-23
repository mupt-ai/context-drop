package billing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// apiVersion is the Stripe API version every call asks for, so what Stripe sends back does not change
// shape when the account's default does. Subscriptions are read in both its shape and the older one.
const apiVersion = "2025-03-31.basil"

// stripe calls Stripe's API with the secret key, which goes in the Authorization header of calls to
// Stripe and nowhere else.
type stripe struct {
	api  string
	key  string
	http *http.Client
}

func newStripe(api, key string, c *http.Client) *stripe {
	if api == "" {
		api = "https://api.stripe.com"
	}
	if c == nil {
		c = &http.Client{Timeout: 20 * time.Second}
	}
	return &stripe{api: strings.TrimRight(api, "/"), key: key, http: c}
}

// form is a request's parameters, in Stripe's bracketed form encoding.
type form map[string]string

// stripeError is Stripe refusing a call: its HTTP status and error type, never the key.
type stripeError struct {
	Status  int
	Type    string
	Code    string
	Message string // Stripe's words, kept out of Error: they can quote what was sent
}

func (e *stripeError) Error() string {
	return fmt.Sprintf("stripe: %d %s %s", e.Status, e.Type, e.Code)
}

// notFound reports whether Stripe said there is no such object.
func notFound(err error) bool {
	var se *stripeError
	return errors.As(err, &se) && se.Status == http.StatusNotFound
}

// post creates or changes something, under an idempotency key of its own.
func (s *stripe) post(ctx context.Context, path string, f form, out any) error {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return s.postKeyed(ctx, path, "cdrop-"+hex.EncodeToString(b), f, out)
}

// postKeyed is post under the idempotency key given: the same request with the same key, within a day,
// is answered as the first was, and does nothing more.
func (s *stripe) postKeyed(ctx context.Context, path, key string, f form, out any) error {
	v := url.Values{}
	for k, x := range f {
		v.Set(k, x)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.api+path, strings.NewReader(v.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Idempotency-Key", key)
	return s.do(req, out)
}

// get reads something.
func (s *stripe) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.api+path, nil)
	if err != nil {
		return err
	}
	return s.do(req, out)
}

// del deletes or ends something, with its parameters in the query, as Stripe takes them on a DELETE.
func (s *stripe) del(ctx context.Context, path string, f form, out any) error {
	v := url.Values{}
	for k, x := range f {
		v.Set(k, x)
	}
	u := s.api + path
	if len(v) > 0 {
		u += "?" + v.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	return s.do(req, out)
}

func (s *stripe) do(req *http.Request, out any) error {
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Stripe-Version", apiVersion)
	resp, err := s.http.Do(req)
	if err != nil {
		// The URL says nothing secret, but the transport's error is kept short anyway.
		return fmt.Errorf("stripe: %s %s: unreachable", req.Method, req.URL.Path)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("stripe: %s %s: %w", req.Method, req.URL.Path, err)
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		return &stripeError{Status: resp.StatusCode, Type: e.Error.Type, Code: e.Error.Code, Message: e.Error.Message}
	}
	return json.Unmarshal(body, out)
}

// ref is a Stripe object's ID where Stripe sends either the ID or the object, as with expandable fields.
type ref string

func (r *ref) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	var id string
	if json.Unmarshal(b, &id) == nil {
		*r = ref(id)
		return nil
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return err
	}
	*r = ref(obj.ID)
	return nil
}

// subscription is what this server reads of a Stripe subscription. Since API version 2025-03-31 the
// period is on each item; before, it was on the subscription.
type subscription struct {
	ID                 string            `json:"id"`
	Object             string            `json:"object"`
	Customer           ref               `json:"customer"`
	Status             string            `json:"status"`
	CancelAtPeriodEnd  bool              `json:"cancel_at_period_end"`
	CurrentPeriodEnd   int64             `json:"current_period_end"`
	Metadata           map[string]string `json:"metadata"`
	Livemode           bool              `json:"livemode"`
	CurrentPeriodStart int64             `json:"current_period_start"`
	Items              struct {
		Data []struct {
			CurrentPeriodStart int64 `json:"current_period_start"`
			CurrentPeriodEnd   int64 `json:"current_period_end"`
			Quantity           int64 `json:"quantity"`
			Price              struct {
				ID        string `json:"id"`
				Recurring *struct {
					UsageType string `json:"usage_type"`
					Meter     string `json:"meter"`
					Interval  string `json:"interval"`
					Count     int64  `json:"interval_count"`
				} `json:"recurring"`
				Currency          string    `json:"currency"`
				UnitAmount        *int64    `json:"unit_amount"`
				BillingScheme     string    `json:"billing_scheme"`
				TiersMode         string    `json:"tiers_mode"`
				UnitAmountDecimal string    `json:"unit_amount_decimal"`
				Tiers             []tier    `json:"tiers"`
				TransformQuantity *struct{} `json:"transform_quantity"`
			} `json:"price"`
		} `json:"data"`
		HasMore bool `json:"has_more"`
	} `json:"items"`
}

// tier is one step of a graduated price: the seconds up to UpTo (nil for no end) cost UnitAmountDecimal
// cents each.
type tier struct {
	UpTo              *int64 `json:"up_to"`
	UnitAmountDecimal string `json:"unit_amount_decimal"`
	FlatAmount        *int64 `json:"flat_amount"`
}

// sold is what a subscription pays: the price it pays by the second it is used and the steps that price
// charges, and the flat monthly price it pays besides, if any, and how much that is.
type sold struct {
	price    string
	steps    []tier
	fee      string
	feeCents int64
}

// sold is what the subscription pays, or nothing: one price billed by usage in steps this server can
// read, and at most one flat monthly price, once. A subscription with anything else is not one this
// server sold, and would charge what nobody here agreed to.
func (x subscription) sold() sold {
	if x.Items.HasMore {
		return sold{}
	}
	var out sold
	for _, item := range x.Items.Data {
		p := item.Price
		switch {
		case p.Recurring != nil && p.Recurring.UsageType == "metered":
			if out.price != "" || p.Recurring.Meter == "" || p.TransformQuantity != nil {
				return sold{}
			}
			switch {
			case p.BillingScheme == "tiered" && p.TiersMode == "graduated":
				out.steps = p.Tiers
			case p.BillingScheme == "per_unit" && p.UnitAmountDecimal != "":
				out.steps = []tier{{UnitAmountDecimal: p.UnitAmountDecimal}}
			}
			if validTiers(out.steps) != nil {
				return sold{}
			}
			out.price = p.ID
		case p.Recurring != nil && p.Recurring.UsageType == "licensed" && p.Recurring.Interval == "month" && p.Recurring.Count == 1 &&
			p.BillingScheme == "per_unit" && p.UnitAmount != nil && *p.UnitAmount >= 0 && p.TransformQuantity == nil && item.Quantity == 1:
			if out.fee != "" {
				return sold{}
			}
			out.fee, out.feeCents = p.ID, *p.UnitAmount
		default:
			return sold{}
		}
	}
	if out.price == "" {
		return sold{}
	}
	return out
}

// meter is the meter of the subscription's one price billed by usage, or "" if it has none or several.
func (x subscription) meter() string {
	meter := ""
	for _, item := range x.Items.Data {
		if r := item.Price.Recurring; r != nil && r.UsageType == "metered" {
			if meter != "" || r.Meter == "" {
				return ""
			}
			meter = r.Meter
		}
	}
	return meter
}

func (x subscription) periodEnd() int64 {
	if len(x.Items.Data) > 0 && x.Items.Data[0].CurrentPeriodEnd > 0 {
		return x.Items.Data[0].CurrentPeriodEnd
	}
	return x.CurrentPeriodEnd
}

func (x subscription) periodStart() int64 {
	if len(x.Items.Data) > 0 && x.Items.Data[0].CurrentPeriodStart > 0 {
		return x.Items.Data[0].CurrentPeriodStart
	}
	return x.CurrentPeriodStart
}
