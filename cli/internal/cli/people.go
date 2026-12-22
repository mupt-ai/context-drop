package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

func newPeopleCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "people [PERSON]",
		Short: "List the org's people, how to reach them, and the agents they own",
		Long: "List the people in this machine's org: each one's ID, name, email, role, how a message reaches them, and\n" +
			"how many agents they own. PERSON shows one of them, by ID, name, first name, or email (me for whoever added\n" +
			"this machine), with the machines they added and each agent of theirs.\n\n" +
			"`cdrop send ID MESSAGE` reaches a person by their ID (like u_1a2b3c), as it reaches an agent by its ID: the\n" +
			"message goes over the first way the org's extensions reach them (a Slack DM, say), and what they answer comes\n" +
			"back to the agent that sent it. A name is never taken for a person, since names change and are shared. A\n" +
			"person owns the agents on the machines they added, the ones started for them from another machine, and the\n" +
			"hires they made. `cdrop people prefer` chooses the way that goes first.",
		Args:    cobra.MaximumNArgs(1),
		PreRunE: taskCommand,
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			req := pool.PeopleRequest{}
			if len(args) == 1 {
				req.Person = args[0]
			}
			people, err := orgPeople(cmd.Context(), m, req)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), people)
			}
			if req.Person != "" && len(people) == 1 {
				return printPerson(cmd.OutOrStdout(), people[0])
			}
			return printPeople(cmd.OutOrStdout(), m.Org, people)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(newPeoplePreferCommand(), newPeopleKeyCommand())
	return cmd
}

// newPeopleKeyCommand manages the API keys of whoever added this machine: an app of theirs reads the messages
// sent to them over the API with one, and answers them.
func newPeopleKeyCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key",
		Short: "Manage your API keys, which apps of yours read your messages and answer them with",
		Long: "An API key lets an app of yours (a terminal app, or a bridge from another messaging app) read the messages\n" +
			"agents send you over the API, and answer them: the answer comes back to the agent that sent the message.\n" +
			"While you have a key, the API is one of the ways the org reaches you; `cdrop people prefer me api` makes it\n" +
			"the first. Keys are yours, for whoever added this machine, and stop working when you leave the org.",
	}
	client := func() (pool.Client, error) {
		m, err := orgMembership()
		return pool.Client{Membership: m}, err
	}
	tooOld := func(err error) error {
		if errors.Is(err, pool.ErrUnsupported) {
			return errors.New("the org's server is too old for people's API keys: update it")
		}
		return err
	}
	var label string
	create := &cobra.Command{
		Use:   "create --label LABEL",
		Short: "Make an API key, shown once",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := client()
			if err != nil {
				return err
			}
			k, err := c.CreatePersonKey(cmd.Context(), label)
			if err != nil {
				return tooOld(err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, k.Key)
			fmt.Fprintf(cmd.ErrOrStderr(), "API key %s (%s) made. It is shown once: keep it in your app's secrets.\n"+
				"Your app reads your messages with GET %s/v1/%s/api/messages and answers one with POST .../api/messages/ID/reply.\n"+
				"`cdrop people prefer me api` sends messages for you there first.\n", k.Label, k.ID, c.Server, c.Org)
			return nil
		},
	}
	create.Flags().StringVar(&label, "label", "", "what the key is for, such as phone")
	_ = create.MarkFlagRequired("label")
	var asJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List your API keys",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := client()
			if err != nil {
				return err
			}
			keys, err := c.PersonKeys(cmd.Context())
			if err != nil {
				return tooOld(err)
			}
			if asJSON {
				if keys == nil {
					keys = []pool.PersonKey{}
				}
				return writeJSON(cmd.OutOrStdout(), keys)
			}
			if len(keys) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "You have no API keys. `cdrop people key create --label LABEL` makes one.")
				return nil
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tLABEL\tMADE")
			for _, k := range keys {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", k.ID, k.Label, k.At.Local().Format("2006-01-02 15:04"))
			}
			return tw.Flush()
		},
	}
	list.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	revoke := &cobra.Command{
		Use:   "revoke KEY",
		Short: "Revoke an API key, by ID or label: it stops working at once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := client()
			if err != nil {
				return err
			}
			k, err := c.RevokePersonKey(cmd.Context(), args[0])
			if err != nil {
				return tooOld(err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Revoked API key %s (%s).\n", k.Label, k.ID)
			return nil
		},
	}
	cmd.AddCommand(create, list, revoke)
	return cmd
}

