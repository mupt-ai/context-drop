package slack

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	_ "golang.org/x/image/webp" // register WebP with image.DecodeConfig

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// file is the metadata common to the signed event and files.info. Download
// addresses are read only from files.info and never enter a queued message.
type file struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Title      string `json:"title"`
	Mimetype   string `json:"mimetype"`
	Subtype    string `json:"subtype"` // slack_audio for a clip recorded in Slack
	Size       int64  `json:"size"`
	DurationMS int64  `json:"duration_ms"`
	UserTeam   string `json:"user_team"`
	SourceTeam string `json:"source_team"`
	External   bool   `json:"is_external"`
}

// maxNamedFiles is how many of a message's files an agent is told the names of; the rest are counted.
const maxNamedFiles = 10

// A hire is given the images and voice messages of a message it may open files from (give), no more than
// maxGiven of them. Limits apply to audio and images together. The runner also checks the actual byte totals
// before sending images to the worker or audio for transcription.
const (
	maxGiven     = 4
	maxFileBytes = 5 << 20
	maxPixels    = 40_000_000
)

func (f file) local(team string) bool {
	return !f.External && (f.UserTeam == "" || f.UserTeam == team) && (f.SourceTeam == "" || f.SourceTeam == team)
}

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
	var given, voice, told []string
	for _, f := range ev.Files {
		switch {
		case slices.Contains(ev.given, f.ID) && strings.HasPrefix(f.mediaType(), "audio/"):
			voice = append(voice, f.describe())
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
	if len(voice) > 0 {
		lines = append(lines, "[Attached on Slack for transcription: "+strings.Join(voice, "; ")+".]")
	}
	if len(told) > 0 || len(given)+len(voice) == 0 {
		what := "a file"
		if len(told) > 0 {
			what = strings.Join(told, "; ")
		}
		lines = append(lines, "[Attached on Slack, which you can't open: "+what+". Ask them for what you need from it as text.]")
	}
	return strings.Join(lines, "\n")
}

// give carries no private URLs. A reply that isn't a DM or a mention must be in
// a thread this agent follows and must not be addressed to someone else.
func (e *Ext) give(ev *event, org, agent string, ref fileRef, shared, direct bool) []pool.Attachment {
	if shared || ref.Team == "" || (ev.UserTeam != "" && ev.UserTeam != ref.Team) || len(ev.Files) == 0 {
		return nil
	}
	ref.Channel, ref.TS, ref.User = ev.Channel, ev.TS, ev.User
	if !direct {
		ref.Thread = ev.ThreadTS
		if ref.Thread == "" || ref.Thread == ev.TS || len(mentions(ev.Text)) != 0 || !e.follows(org, agent, ref) {
			return nil
		}
	}
	var out []pool.Attachment
	for _, f := range ev.Files {
		if len(out) == maxGiven {
			break
		}
		typ := f.mediaType()
		if f.ID == "" || !f.local(ref.Team) || typ == "" || f.Size <= 0 || f.Size > maxFileBytes || slices.Contains(ev.given, f.ID) {
			continue
		}
		if strings.HasPrefix(typ, "audio/") && (f.DurationMS < 0 || f.DurationMS > maxVoice.Milliseconds()) {
			continue
		}
		ref.File, ref.DurationMS = f.ID, f.DurationMS
		raw, _ := json.Marshal(ref)
		out = append(out, pool.Attachment{Ref: string(raw), Name: oneLineName(cmp.Or(f.Name, f.Title)), Type: typ, Size: f.Size})
		ev.given = append(ev.given, f.ID)
	}
	return out
}

// Only a current route for this install and this agent qualifies. A bot can
// also hear replies merely because it overheard the root message.
func (e *Ext) follows(org, agent string, ref fileRef) bool {
	st, err := e.get(org)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(st.Routes, func(r Route) bool {
		return r.App == ref.App && r.Channel == ref.Channel && r.TS == ref.Thread &&
			!r.Overheard && slices.Contains(r.Agents, agent) && time.Since(r.At) < routeTTL
	})
}

// fileRef is which file an agent was given: the file, the message it came with and who said it, and the
// install that took it.
type fileRef struct {
	Team       string  `json:"team"`
	App        string  `json:"app,omitempty"`     // the agent's bot, if any
	OrgApp     *string `json:"org_app,omitempty"` // empty for the shared app, absent on older refs
	Channel    string  `json:"channel"`
	TS         string  `json:"ts"`
	User       string  `json:"user"`
	File       string  `json:"file"`
	DurationMS int64   `json:"duration_ms,omitempty"`
	Thread     string  `json:"thread,omitempty"` // when following this thread is why the agent got the file
}

// What the agent is told when a file it was given cannot be fetched. None names an address or a secret.
var (
	errNotThisFile  = errors.New("it is not a file this message came with")
	errNotInstalled = errors.New("the Slack app that took the message is no longer installed")
	errNotAllowed   = errors.New("the person may no longer reach you there")
	errNoFilesScope = errors.New("the org's Slack app may not read files: an owner installs it again with `cdrop slack install`")
	errRefused      = errors.New("Slack would not give it")
	errNoAddress    = errors.New("Slack gave no address it may be fetched from")
	errTooLarge     = fmt.Errorf("it is larger than %d MB", maxFileBytes>>20)
	errNotImage     = errors.New("it is not a supported image")
)

// Attachment implements extensionapi.Attacher: it fetches a file a message to agent came with, through the
// install that took the message, once it has checked again that the agent may have it. The install must
// still be there and still the agent's (its own bot, or the org's app it speaks as), the person may still
// reach the agent there, and Slack must say the file is theirs, in that conversation, and small enough.
// The file is fetched from Slack's own file host only, and nowhere it redirects to.
func (e *Ext) Attachment(ctx context.Context, org, agent string, a pool.Attachment) (extensionapi.File, error) {
	var ref fileRef
	if json.Unmarshal([]byte(a.Ref), &ref) != nil || ref.Team == "" || ref.Channel == "" || ref.User == "" || ref.File == "" {
		return extensionapi.File{}, errNotThisFile
	}
	tok, err := e.attachmentToken(ctx, org, agent, ref)
	if err != nil {
		return extensionapi.File{}, err
	}
	raw, err := Client{Token: tok, Base: e.API, HTTP: fileClient}.Form(ctx, "files.info", url.Values{"file": {ref.File}})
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
		return extensionapi.File{}, fmt.Errorf("your Slack bot may not open files until it is approved again in Slack: `cdrop hire app %s` gives the link", hireName(agent))
	case errors.As(err, &se) && se.Code == "missing_scope":
		return extensionapi.File{}, errNoFilesScope
	case err != nil:
		return extensionapi.File{}, errRefused
	}
	var info struct {
		File struct {
			file
			User     string                                `json:"user"`
			Channels []string                              `json:"channels"`
			Groups   []string                              `json:"groups"`
			IMs      []string                              `json:"ims"`
			Shares   map[string]map[string]json.RawMessage `json:"shares"`
			Download string                                `json:"url_private_download"`
			Private  string                                `json:"url_private"`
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
	// Slack may give a duration only in the event or only in files.info.
	// Refuse unknown durations and respect the limit in both places.
	duration := cmp.Or(f.DurationMS, ref.DurationMS)
	switch {
	case f.ID != ref.File || f.User != ref.User || !in || !f.local(ref.Team) || f.Size <= 0:
		return extensionapi.File{}, errNotThisFile
	case a.Type == "" || f.mediaType() != a.Type:
		return extensionapi.File{}, errNotThisFile
	case strings.HasPrefix(a.Type, "audio/") && (duration <= 0 || duration > maxVoice.Milliseconds()):
		return extensionapi.File{}, errDuration
	case f.Size > maxFileBytes:
		return extensionapi.File{}, errTooLarge
	}
	return e.download(ctx, tok, cmp.Or(f.Download, f.Private), a.Type)
}

// hireName is a hire's name, from its agent ID.
func hireName(agent string) string {
	machine, _, _ := pool.SplitID(agent)
	return strings.TrimPrefix(machine, pool.AgentPrefix)
}

// attachmentToken is the token of the install that took the message a file came with, while it is still the
// agent's to be reached through, and the person may still reach the agent.
func (e *Ext) attachmentToken(ctx context.Context, org, agent string, ref fileRef) (string, error) {
	if !e.shost.AsApp(ctx, org, agent) || (ref.Thread != "" && !e.follows(org, agent, ref)) {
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
	case err != nil || inst.Org != org || (ref.OrgApp != nil && inst.AppID != *ref.OrgApp):
		return "", errNotInstalled
	case inst.Restricted && !linked:
		return "", errNotAllowed
	}
	return tok, nil
}

var fileClient = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// download fetches a file from Slack's file host with the token, following no redirect, so the token goes
// nowhere else, and keeps it only if its bytes are the type Slack said they are.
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
	res, err := fileClient.Do(req)
	if err != nil {
		return extensionapi.File{}, errRefused
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return extensionapi.File{}, errRefused
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxFileBytes+1))
	switch {
	case err != nil:
		return extensionapi.File{}, errRefused
	case len(data) > maxFileBytes:
		return extensionapi.File{}, errTooLarge
	}
	// Slack answers a request it won't serve with a page, not an error: the bytes say what came.
	if strings.HasPrefix(declared, "audio/") {
		if !audioMatches(data, declared) {
			return extensionapi.File{}, errNotAudio
		}
		return extensionapi.File{Data: data, Type: declared}, nil
	}
	typ := http.DetectContentType(data)
	if typ != declared {
		return extensionapi.File{}, errNotImage
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return extensionapi.File{}, errNotImage
	}
	switch typ {
	case "image/gif":
		// Some models reject animations. Decode just the first frame after
		// checking the canvas size, never allocating all frames.
		frame, err := gif.Decode(bytes.NewReader(data))
		if err != nil {
			return extensionapi.File{}, errNotImage
		}
		var still stillFrame
		if err := png.Encode(&still, frame); err != nil {
			if errors.Is(err, errTooLarge) {
				return extensionapi.File{}, errTooLarge
			}
			return extensionapi.File{}, errNotImage
		}
		data, typ = still.Bytes(), "image/png"
	case "image/webp":
		// VP8X feature flags, bit 1 marks an animated WebP.
		if len(data) > 20 && string(data[12:16]) == "VP8X" && data[20]&2 != 0 {
			return extensionapi.File{}, errNotImage
		}
	}
	return extensionapi.File{Data: data, Type: typ}, nil
}

// A GIF may expand when its first frame is encoded as PNG.
type stillFrame struct{ bytes.Buffer }

func (s *stillFrame) Write(p []byte) (int, error) {
	if len(p) > maxFileBytes-s.Len() {
		return 0, errTooLarge
	}
	return s.Buffer.Write(p)
}

// fileHost says u is Slack's file host, over HTTPS; a server pointed at another Web API (a test's) takes
// files from that one's host instead.
func (e *Ext) fileHost(u *url.URL) bool {
	if u.User != nil {
		return false
	}
	if e.API == "" || e.API == DefaultAPI {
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
