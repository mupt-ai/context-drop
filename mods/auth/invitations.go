package auth

import (
	"encoding/json"
	"net/mail"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

// Policy controls discovery and invocation. Even a grant of the method itself
// must not let a delegate (or a credential created by the owner) manage access.
func requireOwner(ctx modkit.Context) error {
	id, err := personal(ctx)
	if err != nil {
		return err
	}
	_, err = one[bool](ctx, "owner", args{"person": id})
	return err
}

func invitationEmail(ctx modkit.Context, in api.InviteInput) (string, error) {
	if err := requireOwner(ctx); err != nil {
		return "", err
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || len(email) > 254 {
		return "", &modkit.Error{Code: "invalid_input", Message: "expected an email address"}
	}
	return email, nil
}

// Serialize invitation and account writes even when neither row exists yet.
// A separate statement after the lock sees the previous writer's commit.
func writeEmail[T any](ctx modkit.Context, statement string, in args, missing error) (T, error) {
	var out T
	input, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	rows, err := storage.Transaction(ctx, storage.Statement{Name: "lockEmail", Args: input}, storage.Statement{Name: statement, Args: input})
	if err != nil {
		return out, err
	}
	if len(rows) != 2 || len(rows[1]) != 1 {
		return out, missing
	}
	err = json.Unmarshal(rows[1][0], &out)
	return out, err
}

func (cfg Config) invite(ctx modkit.Context, in api.InviteInput) (api.Invitation, error) {
	email, err := invitationEmail(ctx, in)
	if err != nil {
		return api.Invitation{}, err
	}
	inv, err := writeEmail[api.Invitation](ctx, "invite", args{"email": email}, &modkit.Error{Code: "invalid_input", Message: "already a member"})
	if err != nil {
		return api.Invitation{}, err
	}
	inv.SignInURL = cfg.PublicURL + "/console/"
	return inv, nil
}

func (cfg Config) invitations(ctx modkit.Context, _ struct{}) ([]api.Invitation, error) {
	if err := requireOwner(ctx); err != nil {
		return nil, err
	}
	list, err := storage.Query[api.Invitation](ctx, "invitations", args{})
	if err != nil {
		return nil, err
	}
	if list == nil {
		return []api.Invitation{}, nil
	}
	for i := range list {
		list[i].SignInURL = cfg.PublicURL + "/console/"
	}
	return list, nil
}

func cancelInvite(ctx modkit.Context, in api.InviteInput) (bool, error) {
	email, err := invitationEmail(ctx, in)
	if err != nil {
		return false, err
	}
	return writeEmail[bool](ctx, "cancelInvite", args{"email": email}, denied)
}
