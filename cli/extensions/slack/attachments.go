package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// file is a file a Slack message came with, as its event gives it. Only what an agent is told about it is
// read: where Slack keeps the file (url_private and the like) is left out, since it is not for agents.
type file struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Title    string `json:"title"`
	Mimetype string `json:"mimetype"`
	Size     int64  `json:"size"`
}

// maxNamedFiles is how many of a message's files an agent is told the names of; the rest are counted.
const maxNamedFiles = 10

// A persistent agent is given the PNG and JPEG images of a message said to it, no more than maxGiven of them,
// each no larger than maxImageBytes, nor more than maxPixels when decoded. The agent's server fetches them when
// the agent takes the message in (Attachment), and its worker fits them to the model.
const (
	maxGiven      = 4
	maxImageBytes = 5 << 20
	maxPixels     = 40_000_000
)

var givenTypes = []string{"image/png", "image/jpeg"}

// content is what a person said in a message, with a note of the files it came with: those its agent is
// given with it (ev.given), and those it is only told of, so a screenshot sent with "this", or alone, is
// never lost without a word.
func content(ev event) string {
	note := attachments(ev)
	switch {
	case note == "":
		return ev.Text
	case strings.TrimSpace(ev.Text) == "":
		return note
	}
	return ev.Text + "\n\n" + note
}

// attachments says which files a message came with, or "" for none. A message Slack says shared a file,
// with no file in it (one the app may not see), still says it had one.
func attachments(ev event) string {
	if len(ev.Files) == 0 && ev.Subtype != "file_share" {
		return ""
	}
	var given, told []string
	for _, f := range ev.Files {
		switch {
		case slices.Contains(ev.given, f.ID):
			given = append(given, f.describe())
		default:
			told = append(told, f.describe())
		}
	}
	if n := len(told) - maxNamedFiles; n > 0 {
		told = append(told[:maxNamedFiles], fmt.Sprintf("and %d more", n))
	}
	var lines []string
	if len(given) > 0 {
		lines = append(lines, "[Attached on Slack, and given to you with this message: "+strings.Join(given, "; ")+".]")
	}
	if len(told) > 0 || len(given) == 0 {
		what := "a file"
		if len(told) > 0 {
			what = strings.Join(told, "; ")
		}
		lines = append(lines, "[Attached on Slack, which you can't open: "+what+". Ask them for what you need from it as text.]")
	}
	return strings.Join(lines, "\n")
}

// give marks the files of a message said to a persistent agent that it is given, and returns them as the
// server carries them to the agent's server: which file, in which message, through which install (app, the
// agent's own bot, or empty for the org's app). Only a workspace's own conversation gives any: not one
// shared with another organization, nor a message from a person of another workspace.
func give(ev *event, team, app string, shared bool) []pool.Attachment {
	if shared || (ev.UserTeam != "" && ev.UserTeam != team) {
		return nil
	}
	var out []pool.Attachment
	for _, f := range ev.Files {
		if len(out) == maxGiven {
			break
		}
		if f.ID == "" || !slices.Contains(givenTypes, f.Mimetype) || f.Size <= 0 || f.Size > maxImageBytes {
			continue
		}
		ref, _ := json.Marshal(fileRef{Team: team, App: app, Channel: ev.Channel, TS: ev.TS, User: ev.User, File: f.ID})
		out = append(out, pool.Attachment{Ref: string(ref), Name: oneLineName(f.Name), Type: f.Mimetype, Size: f.Size})
		ev.given = append(ev.given, f.ID)
	}
	return out
}

// fileRef is which file an agent was given: the file, the message it came with and who said it, and the
// install that took it.
type fileRef struct {
	Team    string `json:"team"`
	App     string `json:"app,omitempty"`
	Channel string `json:"channel"`
	TS      string `json:"ts"`
	User    string `json:"user"`
	File    string `json:"file"`
}

// What the agent is told when a file it was given cannot be fetched. None names an address or a secret.
var (
	errNotThisFile  = errors.New("it is not a file this message came with")
	errNotInstalled = errors.New("the Slack app that took the message is no longer installed")
	errNotAllowed   = errors.New("the person may no longer reach you there")
	errNoFilesScope = errors.New("the org's Slack app may not read files: an owner installs it again with `cdrop slack install`")
	errRefused      = errors.New("Slack would not give it")
	errNoAddress    = errors.New("Slack gave no address it may be fetched from")
	errTooLarge     = fmt.Errorf("it is larger than %d MB", maxImageBytes>>20)
	errNotImage     = errors.New("only PNG and JPEG images are opened")
)

