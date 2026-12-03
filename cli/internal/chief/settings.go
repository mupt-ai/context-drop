package chief

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// Settings is what a chief of staff is made with, or changed by. On a change, a field left out keeps
// what it was.
type Settings struct {
	Name string `json:"name"`
	// Personal makes one that works for the person who added the machine making it. Only on create.
	Personal bool `json:"personal,omitempty"`
	// Key is a key for the model, sealed once tried; without one the server's model is used.
	Key string `json:"key,omitempty"`
	Model
	// Machines are the machines whose agents it reads and messages: ["*"] for every one, ["mine"] for
	// its person's, or their names.
	Machines []string `json:"machines,omitempty"`
	// People is who it messages directly and who messages it: "owner" or "org".
	People string `json:"people,omitempty"`
	// Channels are the Slack channels it posts in and reads, by ID, or ["*"] for every one; "none"
	// alone takes them all away. ChannelNames are how they were given, to show.
	Channels     []string `json:"channels,omitempty"`
	ChannelNames []string `json:"channel_names,omitempty"`
	// Allow gives tools back, and Deny takes them away.
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	// Front makes it the org's chief that takes what people say to the app, or stops it being that.
	Front *bool `json:"front,omitempty"`
	// Sandbox gives it a computer of its own, or takes it away; E2BKey is the org's own E2B key for it.
	Sandbox *bool  `json:"sandbox,omitempty"`
	E2BKey  string `json:"e2b_key,omitempty"`
}

var chiefName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// None, as the only channel, gives a chief no channels.
const None = "none"

func bad(w http.ResponseWriter, format string, args ...any) {
	extensions.WriteError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf(format, args...))
}

// binding is what an owner's approval of a change is for: the settings, with keys as hashes.
func binding(action string, in Settings) string {
	in.Key, in.E2BKey = digest(in.Key), digest(in.E2BKey)
	b, _ := json.Marshal(in)
	return action + " " + string(b)
}

func digest(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// apply makes the settings' changes to c, a chief being made when fresh. It returns the error for the
// caller, if the settings ask for something that cannot be.
func (e *Ext) apply(org string, c *chief, in Settings, fresh bool) error {
	if in.Machines != nil {
		switch {
		case len(in.Machines) == 1 && in.Machines[0] == "mine":
			if !c.Personal {
				return errors.New(`only a personal chief of staff has machines of its own ("mine"); name the machines, or give it every one with "*"`)
			}
			c.Machines = nil
		case slices.Contains(in.Machines, All):
			c.Machines = []string{All}
		default:
			for _, m := range in.Machines {
				if !e.host.HasMachine(org, m) {
					return fmt.Errorf("the org has no machine %s (`context-drop machines` lists them)", m)
				}
			}
			c.Machines = slices.Clone(in.Machines)
			sort.Strings(c.Machines)
		}
	}
	switch in.People {
	case "":
		if fresh {
			c.People = PeopleOrg
			if c.Personal {
				c.People = PeopleOwner
			}
		}
	case PeopleOwner, PeopleOrg:
		c.People = in.People
	case "me", "mine":
		c.People = PeopleOwner
	default:
		return fmt.Errorf(`people is "owner" (only the person it works for) or "org" (anyone in the org), not %q`, in.People)
	}
	if in.Channels != nil {
		switch {
		case len(in.Channels) == 1 && in.Channels[0] == None:
			c.Channels, c.ChannelNames = nil, nil
		case slices.Contains(in.Channels, All):
			c.Channels, c.ChannelNames = []string{All}, []string{"all"}
		default:
			c.Channels, c.ChannelNames = slices.Clone(in.Channels), slices.Clone(in.ChannelNames)
			if len(c.ChannelNames) != len(c.Channels) {
				c.ChannelNames = slices.Clone(in.Channels)
			}
		}
	}
	if unknown := checkTools(append(slices.Clone(in.Allow), in.Deny...)); len(unknown) > 0 {
		return fmt.Errorf("no tool named %s (the tools are %s)", strings.Join(unknown, ", "), strings.Join(Tools, ", "))
	}
	c.Denied = slices.DeleteFunc(c.Denied, func(t string) bool { return slices.Contains(in.Allow, t) })
	for _, t := range in.Deny {
		if !slices.Contains(c.Denied, t) {
			c.Denied = append(c.Denied, t)
		}
	}
	sort.Strings(c.Denied)
	if in.Front != nil {
		if *in.Front && c.Personal {
			return errors.New("a personal chief of staff takes its own person's DMs; only the org's can take what everyone says to the app")
		}
		c.Front = *in.Front
	}
	if key := strings.TrimSpace(in.E2BKey); key != "" {
		sealed, err := e.host.Seal(key)
		if err != nil {
			return err
		}
		c.E2BSealed = sealed
		if in.Sandbox == nil {
			c.Sandbox = true
		}
	}
	serverBox := e.Sandbox != nil && e.Sandbox.Key != ""
	switch {
	case in.Sandbox != nil:
		c.Sandbox = *in.Sandbox
	case fresh:
		c.Sandbox = serverBox || c.E2BSealed != ""
	}
	if c.Sandbox && !serverBox && c.E2BSealed == "" {
		return errors.New("this server has no E2B account for chiefs' computers: give one with --e2b-key, or leave it without one with --sandbox=false")
	}
	return nil
}

// model works out the model a chief runs with from what it asks for: a key of its own, the key it was
// given before, or the server's. It tries the model, so a wrong key fails here and not on the first
// message. It returns the model and the sealed key, empty for the server's.
func (e *Ext) model(w http.ResponseWriter, r *http.Request, org, name string, in Settings, was chief) (Model, string, bool) {
	key, model := strings.TrimSpace(in.Key), in.Model
	named := model != Model{}
	var err error
	switch {
	case key == "" && !named && (was.KeySealed != "" || e.Key != ""):
		// Nothing about the model changes.
		return was.Model, was.KeySealed, true
	case key == "" && was.KeySealed != "":
		if key, err = e.host.Unseal(was.KeySealed); err != nil {
			extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return Model{}, "", false
		}
	case key == "" && named:
		bad(w, "choosing a model takes a key of your own for it: add --key")
		return Model{}, "", false
	case key == "":
		extensions.WriteError(w, http.StatusBadRequest, "key_required", "this server has no model of its own for chiefs of staff, so you bring one: give a key from Anthropic, OpenAI, Google, or OpenRouter with --key")
		return Model{}, "", false
	}
	if !named {
		model = was.Model
	}
	if model, err = model.complete(key); err != nil {
		bad(w, "%v", err)
		return Model{}, "", false
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Minute))
	l := e.launch(org, name)
	l.Model, l.Key = model, key
	if err := l.check(r.Context()); err != nil {
		extensions.WriteError(w, http.StatusBadGateway, "model", fmt.Sprintf("%s did not answer as %s: %v", model.Provider, model.Model, err))
		return Model{}, "", false
	}
	sealed, err := e.host.Seal(key)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return Model{}, "", false
	}
	return model, sealed, true
}

