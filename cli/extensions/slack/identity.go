package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"time"

	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

func (e *Ext) identity(org, agent string) (extensionapi.AgentIdentity, error) {
	h, ok := e.host.(extensionapi.IdentityHost)
	if !ok {
		return extensionapi.AgentIdentity{}, errors.New("agent profiles unavailable")
	}
	return h.AgentIdentity(org, agent)
}

// CheckName runs before a rename, including for bots waiting for installation.
func (e *Ext) CheckName(org, agent, name string) error {
	st, err := e.get(org)
	if err != nil {
		return err
	}
	if agent == "" { // Agent creation automatically makes a bot if configured.
		if st.BotConfig == nil {
			return nil
		}
		_, err = validBotName(name)
		return err
	}
	e.resolveNames(org, st.Bots)
	var linked, collision bool
	for _, b := range st.Bots {
		if b.Agent == agent {
			linked = true
		} else if strings.EqualFold(b.Name, name) {
			collision = true
		}
	}
	if !linked {
		return nil
	}
	if collision {
		return errors.New("another Slack bot already has that name")
	}
	_, err = validBotName(name)
	return err
}

// Slack has no clear-icon operation. Use the agent's initials instead of leaving
// a removed photo on its profile. Agent names are ASCII slugs.
func initialsIcon(name string) ([]byte, error) {
	parts := strings.FieldsFunc(strings.ToUpper(name), func(r rune) bool { return r == '-' })
	if len(parts) == 0 {
		return nil, errors.New("missing agent initials")
	}
	initials := parts[0][:1]
	if len(parts) > 1 {
		initials += parts[len(parts)-1][:1]
	}
	small := image.NewRGBA(image.Rect(0, 0, 24, 24))
	draw.Draw(small, small.Bounds(), image.NewUniform(color.RGBA{37, 70, 65, 255}), image.Point{}, draw.Src)
	d := font.Drawer{Dst: small, Src: image.White, Face: basicfont.Face7x13, Dot: fixed.P((24-7*len(initials))/2, 17)}
	d.DrawString(initials)
	img := image.NewRGBA(image.Rect(0, 0, IconMinSide, IconMinSide))
	draw.CatmullRom.Scale(img, img.Bounds(), small, small.Bounds(), draw.Src, nil)
	var buf bytes.Buffer
	err := png.Encode(&buf, img)
	return buf.Bytes(), err
}

func iconKey(p extensionapi.AgentIdentity) string {
	if p.Version == "" {
		return "initials:" + p.Name
	}
	return p.Version
}

const syncPending = "Slack hasn't applied the agent's name or picture yet. Context Drop will retry automatically."

// Report Slack's rejection without exposing raw response bodies, credentials
// or manifest contents to readers of the agent page.
func nameWarning(err error) string {
	var se *Error
	if !errors.As(err, &se) || se.Method != "apps.manifest.update" {
		return ""
	}
	detail := strings.ToLower(se.Code + " " + se.Detail)
	switch {
	case strings.Contains(detail, "reserved"):
		return "Slack reserves that name. Choose another agent name. "
	case strings.Contains(detail, "taken"), strings.Contains(detail, "already"), strings.Contains(detail, "duplicate"), strings.Contains(detail, "in_use"):
		return "That name is already in use in Slack. Choose another agent name. "
	case se.Code == "invalid_manifest" || strings.Contains(detail, "invalid_name"):
		return "Slack rejected the app manifest. Check the agent name. "
	}
	return ""
}

// SyncIdentity always reads the current profile, including after an interrupted
// attempt. A successful half is checkpointed independently of the other.
func (e *Ext) SyncIdentity(ctx context.Context, org, agent string) error {
	st, err := e.get(org)
	if err != nil {
		return err
	}
	var pending string
	for _, b := range st.Bots {
		if b.Agent != agent || !pool.IsPersistentID(agent) {
			continue
		}
		if err := e.syncBot(ctx, org, b); err != nil {
			if pending == "" || nameWarning(err) != "" {
				pending = nameWarning(err) + syncPending
			}
			e.log().Warn("Slack profile sync pending", "org", org, "app", b.AppID, "err", err)
		}
	}
	if pending != "" {
		return errors.New(pending)
	}
	return nil
}

