package hires

import (
	"context"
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
	"unicode/utf8"

	"contextdrop.dev/context-drop/extensionapi"
)

// Settings is what a hire is made with, or changed by. On a change, a field left out keeps
// what it was.
type Settings struct {
	// Older clients must not silently turn a private request into an org key charge.
	ObsoleteScope *bool     `json:"personal,omitempty"`
	SenderPlan    bool      `json:"sender_plan,omitempty"`
	UsePlan       string    `json:"use_plan,omitempty"`
	PlanAt        time.Time `json:"plan_at,omitzero"`
	sharedPayer   string    // set only by the authenticated console edit handler
	Name          string    `json:"name"`

	// Key is a key of its own for the model, sealed once tried. Without one, a new agent thinks with saved
	// credentials (see credentials.go), or else the server's model. KeySaved puts one that has a key of its own,
	// or the server's model, on saved credentials: the provider's named, or the first there is.
	Key      string `json:"key,omitempty"`
	KeySaved bool   `json:"key_saved,omitempty"`
	Model
	// Machines are the machines whose agents it reads and messages: ["*"] for every one, ["mine"] for
	// its person's, or their names.
	Machines []string `json:"machines"`
	// People is who it messages directly and who messages it: "owner" or "org".
	People string `json:"people,omitempty"`
	// Channels are the Slack channels it posts in and reads, by ID, or ["*"] for every one; "none"
	// alone takes them all away. ChannelNames are how they were given, to show.
	Channels     []string `json:"channels,omitempty"`
	ChannelNames []string `json:"channel_names,omitempty"`
	Repos        []string `json:"repos,omitempty"`
	// Allow gives tools back, and Deny takes them away.
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	// Prompt is what it is told to do and be, added to its system prompt: empty takes it away, and left out
	// keeps what it was.
	Prompt *string `json:"prompt,omitempty"`
	// Front makes it the org's hire that takes what people say to the app, or stops it being that.
	Front *bool `json:"front,omitempty"`
	// E2BKey is the org's own E2B key for its computer, where the server has no account of its own. Sandbox is
	// from when a hire could be without a computer: false is refused.
	// E2BSaved moves its computer to the saved E2B key, from a key of its own or the server's account.
	Sandbox  *bool  `json:"sandbox,omitempty"`
	E2BKey   string `json:"e2b_key,omitempty"`
	E2BSaved bool   `json:"e2b_saved,omitempty"`
}

// MaxPrompt is the most characters a hire's prompt may have.
const MaxPrompt = 20000

var hireName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// None, as the only channel, gives a hire no channels.
const None = "none"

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

func canonicalPeople(value string) string {
	if value == "me" || value == "mine" {
		return PeopleOwner
	}
	return value
}

