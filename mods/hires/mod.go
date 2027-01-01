// Package hires manages hosted agents and their durable inboxes.
package hires

import (
	"regexp"
	"strings"
	"unicode"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func Mod() modkit.Definition {
	return modkit.Definition{
		Name: api.Name, Version: "1.0.0", Description: "Hosted agents with durable memory",
		Requires: map[string]string{storage.Name: "1.1.0"}, Permissions: []string{storage.QueryMethod, api.SendMethod, api.HistoryMethod},
		Methods: map[string]modkit.Method{
			"tools":        modkit.Handle("List exact hire grants as owner", byID[[]api.Grant]("tools")),
			"setTools":     modkit.Handle("Replace explicit sender and target grants", setTools(nil)),
			"tool":         modkit.Handle("Run one authorized worker tool step", tool),
			"activity":     modkit.Handle("Read a turn and its tool receipts", activity),
			"steer":        modkit.Handle("Correct your pending head turn before tool dispatch", steer),
			"create":       modkit.Handle("Create a hosted agent owned by the calling person", create),
			"readSettings": modkit.Handle("Read editable hire settings and revision as owner", byID[api.Settings]("readSettings")),
			"update":       modkit.Handle("Replace hire settings at the given revision as owner when no lease is live", update),
			"get":          modkit.Handle("Read a hire", byID[api.Hire]("get")),
			"list":         modkit.Handle("List up to 50 accessible hires after an ID", list),
			"delegate":     modkit.Handle("Replace the principal allowed to send and read their own turns. Empty revokes.", delegate),
			"pause":        modkit.Handle("Suspend work and invalidate the current lease", byID[api.Hire]("pause")),
			"resume":       modkit.Handle("Resume a paused hire", byID[api.Hire]("resume")),
			"fire":         modkit.Handle("Permanently retire a hire and cancel outstanding work", byID[api.Hire]("fire")),
			"send":         modkit.Handle("Queue a message", send),
			"history":      modkit.Handle("Read up to eight turns after a sequence number", history),
			"readMemory":   modkit.Handle("Read the current memory as owner", byID[api.Memory]("readMemory")),
			"claim":        modkit.Handle("Lease the oldest turn as this agent", byID[api.Work]("claim")),
			"renew":        modkit.Handle("Extend a live worker lease", renew),
			"finish":       modkit.Handle("Commit reply and replacement memory, or mark the leased turn failed", finish),
		},
	}
}

var (
	uuid      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	principal = regexp.MustCompile(`^(person|machine|agent|key):[a-zA-Z0-9_.-]{1,128}$`)
)

func invalid(msg string) error { return &modkit.Error{Code: "invalid_input", Message: msg} }

type args map[string]any

func query[T any](ctx modkit.Context, name string, a args) ([]T, error) {
	caller := ctx.Caller()
	if caller.Provider || !principal.MatchString(caller.ID) || caller.Namespace != ctx.Self().Namespace {
		return nil, &modkit.Error{Code: "denied", Message: "expected an organization principal"}
	}
	if id, ok := a["id"]; ok && !uuid.MatchString(id.(string)) {
		return nil, invalid("expected a hire UUID")
	}
	if worker, ok := ctx.(workerContext); ok {
		a["credential"] = worker.credential
	}
	a["actor"] = caller.ID
	return storage.Query[T](ctx, name, a)
}

func one[T any](ctx modkit.Context, name string, a args) (T, error) {
	var zero T
	rows, err := query[T](ctx, name, a)
	if err != nil {
		return zero, err
	}
	if len(rows) == 0 {
		return zero, &modkit.Error{Code: "unavailable", Message: "hire or operation unavailable"}
	}
	return rows[0], nil
}

func byID[T any](name string) func(modkit.Context, api.ByID) (T, error) {
	return func(ctx modkit.Context, in api.ByID) (T, error) { return one[T](ctx, name, args{"id": in.ID}) }
}

func label(s string) bool {
	return s != "" && len(s) <= 256 && !strings.ContainsFunc(s, unicode.IsControl)
}
func validText(s string, maxBytes int) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0) && len(s) <= maxBytes
}

