package plans

import (
	"context"
	"crypto/cipher"
	"net/url"
	"os"
	"sort"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	attemptTTL       = 10 * time.Minute
	maxAttempts      = 128
	maxOwnerAttempts = 8
	refreshMargin    = time.Minute
)

type attempt struct {
	owner, provider, label, state, account string
	expires, next                          time.Time
	interval                               int
	connected                              bool
}

type accountLock struct {
	token chan struct{}
	refs  int
}

// Vault is a server-only credential store and invocation gateway. Its exported
// results contain metadata, user-facing device challenges, or completion text,
// never credentials or opaque provider state. Do not serialize the Vault.
type Vault struct {
	// Protect file snapshots only, never provider I/O.
	files      sync.RWMutex
	root       *os.Root
	executable string
	aead       cipher.AEAD
	mu         sync.Mutex
	attempts   map[string]*attempt
	locks      map[string]*accountLock
}

// lock is cancellable and reference counted so arbitrary account IDs do not
// accumulate locks. Refresh, completion, rename and remove share the same lock.
func (v *Vault) lock(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v.mu.Lock()
	l := v.locks[key]
	if l == nil {
		l = &accountLock{token: make(chan struct{}, 1)}
		l.token <- struct{}{}
		v.locks[key] = l
	}
	l.refs++
	v.mu.Unlock()
	drop := func() {
		v.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(v.locks, key)
		}
		v.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	case <-l.token:
		if err := ctx.Err(); err != nil {
			l.token <- struct{}{}
			drop()
			return nil, err
		}
		return func() { l.token <- struct{}{}; drop() }, nil
	}
}

func (v *Vault) List(ctx context.Context, owner string) (Catalog, error) {
	if !plain(owner, 256) {
		return Catalog{}, ErrInvalid
	}
	providers, err := v.providers(ctx)
	if err != nil {
		return Catalog{}, err
	}
	ids, err := v.accountIDs(owner)
	if err != nil {
		return Catalog{}, err
	}
	out := Catalog{Providers: providers, Accounts: []Account{}}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return Catalog{}, err
		}
		account, err := v.load(owner, id)
		if err == ErrNotFound { // Removed after the directory snapshot.
			continue
		}
		if err != nil {
			return Catalog{}, err
		}
		out.Accounts = append(out.Accounts, account.Account)
	}
	sort.Slice(out.Accounts, func(i, j int) bool { return out.Accounts[i].ID < out.Accounts[j].ID })
	return out, nil
}