// apply makes the settings' changes to c, a hire being made when fresh. It returns the error for the
// caller, if the settings ask for something that cannot be.
func (e *Ext) apply(org string, c *hire, in Settings, fresh bool) error {
	if in.ObsoleteScope != nil {
		return errors.New("update cdrop and specify permissions instead of a hire type")
	}
	if in.Machines != nil {
		switch {
		case len(in.Machines) == 1 && in.Machines[0] == "mine":
			if !c.DelegateCreator {
				return errors.New("name machines explicitly instead of mine")
			}
			c.Machines = []string{"mine"}
		case len(in.Machines) == 1 && in.Machines[0] == None:
			c.Machines = []string{}
		case slices.Contains(in.Machines, All):
			c.Machines = []string{All}
		default:
			for _, m := range in.Machines {
				if !e.host.HasMachine(org, m) {
					return fmt.Errorf("the org has no machine %s (`cdrop machines` lists them)", m)
				}
			}
			c.Machines = slices.Clone(in.Machines)
			sort.Strings(c.Machines)
		}
	}
	switch people := canonicalPeople(in.People); people {
	case "":
		if fresh {
			c.People = PeopleOrg
			if c.Owner != "" && !in.SenderPlan {
				c.People = PeopleOwner
			}
		}
	case PeopleOwner, PeopleOrg:
		c.People = people
	default:
		return fmt.Errorf(`people is "owner" (only the person it works for) or "org" (anyone in the org), not %q`, in.People)
	}
	if in.Repos != nil {
		switch {
		case len(in.Repos) == 0:
			return errors.New("use none to clear the repositories")
		case len(in.Repos) == 1 && in.Repos[0] == None:
			c.Repos = nil
		case len(in.Repos) == 1 && (in.Repos[0] == "all" || in.Repos[0] == All):
			c.Repos = []string{All}
		default:
			names := make([]string, 0, len(in.Repos))
			for _, raw := range in.Repos {
				n, err := e.normalizeRepo(raw)
				if err != nil {
					return err
				}
				names = append(names, n)
			}
			slices.Sort(names)
			c.Repos = slices.Compact(names)
		}
	}
	if in.Channels != nil {
		switch {
		case len(in.Channels) == 1 && in.Channels[0] == None:
			c.Channels, c.ChannelNames = nil, nil
		case slices.Contains(in.Channels, All):
			c.Channels, c.ChannelNames = []string{All}, []string{"all"}
		default:
			if len(in.ChannelNames) == 0 && e.host != nil && slices.ContainsFunc(in.Channels, func(s string) bool { return strings.HasPrefix(s, "#") }) {
				ids, err := e.host.Places(context.Background(), "", org, in.Channels)
				if err != nil {
					return err
				}
				c.Channels, c.ChannelNames = ids, slices.Clone(in.Channels)
			} else {
				c.Channels, c.ChannelNames = slices.Clone(in.Channels), slices.Clone(in.ChannelNames)
				if len(c.ChannelNames) != len(c.Channels) {
					c.ChannelNames = slices.Clone(in.Channels)
				}
			}
		}
	}
	if fresh || len(in.Allow)+len(in.Deny) > 0 {
		tools := e.catalog(context.Background(), org)
		if fresh {
			c.setAppDefaults(tools)
		}
		in.Allow, in.Deny = tools.expandTools(in.Allow), tools.expandTools(in.Deny)
		names := tools.names()
		var unknown []string
		for _, n := range append(slices.Clone(in.Allow), in.Deny...) {
			if !slices.Contains(names, n) {
				unknown = append(unknown, n)
			}
		}
		if len(unknown) > 0 {
			return fmt.Errorf("no tool named %s (the tools are %s)", strings.Join(unknown, ", "), strings.Join(names, ", "))
		}
		applyToolChanges(c, in, c.defaultDeniedTools(tools))
	}
	if in.Prompt != nil {
		p := strings.TrimSpace(*in.Prompt)
		if n := utf8.RuneCountInString(p); n > MaxPrompt {
			return fmt.Errorf("its prompt is %d characters; the most is %d", n, MaxPrompt)
		}
		c.Prompt = p
	}
	if in.Front != nil {
		if *in.Front && (in.SenderPlan || c.ModelFrom == senderPlan) {
			return errors.New("a sender-funded hire only takes messages in the console")
		}
		if *in.Front && c.CreatorEdits {
			return errors.New("app routing requires administrator control")
		}
		c.Front = *in.Front
	}
	if key := strings.TrimSpace(in.E2BKey); key != "" {
		sealed, err := e.host.Seal(key)
		if err != nil {
			return err
		}
		c.E2BSealed, c.E2BFrom = sealed, ""
	}
	// Every hire has a computer of its own, in the server's E2B account or one the org brings: it
	// is where it does its work. None is made without one, and none gives its up.
	if in.Sandbox != nil && !*in.Sandbox {
		return errors.New("every hire has a computer of its own; it cannot be without one")
	}
	switch {
	case e.E2BKey != "" || c.E2BSealed != "" || c.E2BFrom != "":
		c.Sandbox = true
	case fresh || in.Sandbox != nil:
		return errNeedsComputer
	}
	// One made before every agent had a computer, on a server with no E2B account, stays as it is until it is
	// given a key.
	return nil
}

// computerKeyWorks tries an E2B key the org gave, and answers the request when E2B will not take it. The
// refusal is the one for a missing key, so a person is asked again.
func (e *Ext) computerKeyWorks(w http.ResponseWriter, r *http.Request, in Settings) bool {
	key := strings.TrimSpace(in.E2BKey)
	if key == "" {
		return true
	}
	if e.off() {
		noWorker(w)
		return false
	}
	switch refused, err := e.checkComputer(r.Context(), key); {
	case err != nil:
		// The worker did not answer: nothing is known of the key, so no other is asked for.
		extensionapi.WriteError(w, http.StatusBadGateway, "failed", fmt.Sprintf("could not try the E2B key: %v", err))
		return false
	case refused != "":
		extensionapi.WriteError(w, http.StatusBadRequest, "e2b_required", "E2B did not take that key: "+refused)
		return false
	}
	return true
}

// computer works out whose saved E2B key an agent's computer is on, where it is to be on one: a new agent given
// no key of its own, or one moved there. It reports whether it could; when not, it has answered.
func (e *Ext) computer(w http.ResponseWriter, org string, draft *hire, in Settings, fresh bool) bool {
	if strings.TrimSpace(in.E2BKey) != "" {
		if in.E2BSaved {
			bad(w, "give its computer a key of its own or put it on the saved one, not both")
			return false
		}
		return true
	}
	if !fresh && !in.E2BSaved {
		return true
	}
	if !draft.OrgKeys {
		if in.E2BSaved {
			bad(w, "using a saved sandbox requires owner approval")
			return false
		}
		return true
	}
	st, err := e.all(org)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return false
	}
	if cr := st.Creds[CredsOrg]; cr != nil && cr.E2B != "" {
		draft.E2BFrom, draft.E2BSealed = CredsOrg, ""
	} else if in.E2BSaved {
		bad(w, "no E2B key is saved for its computer: save one with `cdrop hire credentials set --org --e2b-key KEY`")
		return false
	}
	return true
}