// mayChange reports whether the caller may make a change to a chief, and when not, has answered: a
// person's own chief is theirs to change, and the org's waits for an owner's approval once the org has
// an owner.
func (e *Ext) mayChange(w http.ResponseWriter, r *http.Request, c extensions.Caller, ch chief, action string, in Settings) bool {
	if ch.Personal {
		if user, _ := e.host.Person(c.Org, c.Machine); user == "" || user != ch.Owner {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s is %s's chief of staff; only they change it, from a machine they added", ch.Name, firstOf(ch.OwnerName, "someone else")))
			return false
		}
		return true
	}
	return e.host.Approved(w, r, c, Name+"."+action, binding(action, in))
}

func (e *Ext) handleCreate(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) || !e.available(w) {
		return
	}
	var in Settings
	if !extensions.Decode(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if !chiefName.MatchString(in.Name) || !pool.ValidMachineName(Machine(in.Name)) {
		bad(w, "a chief of staff's name is lowercase letters, digits, and dashes, like ops or sam")
		return
	}
	if cur, err := e.get(c.Org, in.Name); err == nil {
		extensions.WriteError(w, http.StatusConflict, "exists", fmt.Sprintf("the org has a chief of staff named %s already (%s); change it with `context-drop chief edit %s`", in.Name, AgentID(c.Org, cur.Name), in.Name))
		return
	} else if !errors.Is(err, errNoChief) {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	user, person := e.host.Person(c.Org, c.Machine)
	if in.Personal && user == "" {
		extensions.WriteError(w, http.StatusForbidden, "forbidden", "a personal chief of staff works for the person who added this machine, and this machine was added before the org knew people; sign in with `context-drop web`, or make the org's with no --personal")
		return
	}
	draft := &chief{Name: in.Name, Personal: in.Personal, Owner: user, OwnerName: firstOf(person, c.Machine), By: c.Machine, At: time.Now().UTC()}
	if err := e.apply(c.Org, draft, in, true); err != nil {
		bad(w, "%v", err)
		return
	}
	if !e.mayChange(w, r, c, *draft, "create", in) {
		return
	}
	model, sealed, ok := e.model(w, r, c.Org, in.Name, in, chief{})
	if !ok {
		return
	}
	draft.KeySealed = sealed
	if sealed != "" {
		draft.Model = model
	}
	err := e.change(c.Org, func(st *orgState) error {
		if st.Chiefs[in.Name] != nil {
			return fmt.Errorf("the org has a chief of staff named %s already", in.Name)
		}
		if !draft.Personal && in.Front == nil {
			// The org's first is the one people reach when they message the app.
			draft.Front = !slices.ContainsFunc(mapValues(st.Chiefs), func(o *chief) bool { return o.Front })
		}
		if draft.Front {
			for _, o := range st.Chiefs {
				o.Front = false
			}
		}
		st.Chiefs[in.Name] = draft
		return nil
	})
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.forget(c.Org)
	e.host.Connection(r, c.Org, c.Machine, "Chief of staff "+in.Name, model.Provider+" "+model.Model, true)
	e.host.Log().Info("chief made", "org", c.Org, "chief", in.Name, "personal", in.Personal, "by", c.Machine)
	e.wake()
	e.waitRunning(r.Context(), c.Org, in.Name, 5*time.Second)
	e.answer(w, c.Org, in.Name)
}

func (e *Ext) handleEdit(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) || !e.available(w) {
		return
	}
	var in Settings
	if !extensions.Decode(w, r, &in) {
		return
	}
	cur, err := e.get(c.Org, in.Name)
	if errors.Is(err, errNoChief) {
		extensions.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no chief of staff named %s (`context-drop chief list`)", in.Name))
		return
	} else if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	draft := cur
	draft.Denied, draft.Machines, draft.Channels = slices.Clone(cur.Denied), slices.Clone(cur.Machines), slices.Clone(cur.Channels)
	if err := e.apply(c.Org, &draft, in, false); err != nil {
		bad(w, "%v", err)
		return
	}
	if !e.mayChange(w, r, c, cur, "edit", in) {
		return
	}
	model, sealed, ok := e.model(w, r, c.Org, in.Name, in, cur)
	if !ok {
		return
	}
	// The same E2B key given again seals differently each time, and is no move to another account.
	if draft.E2BSealed != cur.E2BSealed && cur.E2BSealed != "" {
		was, err1 := e.host.Unseal(cur.E2BSealed)
		now, err2 := e.host.Unseal(draft.E2BSealed)
		if err1 == nil && err2 == nil && was == now {
			draft.E2BSealed = cur.E2BSealed
		}
	}
	// A computer taken away, or moved to another E2B account, is thrown away.
	drop := ""
	err = e.update(c.Org, in.Name, func(ch *chief) error {
		pending, convos, box := ch.Pending, ch.Convos, ch.Box
		if box != "" && (!draft.Sandbox || draft.E2BSealed != ch.E2BSealed) {
			drop, box = box, ""
		}
		*ch = draft
		ch.Pending, ch.Convos, ch.Box = pending, convos, box
		ch.KeySealed = sealed
		ch.Model = Model{}
		if sealed != "" {
			ch.Model = model
		}
		return nil
	})
	if err == nil && drop != "" {
		e.throwAway(c.Org, cur, drop)
	}
	if err == nil && draft.Front {
		err = e.change(c.Org, func(st *orgState) error {
			for n, o := range st.Chiefs {
				o.Front = n == in.Name
			}
			return nil
		})
	}
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.forget(c.Org)
	// A running one starts again with its new settings before its next message.
	if run := e.runner(c.Org, in.Name); run != nil {
		run.reload()
	}
	e.answer(w, c.Org, in.Name)
}

