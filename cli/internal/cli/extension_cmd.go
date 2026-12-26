package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/api/orgserver"
	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/clikit"
	"contextdrop.dev/context-drop/internal/pool"
)

func newExtensionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "extension",
		Aliases: []string{"ext", "extensions"},
		Short:   "Add, list, remove, and run org extensions and MCP servers",
		Long: "Manage the org's extensions: the bundled ones, remote ones, and remote MCP servers, whose tools\n" +
			"hires, mods and people use as they do an extension's. An org owner approves adding or removing one.",
	}
	cmd.AddCommand(
		newExtensionAddCommand(),
		newExtensionListCommand(),
		newExtensionRefreshCommand(),
		newExtensionEditCommand(),
		newExtensionRemoveCommand(),
		newExtensionRunCommand(),
	)
	return cmd
}

func newExtensionAddCommand() *cobra.Command {
	var secret, name, header, clientID, clientSecret string
	var machines, asJSON bool
	cmd := &cobra.Command{
		Use:   "add URL",
		Short: "Add a remote extension or MCP server to the org",
		Long: "Add what is at URL to the org, once an org owner approves: an extension, which serves a manifest at\n" +
			"URL/manifest, or a remote MCP server. An MCP server that has people sign in opens the browser for\n" +
			"an owner to connect it.",
		Example: "  cdrop extension add https://mcp.linear.app/mcp\n" +
			"  cdrop extension add https://mcp.example.com/mcp --header 'Authorization: Bearer KEY'",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			c := orgClient(cmd, m)
			var res struct {
				orgserver.AddedServer
				Version       string              `json:"version,omitempty"`
				Needs         []extensionapi.Need `json:"needs,omitempty"`
				HostToken     string              `json:"host_token,omitempty"`
				SigningSecret string              `json:"signing_secret,omitempty"`
			}
			req := map[string]any{"url": args[0], "secret": secret, "name": name, "header": header,
				"client_id": clientID, "client_secret": clientSecret, "machines": machines}
			if err := c.Post(cmd.Context(), "extensions/add", req, &res); err != nil {
				var perr *pool.Error
				if errors.As(err, &perr) && perr.Code == "needs_key" {
					return fmt.Errorf("%w; give it with --header 'Authorization: Bearer KEY'", err)
				} else if errors.As(err, &perr) && perr.Code == "needs_name" {
					return fmt.Errorf("%w (--name)", err)
				}
				return err
			}
			if res.Kind == "mcp" {
				return addedServer(cmd, c, res.AddedServer, asJSON)
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), map[string]any{"name": res.Name, "version": res.Version, "title": res.Title, "url": res.URL,
					"needs": res.Needs, "host_token": res.HostToken, "signing_secret": res.SigningSecret})
			}
			needs := "none"
			if len(res.Needs) > 0 {
				parts := make([]string, len(res.Needs))
				for i, n := range res.Needs {
					parts[i] = string(n)
				}
				needs = strings.Join(parts, ", ")
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Added extension %s v%s (%s)\n", res.Name, res.Version, res.URL)
			fmt.Fprintf(cmd.OutOrStdout(), "Approved needs: %s\n", needs)
			if res.SigningSecret != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Signing secret (configure on the extension): %s\n", res.SigningSecret)
			}
			if res.HostToken != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Host API token (for async callbacks): %s\n", res.HostToken)
			}
			return nil
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&secret, "secret", "", "an extension's shared HMAC signing secret")
	fs.StringVar(&name, "name", "", "an MCP server's name (default: from its URL)")
	fs.StringVar(&header, "header", "", "the header an MCP server takes its key in, such as 'Authorization: Bearer KEY'")
	fs.StringVar(&clientID, "client-id", "", "an OAuth client registered beforehand with an MCP server")
	fs.StringVar(&clientSecret, "client-secret", "", "that client's secret")
	fs.BoolVar(&machines, "machines", false, "let the org's machines, and the agents on them, call an MCP server's tools")
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// signInWait is how long add waits for an owner to connect a server in the browser.
const signInWait = 5 * time.Minute

