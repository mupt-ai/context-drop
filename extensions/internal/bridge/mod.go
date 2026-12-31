// Package bridge implements the org-scoped lifecycle shared by the providers.
package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

type Provider interface {
	Authorize(url.Values)
	Install(context.Context, Client, Exchange, url.Values) (Grant, error)
	Read(context.Context, Client, Grant, string) (api.Item, error)
	Send(context.Context, Client, Grant, api.Message) (api.Receipt, error)
	Event(string, http.Header, []byte) (Event, error)
}
type Event struct {
	extensions.Incoming
	Challenge string
	Ignore    bool
}
type Bridge struct {
	Client
	provider Provider
	inflight sync.Map
	mu       sync.Mutex // serialize installation changes and rotating token refresh
}

func Mod(name string, c extensions.Config, p Provider) modkit.Definition {
	c.APIURL = strings.TrimRight(c.APIURL, "/")
	c.Key = slices.Clone(c.Key)
	b := &Bridge{Client: Client{Config: c}, provider: p}
	deps := map[string]string{}
	maps.Copy(deps, c.Dependencies)
	deps[storage.Name] = "1.1.0"
	d := modkit.Definition{Name: name, Version: "1.0.0", Requires: deps, Permissions: append([]string{storage.QueryMethod}, c.Permissions...),
		Start: func(context.Context) error {
			if len(c.Key) != 32 || c.ClientID == "" || c.ClientSecret == "" || c.WebhookSecret == "" || !endpoint(c.AuthorizeURL) || !endpoint(c.TokenURL) || !endpoint(c.APIURL) || !endpoint(c.RedirectURL) {
				return errors.New("invalid extension credentials or endpoints")
			}
			return nil
		},
		Methods: map[string]modkit.Method{
			"feed": modkit.Handle("Read a subscription cursor or one matching verified event", b.feed),
			"events": modkit.Handle("Read the next verified event for an exact target", func(ctx modkit.Context, in api.EventsInput) ([]api.Envelope, error) {
				if strings.TrimSpace(in.Target) == "" || in.After < 0 {
					return nil, ErrProvider
				}
				return storage.Query[api.Envelope](ctx, "events", in)
			}),
			"reply_to": modkit.Handle("Reply to an event at the specified target", func(ctx modkit.Context, in api.ReplyToInput) (api.Receipt, error) {
				if strings.TrimSpace(in.Target) == "" {
					return api.Receipt{}, ErrProvider
				}
				return b.replyAt(ctx, api.ReplyInput{ID: in.ID, Text: in.Text}, in.Target, in.Account)
			}),
			"incoming": modkit.Handle("Read one verified inbound event after a cursor", func(ctx modkit.Context, in api.Cursor) ([]api.Envelope, error) {
				return storage.Query[api.Envelope](ctx, "incoming", in)
			}),
			"connect":    modkit.Handle("Start organization authorization", b.connect),
			"status":     modkit.Handle("Show the connected account", b.status),
			"disconnect": modkit.Handle("Forget credentials and pending authorizations", b.disconnect),
			"reply":      modkit.Handle("Reply to a verified event in its original conversation", b.reply),
			"send":       modkit.Handle("Post a message or issue comment", b.send),
			"read":       modkit.Handle("Read a channel or issue", b.read),
		},
		Routes: []modkit.Route{{Method: "GET", Path: "/oauth", Handler: b.callback}, {Method: "POST", Path: "/webhook", Handler: b.webhook}},
	}
	if tools, ok := p.(interface {
		Tools(*Bridge) map[string]modkit.Method
	}); ok {
		for name, method := range tools.Tools(b) {
			if _, exists := d.Methods[name]; exists {
				panic("duplicate provider method")
			}
			d.Methods[name] = method
		}
	}
	return d
}

// ReadTool preserves retryable HTTP status across adapters that deliberately
// collapse errors. The flag belongs to this invocation, never a write.
func ReadTool[I, O any](b *Bridge, description string, fn func(context.Context, Client, Grant, I) (O, error)) modkit.Method {
	return Tool(b, description, func(ctx context.Context, c Client, g Grant, in I) (O, error) {
		var temporary bool
		c.temporary = &temporary
		out, err := fn(ctx, c, g, in)
		if err != nil && temporary && ctx.Err() == nil {
			var zero O
			return zero, &modkit.Error{Code: "unavailable", Message: "provider read unavailable"}
		}
		return out, err
	})
}