// Attachment implements extensionapi.Attacher: it fetches a file a message to agent came with, through the
// install that took the message, once it has checked again that the agent may have it. The install must
// still be there and still the agent's (its own bot, or the org's app it speaks as), the person may still
// reach the agent there, and Slack must say the file is theirs, in that conversation, and an image small
// enough. The file is fetched from Slack's own file host only, and nowhere it redirects to.
func (e *Ext) Attachment(ctx context.Context, org, agent string, a pool.Attachment) (extensionapi.File, error) {
	var ref fileRef
	if json.Unmarshal([]byte(a.Ref), &ref) != nil || ref.Team == "" || ref.Channel == "" || ref.User == "" || ref.File == "" {
		return extensionapi.File{}, errNotThisFile
	}
	tok, err := e.attachmentToken(ctx, org, agent, ref)
	if err != nil {
		return extensionapi.File{}, err
	}
	raw, err := Client{Token: tok, Base: e.API}.Form(ctx, "files.info", url.Values{"file": {ref.File}})
	var se *Error
	switch {
	case errors.As(err, &se) && se.Code == "missing_scope" && ref.App != "":
		// The bot was installed before bots asked for files:read, or without it: it is shown as needing approving
		// again, and the agent is told how.
		_ = e.withBot(org, ref.App, func(b *Bot) error {
			// Its manifest is written again too before it is approved, in case it was changed in Slack since.
			b.Scopes = slices.DeleteFunc(slices.Clone(b.Scopes), func(s string) bool { return s == "files:read" })
			b.Asks = nil
			return nil
		})
		return extensionapi.File{}, fmt.Errorf("your Slack bot may not open files until it is approved again in Slack: `cdrop agent slack %s` gives the link", persistentName(agent))
	case errors.As(err, &se) && se.Code == "missing_scope":
		return extensionapi.File{}, errNoFilesScope
	case err != nil:
		return extensionapi.File{}, errRefused
	}
	var info struct {
		File struct {
			User     string                                `json:"user"`
			Mimetype string                                `json:"mimetype"`
			Size     int64                                 `json:"size"`
			External bool                                  `json:"is_external"`
			Channels []string                              `json:"channels"`
			Groups   []string                              `json:"groups"`
			IMs      []string                              `json:"ims"`
			Shares   map[string]map[string]json.RawMessage `json:"shares"`
			Download string                                `json:"url_private_download"`
		} `json:"file"`
	}
	if json.Unmarshal(raw, &info) != nil {
		return extensionapi.File{}, errRefused
	}
	f := info.File
	in := slices.Contains(f.Channels, ref.Channel) || slices.Contains(f.Groups, ref.Channel) || slices.Contains(f.IMs, ref.Channel)
	for _, where := range f.Shares {
		_, ok := where[ref.Channel]
		in = in || ok
	}
	switch {
	case f.User != ref.User || !in || f.External:
		return extensionapi.File{}, errNotThisFile
	case !slices.Contains(givenTypes, f.Mimetype):
		return extensionapi.File{}, errNotImage
	case f.Size > maxImageBytes:
		return extensionapi.File{}, errTooLarge
	}
	return e.download(ctx, tok, f.Download, f.Mimetype)
}

// persistentName is a persistent agent's name, from its agent ID.
func persistentName(agent string) string {
	machine, _, _ := pool.SplitID(agent)
	return strings.TrimPrefix(machine, pool.AgentPrefix)
}

// attachmentToken is the token of the install that took the message a file came with, while it is still the
// agent's to be reached through, and the person may still reach the agent.
func (e *Ext) attachmentToken(ctx context.Context, org, agent string, ref fileRef) (string, error) {
	if !e.shost.AsApp(ctx, org, agent) {
		return "", errNotAllowed
	}
	_, linked := e.Member(org, ref.User)
	if ref.App != "" {
		b, err := e.botNamed(org, ref.App)
		switch {
		case err != nil || b.AppID != ref.App || b.TokenSealed == "" || b.Archived:
			return "", errNotInstalled
		case b.Agent != agent || (b.TeamID != "" && b.TeamID != ref.Team) || (e.restricted(org) && !linked):
			return "", errNotAllowed
		}
		return e.unseal(b.TokenSealed)
	}
	inst, tok, err := e.byTeam(ref.Team)
	switch {
	case err != nil || inst.Org != org:
		return "", errNotInstalled
	case inst.Restricted && !linked:
		return "", errNotAllowed
	}
	return tok, nil
}

// download fetches a file from Slack's file host with the token, following no redirect, so the token goes
// nowhere else, and keeps it only if its bytes are the image Slack said it is.
func (e *Ext) download(ctx context.Context, tok, address, declared string) (extensionapi.File, error) {
	u, err := url.Parse(address)
	if err != nil || !e.fileHost(u) {
		return extensionapi.File{}, errNoAddress
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return extensionapi.File{}, errNoAddress
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	cl := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Do(req)
	if err != nil {
		return extensionapi.File{}, errRefused
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return extensionapi.File{}, errRefused
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxImageBytes+1))
	switch {
	case err != nil:
		return extensionapi.File{}, errRefused
	case len(data) > maxImageBytes:
		return extensionapi.File{}, errTooLarge
	}
	// Slack answers a request it won't serve with a page, not an error: the bytes say what came.
	typ := http.DetectContentType(data)
	if typ != declared {
		return extensionapi.File{}, errNotImage
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return extensionapi.File{}, errNotImage
	}
	return extensionapi.File{Data: data, Type: typ}, nil
}

// fileHost says u is Slack's file host, over HTTPS; a server pointed at another Web API (a test's) takes
// files from that one's host instead.
func (e *Ext) fileHost(u *url.URL) bool {
	if u.User != nil {
		return false
	}
	if e.API == "" {
		return u.Scheme == "https" && u.Host == "files.slack.com"
	}
	base, err := url.Parse(e.API)
	return err == nil && u.Scheme == base.Scheme && u.Host == base.Host
}

// describe is a file's name, type and size, as far as the event gives them.
func (f file) describe() string {
	name := oneLineName(f.Name)
	if name == "" {
		name = oneLineName(f.Title)
	}
	if name == "" {
		name = "a file"
	}
	var about []string
	if t := oneLineName(f.Mimetype); t != "" {
		about = append(about, t)
	}
	if f.Size > 0 {
		about = append(about, byteSize(f.Size))
	}
	if len(about) > 0 {
		name += " (" + strings.Join(about, ", ") + ")"
	}
	return name
}

// oneLineName is a name from Slack on one line, and no longer than a name needs to be.
func oneLineName(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100]) + "…"
	}
	return s
}

func byteSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
