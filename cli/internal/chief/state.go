package chief

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"time"
)

// Model is the model a chief of staff thinks with, and where it is served.
type Model struct {
	// Provider is anthropic, openai, google, openrouter, or custom for an OpenAI-compatible endpoint
	// at BaseURL.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
}

// orgState is what the extension saves for an org: its chiefs of staff, by name.
type orgState struct {
	Chiefs map[string]*chief `json:"chiefs,omitempty"`
}

// Who a chief of staff may message among people, and who may message it.
const (
	// PeopleOwner is the person it works for, and nobody else.
	PeopleOwner = "owner"
	// PeopleOrg is anyone in the org.
	PeopleOrg = "org"
)

// All, in a list of machines or channels, is every one.
const All = "*"

// chief is one chief of staff and everything it was given.
type chief struct {
	Name string `json:"name"`
	// Personal is set for one that works for one person, Owner; one that is not works for the org.
	// Owner is the person who made it either way, and OwnerName their name.
	Personal  bool   `json:"personal,omitempty"`
	Owner     string `json:"owner,omitempty"`
	OwnerName string `json:"owner_name,omitempty"`
	Model
	// KeySealed is the org's own key for the model's provider. Without one, it uses the server's model
	// and key.
	KeySealed string    `json:"key_sealed,omitempty"`
	By        string    `json:"by,omitempty"`
	At        time.Time `json:"at,omitzero"`
	// Machines are the machines whose agents it reads and messages: nil for its default (the owner's
	// for a personal one, every one for the org's), or a list, in which All is every machine.
	Machines []string `json:"machines,omitempty"`
	// People is who it messages directly and who messages it: PeopleOwner or PeopleOrg.
	People string `json:"people,omitempty"`
	// Channels are the Slack channels it posts in and reads, by ID, beside the conversations people
	// messaged it in; All is every one. ChannelNames are how they were given, to show.
	Channels     []string `json:"channels,omitempty"`
	ChannelNames []string `json:"channel_names,omitempty"`
	// Denied are the tools taken away from it.
	Denied []string `json:"denied,omitempty"`
	// Front is set for the org's chief that takes what people say to the org's app.
	Front bool `json:"front,omitempty"`
	// Sandbox gives it a computer of its own, an E2B sandbox, made when it first needs one. E2BSealed is
	// the org's own E2B key, and Box the sandbox's ID once made.
	Sandbox   bool   `json:"sandbox,omitempty"`
	E2BSealed string `json:"e2b_sealed,omitempty"`
	Box       string `json:"box,omitempty"`
	// Convos are the Slack conversations people it takes messages from reached it in, newest last: it
	// may answer in them whatever its channels.
	Convos []string `json:"convos,omitempty"`
	// Pending are the messages it has not finished with, oldest first, so a server that stops in the
	// middle of one leaves it for the next to pick up.
	Pending []job `json:"pending,omitempty"`
}

// maxConvos is how many conversations a chief remembers being reached in.
const maxConvos = 200