// addedServer finishes adding an MCP server: where people sign in to it, it opens the console for an
// owner to, and waits.
func addedServer(cmd *cobra.Command, c pool.Client, at orgserver.AddedServer, asJSON bool) error {
	if at.ConnectURL != "" && !at.Connected {
		fmt.Fprintf(cmd.ErrOrStderr(), "Added %s. An owner of the org connects it here:\n", at.Name)
		clikit.ShowLink(cmd, at.ConnectURL, true)
		deadline := time.Now().Add(signInWait)
		for !at.Connected {
			if time.Now().After(deadline) {
				return fmt.Errorf("%s was added but nobody has connected it yet: %s", at.Name, at.ConnectURL)
			}
			select {
			case <-cmd.Context().Done():
				return cmd.Context().Err()
			case <-time.After(2 * time.Second):
			}
			list, err := listExtensions(cmd.Context(), c)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(list, func(e orgserver.ExtensionInfo) bool { return e.Kind == "mcp" && e.Name == at.Name })
			if i < 0 {
				return fmt.Errorf("%s was removed before anyone connected it", at.Name)
			}
			// It is connected a moment before its tools are listed.
			if e := list[i]; e.Connected && len(e.Tools) > 0 {
				at.Connected, at.ConnectURL = true, ""
				for _, t := range e.Tools {
					at.Tools = append(at.Tools, orgserver.AddedTool{Name: t.Name, ReadOnly: t.Safe})
				}
			}
		}
	}
	return printServer(cmd, "Added", at, asJSON)
}

func printServer(cmd *cobra.Command, did string, at orgserver.AddedServer, asJSON bool) error {
	w := cmd.OutOrStdout()
	if asJSON {
		return writeJSON(w, at)
	}
	fmt.Fprintf(w, "%s the MCP server %s (%s), with %d tools:\n", did, at.Name, at.URL, len(at.Tools))
	for _, t := range at.Tools {
		kind := "write"
		if t.ReadOnly {
			kind = "read "
		}
		fmt.Fprintf(w, "  %s  %s\n", kind, t.Name)
	}
	fmt.Fprintf(w, "Give them to a hire: cdrop hire edit NAME --allow %s:read (or %s, for the writes too)\n", at.Name, at.Name)
	if !at.Machines {
		fmt.Fprintf(w, "Let machines and their agents use them: cdrop extension edit %s --machines\n", at.Name)
	}
	return nil
}

func newExtensionRefreshCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "refresh NAME",
		Short: "List an MCP server's tools again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			var res orgserver.AddedServer
			if err := orgClient(cmd, m).Post(cmd.Context(), "extensions/refresh", map[string]string{"name": args[0]}, &res); err != nil {
				return err
			}
			return printServer(cmd, "Refreshed", res, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newExtensionEditCommand() *cobra.Command {
	var machines, asJSON bool
	cmd := &cobra.Command{
		Use:   "edit NAME",
		Short: "Choose whether the org's machines may call an MCP server's tools",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("machines") {
				return errors.New("nothing to change; give --machines or --machines=false")
			}
			m, err := orgMembership()
			if err != nil {
				return err
			}
			var res orgserver.AddedServer
			if err := orgClient(cmd, m).Post(cmd.Context(), "extensions/edit", map[string]any{"name": args[0], "machines": machines}, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if res.Machines {
				fmt.Fprintf(cmd.OutOrStdout(), "The org's machines and their agents can now call %s's tools: cdrop %s --help\n", res.Title, res.Name)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "Only hires and mods can now call %s's tools.\n", res.Title)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&machines, "machines", false, "let the org's machines, and the agents on them, call its tools")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newExtensionListCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the org's extensions and MCP servers",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			list, err := listExtensions(cmd.Context(), pool.Client{Membership: m})
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), list)
			}
			if len(list) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Org %s has no extensions.\n", m.Org)
				return nil
			}
			t := newTable(cmd.OutOrStdout(), "EXTENSION", "VERSION", "KIND", "CONNECTED", "TOOLS", "NEEDS", "TARGETS", "URL")
			for _, e := range list {
				kind := "bundled"
				if e.Kind != "" {
					kind = e.Kind
				} else if e.Remote {
					kind = "remote"
				}
				conn := "no"
				if e.Connected {
					conn = "yes"
				}
				needs := "-"
				if len(e.Needs) > 0 {
					parts := make([]string, len(e.Needs))
					for i, n := range e.Needs {
						parts[i] = string(n)
					}
					needs = strings.Join(parts, ",")
				}
				targets := "-"
				if len(e.Targets) > 0 {
					var ts []string
					for _, to := range e.Targets {
						if to.Example != "" {
							ts = append(ts, to.Example)
						} else if to.Prefix != "" {
							ts = append(ts, to.Prefix+"*")
						} else if to.Regex != "" {
							ts = append(ts, to.Regex)
						}
					}
					if len(ts) > 0 {
						targets = strings.Join(ts, ",")
					}
				}
				u := "-"
				if e.URL != "" {
					u = e.URL
				}
				t.row(e.Name, e.Version, kind, conn, strconv.Itoa(len(e.Tools)), needs, targets, u)
			}
			return t.flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newExtensionRemoveCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "remove NAME",
		Aliases: []string{"rm"},
		Short:   "Remove a remote extension or MCP server from the org",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			var res struct {
				Removed bool `json:"removed"`
			}
			if err := orgClient(cmd, m).Post(cmd.Context(), "extensions/remove", map[string]string{"name": args[0]}, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed extension %s.\n", args[0])
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newExtensionRunCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "run EXTENSION [COMMAND...] [ARGS...]",
		Short:              "Run a declarative command provided by an extension",
		DisableFlagParsing: true,
		Args:               cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] == "-h" || args[0] == "--help" {
				return cmd.Help()
			}
			m, err := orgMembership()
			if err != nil {
				return err
			}
			c := orgClient(cmd, m)
			ext, found, err := findExtension(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("no extension named %q; `cdrop extension list` shows the org's extensions", args[0])
			}
			return runDeclarativeExtensionCommand(cmd, c, ext, args[1:])
		},
	}
}

func listExtensions(ctx context.Context, c pool.Client) ([]orgserver.ExtensionInfo, error) {
	var list []orgserver.ExtensionInfo
	err := c.Post(ctx, "extensions", struct{}{}, &list)
	return list, err
}

func findExtension(ctx context.Context, c pool.Client, name string) (orgserver.ExtensionInfo, bool, error) {
	list, err := listExtensions(ctx, c)
	if err != nil {
		return orgserver.ExtensionInfo{}, false, err
	}
	for _, e := range list {
		if e.Name == name {
			return e, true, nil
		}
	}
	return orgserver.ExtensionInfo{}, false, nil
}