func (v *Vault) Start(ctx context.Context, owner, provider, label string) (Challenge, error) {
	if !plain(owner, 256) || !providerPattern.MatchString(provider) || !plain(label, 128) {
		return Challenge{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return Challenge{}, err
	}
	id, err := newID()
	if err != nil {
		return Challenge{}, err
	}
	account, err := newID()
	if err != nil {
		return Challenge{}, err
	}
	// Reserve capacity before spawning any provider processes. Expiration is
	// absolute and polling cannot extend it; at most 128 states are retained.
	v.mu.Lock()
	now := time.Now()
	owned := 0
	for key, a := range v.attempts {
		if !now.Before(a.expires) {
			delete(v.attempts, key)
		} else if a.owner == owner {
			owned++
		}
	}
	if len(v.attempts) >= maxAttempts || owned >= maxOwnerAttempts {
		v.mu.Unlock()
		return Challenge{}, ErrBusy
	}
	a := &attempt{owner: owner, provider: provider, label: label, account: account, expires: now.Add(attemptTTL)}
	v.attempts[id] = a
	v.mu.Unlock()
	keep := false
	defer func() {
		if !keep {
			v.mu.Lock()
			delete(v.attempts, id)
			v.mu.Unlock()
		}
	}()
	providers, err := v.providers(ctx)
	if err != nil {
		return Challenge{}, err
	}
	found := false
	for _, p := range providers {
		found = found || p.ID == provider
	}
	if !found {
		return Challenge{}, ErrInvalid
	}
	out, err := v.invoke(ctx, request{Op: "start", Provider: provider})
	if err != nil {
		return Challenge{}, err
	}
	u, err := url.Parse(out.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || !plain(out.URL, 2048) || !plain(out.Code, 128) || out.State == "" || len(out.State) > maxState || out.Interval < 1 || out.Interval > 60 {
		return Challenge{}, ErrUnavailable
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.attempts[id] != a || !time.Now().Before(a.expires) {
		return Challenge{}, ErrUnavailable
	}
	a.state, a.interval, a.next = out.State, out.Interval, time.Now().Add(time.Duration(out.Interval)*time.Second)
	keep = true
	return Challenge{Attempt: id, URL: out.URL, Code: out.Code, Interval: out.Interval}, nil
}

func (v *Vault) Finish(ctx context.Context, owner, id string) (Progress, error) {
	if !plain(owner, 256) || !uuidPattern.MatchString(id) {
		return Progress{}, ErrInvalid
	}
	release, err := v.lock(ctx, "attempt:"+id)
	if err != nil {
		return Progress{}, err
	}
	defer release()
	v.mu.Lock()
	a := v.attempts[id]
	if a == nil || a.owner != owner {
		v.mu.Unlock()
		return Progress{}, ErrNotFound
	}
	if !time.Now().Before(a.expires) {
		delete(v.attempts, id)
		v.mu.Unlock()
		return Progress{}, ErrNotFound
	}
	copy := *a
	v.mu.Unlock()
	if copy.connected {
		return Progress{Status: "connected"}, nil
	}
	if time.Now().Before(copy.next) {
		remaining := max(1, int((time.Until(copy.next)+time.Second-1)/time.Second))
		return Progress{Status: "pending", Interval: remaining}, nil
	}
	out, err := v.invoke(ctx, request{Op: "finish", State: copy.state})
	if err != nil {
		return Progress{}, err
	}
	// The account lock also fences a simultaneous rename/removal once saved.
	unlock, err := v.lock(ctx, fileName(owner, copy.account))
	if err != nil {
		return Progress{}, err
	}
	defer unlock()
	v.mu.Lock()
	if v.attempts[id] != a || !time.Now().Before(a.expires) {
		delete(v.attempts, id)
		v.mu.Unlock()
		return Progress{}, ErrNotFound
	}
	if out.Status == "pending" {
		if out.State == "" || len(out.State) > maxState || out.Interval < 1 || out.Interval > 60 {
			v.mu.Unlock()
			return Progress{}, ErrUnavailable
		}
		a.state, a.interval, a.next = out.State, out.Interval, time.Now().Add(time.Duration(out.Interval)*time.Second)
		v.mu.Unlock()
		return Progress{Status: "pending", Interval: out.Interval}, nil
	}
	v.mu.Unlock()
	if out.Status != "connected" {
		return Progress{}, ErrUnavailable
	}
	if _, ok := credentialsExpiry(out.Credentials, copy.provider); !ok || !validModels(out.Models) {
		return Progress{}, ErrUnavailable
	}
	models := append([]string{}, out.Models...)
	account := record{Account: Account{ID: copy.account, Provider: copy.provider, Label: copy.label, Models: models}, Owner: owner, Credentials: out.Credentials}
	if err := v.save(account); err != nil {
		return Progress{}, err
	}
	v.mu.Lock()
	a.connected, a.state = true, ""
	v.mu.Unlock()
	return Progress{Status: "connected"}, nil
}

func (v *Vault) Rename(ctx context.Context, owner, id, label string) error {
	if !plain(owner, 256) || !uuidPattern.MatchString(id) || !plain(label, 128) {
		return ErrInvalid
	}
	release, err := v.lock(ctx, fileName(owner, id))
	if err != nil {
		return err
	}
	defer release()
	account, err := v.load(owner, id)
	if err != nil {
		return err
	}
	account.Label = label
	return v.save(account)
}

func (v *Vault) Remove(ctx context.Context, owner, id string) error {
	if !plain(owner, 256) || !uuidPattern.MatchString(id) {
		return ErrInvalid
	}
	release, err := v.lock(ctx, fileName(owner, id))
	if err != nil {
		return err
	}
	defer release()
	if _, err := v.load(owner, id); err != nil {
		return err
	}
	v.files.Lock()
	defer v.files.Unlock()
	if err := v.root.Remove(fileName(owner, id)); err != nil {
		return ErrUnavailable
	}
	return v.syncDirectory()
}

// Validate checks an owner-scoped alias locally, without invoking the adapter
// or refreshing credentials. Use it before attaching a plan alias to a hire.
func (v *Vault) Validate(ctx context.Context, owner, model string) error {
	id, model, ok := parseModel(model)
	if !plain(owner, 256) || !ok {
		return ErrInvalid
	}
	release, err := v.lock(ctx, fileName(owner, id))
	if err != nil {
		return err
	}
	defer release()
	account, err := v.load(owner, id)
	if err != nil {
		return err
	}
	if !hasModel(account, model) {
		return ErrNotFound
	}
	return nil
}

// Complete invokes the provider only on the server. Credentials are loaded,
// refreshed and persisted under one cancellable account lock; the worker gets
// only the resulting text. A refresh is never retried with stale credentials.
func (v *Vault) Complete(ctx context.Context, owner, model string, messages []Message) (string, error) {
	id, model, ok := parseModel(model)
	if !plain(owner, 256) || !ok || len(messages) == 0 || len(messages) > 256 {
		return "", ErrInvalid
	}
	total := 0
	for _, message := range messages {
		if message.Role != "system" && message.Role != "user" && message.Role != "assistant" {
			return "", ErrInvalid
		}
		total += len(message.Content)
		if len(message.Content) > 256<<10 || total > 1<<20 || !utf8.ValidString(message.Content) {
			return "", ErrInvalid
		}
	}
	release, err := v.lock(ctx, fileName(owner, id))
	if err != nil {
		return "", err
	}
	defer release()
	account, err := v.load(owner, id)
	if err != nil {
		return "", err
	}
	if !hasModel(account, model) {
		return "", ErrNotFound
	}
	expiry, _ := credentialsExpiry(account.Credentials, account.Provider)
	if !time.Now().Add(refreshMargin).Before(expiry) {
		out, err := v.invoke(ctx, request{Op: "refresh", Credentials: account.Credentials})
		if err != nil {
			return "", err
		}
		expiry, ok = credentialsExpiry(out.Credentials, account.Provider)
		if !ok {
			return "", ErrUnavailable
		}
		// Keep rotated credentials even if the refreshed catalog is unusable.
		// Fail closed on model access, rather than losing a one-use refresh token.
		account.Credentials, account.Models = out.Credentials, []string{}
		modelsOK := validModels(out.Models)
		if modelsOK {
			account.Models = append(account.Models, out.Models...)
		}
		if err := v.save(account); err != nil {
			return "", err
		}
		if !modelsOK || !time.Now().Before(expiry) {
			return "", ErrUnavailable
		}
		if !hasModel(account, model) {
			return "", ErrNotFound
		}
	}
	out, err := v.invoke(ctx, request{Op: "complete", Credentials: account.Credentials, Model: model, Messages: messages})
	if err != nil {
		return "", err
	}
	if len(out.Text) == 0 || len(out.Text) > 1<<20 || !utf8.ValidString(out.Text) {
		return "", ErrUnavailable
	}
	return out.Text, nil
}
