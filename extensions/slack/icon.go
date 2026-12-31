package slack

// An app's icon is the picture Slack shows for the org's own app and for each agent's bot: on its
// messages, its profile and the app directory. A manifest has no icon, so the icon goes to Slack's
// apps.icon.set, with the configuration token the server makes and changes the org's apps with. Slack
// documents that method with a user token's app_configurations:write rather than a configuration token,
// so it may refuse the server's token: then the icon is changed by hand, on the app's page in Slack.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg" // icons are PNG or JPEG
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// Slack takes an app icon from IconMinSide to IconMaxSide pixels a side.
const (
	IconMinSide = 512
	IconMaxSide = 2000
)

// SettingsURL is an app's Basic Information page in Slack, where its icon is changed by hand.
func SettingsURL(appID string) string {
	return "https://api.slack.com/apps/" + url.PathEscape(appID) + "/general"
}

// checkIcon says whether raw is a picture Slack takes as an app icon, and gives its format: a PNG or
// JPEG from IconMinSide to IconMaxSide pixels a side, which decodes. The size is read before the picture
// is decoded, so a small file that claims to be huge is refused before it takes any memory.
func checkIcon(raw []byte) (format string, err error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (format != "png" && format != "jpeg") {
		return "", agentapi.Errorf("bad_request", "an app icon is a PNG or JPEG image")
	}
	if cfg.Width < IconMinSide || cfg.Height < IconMinSide || cfg.Width > IconMaxSide || cfg.Height > IconMaxSide {
		return "", agentapi.Errorf("bad_request", "Slack takes an app icon from %d to %d pixels a side, and this one is %d by %d",
			IconMinSide, IconMaxSide, cfg.Width, cfg.Height)
	}
	if _, _, err := image.Decode(bytes.NewReader(raw)); err != nil {
		return "", agentapi.Errorf("bad_request", "the image could not be read")
	}
	return format, nil
}