// runDeclarativeExtensionCommand parses CLI args/flags against an extension manifest's Commands,
// runs the command on the server, and executes the returned steps (text, table, json, link,
// open_and_wait, and interactive form steps).
func runDeclarativeExtensionCommand(cmd *cobra.Command, c pool.Client, ext orgserver.ExtensionInfo, rawArgs []string) error {
	if len(ext.Commands) == 0 {
		return fmt.Errorf("extension %q declares no CLI commands", ext.Name)
	}
	if len(rawArgs) == 0 || rawArgs[0] == "-h" || rawArgs[0] == "--help" {
		printExtensionCommandsHelp(cmd.OutOrStdout(), ext)
		return nil
	}

	// Walk subcommand tree.
	var cmdPath []string
	candidates := ext.Commands
	var spec *extensionapi.CommandSpec
	rest := rawArgs
	for len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		var matched *extensionapi.CommandSpec
		for i := range candidates {
			if candidates[i].Name == rest[0] {
				matched = &candidates[i]
				break
			}
		}
		if matched == nil {
			break
		}
		cmdPath = append(cmdPath, matched.Name)
		spec = matched
		candidates = matched.Subcommands
		rest = rest[1:]
		if len(candidates) == 0 {
			break
		}
	}
	if spec == nil {
		return fmt.Errorf("%s: unknown subcommand %q (run `cdrop %s --help`)", ext.Name, rawArgs[0], ext.Name)
	}
	if slices.ContainsFunc(rest, func(a string) bool { return a == "-h" || a == "--help" }) {
		printCommandSpecHelp(cmd.OutOrStdout(), ext.Name, cmdPath, *spec)
		return nil
	}
	if len(spec.Subcommands) > 0 && len(rest) == 0 && spec.Name != "access" {
		printCommandSpecHelp(cmd.OutOrStdout(), ext.Name, cmdPath, *spec)
		return nil
	}

	posArgs, flagVals, err := parseDeclarativeArgs(*spec, rest)
	if err != nil {
		return fmt.Errorf("%s %s: %w", ext.Name, strings.Join(cmdPath, " "), err)
	}

	inReader := bufio.NewReader(cmd.InOrStdin())
	payload := map[string]any{
		"command": cmdPath,
		"args":    posArgs,
		"flags":   flagVals,
	}
	return executeDeclarativeSteps(cmd, c, ext.Name, cmdPath, payload, inReader)
}

func executeDeclarativeSteps(cmd *cobra.Command, c pool.Client, extName string, cmdPath []string, payload map[string]any, in *bufio.Reader) error {
	endpoint := "extensions/" + url.PathEscape(extName) + "/command"
	origArgs := payload["args"]
	origFlags := payload["flags"]
	for {
		var resp extensionapi.CommandResponse
		if err := c.Post(cmd.Context(), endpoint, payload, &resp); err != nil {
			return err
		}
		var nextForm *extensionapi.CommandStep
		var nextWait *extensionapi.CommandStep
		for i := range resp.Steps {
			step := resp.Steps[i]
			switch step.Kind {
			case extensionapi.StepText:
				if step.Text != "" {
					fmt.Fprintln(cmd.OutOrStdout(), step.Text)
				}
			case extensionapi.StepTable:
				if step.Table != nil {
					t := newTable(cmd.OutOrStdout(), step.Table.Columns...)
					for _, row := range step.Table.Rows {
						t.row(row...)
					}
					_ = t.flush()
				}
			case extensionapi.StepJSON:
				if len(step.JSON) > 0 {
					var v any
					if json.Unmarshal(step.JSON, &v) == nil {
						_ = writeJSON(cmd.OutOrStdout(), v)
					} else {
						fmt.Fprintln(cmd.OutOrStdout(), string(step.JSON))
					}
				}
			case extensionapi.StepLink:
				if step.Label != "" {
					fmt.Fprintln(cmd.ErrOrStderr(), step.Label)
				}
				clikit.ShowLink(cmd, step.URL, step.Open)
			case extensionapi.StepOpenAndWait:
				nextWait = &resp.Steps[i]
			case extensionapi.StepForm:
				nextForm = &resp.Steps[i]
			}
		}

		if nextForm != nil {
			if nextForm.Title != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), nextForm.Title)
			}
			if nextForm.Note != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), nextForm.Note)
			}
			values := make(map[string]string, len(nextForm.Fields))
			for _, f := range nextForm.Fields {
				prompt := f.Label
				if prompt == "" {
					prompt = f.Name
				}
				if f.Value != "" {
					prompt += " [" + f.Value + "]"
				} else if f.Hint != "" {
					prompt += " (" + f.Hint + ")"
				}
				prompt += ": "
				var val string
				var err error
				if f.Secret {
					val, err = clikit.ReadSecret(cmd, in, prompt)
				} else {
					fmt.Fprint(cmd.ErrOrStderr(), prompt)
					val, err = in.ReadString('\n')
					if errors.Is(err, io.EOF) {
						err = nil
					}
					val = strings.TrimSpace(val)
				}
				if err != nil {
					return err
				}
				if val == "" && f.Value != "" {
					val = f.Value
				}
				values[f.Name] = val
			}
			payload = map[string]any{
				"command":      cmdPath,
				"args":         origArgs,
				"flags":        origFlags,
				"form_values":  values,
				"continuation": nextForm.Continuation,
			}
			continue
		}

		if nextWait != nil && !nextWait.Done && !resp.Done {
			if nextWait.Label != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), nextWait.Label)
			}
			if nextWait.URL != "" {
				clikit.ShowLink(cmd, nextWait.URL, nextWait.Open)
			}
			pollEvery := time.Duration(nextWait.PollSeconds) * time.Second
			if pollEvery <= 0 {
				pollEvery = 2 * time.Second
			}
			timeout := time.Duration(nextWait.TimeoutSec) * time.Second
			if timeout <= 0 {
				timeout = 5 * time.Minute
			}
			deadline := time.Now().Add(timeout)
			cont := nextWait.Continuation
			lastURL := nextWait.URL
			for {
				if time.Now().After(deadline) {
					return errors.New("timed out waiting for browser step to finish")
				}
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(pollEvery):
				}
				var pollResp extensionapi.CommandResponse
				if err := c.Post(cmd.Context(), endpoint, map[string]any{
					"command":      cmdPath,
					"args":         origArgs,
					"flags":        origFlags,
					"continuation": cont,
					"poll":         true,
				}, &pollResp); err != nil {
					return err
				}
				if pollResp.Done {
					for _, st := range pollResp.Steps {
						if st.Kind == extensionapi.StepText && st.Text != "" {
							fmt.Fprintln(cmd.OutOrStdout(), st.Text)
						} else if st.Kind == extensionapi.StepJSON && len(st.JSON) > 0 {
							fmt.Fprintln(cmd.OutOrStdout(), string(st.JSON))
						}
					}
					return nil
				}
				for _, st := range pollResp.Steps {
					if st.Kind == extensionapi.StepText && st.Text != "" {
						fmt.Fprintln(cmd.OutOrStdout(), st.Text)
					}
					if st.Kind == extensionapi.StepOpenAndWait {
						if st.URL != "" && st.URL != lastURL {
							if st.Label != "" {
								fmt.Fprintln(cmd.ErrOrStderr(), st.Label)
							}
							clikit.ShowLink(cmd, st.URL, st.Open)
							lastURL = st.URL
						}
						if st.Continuation != "" {
							cont = st.Continuation
						}
					}
				}
			}
		}

		return nil
	}
}