func create(ctx modkit.Context, in api.CreateInput) (api.Hire, error) {
	if !strings.HasPrefix(ctx.Caller().ID, "person:") {
		return api.Hire{}, &modkit.Error{Code: "denied", Message: "only people can hire"}
	}
	a, err := settingsArgs(in.Name, in.Model, in.Instructions)
	if err != nil {
		return api.Hire{}, err
	}
	return one[api.Hire](ctx, "create", a)
}

func settingsArgs(name, model, instructions string) (args, error) {
	name, model = strings.TrimSpace(name), strings.TrimSpace(model)
	if !label(name) || !label(model) || len(instructions) > 16384 || strings.ContainsRune(instructions, 0) {
		return nil, invalid("expected name and model of 1-256 bytes and instructions up to 16 KiB")
	}
	return args{"name": name, "model": model, "instructions": instructions}, nil
}

func update(ctx modkit.Context, in api.Settings) (api.Hire, error) {
	if in.Revision < 1 {
		return api.Hire{}, invalid("expected a positive settings revision")
	}
	a, err := settingsArgs(in.Name, in.Model, in.Instructions)
	if err != nil {
		return api.Hire{}, err
	}
	a["id"], a["revision"] = in.ID, in.Revision
	return one[api.Hire](ctx, "update", a)
}

func list(ctx modkit.Context, in api.ListInput) ([]api.Hire, error) {
	a := args{}
	if in.After != "" {
		if !uuid.MatchString(in.After) {
			return nil, invalid("expected a UUID cursor")
		}
		a["after"] = in.After
	}
	return query[api.Hire](ctx, "list", a)
}

func delegate(ctx modkit.Context, in api.DelegateInput) (api.Hire, error) {
	if in.Principal != "" && (!principal.MatchString(in.Principal) || in.Principal == ctx.Caller().ID) {
		return api.Hire{}, invalid("expected a principal ID or empty string")
	}
	return one[api.Hire](ctx, "delegate", args{"id": in.ID, "principal": in.Principal})
}

func send(ctx modkit.Context, in api.SendInput) (api.Turn, error) {
	if !validText(in.Text, 8192) {
		return api.Turn{}, invalid("expected a message of 1-8192 bytes")
	}
	return one[api.Turn](ctx, "send", args{"id": in.ID, "text": in.Text})
}

func history(ctx modkit.Context, in api.HistoryInput) ([]api.Turn, error) {
	if in.After < 0 {
		return nil, invalid("expected a nonnegative sequence")
	}
	return query[api.Turn](ctx, "history", args{"id": in.ID, "after": in.After})
}

func renew(ctx modkit.Context, in api.RenewInput) (api.Renewal, error) {
	if !uuid.MatchString(in.Lease) {
		return api.Renewal{}, invalid("expected a lease UUID")
	}
	return one[api.Renewal](ctx, "renew", args{"id": in.ID, "lease": in.Lease})
}

func finish(ctx modkit.Context, in api.FinishInput) (api.Turn, error) {
	if !uuid.MatchString(in.Lease) {
		return api.Turn{}, invalid("expected a lease UUID")
	}
	a := args{"id": in.ID, "lease": in.Lease}
	if in.Failed {
		if in.Reply != "" || in.Memory != "" {
			return api.Turn{}, invalid("failed turns cannot write reply or memory")
		}
	} else {
		if !validText(in.Reply, 8192) || !validText(in.Memory, 65536) {
			return api.Turn{}, invalid("expected nonempty reply up to 8 KiB and memory up to 64 KiB")
		}
		a["reply"], a["memory"] = in.Reply, in.Memory
	}
	return one[api.Turn](ctx, "finish", a)
}
