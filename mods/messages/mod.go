// Package messages provides private, durable mailboxes for organization identities.
package messages

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

type Notification struct {
	Namespace string
	To        string
	ID        string
}

type Config struct {
	// Resolve must authorize aliases and group expansion as the original caller.
	Resolve func(modkit.Context, string) ([]string, error)
	// Notify receives a private wakeup after storage commits.
	Notify func(context.Context, Notification) error
}

func Mod() modkit.Definition { return New(Config{}) }

func New(c Config) modkit.Definition {
	return modkit.Definition{
		Name: api.Name, Version: "1.1.0", Description: "Private organization mailboxes",
		Requires:    map[string]string{storage.Name: "1.1.0"},
		Permissions: []string{storage.QueryMethod},
		Events:      map[string]modkit.Event{"available": modkit.Emits[string]()},
		Methods: map[string]modkit.Method{
			"download":    modkit.Handle("Download one private message attachment by zero-based index", download),
			"send":        modkit.Command(modkit.Handle("Send a private message", c.send), "send", "to", "body"),
			"ask":         modkit.Command(modkit.Handle("Ask for up to 16 replies per recipient", c.ask), "ask-live", "to", "body"),
			"reply":       modkit.Command(modkit.Handle("Reply to a received message", c.reply), "reply", "id", "body"),
			"list":        modkit.Handle("List sent and received messages oldest first", page("list")),
			"group_batch": modkit.Handle("List exact saved copies of an outgoing group send by copy ID", groupBatch),
			"inbox":       modkit.Command(modkit.Handle("Fetch unread messages and record delivery", page("inbox")), "inbox"),
			"read":        modkit.Handle("Mark a received message read", read),
		},
	}
}

