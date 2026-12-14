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
			"persistent agents they made.",
		Args: cobra.MaximumNArgs(1),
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