func (e *Ext) syncBot(ctx context.Context, org string, b Bot) error {
	p, err := e.identity(org, b.Agent)
	if err != nil {
		return err
	}
	// A legacy name may be too long. Keep its picture current regardless.
	_, nameErr := validBotName(p.Name)
	if nameErr != nil && b.SyncedIcon == iconKey(p) {
		return nameErr
	}
	if b.SyncedName == p.Name && b.SyncedIcon == iconKey(p) && b.Name == p.Name {
		return nil
	}
	// Serialize across servers without keeping a database transaction open over
	// HTTP. Expiration lets the next pass recover a crashed worker.
	until := time.Now().UTC().Add(time.Minute)
	alreadySynced := errors.New("profile already synced")
	err = e.withBot(org, b.AppID, func(cur *Bot) error {
		if cur.Agent == b.Agent && cur.SyncedName == p.Name && cur.SyncedIcon == iconKey(p) && cur.Name == p.Name {
			return alreadySynced
		}
		if cur.AppID != b.AppID || cur.Agent != b.Agent || cur.SyncUntil.After(time.Now()) || cur.SyncedName != b.SyncedName || cur.SyncedIcon != b.SyncedIcon {
			return errors.New("bot changed during sync")
		}
		cur.SyncUntil = until
		cur.Name = p.Name
		if cur.SyncedName != p.Name {
			cur.SyncedName = ""
		}
		if cur.SyncedIcon != iconKey(p) {
			cur.SyncedIcon = ""
		}
		return nil
	})
	if errors.Is(err, alreadySynced) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	var iconErr error
	if nameErr == nil && b.SyncedName != p.Name {
		nameErr = e.renewing(ctx, org, func() error {
			tok, err := e.configToken(ctx, org)
			if err != nil {
				return err
			}
			// A rename must not change any event subscriptions, scopes or redirects.
			manifest, err := ExportApp(ctx, e.API, tok, b.AppID)
			if err != nil {
				return err
			}
			features, _ := manifest["features"].(map[string]any)
			if _, ok := features["bot_user"].(map[string]any); !ok {
				return errors.New("exported app manifest is missing its bot user")
			}
			return UpdateApp(ctx, e.API, tok, b.AppID, Rename(manifest, p.Name))
		})
	}
	if b.SyncedIcon != iconKey(p) {
		var raw []byte
		if p.Version == "" {
			raw, iconErr = initialsIcon(p.Name)
		} else {
			raw, iconErr = p.Icon()
		}
		if iconErr == nil {
			iconErr = e.setAgentIcon(ctx, org, b.Agent, b.AppID, raw)
		}
	}
	err = e.withBot(org, b.AppID, func(cur *Bot) error {
		if cur.AppID != b.AppID || cur.Agent != b.Agent || !cur.SyncUntil.Equal(until) {
			return fmt.Errorf("bot changed while updating Slack")
		}
		cur.SyncUntil = time.Time{}
		cur.NameWarning = nameWarning(nameErr)
		if nameErr == nil {
			cur.SyncedName = p.Name
		}
		if iconErr == nil {
			cur.SyncedIcon = iconKey(p)
		}
		return nil
	})
	return errors.Join(err, nameErr, iconErr)
}

// Run reconciles existing installations, missed notifications and partial
// failures. Don't issue HTTP requests while iterating the store's rows.
func (e *Ext) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		var work []struct {
			org string
			b   Bot
		}
		err := e.host.Each(Name, func(org string, data json.RawMessage) error {
			var st state
			if err := json.Unmarshal(data, &st); err != nil {
				return err
			}
			for _, b := range st.Bots {
				if pool.IsPersistentID(b.Agent) {
					work = append(work, struct {
						org string
						b   Bot
					}{org, b})
				}
			}
			return nil
		})
		if err != nil {
			e.log().Warn("Slack bot profile scan", "err", err)
		}
		for _, w := range work {
			if ctx.Err() != nil {
				return
			}
			if err := e.syncBot(ctx, w.org, w.b); err != nil {
				e.log().Warn("Slack profile sync pending", "app", w.b.AppID, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Keep standalone edits and scope upgrades from crossing a rebind or sync.
func (e *Ext) lockProfile(org string, b Bot) (func(), error) {
	until := time.Now().UTC().Add(time.Minute)
	err := e.withBot(org, b.AppID, func(cur *Bot) error {
		if cur.AppID != b.AppID || cur.Agent != b.Agent || cur.SyncUntil.After(time.Now()) {
			return errors.New("the bot changed or is syncing; try again")
		}
		cur.SyncUntil = until
		return nil
	})
	return func() {
		_ = e.withBot(org, b.AppID, func(cur *Bot) error {
			if cur.SyncUntil.Equal(until) {
				cur.SyncUntil = time.Time{}
			}
			return nil
		})
	}, err
}