// Tool binds a separately permissioned method to this installation's grant.
func Tool[I, O any](b *Bridge, description string, fn func(context.Context, Client, Grant, I) (O, error)) modkit.Method {
	return modkit.Handle(description, func(ctx modkit.Context, in I) (O, error) {
		g, err := b.grant(ctx)
		if err != nil {
			var zero O
			return zero, err
		}
		if scoped, ok := any(in).(interface{ ExpectedAccount() string }); ok {
			if expected := scoped.ExpectedAccount(); expected != "" && expected != g.Account {
				var zero O
				return zero, ErrProvider
			}
		}
		return fn(ctx, b.Client, g, in)
	})
}

func digest(raw []byte) string { d := sha256.Sum256(raw); return hex.EncodeToString(d[:]) }
func (b *Bridge) connect(ctx modkit.Context, _ struct{}) (api.Authorization, error) {
	state := rand.Text()
	_, err := storage.Query[bool](ctx, "beginOAuth", map[string]string{"digest": digest([]byte(state)), "by": ctx.Caller().ID})
	if err != nil {
		return api.Authorization{}, err
	}
	q := url.Values{"client_id": {b.Config.ClientID}, "redirect_uri": {b.Config.RedirectURL}, "state": {state}, "response_type": {"code"}}
	b.provider.Authorize(q)
	return api.Authorization{URL: b.Config.AuthorizeURL + "?" + q.Encode()}, nil
}

func (b *Bridge) callback(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("code") == "" || q.Get("state") == "" || q.Has("error") {
		w.WriteHeader(400)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rows, err := storage.Query[string](ctx, "consume", map[string]string{"digest": digest([]byte(q.Get("state")))})
	if err != nil {
		w.WriteHeader(503)
		return
	}
	if len(rows) != 1 {
		w.WriteHeader(403)
		return
	}
	x, err := b.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "redirect_uri": {b.Config.RedirectURL}})
	if err != nil {
		w.WriteHeader(502)
		return
	}
	g, err := b.provider.Install(ctx, b.Client, x, q)
	if err != nil || g.Account == "" {
		w.WriteHeader(403)
		return
	}
	// Switching accounts requires an explicit disconnect to clear the inbox.
	previous, err := b.load(ctx)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	if previous.Account != "" && previous.Account != g.Account {
		w.WriteHeader(409)
		return
	}
	g.By = rows[0]
	if b.save(ctx, g, true) != nil {
		w.WriteHeader(503)
		return
	}
	w.WriteHeader(204)
}

func (b *Bridge) status(ctx modkit.Context, _ struct{}) (api.Status, error) {
	g, err := b.load(ctx)
	return api.Status{Connected: g.Account != "", Account: g.Account, By: g.By}, err
}
func (b *Bridge) disconnect(ctx modkit.Context, _ struct{}) (api.Status, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, err := storage.Query[bool](ctx, "disconnect", struct{}{})
	return api.Status{}, err
}
func (b *Bridge) grant(ctx modkit.Context) (Grant, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g, err := b.load(ctx)
	if err != nil {
		return Grant{}, err
	}
	if g.Account == "" {
		return Grant{}, errors.New("provider disconnected")
	}
	if !g.Expires.IsZero() && time.Until(g.Expires) < time.Minute {
		if g.Refresh == "" {
			return Grant{}, ErrProvider
		}
		x, err := b.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {g.Refresh}})
		if err != nil {
			return Grant{}, err
		}
		if x.Refresh == "" {
			x.Refresh = g.Refresh
		}
		g.Token = x.Token
		if err = b.save(ctx, g, false); err != nil {
			return Grant{}, err
		}
	}
	return g, nil
}
func (b *Bridge) send(ctx modkit.Context, m api.Message) (api.Receipt, error) {
	if strings.TrimSpace(m.Text) == "" || strings.TrimSpace(m.Target) == "" || len(m.Text) > 65536 {
		return api.Receipt{}, errors.New("target and text required")
	}
	g, err := b.grant(ctx)
	if err != nil {
		return api.Receipt{}, err
	}
	return b.provider.Send(ctx, b.Client, g, m)
}
func (b *Bridge) read(ctx modkit.Context, t api.Target) (api.Item, error) {
	if strings.TrimSpace(t.Target) == "" {
		return api.Item{}, ErrProvider
	}
	g, err := b.grant(ctx)
	if err != nil {
		return api.Item{}, err
	}
	return b.provider.Read(ctx, b.Client, g, t.Target)
}

