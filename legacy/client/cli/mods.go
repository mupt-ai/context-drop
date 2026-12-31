package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/mods"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
)

// orgMembership is the membership commands that only work in an org need.
func orgMembership() (agentapi.Membership, error) {
	m, isJoined, err := joined()
	if err != nil {
		return m, err
	}
	if !isJoined {
		return m, agentapi.ErrNotJoined
	}
	return m, nil
}

func newDeployCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "deploy FILE",
		Short: "Deploy a mod to the org",
		Long: "Upload a mod and make it live for the whole org at once, replacing any mod of the same name. A mod is\n" +
			"one TypeScript file that exports `mod({ name, description, input, can, run })` from \"@contextdrop/mod\";\n" +
			"see https://docs.cdrop.dev/mods.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			source, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			var res mods.Summary
			req := map[string]any{"source": string(source), "agent": callerAgent(cmd.Context())}
			if err := orgClient(cmd, m).Post(cmd.Context(), "mods/deploy", req, &res); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deployed %s (can: %s). Call it: cdrop %s\n", res.Name,
				cmp.Or(strings.Join(res.Can, ", "), "nothing"), res.Name)
			return nil
		},
	}
}

func newModsCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "mods",
		Short: "List the org's mods, or deploy one",
		Long:  "List the org's mods with their capabilities and author.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if endpoint := os.Getenv("CDROP_RELAY_URL"); endpoint != "" {
				return listRelay(cmd, endpoint, asJSON)
			}
			m, err := orgMembership()
			if err != nil {
				return err
			}
			list, err := listMods(cmd.Context(), agentapi.Client{Membership: m})
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), list)
			}
			if len(list) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Org %s has no mods yet. Write one and run `cdrop mods deploy FILE`.\n", m.Org)
				return nil
			}
			t := newTable(cmd.OutOrStdout(), "MOD", "CAN", "REQUIRES", "AUTHOR", "DEPLOYED", "STORED", "DESCRIPTION")
			for _, s := range list {
				t.row(s.Name, cmp.Or(strings.Join(s.Can, ","), "-"), formatRequires(s.Requires), s.Author,
					ago(s.Deployed), humanize.IBytes(uint64(s.Stored)), truncateRunes(s.Description, 60))
			}
			return t.flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(newDeployCommand(), &cobra.Command{
		Use:   "base",
		Short: "Print the bundled mod catalog with input and output schemas",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return writeJSON(cmd.OutOrStdout(), mods.Discover()) },
	})
	return cmd
}

func newCallCommand() *cobra.Command {
	return &cobra.Command{
		Use: "call MOD [--FIELD VALUE]... [--json INPUT]",
		// `cdrop MOD` is how people call a mod; this is what it runs.
		Hidden: true,
		Short:  "Call a mod; `cdrop MOD` does the same",
		Long: "Run a mod and print what it returns: text as is, a list of objects as a table, anything else as\n" +
			"JSON. Input comes from flags named after the mod's input fields (coerced to their types), or whole\n" +
			"from --json. One positional argument fills the mod's only required field. --print-json prints raw JSON.",
		DisableFlagParsing: true,
		Args:               cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Flags are the mod's, so help for call itself is asked for before any mod is named.
			if args[0] == "-h" || args[0] == "--help" {
				return cmd.Help()
			}
			return callMod(cmd, args[0], args[1:])
		},
	}
}

func callMod(cmd *cobra.Command, name string, args []string) error {
	if endpoint := os.Getenv("CDROP_RELAY_URL"); endpoint != "" && !strings.HasPrefix(name, mods.BasePrefix) {
		return callRelay(cmd, endpoint, name, args)
	}
	m, err := orgMembership()
	if err != nil {
		return err
	}
	c := orgClient(cmd, m)
	// Extensions registered on the org server declare their own CLI commands in their manifests.
	if !strings.HasPrefix(name, mods.BasePrefix) {
		if ext, extFound, extErr := findExtension(cmd.Context(), c, name); extErr == nil && extFound && len(ext.Commands) > 0 {
			return runDeclarativeExtensionCommand(cmd, c, ext, args)
		}
	}
	if slices.ContainsFunc(args, func(a string) bool { return a == "-h" || a == "--help" }) {
		return modHelp(cmd, c, name)
	}
	_, schema, found, err := findMod(cmd.Context(), c, name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("unknown command, extension, or mod %q; `cdrop extension list` and `cdrop mods` show what the org has", name)
	}
	input, raw, err := modInput(schema, args)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	var out struct {
		Output json.RawMessage `json:"output"`
	}
	if err := c.Post(cmd.Context(), "mods/"+name+"/call", map[string]any{"input": input, "agent": callerAgent(cmd.Context())}, &out); err != nil {
		return err
	}
	return printOutput(cmd.OutOrStdout(), out.Output, raw)
}

