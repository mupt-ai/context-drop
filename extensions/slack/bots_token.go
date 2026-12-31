package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// BotConfig is the configuration token the server makes and deletes bots' apps with, sealed. Slack
// expires it after 12 hours; the server rotates it with its refresh token before then.
type BotConfig struct {
	TokenSealed   string    `json:"token_sealed"`
	RefreshSealed string    `json:"refresh_sealed"`
	Expires       time.Time `json:"expires"`
	TeamID        string    `json:"team_id"`
	UserID        string    `json:"user_id"`
	By            string    `json:"by"`
}

var rotateMu sync.Mutex

// rotate trades a refresh token for a fresh configuration token pair.
func (e *Ext) rotate(ctx context.Context, refresh string) (token, next string, cfg BotConfig, err error) {
	// Slack reads this method's argument from a form, and it takes no token: the refresh token is the credential.
	raw, err := Client{Base: e.API}.Form(ctx, "tooling.tokens.rotate", url.Values{"refresh_token": {refresh}})
	if err != nil {
		return "", "", cfg, err
	}
	var out struct {
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
		TeamID       string `json:"team_id"`
		UserID       string `json:"user_id"`
		Exp          int64  `json:"exp"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", cfg, err
	}
	if out.Token == "" || out.RefreshToken == "" {
		return "", "", cfg, errors.New("slack tooling.tokens.rotate returned no token")
	}
	exp := time.Unix(out.Exp, 0).UTC()
	if out.Exp == 0 {
		exp = time.Now().Add(12 * time.Hour).UTC()
	}
	if cfg.TokenSealed, err = e.host.Seal(out.Token); err != nil {
		return "", "", cfg, err
	}
	if cfg.RefreshSealed, err = e.host.Seal(out.RefreshToken); err != nil {
		return "", "", cfg, err
	}
	cfg.Expires, cfg.TeamID, cfg.UserID = exp, out.TeamID, out.UserID
	return out.Token, out.RefreshToken, cfg, nil
}

// TokenLost is the code of the error that says Slack no longer takes the org's configuration token, and
// the server has forgotten it: `slack setup` gives it another.
const TokenLost = "slack_token"

// refused reports an answer from Slack that says a configuration token is no use any more: revoked, run
// out, or not one. Slack revokes a token that is renewed, and the ones a person revokes on its page.
func refused(err error) bool {
	var se *Error
	return errors.As(err, &se) && slices.Contains([]string{"token_revoked", "token_expired", "invalid_auth", "not_authed", "invalid_refresh_token"}, se.Code)
}

var errNoBotConfig = errors.New("agents get their own Slack bots only with the org's own Slack app: run `cdrop slack setup`, which makes it and shows where to get the token Slack asks for")

// configToken is the org's configuration token, renewed first when it has under an hour left.
func (e *Ext) configToken(ctx context.Context, org string) (string, error) {
	return e.token(ctx, org, false)
}

// token is the org's configuration token, renewed with its refresh token first when it has under an hour
// left, or when renew says Slack refused it. One Slack will not renew is forgotten, so the org is asked
// for another rather than told it has one.
func (e *Ext) token(ctx context.Context, org string, renew bool) (string, error) {
	rotateMu.Lock()
	defer rotateMu.Unlock()
	st, err := e.get(org)
	if err != nil {
		return "", err
	}
	c := st.BotConfig
	if c == nil {
		return "", errNoBotConfig
	}
	if !renew && time.Until(c.Expires) > time.Hour {
		return e.host.Unseal(c.TokenSealed)
	}
	refresh, err := e.host.Unseal(c.RefreshSealed)
	if err != nil {
		return "", err
	}
	tok, _, fresh, err := e.rotate(ctx, refresh)
	if refused(err) {
		return e.lost(org, *c, err)
	}
	if err != nil {
		return "", fmt.Errorf("could not renew the Slack configuration token (%v)", err)
	}
	fresh.By = c.By
	return tok, e.keep(org, fresh)
}

// lost forgets a configuration token Slack will not renew, and says how the org gets another. Another
// server may have renewed it in the meantime, which spends the refresh token this one tried: then the
// token it kept is the org's.
func (e *Ext) lost(org string, c BotConfig, cause error) (string, error) {
	var now *BotConfig
	err := e.update(org, func(st *state) error {
		if st.BotConfig == nil || st.BotConfig.RefreshSealed != c.RefreshSealed {
			now = st.BotConfig
			return errNoChange
		}
		st.BotConfig = nil
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		return "", err
	}
	if now != nil {
		return e.host.Unseal(now.TokenSealed)
	}
	e.host.Log().Warn("slack configuration token lost", "org", org, "err", cause)
	var se *Error
	code := ""
	if errors.As(cause, &se) {
		code = " (" + se.Code + ")"
	}
	return "", agentapi.Errorf(TokenLost, "Slack no longer takes the configuration token the server held for this org%s. The org's Slack app and its bots are as they were, "+
		"but the server makes and changes them with that token: run `cdrop slack setup` to give it a new one, which keeps the app the org has", code)
}

// keep saves the configuration token pair Slack just gave. Slack retired the pair before it as it answered, so a
// save that fails is tried again for a few seconds: giving up leaves the org with a refresh token that no longer works.
func (e *Ext) keep(org string, cfg BotConfig) error {
	for wait := 100 * time.Millisecond; ; wait *= 3 {
		err := e.update(org, func(st *state) error { st.BotConfig = &cfg; return nil })
		if err == nil {
			return nil
		}
		if wait > 3*time.Second {
			return fmt.Errorf("the server could not save the new configuration token Slack gave it (%v); run `cdrop slack setup` with a new one", err)
		}
		time.Sleep(wait)
	}
}

// keepConfig trades a configuration token's refresh token for a fresh pair, which proves it works and
// starts a new 12 hours, and keeps it for the org. It returns the fresh token.
func (e *Ext) keepConfig(ctx context.Context, org, by, refresh string) (string, error) {
	rotateMu.Lock()
	defer rotateMu.Unlock()
	tok, _, cfg, err := e.rotate(ctx, refresh)
	if err != nil {
		return "", err
	}
	if inst, _, werr := e.workspace(org); werr == nil && cfg.TeamID != "" && inst.TeamID != cfg.TeamID {
		return "", fmt.Errorf("that token is for workspace %s, but the org is connected to %s (%s)", cfg.TeamID, inst.TeamName, inst.TeamID)
	}
	cfg.By = by
	return tok, e.keep(org, cfg)
}