func (b *Bridge) webhook(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	ev, err := b.provider.Event(b.Config.WebhookSecret, r.Header, body)
	if err != nil {
		w.WriteHeader(403)
		return
	}
	if ev.Challenge != "" {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, ev.Challenge)
		return
	}
	if ev.Ignore {
		w.WriteHeader(204)
		return
	}
	if b.Config.Deliver == nil {
		b.mu.Lock()
		defer b.mu.Unlock()
	}
	g, err := b.load(ctx)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	if g.Account == "" || ev.Account != g.Account {
		w.WriteHeader(403)
		return
	}
	if ev.Sender != "" && ev.Sender == g.Bot {
		w.WriteHeader(204)
		return
	}

	ev.Provider = ctx.Self().ID
	if ev.Delivery == "" {
		ev.Delivery = digest(body)
	}
	key := map[string]string{"digest": digest([]byte(ev.Account + "\x00" + ev.Delivery))}
	if b.Config.Deliver == nil {
		if rows, err := storage.Query[bool](ctx, "receive", map[string]any{"digest": key["digest"], "payload": ev.Incoming, "generation": g.generation}); err != nil || len(rows) != 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
		return
	}
	// Only completed deliveries survive a restart. A concurrent retry must
	// not acknowledge a callback that can still fail or be cancelled.
	if _, busy := b.inflight.LoadOrStore(key["digest"], struct{}{}); busy {
		w.WriteHeader(503)
		return
	}
	defer b.inflight.Delete(key["digest"])
	rows, err := storage.Query[bool](ctx, "delivered", key)
	if err == nil && len(rows) == 0 {
		err = b.Config.Deliver(ctx, ev.Incoming)
		if err == nil {
			_, err = storage.Query[bool](ctx, "complete", key)
		}
	}
	if err != nil {
		w.WriteHeader(503)
		return
	}
	w.WriteHeader(204)
}

// The caller cannot substitute a channel, issue or thread for a stored event.
func (b *Bridge) reply(ctx modkit.Context, in api.ReplyInput) (api.Receipt, error) {
	return b.replyAt(ctx, in, "", "")
}
func (b *Bridge) replyAt(ctx modkit.Context, in api.ReplyInput, target, account string) (api.Receipt, error) {
	if in.ID <= 0 || len(in.Text) > 65536 || strings.TrimSpace(in.Text) == "" {
		return api.Receipt{}, errors.New("event id and text required")
	}
	rows, err := storage.Query[extensions.Incoming](ctx, "event", api.ReplyInput{ID: in.ID})
	if err != nil {
		return api.Receipt{}, err
	}
	if len(rows) != 1 {
		return api.Receipt{}, ErrProvider
	}
	e := rows[0]
	if target != "" && e.Target != target || account != "" && e.Account != account {
		return api.Receipt{}, ErrProvider
	}
	// Older inboxes can contain events without a usable thread. Never
	// silently turn a reply into a top-level post.
	if (e.Provider == "slack" || e.Provider == "linear") && strings.TrimSpace(e.Thread) == "" {
		return api.Receipt{}, ErrProvider
	}
	g, err := b.grant(ctx)
	if err != nil {
		return api.Receipt{}, err
	}
	if e.Account != g.Account || e.Provider != ctx.Self().ID || e.Target == "" {
		return api.Receipt{}, ErrProvider
	}
	return b.provider.Send(ctx, b.Client, g, api.Message{Target: e.Target, Thread: e.Thread, Text: in.Text})
}

// Read under the same lock as inbox appends and disconnect. Reinstalling
// even the same account requires fresh consent.
func (b *Bridge) feed(ctx modkit.Context, in api.FeedInput) (api.Feed, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var zero api.Feed
	if b.Config.Deliver != nil || in.Account == "" || in.Target == "" || in.Kind == "" || in.After < 0 {
		return zero, ErrProvider
	}
	g, err := b.load(ctx)
	if err != nil || g.Account != in.Account {
		return zero, ErrProvider
	}
	rows, err := storage.Query[api.Feed](ctx, "feed", in)
	if err != nil {
		return zero, err
	}
	if len(rows) != 1 {
		return zero, ErrProvider
	}
	return rows[0], nil
}