type inputSchema struct {
	Properties map[string]inputField `json:"properties"`
	Required   []string              `json:"required"`
}

type inputField struct {
	Type        string          `json:"type"`
	Description string          `json:"description"`
	Default     any             `json:"default"`
	Items       json.RawMessage `json:"items"`
}

func listMods(ctx context.Context, c agentapi.Client) ([]mods.Summary, error) {
	var list []mods.Summary
	err := c.Post(ctx, "mods", struct{}{}, &list)
	return list, err
}

// findMod is the org's mod of this name, and its input's schema.
func findMod(ctx context.Context, c agentapi.Client, name string) (mods.Summary, inputSchema, bool, error) {
	if strings.HasPrefix(name, mods.BasePrefix) {
		for _, d := range mods.Discover() {
			if d.Name == name {
				var schema inputSchema
				err := json.Unmarshal(d.Input, &schema)
				return mods.Summary{Name: d.Name, Description: d.Description, Input: d.Input, Author: "cdrop"}, schema, true, err
			}
		}
		return mods.Summary{}, inputSchema{}, false, nil
	}
	list, err := listMods(ctx, c)
	if err != nil {
		return mods.Summary{}, inputSchema{}, false, err
	}
	for _, s := range list {
		if s.Name == name {
			var schema inputSchema
			_ = json.Unmarshal(s.Input, &schema)
			return s, schema, true, nil
		}
	}
	return mods.Summary{}, inputSchema{}, false, nil
}

func modHelp(cmd *cobra.Command, c agentapi.Client, name string) error {
	s, schema, found, err := findMod(cmd.Context(), c, name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no mod %q", name)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n\nUsage: cdrop %s", s.Name, s.Description, s.Name)
	fields := make([]string, 0, len(schema.Properties))
	for k := range schema.Properties {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	for _, f := range fields {
		fmt.Fprintf(cmd.OutOrStdout(), " [--%s %s]", f, schema.Properties[f].Type)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "\n\nBy %s, can: %s\n", s.Author, cmp.Or(strings.Join(s.Can, ", "), "nothing"))
	if req := formatRequires(s.Requires); req != "-" {
		fmt.Fprintf(cmd.OutOrStdout(), "Requires: %s\n", req)
	}
	for _, f := range fields {
		p := schema.Properties[f]
		line := fmt.Sprintf("  --%s %s", f, p.Type)
		if p.Description != "" {
			line += "  " + p.Description
		}
		if p.Default != nil {
			line += fmt.Sprintf(" (default %v)", p.Default)
		}
		fmt.Fprintln(cmd.OutOrStdout(), line)
	}
	return nil
}

// modInput turns CLI arguments into a mod's input, coercing flag values to the schema's types.
func modInput(schema inputSchema, args []string) (map[string]any, bool, error) {
	input := map[string]any{}
	raw := false
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			positional = append(positional, a)
			continue
		}
		key, val, hasVal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		switch key {
		case "print-json":
			raw = true
			continue
		case "json":
			if !hasVal {
				if i+1 >= len(args) {
					return nil, false, errors.New("--json needs a value")
				}
				i++
				val = args[i]
			}
			if err := json.Unmarshal([]byte(val), &input); err != nil {
				return nil, false, fmt.Errorf("--json: %w", err)
			}
			if input == nil {
				return nil, false, errors.New("--json needs an object")
			}
			continue
		}
		prop, known := schema.Properties[key]
		if !known {
			return nil, false, fmt.Errorf("unknown flag --%s", key)
		}
		if !hasVal {
			if prop.Type == "boolean" {
				input[key] = true
				continue
			}
			if i+1 >= len(args) {
				return nil, false, fmt.Errorf("--%s needs a value", key)
			}
			i++
			val = args[i]
		}
		v, err := prop.coerce(val)
		if err != nil {
			return nil, false, fmt.Errorf("--%s: %w", key, err)
		}
		if prop.Type == "array" {
			prev, _ := input[key].([]any)
			input[key] = append(prev, v.([]any)...)
		} else {
			input[key] = v
		}
	}
	if len(positional) > 0 {
		var missing []string
		for _, r := range schema.Required {
			if _, ok := input[r]; !ok {
				missing = append(missing, r)
			}
		}
		if len(missing) != 1 {
			return nil, false, fmt.Errorf("unexpected argument %q; pass input as --FIELD VALUE", positional[0])
		}
		v, err := schema.Properties[missing[0]].coerce(strings.Join(positional, " "))
		if err != nil {
			return nil, false, err
		}
		input[missing[0]] = v
	}
	return input, raw, nil
}