func newPeoplePreferCommand() *cobra.Command {
	var clear bool
	cmd := &cobra.Command{
		Use:   "prefer PERSON [WAY]",
		Short: "Choose the way a message to a person goes first",
		Long: "Choose which of the ways the org reaches a person a message to them takes first: WAY is one that `cdrop\n" +
			"people PERSON` lists, by its extension's name (slack) or title. PERSON is their ID, or me for whoever added\n" +
			"this machine. You choose your own; an owner of the org chooses anyone's. While the way chosen does not reach\n" +
			"them, the others are taken in the server's order. --clear goes back to that order.",
		Example: "  cdrop people prefer me slack\n  cdrop people prefer u_3f9a1c0b7d2e4a6f8b1c9d0e --clear",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if clear == (len(args) == 2) {
				return errors.New("name a WAY to prefer, or --clear, not both")
			}
			req := pool.PreferRequest{Person: args[0]}
			if len(args) == 2 {
				req.Via = args[1]
			}
			m, err := orgMembership()
			if err != nil {
				return err
			}
			p, err := (pool.Client{Membership: m}).Prefer(cmd.Context(), req)
			if errors.Is(err, pool.ErrUnsupported) {
				return errors.New("the org's server is too old to let people choose how they are reached: update it")
			}
			if err != nil {
				return err
			}
			who := p.Name
			if p.You {
				who = "you"
			}
			if len(p.Reach) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Nothing connected to the org reaches %s yet.\n", who)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "A message to %s goes by %s first.\n", who, reachText(p.Reach[:1], 0))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&clear, "clear", false, "go back to the server's order")
	return cmd
}

// orgPeople asks the org's server for its people, or the one req names.
func orgPeople(ctx context.Context, m pool.Membership, req pool.PeopleRequest) ([]pool.Person, error) {
	people, err := (pool.Client{Membership: m}).People(ctx, req)
	if errors.Is(err, pool.ErrUnsupported) {
		return nil, errors.New("the org's server is too old to know its people: update it")
	}
	if people == nil {
		people = []pool.Person{}
	}
	return people, err
}

func printPeople(w io.Writer, org string, people []pool.Person) error {
	if len(people) == 0 {
		fmt.Fprintf(w, "Nobody in org %s has an account on its server, so it has machines and their agents only.\n", org)
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tEMAIL\tROLE\tREACH\tAGENTS")
	for _, p := range people {
		name := p.Name
		if p.You {
			name += " (you)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", p.ID, truncateRunes(name, 40), firstNonEmptyString(p.Email, "-"), firstNonEmptyString(p.Role, "-"), reachText(p.Reach, 1), len(p.Agents))
	}
	return tw.Flush()
}

func printPerson(w io.Writer, p pool.Person) error {
	head := p.Name
	if p.Role != "" {
		head += ", " + p.Role
	}
	if p.You {
		head += ", you"
	}
	fmt.Fprintln(w, head)
	fmt.Fprintln(w, "ID:       "+p.ID)
	if p.Email != "" {
		fmt.Fprintln(w, "Email:    "+p.Email)
	}
	fmt.Fprintln(w, "Machines: "+firstNonEmptyString(strings.Join(p.Machines, ", "), "none"))
	if len(p.Reach) == 0 {
		fmt.Fprintln(w, "Reach:    nothing connected to the org reaches them yet")
	} else {
		fmt.Fprintf(w, "Reach:    %s (`cdrop send %s` goes the first way)\n", reachText(p.Reach, 0), p.ID)
	}
	if p.Prefer != "" {
		prefers := "Prefers:  " + p.Prefer
		if len(p.Reach) == 0 || p.Reach[0].Via != p.Prefer {
			prefers += ", which does not reach them now"
		}
		fmt.Fprintln(w, prefers)
	}
	if len(p.Agents) == 0 {
		fmt.Fprintln(w, "Agents:   none running")
		return nil
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAGENT\tSTATUS\tNAME")
	for _, a := range p.Agents {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", a.ID, firstNonEmptyString(a.Kind, "-"), a.Status, truncateRunes(firstNonEmptyString(a.Name, "-"), 70))
	}
	return tw.Flush()
}

// reachText names the ways a message reaches someone, the first `most` of them (all when 0).
func reachText(reach []pool.Reach, most int) string {
	if len(reach) == 0 {
		return "-"
	}
	var ways []string
	for i, r := range reach {
		if most > 0 && i == most {
			ways = append(ways, fmt.Sprintf("+%d", len(reach)-most))
			break
		}
		way := firstNonEmptyString(r.Title, r.Via)
		if r.Handle != "" {
			way += " " + r.Handle
		}
		if most == 0 && r.Target != r.Handle && r.Target != "@"+r.Handle {
			way += " (" + r.Target + ")"
		}
		ways = append(ways, way)
	}
	return strings.Join(ways, ", ")
}