// SetIcon gives an app a new icon, PNG or JPEG bytes, with a token that can change the app. Only the
// picture itself is sent, never a link for Slack to fetch it from.
func SetIcon(ctx context.Context, base, token, appID string, raw []byte, format string) error {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("app_id", appID); err != nil {
		return err
	}
	head := textproto.MIMEHeader{}
	head.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="icon.%s"`, format))
	head.Set("Content-Type", "image/"+format)
	part, err := form.CreatePart(head)
	if err != nil {
		return err
	}
	if _, err := part.Write(raw); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	c := Client{Token: token, Base: base}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/apps.icon.set", &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	_, err = c.do(req, "apps.icon.set")
	return err
}

// iconRefusals are what Slack answers when the server's token may not change an app's icon: the token is
// not one the method takes, or its owner can't edit the app, as with an app the org brought.
var iconRefusals = []string{
	"not_allowed_token_type", "missing_scope", "no_permission", "app_not_owned_by_manager_app", "app_edit_disabled",
	"access_denied", "restricted_action", "enterprise_is_restricted", "team_access_not_granted",
	"method_deprecated", "deprecated_endpoint", "unknown_method",
	// What a token renewed once already is still refused with.
	"invalid_auth", "not_authed", "token_revoked", "token_expired",
}

// SetIcon implements extensions.Iconer: it gives the org's own app, or one of its agents' bots, a new icon.
// app must be one of the org's own, and the picture one Slack takes, before Slack is asked; the picture
// goes to Slack and is not kept. An error with the code "refused" means Slack would not take it from the
// server: the icon is changed on the app's page in Slack instead.
func (e *Ext) SetIcon(ctx context.Context, org, app string, raw []byte) error {
	return e.setIcon(ctx, org, app, raw, func(st state) bool {
		return (st.App != nil && st.App.AppID == app) || slices.ContainsFunc(st.Bots, func(b Bot) bool { return b.AppID == app })
	}, fmt.Sprintf("%s has no Slack app %s of its own", org, app))
}

// SetAgentIcon implements extensions.AgentIconer: it gives one agent's own bot a new icon. The bot must
// be agent's now, and not archived, both when it is asked and again just before Slack is: a bot given to
// another agent meanwhile, or an app the org brought that was let go and brought again for another, is
// refused. Slack's call itself holds no lock, so a bot given to another agent while Slack is changing its
// icon still gets the picture it was sent.
func (e *Ext) SetAgentIcon(ctx context.Context, org, agent, app string, raw []byte) error {
	icon, err := iconOf(raw)
	if err != nil {
		return err
	}
	return e.setIcon(ctx, org, app, icon, func(st state) bool {
		return slices.ContainsFunc(st.Bots, func(b Bot) bool { return b.AppID == app && b.Agent == agent && !b.Archived })
	}, fmt.Sprintf("%s has no Slack bot %s of its own", agent, app))
}

// setIcon gives an app of the org's a new icon, when ours says it may be changed so.
func (e *Ext) setIcon(ctx context.Context, org, app string, raw []byte, ours func(state) bool, notOurs string) error {
	may := func() error {
		st, err := e.get(org)
		if err != nil {
			return err
		}
		if app == "" || !ours(st) {
			return agentapi.Errorf("not_found", "%s", notOurs)
		}
		if st.BotConfig == nil {
			return agentapi.Errorf("refused", "the server has no Slack configuration token for %s to change the icon with", org)
		}
		return nil
	}
	if err := may(); err != nil {
		return err
	}
	format, err := checkIcon(raw)
	if err != nil {
		return err
	}
	err = e.renewing(ctx, org, func() error {
		tok, err := e.configToken(ctx, org)
		if err != nil {
			return err
		}
		// Asked again with the token in hand: renewing it may have taken a while.
		if err := may(); err != nil {
			return err
		}
		return SetIcon(ctx, e.API, tok, app, raw, format)
	})
	if err == nil {
		e.host.Log().Info("slack app icon changed", "org", org, "app", app)
		e.iconMu.Lock()
		delete(e.icons, org+"|"+app)
		if e.iconsSet == nil {
			e.iconsSet = map[string]int{}
		}
		e.iconsSet[org+"|"+app]++
		e.iconMu.Unlock()
	}
	return iconError(err)
}

// shownIcon is the picture a bot shows in Slack, as Slack said it at a time.
type shownIcon struct {
	url string
	at  time.Time
}

// iconFresh is how long what Slack says a bot's picture is holds before it is asked again.
const iconFresh = 10 * time.Minute

// cachedBotIcon returns immediately; a cold result leaves the hire's initials in
// place until a poll can show its picture. Only installed bots can have one.
func (e *Ext) cachedBotIcon(org string, b Bot) string {
	if b.TokenSealed == "" || b.BotUserID == "" {
		return ""
	}
	key := org + "|" + b.AppID
	e.iconMu.Lock()
	had := e.icons[key]
	e.iconMu.Unlock()
	if time.Since(had.at) >= iconFresh {
		e.tryRefresh("icon/"+key, func() { e.botIcon(context.Background(), org, b) })
	}
	return had.url
}

// botIcon is the picture b shows people in Slack, its bot user's, as Slack says with b's own token, as a
// data: address: the console loads pictures from the server alone. Slack is asked at most every few
// minutes; a bot not installed yet has no picture, and one Slack could not be asked about keeps the one it
// had.
func (e *Ext) botIcon(ctx context.Context, org string, b Bot) string {
	if b.TokenSealed == "" || b.BotUserID == "" {
		return ""
	}
	key := org + "|" + b.AppID
	e.iconMu.Lock()
	had, ok := e.icons[key]
	set := e.iconsSet[key]
	e.iconMu.Unlock()
	if ok && time.Since(had.at) < iconFresh {
		return had.url
	}
	now := had.url
	if tok, err := e.host.Unseal(b.TokenSealed); err == nil {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		raw, err := Client{Token: tok, Base: e.API}.Get(ctx, "users.info", url.Values{"user": {b.BotUserID}})
		var out struct {
			User struct {
				Profile struct {
					Image72 string `json:"image_72"`
				} `json:"profile"`
			} `json:"user"`
		}
		if err == nil && json.Unmarshal(raw, &out) == nil && out.User.Profile.Image72 != "" {
			if data := e.pictureData(ctx, out.User.Profile.Image72); data != "" {
				now = data
			}
		}
	}
	e.iconMu.Lock()
	// A new icon given while Slack was asked makes what it said old: the next load asks again.
	if e.iconsSet[key] == set {
		if e.icons == nil {
			e.icons = map[string]shownIcon{}
		}
		e.icons[key] = shownIcon{url: now, at: time.Now()}
	}
	e.iconMu.Unlock()
	return now
}

// iconError says what came of asking Slack to change an icon in the words the console shows.
func iconError(err error) error {
	var se *Error
	if !errors.As(err, &se) {
		return err
	}
	switch {
	case se.Code == "invalid_icon_size":
		return agentapi.Errorf("bad_request", "Slack takes an app icon from %d to %d pixels a side", IconMinSide, IconMaxSide)
	case se.Code == "error_bad_format" || se.Code == "unable_to_open_file":
		return agentapi.Errorf("bad_request", "Slack could not read the image as an icon")
	case se.Code == "invalid_app" || se.Code == "invalid_app_id" || se.Code == "app_not_found":
		return agentapi.Errorf("not_found", "Slack no longer has this app")
	case strings.HasPrefix(se.Code, "ratelimited"):
		return agentapi.Errorf("unavailable", "Slack is taking too many changes just now; try again in a minute")
	case slices.Contains(iconRefusals, se.Code):
		return agentapi.Errorf("refused", "Slack would not let Context Drop change this app's icon (%s)", se.Code)
	}
	return agentapi.Errorf("failed", "Slack could not change the icon: %s", se.Code)
}

// pictureMax is the most a bot's picture is fetched up to: Slack's 72-pixel one is a few kilobytes.
const pictureMax = 256 << 10

// pictureData fetches the picture at addr, one Slack gave, and gives it as a data: address. Only Slack's
// own hosts over HTTPS, and the Web API's host (a stand-in's, in tests), are asked, with no redirect
// followed; anything but a PNG, JPEG or GIF under pictureMax is no picture.
func (e *Ext) pictureData(ctx context.Context, addr string) string {
	u, err := url.Parse(addr)
	if err != nil {
		return ""
	}
	api, _ := url.Parse(Client{Base: e.API}.base())
	slackHost := u.Scheme == "https" && (strings.HasSuffix(u.Hostname(), ".slack-edge.com") || strings.HasSuffix(u.Hostname(), ".slack.com"))
	if !slackHost && (api == nil || u.Scheme != api.Scheme || u.Host != api.Host) {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return ""
	}
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	kind, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	kind = strings.TrimSpace(kind)
	if resp.StatusCode != http.StatusOK || (kind != "image/png" && kind != "image/jpeg" && kind != "image/gif") {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, pictureMax+1))
	if err != nil || len(raw) == 0 || len(raw) > pictureMax {
		return ""
	}
	return "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(raw)
}

// iconOf is a kept picture as an app's icon: as it is when it is a square of at least IconMinSide pixels,
// and otherwise drawn again, scaled to fit, in the middle of a clear IconMinSide square, as a PNG.
func iconOf(raw []byte) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	if b.Dx() == b.Dy() && b.Dx() >= IconMinSide {
		return raw, nil
	}
	scale := float64(IconMinSide) / float64(max(b.Dx(), b.Dy()))
	w, h := max(1, int(float64(b.Dx())*scale)), max(1, int(float64(b.Dy())*scale))
	off := image.Pt((IconMinSide-w)/2, (IconMinSide-h)/2)
	out := image.NewRGBA(image.Rect(0, 0, IconMinSide, IconMinSide))
	src := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(src, src.Bounds(), img, b.Min, draw.Src)
	// Each pixel of the square takes the source pixel it falls on: a picture this small has no detail to
	// lose by it.
	for y := 0; y < h; y++ {
		sy := min(b.Dy()-1, y*b.Dy()/h)
		for x := 0; x < w; x++ {
			sx := min(b.Dx()-1, x*b.Dx()/w)
			copy(out.Pix[(off.Y+y)*out.Stride+(off.X+x)*4:][:4], src.Pix[sy*src.Stride+sx*4:][:4])
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