func (field inputField) coerce(val string) (any, error) {
	switch field.Type {
	case "integer":
		return strconv.ParseInt(val, 10, 64)
	case "number":
		return strconv.ParseFloat(val, 64)
	case "boolean":
		return strconv.ParseBool(val)
	case "array":
		var list []any
		if strings.HasPrefix(strings.TrimSpace(val), "[") {
			err := json.Unmarshal([]byte(val), &list)
			return list, err
		}
		// A repeated flag contributes one item. Unknown item schemas keep
		// the original string. Nested arrays use the full JSON form above.
		var item inputField
		if json.Unmarshal(field.Items, &item) != nil || item.Type == "array" {
			return []any{val}, nil
		}
		value, err := item.coerce(val)
		return []any{value}, err
	case "object":
		var obj map[string]any
		err := json.Unmarshal([]byte(val), &obj)
		return obj, err
	}
	return val, nil
}

// printOutput prints a mod's result: text as is, a list of objects as a table, anything else as JSON.
func printOutput(w io.Writer, out json.RawMessage, raw bool) error {
	if raw {
		_, err := fmt.Fprintln(w, string(out))
		return err
	}
	var s string
	if json.Unmarshal(out, &s) == nil {
		_, err := fmt.Fprintln(w, strings.TrimRight(s, "\n"))
		return err
	}
	var rows []map[string]any
	if json.Unmarshal(out, &rows) == nil && len(rows) > 0 {
		var cols []string
		seen := map[string]bool{}
		var objs []json.RawMessage
		_ = json.Unmarshal(out, &objs) // it is the rows' array, so it decodes
		for _, k := range orderedKeys(objs[0]) {
			cols, seen[k] = append(cols, k), true
		}
		for _, r := range rows {
			extra := []string{}
			for k := range r {
				if !seen[k] {
					extra, seen[k] = append(extra, k), true
				}
			}
			sort.Strings(extra)
			cols = append(cols, extra...)
		}
		names := make([]string, len(cols))
		for i, c := range cols {
			names[i] = strings.ToUpper(c)
		}
		t := newTable(w, names...)
		for _, r := range rows {
			cells := make([]string, len(cols))
			for i, c := range cols {
				cells[i] = cell(r[c])
			}
			t.row(cells...)
		}
		return t.flush()
	}
	var v any
	if err := json.Unmarshal(out, &v); err != nil {
		_, err := fmt.Fprintln(w, string(out))
		return err
	}
	if v == nil {
		return nil
	}
	return writeJSON(w, v)
}

func cell(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case string:
		return truncateRunes(strings.Join(strings.Fields(x), " "), 70)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, _ := json.Marshal(x)
		return truncateRunes(string(b), 70)
	}
}

// orderedKeys returns an object's keys in the order they appear.
func orderedKeys(obj json.RawMessage) []string {
	dec := json.NewDecoder(strings.NewReader(string(obj)))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return keys
		}
		keys = append(keys, t.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return keys
		}
	}
	return keys
}

func formatRequires(req map[string]string) string {
	if len(req) == 0 {
		return "-"
	}
	names := make([]string, 0, len(req))
	for k := range req {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		if v := strings.TrimSpace(req[k]); v != "" {
			parts = append(parts, k+"@"+v)
		} else {
			parts = append(parts, k)
		}
	}
	return strings.Join(parts, ",")
}

// ModCallArgs rewrites `cdrop NAME ...` into `cdrop call NAME ...` when NAME is not a
// built-in command and this machine has joined an org or selected a standalone relay.
func ModCallArgs(root *cobra.Command, args []string) []string {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") || args[0] == "help" {
		return args
	}
	for _, c := range root.Commands() {
		if c.Name() == args[0] || c.HasAlias(args[0]) {
			return args
		}
	}
	if os.Getenv("CDROP_RELAY_URL") != "" {
		return append([]string{"call"}, args...)
	}
	if _, isJoined, err := joined(); err != nil || !isJoined {
		return args
	}
	return append([]string{"call"}, args...)
}