func parseDeclarativeArgs(spec extensionapi.CommandSpec, args []string) ([]string, map[string]any, error) {
	byName := map[string]extensionapi.FlagSpec{}
	byShort := map[string]extensionapi.FlagSpec{}
	values := map[string]any{}
	for _, f := range spec.Flags {
		byName[f.Name] = f
		if f.Short != "" {
			byShort[f.Short] = f
		}
		if f.Default != "" {
			if v, err := coerceFlagValue(f.Type, f.Default); err == nil {
				values[f.Name] = v
			}
		}
	}
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		var f extensionapi.FlagSpec
		var found bool
		var rawVal string
		var hasVal bool
		switch {
		case strings.HasPrefix(a, "--"):
			k, v, eq := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			f, found = byName[k]
			rawVal, hasVal = v, eq
			if !found {
				return nil, nil, fmt.Errorf("unknown flag --%s", k)
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			k := strings.TrimPrefix(a, "-")
			f, found = byShort[k]
			if !found {
				return nil, nil, fmt.Errorf("unknown flag -%s", k)
			}
		default:
			positional = append(positional, a)
			continue
		}
		if !hasVal {
			if f.Type == "bool" {
				values[f.Name] = true
				continue
			}
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("--%s needs a value", f.Name)
			}
			i++
			rawVal = args[i]
		}
		v, err := coerceFlagValue(f.Type, rawVal)
		if err != nil {
			return nil, nil, fmt.Errorf("--%s: %w", f.Name, err)
		}
		if f.Type == "string_slice" {
			prev, _ := values[f.Name].([]string)
			values[f.Name] = append(prev, v.([]string)...)
		} else {
			values[f.Name] = v
		}
	}
	for _, f := range spec.Flags {
		if f.Required {
			if _, ok := values[f.Name]; !ok {
				return nil, nil, fmt.Errorf("missing required flag --%s", f.Name)
			}
		}
	}
	requiredArgs := 0
	hasVariadic := false
	for _, a := range spec.Args {
		if a.Required {
			requiredArgs++
		}
		if a.Variadic {
			hasVariadic = true
		}
	}
	if len(positional) < requiredArgs {
		return nil, nil, fmt.Errorf("needs at least %d argument(s), got %d", requiredArgs, len(positional))
	}
	if !hasVariadic && len(spec.Args) > 0 && len(positional) > len(spec.Args) {
		return nil, nil, fmt.Errorf("takes at most %d argument(s), got %d", len(spec.Args), len(positional))
	}
	return positional, values, nil
}