// job is one message for a chief.
type job struct {
	ID   string    `json:"id"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
	// Tries counts the times a server started on it.
	Tries int `json:"tries,omitempty"`
}

// maxTries is how many times a message is started before it is given up on: one that stops the server
// every time must not stop it forever.
const maxTries = 3

// maxPending is how many unfinished messages a chief holds; more are refused.
const maxPending = 200

// errNoChange makes an update write nothing.
var errNoChange = errors.New("no change")

// errNoChief is a chief that is not there, or no longer.
var errNoChief = errors.New("no such chief of staff")

func (e *Ext) all(org string) (orgState, error) {
	var st orgState
	_, err := e.host.Get(Name, org, &st)
	return st, err
}

// get returns one of the org's chiefs, or errNoChief.
func (e *Ext) get(org, name string) (chief, error) {
	st, err := e.all(org)
	if err != nil {
		return chief{}, err
	}
	c := st.Chiefs[name]
	if c == nil {
		return chief{}, errNoChief
	}
	return *c, nil
}

// update changes one chief; it fails with errNoChief when the chief is gone.
func (e *Ext) update(org, name string, fn func(*chief) error) error {
	return e.change(org, func(st *orgState) error {
		c := st.Chiefs[name]
		if c == nil {
			return errNoChief
		}
		return fn(c)
	})
}

// change changes the org's chiefs.
func (e *Ext) change(org string, fn func(*orgState) error) error {
	var st orgState
	err := e.host.Update(context.Background(), Name, org, &st, func() error {
		if st.Chiefs == nil {
			st.Chiefs = map[string]*chief{}
		}
		return fn(&st)
	})
	if errors.Is(err, errNoChange) {
		return nil
	}
	return err
}

// logName is the log a chief's commits are kept in, and sessionName where the copy of its storage is.
// They are apart from the org's state so that reading its chiefs does not read their conversations.
func logName(chief string) string     { return Name + "-log/" + chief }
func sessionName(chief string) string { return Name + "-session/" + chief }

// maxSession is the largest storage copied to the database, in bytes.
const maxSession = 64 << 20

// snapshot is a whole copy of a chief's pi-durable storage, which a server with no file of its own
// starts from, so the log of commits need go back no further.
type snapshot struct {
	// Data is the SQLite database, gzipped and base64-encoded.
	Data string `json:"data,omitempty"`
	// Seq is the commit the copy holds.
	Seq int64     `json:"seq,omitempty"`
	At  time.Time `json:"at,omitzero"`
}

func (e *Ext) saveSession(org, name string, file []byte, seq int64) error {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(file); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	var snap snapshot
	return e.host.Update(context.Background(), sessionName(name), org, &snap, func() error {
		snap = snapshot{Data: base64.StdEncoding.EncodeToString(buf.Bytes()), Seq: seq, At: time.Now().UTC()}
		return nil
	})
}

// loadSession returns the saved copy of a chief's storage and the commit it holds, or nil when there is
// none.
func (e *Ext) loadSession(org, name string) ([]byte, int64, error) {
	var snap snapshot
	if ok, err := e.host.Get(sessionName(name), org, &snap); err != nil || !ok || snap.Data == "" {
		return nil, 0, err
	}
	raw, err := base64.StdEncoding.DecodeString(snap.Data)
	if err != nil {
		return nil, 0, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, err
	}
	file, err := io.ReadAll(io.LimitReader(zr, maxSession))
	return file, snap.Seq, err
}

// forgetSession deletes a chief's conversation: the saved copy and the log.
func (e *Ext) forgetSession(org, name string) error {
	var snap snapshot
	err := e.host.Update(context.Background(), sessionName(name), org, &snap, func() error {
		snap = snapshot{}
		return nil
	})
	if err != nil {
		return err
	}
	return e.host.Trim(logName(name), org, math.MaxInt64)
}

// Tools are what a chief of staff can do, by the names its model calls them. Each is one kind of reach,
// so any of them can be taken away.
var Tools = []string{"message_slack", "read_slack", "list_agents", "read_agent", "message_agent", "ask_agent",
	"agent_messages", "message_linear", "read_linear", "list_mods", "call_mod", "bash", "read_file", "write_file"}

// sandboxTools are the tools that run on its computer, which a chief without one does not have.
var sandboxTools = []string{"bash", "read_file", "write_file"}

// checkTools returns the names that are not tools.
func checkTools(names []string) (unknown []string) {
	for _, n := range names {
		if !slices.Contains(Tools, n) {
			unknown = append(unknown, n)
		}
	}
	return unknown
}

// tools are the tools a chief has: the ones not taken away, and those of a computer only with one.
func (c chief) tools() []string {
	out := []string{}
	for _, t := range Tools {
		if slices.Contains(c.Denied, t) || (!c.Sandbox && slices.Contains(sandboxTools, t)) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (c chief) has(tool string) bool { return slices.Contains(c.tools(), tool) }

// providers are the model providers an org can bring a key for, with the model used when it names
// none, the environment variable the host reads the key from, and the address its API is at, which is
// the one address outside the server a host may reach.
var providers = map[string]struct{ model, env, api string }{
	"anthropic":  {"claude-sonnet-5-5", "ANTHROPIC_API_KEY", "https://api.anthropic.com"},
	"openai":     {"gpt-5.5", "OPENAI_API_KEY", "https://api.openai.com"},
	"google":     {"gemini-flash-latest", "GEMINI_API_KEY", "https://generativelanguage.googleapis.com"},
	"openrouter": {"", "OPENROUTER_API_KEY", "https://openrouter.ai"},
	custom:       {"", customKeyEnv, ""},
}

// endpoint is the address the model is served at.
func (m Model) endpoint() string {
	if m.BaseURL != "" {
		return m.BaseURL
	}
	return providers[m.Provider].api
}

const (
	// custom is the provider of an OpenAI-compatible endpoint the org or the server names by URL.
	custom       = "custom"
	customKeyEnv = "CONTEXT_DROP_MODEL_KEY"
)

// providerOf guesses a key's provider from how it starts.
func providerOf(key string) string {
	switch {
	case strings.HasPrefix(key, "sk-ant-"):
		return "anthropic"
	case strings.HasPrefix(key, "sk-or-"):
		return "openrouter"
	case strings.HasPrefix(key, "AIza"):
		return "google"
	case strings.HasPrefix(key, "sk-"):
		return "openai"
	}
	return ""
}

// complete fills in what a model leaves out, and says what is still missing. key is the key it will
// be used with.
func (m Model) complete(key string) (Model, error) {
	m.Provider, m.Model, m.BaseURL = strings.TrimSpace(m.Provider), strings.TrimSpace(m.Model), strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	if m.BaseURL != "" && m.Provider == "" {
		m.Provider = custom
	}
	if m.Provider == "" {
		m.Provider = providerOf(key)
	}
	p, ok := providers[m.Provider]
	switch {
	case m.Provider == "":
		return m, errors.New("say whose key that is with --provider: anthropic, openai, google, or openrouter; or give an OpenAI-compatible endpoint with --base-url")
	case !ok:
		return m, errors.New("provider is anthropic, openai, google, or openrouter; or give an OpenAI-compatible endpoint with --base-url")
	case m.Provider == custom && m.BaseURL == "":
		return m, errors.New("a custom provider needs --base-url")
	case m.Provider != custom && m.BaseURL != "":
		return m, errors.New("--base-url is for an endpoint of your own; leave out --provider with it")
	}
	if m.Model == "" {
		m.Model = p.model
	}
	if m.Model == "" {
		return m, errors.New("name the model with --model")
	}
	return m, nil
}
