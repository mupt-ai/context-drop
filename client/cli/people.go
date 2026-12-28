package cli

import (
	"cmp"
	"fmt"
	"io"
	"strconv"
	"strings"

	"contextdrop.dev/context-drop/core/pool"
	"github.com/spf13/cobra"
)

func newPeopleCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "people [PERSON]",
		Short: "List the org's people and the agents they own",
		Long: "List the people in this machine's org: the name each goes by, their full name, email and role, and how many\n" +
			"agents they own. PERSON shows one of them, by name, first name, or email (me for whoever added this machine),\n" +
			"with the machines they added and each agent of theirs.\n\n" +
			"`cdrop send NAME MESSAGE` (like `cdrop send ben \"ship it?\"`) reaches a person: the message waits for them, they are\n" +
			"notified where they said in the console, and what they answer comes back to the agent that sent it. A person\n" +
			"owns the agents on the machines they added, the ones started for them from another machine, and the hires\n" +
			"they made.",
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
			people, err := (pool.Client{Membership: m}).People(cmd.Context(), req)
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
	cmd.AddCommand(newStyleCommand())
	return cmd
}

func printPeople(w io.Writer, org string, people []pool.Person) error {
	if len(people) == 0 {
		fmt.Fprintf(w, "Nobody in org %s has an account on its server, so it has machines and their agents only.\n", org)
		return nil
	}
	t := newTable(w, "NAME", "PERSON", "EMAIL", "ROLE", "AGENTS")
	for _, p := range people {
		name := p.Name
		if p.You {
			name += " (you)"
		}
		t.row(p.Handle, truncateRunes(name, 40), cmp.Or(p.Email, "-"), cmp.Or(p.Role, "-"), strconv.Itoa(len(p.Agents)))
	}
	return t.flush()
}

func printPerson(w io.Writer, p pool.Person) error {
	paint := paintFor(w)
	head := paint.bold(p.Name)
	if p.Role != "" {
		head += ", " + p.Role
	}
	if p.You {
		head += ", you"
	}
	fmt.Fprintln(w, head)
	fmt.Fprintln(w, paint.dim("Name:")+"     "+p.Handle)
	if p.Email != "" {
		fmt.Fprintln(w, paint.dim("Email:")+"    "+p.Email)
	}
	fmt.Fprintln(w, paint.dim("Machines:")+" "+cmp.Or(strings.Join(p.Machines, ", "), "none"))
	if len(p.Agents) == 0 {
		fmt.Fprintln(w, paint.dim("Agents:")+"   none running")
		return nil
	}
	fmt.Fprintln(w)
	t := newTable(w, "ID", "AGENT", "STATUS", "NAME")
	for _, a := range p.Agents {
		t.row(a.ID, cmp.Or(a.Kind, "-"), a.Status, truncateRunes(cmp.Or(a.Name, "-"), 70))
	}
	return t.flush()
}