func coerceFlagValue(typ, val string) (any, error) {
	switch typ {
	case "int":
		return strconv.Atoi(val)
	case "bool":
		return strconv.ParseBool(val)
	case "string_slice":
		parts := strings.Split(val, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out, nil
	default:
		return val, nil
	}
}

func printExtensionCommandsHelp(w io.Writer, ext orgserver.ExtensionInfo) {
	p := paintFor(w)
	about := firstNonEmptyString(ext.Description, ext.Title)
	if p {
		fmt.Fprintf(w, "%s %s  %s\n", p.accent("◆"), p.bold(ext.Name), p.dim(about))
	} else {
		fmt.Fprintf(w, "%s (v%s): %s\n", ext.Name, ext.Version, about)
	}
	fmt.Fprintf(w, "\n%s\n  cdrop %s%s\n\n%s\n", p.title("Usage"), ext.Name, p.dim(" <command> [flags]"), p.title("Commands"))
	writeSpecCommands(w, ext.Commands)
}

// writeSpecCommands lists an extension's commands, but for its hidden ones.
func writeSpecCommands(w io.Writer, specs []extensionapi.CommandSpec) {
	p := paintFor(w)
	var rows [][2]string
	for _, c := range specs {
		if !c.Hidden {
			rows = append(rows, [2]string{c.Name, c.Short})
		}
	}
	for _, line := range p.pairs(rows, p.accent) {
		fmt.Fprintln(w, line)
	}
}

func printCommandSpecHelp(w io.Writer, extName string, path []string, spec extensionapi.CommandSpec) {
	p := paintFor(w)
	use := spec.Use
	if use == "" {
		use = strings.Join(path, " ")
		for _, a := range spec.Args {
			if a.Required {
				use += " <" + a.Name + ">"
			} else {
				use += " [" + a.Name + "]"
			}
		}
	}
	fmt.Fprintf(w, "%s\n\n%s\n  cdrop %s %s\n", p.prose(firstNonEmptyString(spec.Long, spec.Short)), p.title("Usage"), extName, use)
	if len(spec.Subcommands) > 0 {
		fmt.Fprintf(w, "\n%s\n", p.title("Subcommands"))
		writeSpecCommands(w, spec.Subcommands)
	}
	if len(spec.Flags) > 0 {
		fmt.Fprintf(w, "\n%s\n", p.title("Flags"))
		var rows [][2]string
		for _, f := range spec.Flags {
			label := "--" + f.Name
			if f.Short != "" {
				label = "-" + f.Short + ", " + label
			}
			desc := f.Description
			if f.Default != "" {
				desc += fmt.Sprintf(" (default %s)", f.Default)
			}
			rows = append(rows, [2]string{label + " " + firstNonEmptyString(f.Type, "string"), desc})
		}
		for _, line := range p.pairs(rows, p.cyan) {
			fmt.Fprintln(w, line)
		}
	}
}
