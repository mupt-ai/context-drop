package hires

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Settings is what a hire is made with, or changed by. On a change, a field left out keeps
// what it was.
type Settings struct {
	SenderPlan  bool      `json:"sender_plan,omitempty"`
	UsePlan     string    `json:"use_plan,omitempty"`
	PlanAt      time.Time `json:"plan_at,omitzero"`
	sharedPayer string    // set only by the authenticated console edit handler
	Name        string    `json:"name"`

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

// apply makes the settings' changes to c, a hire being made when fresh, except for its model.
func (e *Ext) apply(org string, c *hire, in Settings, fresh bool) error {
	if err := e.applyMachines(org, c, in.Machines); err != nil {
		return err
	}
	switch people := canonicalPeople(in.People); people {
	case PeopleOwner, PeopleOrg:
		c.People = people
	case "":
		if fresh && c.Owner != "" && !in.SenderPlan {
			c.People = PeopleOwner
		} else if fresh {
			c.People = PeopleOrg
		}
	default:
		return refuse(`people is "owner" (only the person it works for) or "org" (anyone in the org), not %q`, in.People)
	}
	if err := e.applyRepos(c, in.Repos); err != nil {
		return err
	}
	if err := e.applyChannels(org, c, in); err != nil {
		return err
	}
	if fresh || len(in.Allow)+len(in.Deny) > 0 {
		if err := c.applyTools(e.catalog(context.Background(), org), in, fresh); err != nil {
			return err
		}
	}
	if in.Prompt != nil {
		c.Prompt = strings.TrimSpace(*in.Prompt)
		if n := utf8.RuneCountInString(c.Prompt); n > MaxPrompt {
			return refuse("its prompt is %d characters; the most is %d", n, MaxPrompt)
		}
	}
	if in.Front != nil {
		if *in.Front && (in.SenderPlan || c.ModelFrom == senderPlan) {
			return refuse("a sender-funded hire only takes messages in the console")
		}
		if *in.Front && c.CreatorEdits {
			return refuse("app routing requires administrator control")
		}
		c.Front = *in.Front
	}
	return e.applyComputer(c, in, fresh)
}

func (e *Ext) applyMachines(org string, c *hire, machines []string) error {
	switch {
	case machines == nil:
	case slices.Equal(machines, []string{"mine"}):
		if !c.DelegateCreator {
			return refuse("name machines explicitly instead of mine")
		}
		c.Machines = machines
	case slices.Equal(machines, []string{None}):
		c.Machines = []string{}
	case slices.Contains(machines, All):
		c.Machines = []string{All}
	default:
		for _, m := range machines {
			if !e.host.HasMachine(org, m) {
				return refuse("the org has no machine %s (`cdrop machines` lists them)", m)
			}
		}
		c.Machines = slices.Sorted(slices.Values(machines))
	}
	return nil
}

func (e *Ext) applyRepos(c *hire, repos []string) error {
	switch {
	case repos == nil:
	case len(repos) == 0:
		return refuse("use none to clear the repositories")
	case slices.Equal(repos, []string{None}):
		c.Repos = nil
	case slices.Equal(repos, []string{"all"}), slices.Equal(repos, []string{All}):
		c.Repos = []string{All}
	default:
		names := make([]string, len(repos))
		for i, raw := range repos {
			var err error
			if names[i], err = e.host.NormalizeRepo(raw); err != nil {
				return refuse("%v", err)
			}
		}
		slices.Sort(names)
		c.Repos = slices.Compact(names)
	}
	return nil
}

func (e *Ext) applyChannels(org string, c *hire, in Settings) error {
	named := func(ch string) bool { return strings.HasPrefix(ch, "#") }
	switch {
	case in.Channels == nil:
	case slices.Equal(in.Channels, []string{None}):
		c.Channels, c.ChannelNames = nil, nil
	case slices.Contains(in.Channels, All):
		c.Channels, c.ChannelNames = []string{All}, []string{"all"}
	case len(in.ChannelNames) == 0 && slices.ContainsFunc(in.Channels, named):
		ids, err := e.host.Places(context.Background(), "", org, in.Channels)
		if err != nil {
			return refuse("%v", err)
		}
		c.Channels, c.ChannelNames = ids, in.Channels
	default:
		c.Channels, c.ChannelNames = in.Channels, in.ChannelNames
		if len(c.ChannelNames) != len(c.Channels) {
			c.ChannelNames = in.Channels
		}
	}
	return nil
}

// applyComputer gives c the E2B key its computer runs with. Every hire has a computer of its own, in the server's
// E2B account or one the org brings, and none gives its up. One made before that, on a server with no E2B
// account, stays without until it is given a key.
func (e *Ext) applyComputer(c *hire, in Settings, fresh bool) error {
	if key := strings.TrimSpace(in.E2BKey); key != "" {
		sealed, err := e.host.Seal(key)
		if err != nil {
			return err
		}
		c.E2BSealed, c.E2BFrom = sealed, ""
	}
	switch {
	case in.Sandbox != nil && !*in.Sandbox:
		return refuse("every hire has a computer of its own; it cannot be without one")
	case e.E2BKey != "" || c.ownE2B():
		c.Sandbox = true
	case fresh || in.Sandbox != nil:
		return errNeedsComputer
	}
	return nil
}

// useSavedComputerKey puts the hire's computer on the org's saved E2B key: a new hire given no key of its own, or one
// moved there.
func (e *Ext) useSavedComputerKey(org string, draft *hire, in Settings, fresh bool) error {
	own := strings.TrimSpace(in.E2BKey) != ""
	switch {
	case own && in.E2BSaved:
		return refuse("give its computer a key of its own or put it on the saved one, not both")
	case own || !fresh && !in.E2BSaved:
		return nil
	case !draft.OrgKeys && in.E2BSaved:
		return refuse("using a saved sandbox requires owner approval")
	case !draft.OrgKeys:
		return nil
	}
	st, err := e.all(org)
	if err != nil {
		return err
	}
	if cr := st.Creds[CredsOrg]; cr != nil && cr.E2B != "" {
		draft.E2BFrom, draft.E2BSealed = CredsOrg, ""
	} else if in.E2BSaved {
		return refuse("no E2B key is saved for its computer: save one with `cdrop hire credentials set --org --e2b-key KEY`")
	}
	return nil
}

// tryComputerKey tries the E2B key the settings give, if any. A refusal by E2B is the one for a missing key, so a
// person is asked again.
func (e *Ext) tryComputerKey(ctx context.Context, in Settings) error {
	key := strings.TrimSpace(in.E2BKey)
	if key == "" {
		return nil
	}
	if e.off() {
		return errNoWorker
	}
	refused, err := e.checkComputer(ctx, key)
	switch {
	case err != nil:
		// The worker did not answer: nothing is known of the key, so no other is asked for.
		return refusal{http.StatusBadGateway, "failed", fmt.Sprintf("could not try the E2B key: %v", err)}
	case refused != "":
		return refusal{http.StatusBadRequest, errNeedsComputer.code, "E2B did not take that key: " + refused}
	}
	return nil
}