var identity = regexp.MustCompile(`^(person|machine|agent|key):[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
var requestID = regexp.MustCompile(`^[a-f0-9]{32}$`)
var uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func invalid(message string) error { return &modkit.Error{Code: "invalid_input", Message: message} }

func mailbox(ctx modkit.Context) (string, error) {
	caller := ctx.Caller()
	if caller.Provider || caller.Namespace != ctx.Self().Namespace || !identity.MatchString(caller.ID) {
		return "", &modkit.Error{Code: "denied", Message: "organization identity required"}
	}
	return caller.ID, nil
}

func (c Config) recipients(ctx modkit.Context, to string) ([]string, error) {
	if identity.MatchString(to) {
		return []string{to}, nil
	}
	if c.Resolve == nil || len(to) > 256 || strings.TrimSpace(to) == "" || strings.IndexFunc(to, unicode.IsControl) >= 0 {
		return nil, invalid("invalid address")
	}
	ids, err := c.Resolve(ctx, to)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 || len(ids) > api.MaxRecipients {
		return nil, invalid("expected 1 to 16 recipients")
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !identity.MatchString(id) {
			return nil, invalid("invalid recipient")
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

func validateBody(body string, hasAttachments bool) error {
	if len(body) > api.MaxBodyBytes || strings.ContainsRune(body, 0) {
		return invalid("expected body of up to 8192 bytes without NUL")
	}
	if !hasAttachments && strings.TrimSpace(body) == "" {
		return invalid("expected nonblank body")
	}
	return nil
}

func (c Config) send(ctx modkit.Context, in api.SendInput) ([]api.Message, error) {
	return c.create(ctx, "send", in.To, in.Body, 1, in.Attachments, in.ClientID)
}

func (c Config) ask(ctx modkit.Context, in api.AskInput) ([]api.Message, error) {
	maxReplies := 1
	if in.MaxReplies != nil {
		maxReplies = *in.MaxReplies
	}
	return c.create(ctx, "ask", in.To, in.Body, maxReplies, nil, "")
}

func (c Config) create(ctx modkit.Context, kind, to, body string, maxReplies int, uploads []api.Upload, clientID string) ([]api.Message, error) {
	caller, err := mailbox(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateBody(body, len(uploads) > 0); err != nil {
		return nil, err
	}
	if maxReplies < 1 || maxReplies > api.MaxReplies {
		return nil, invalid("max_replies must be between 1 and 16")
	}
	args, err := messageArgs(ctx, caller, body, uploads)
	if err != nil {
		return nil, err
	}
	if clientID != "" {
		if !identity.MatchString(to) {
			return nil, invalid("client_id requires a direct recipient ID")
		}
		args["to"] = to
		m, err := c.sendOnce(ctx, args, clientID)
		if err != nil {
			return nil, err
		}
		return []api.Message{m}, nil
	}
	ids, err := c.recipients(ctx, to)
	if err != nil {
		return nil, err
	}
	if kind == "send" && strings.HasPrefix(to, "group:") {
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == caller })
		if len(ids) == 0 {
			return nil, invalid("group has no recipients other than the sender")
		}
		args["group_send"] = true
	}
	args["kind"], args["recipients"], args["max_replies"] = kind, ids, maxReplies
	rows, err := storage.Query[api.Message](ctx, "create", args)
	if err != nil {
		return nil, err
	}
	for _, m := range rows {
		c.notify(ctx, m)
	}
	return rows, nil
}

func (c Config) sendOnce(ctx modkit.Context, args map[string]any, clientID string) (api.Message, error) {
	if !requestID.MatchString(clientID) {
		return api.Message{}, invalid("expected client_id to be 32 lowercase hex digits")
	}
	args["client_id"] = clientID
	type result struct {
		Message     api.Message `json:"message"`
		Created     bool        `json:"created"`
		Unavailable bool        `json:"unavailable"`
		Retry       bool        `json:"retry"`
	}
	for attempt := 0; attempt < 3; attempt++ {
		rows, err := storage.Query[result](ctx, "send_once", args)
		// Under repeatable read a stale snapshot may miss a key or parent
		// update. Retry the rolled-back write in a fresh transaction.
		var e *modkit.Error
		if errors.As(err, &e) && e.Code == "conflict" {
			continue
		}
		if err != nil {
			return api.Message{}, err
		}
		if len(rows) == 0 {
			return api.Message{}, &modkit.Error{Code: "conflict", Message: "client_id was already used for a different message"}
		}
		r := rows[0]
		if r.Retry {
			continue
		}
		if r.Unavailable {
			return api.Message{}, unavailable()
		}
		if r.Created {
			c.notify(ctx, r.Message)
		}
		return r.Message, nil
	}
	return api.Message{}, &modkit.Error{Code: "conflict", Message: "concurrent message update; retry the request"}
}

func (c Config) notify(ctx modkit.Context, m api.Message) {
	payload, _ := json.Marshal(m.ID)
	_ = modkit.PublishTo(ctx, m.To, "available", payload)
	if c.Notify == nil {
		return
	}
	if err := c.Notify(ctx, Notification{Namespace: ctx.Self().Namespace, To: m.To, ID: m.ID}); err != nil {
		ctx.Logger().Warn("private message wakeup failed")
	}
}

func (c Config) reply(ctx modkit.Context, in api.ReplyInput) (api.Message, error) {
	if err := validateBody(in.Body, len(in.Attachments) > 0); err != nil {
		return api.Message{}, err
	}
	args, err := byID(ctx, in.ID, in.Body, in.Attachments)
	if err != nil {
		return api.Message{}, err
	}
	if in.ClientID != "" {
		return c.sendOnce(ctx, args, in.ClientID)
	}
	m, err := one(ctx, "reply", args)
	if err == nil {
		c.notify(ctx, m)
	}
	return m, err
}

func groupBatch(ctx modkit.Context, in api.ByID) ([]api.SavedCopy, error) {
	caller, err := mailbox(ctx)
	if err != nil {
		return nil, err
	}
	if !uuid.MatchString(in.ID) {
		return nil, invalid("expected message UUID")
	}
	rows, err := storage.Query[api.SavedCopy](ctx, "group_batch", map[string]any{"caller": caller, "id": in.ID})
	if err == nil && len(rows) == 0 {
		return nil, unavailable()
	}
	return rows, err
}

func read(ctx modkit.Context, in api.ByID) (api.Message, error) {
	args, err := byID(ctx, in.ID, "", nil)
	if err != nil {
		return api.Message{}, err
	}
	return one(ctx, "read", args)
}

func byID(ctx modkit.Context, id, body string, uploads []api.Upload) (map[string]any, error) {
	caller, err := mailbox(ctx)
	if err != nil {
		return nil, err
	}
	if !uuid.MatchString(id) {
		return nil, invalid("expected message UUID")
	}
	args, err := messageArgs(ctx, caller, body, uploads)
	if err != nil {
		return nil, err
	}
	args["id"] = id
	return args, nil
}

func one(ctx modkit.Context, op string, args map[string]any) (api.Message, error) {
	rows, err := storage.Query[api.Message](ctx, op, args)
	if err != nil {
		return api.Message{}, err
	}
	if len(rows) == 0 {
		return api.Message{}, unavailable()
	}
	return rows[0], nil
}

func unavailable() error { return &modkit.Error{Code: "not_found", Message: "message unavailable"} }

func page(op string) func(modkit.Context, api.ListInput) ([]api.Message, error) {
	return func(ctx modkit.Context, in api.ListInput) ([]api.Message, error) {
		caller, err := mailbox(ctx)
		if err != nil {
			return nil, err
		}
		if in.After != "" && !uuid.MatchString(in.After) {
			return nil, invalid("expected message UUID for after")
		}
		limit := api.DefaultPageSize
		if in.Limit != nil {
			limit = *in.Limit
		}
		if limit < 1 || limit > api.MaxPageSize {
			return nil, invalid("limit must be between 1 and 16")
		}
		rows, err := storage.Query[api.Message](ctx, op, map[string]any{"caller": caller, "after": in.After, "limit": limit})
		if err == nil && rows == nil {
			rows = []api.Message{}
		}
		return rows, err
	}
}