func (e *Ext) handleRemove(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Name   string `json:"name"`
		Forget bool   `json:"forget"`
	}
	if !extensions.Decode(w, r, &in) {
		return
	}
	cur, err := e.get(c.Org, in.Name)
	if errors.Is(err, errNoChief) {
		extensions.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("the org has no chief of staff named %s", in.Name))
		return
	} else if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	what := Settings{Name: in.Name}
	if in.Forget {
		what.People = "forget"
	}
	if !e.mayChange(w, r, c, cur, "remove", what) {
		return
	}
	if _, err := e.remove(c.Org, in.Name, in.Forget); err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.host.Connection(r, c.Org, c.Machine, "Chief of staff "+in.Name, "", false)
	extensions.WriteJSON(w, http.StatusOK, map[string]string{"removed": in.Name})
}

// answer writes a chief's status.
func (e *Ext) answer(w http.ResponseWriter, org, name string) {
	cur, err := e.get(org, name)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, e.status(org, cur))
}

// available refuses a request on a server that cannot run a chief of staff.
func (e *Ext) available(w http.ResponseWriter) bool {
	if !e.can() {
		extensions.WriteError(w, http.StatusNotImplemented, "unsupported", "this server cannot run a chief of staff: it has no pi-durable (set CONTEXT_DROP_PI_DURABLE, or use the server's Docker image)")
		return false
	}
	return true
}

func mapValues[K comparable, V any](m map[K]V) []V {
	out := make([]V, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
