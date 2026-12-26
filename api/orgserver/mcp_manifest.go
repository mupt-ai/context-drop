package orgserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/mcpremote"
	"contextdrop.dev/context-drop/internal/pool"
)

// A remote MCP server is an extension whose manifest is made here, from the tools it lists: one tool, one
// command and one typed mod method for each.

// mcpTool is one of a server's tools under the names the org sees it by.
type mcpTool struct {
	mcpremote.Tool
	as      string   // its name to an agent: <connection>_<tool>
	command []string // its command's path under cdrop <connection>
	flags   []mcpFlag
	arg     string // the property its one positional argument sets, or ""
}

// mcpFlag is a command's flag and the property of the tool's input it sets.
type mcpFlag struct {
	extensionapi.FlagSpec
	prop     string
	number   bool
	enum     []string
	required bool
	fallback json.RawMessage
}

// mcpNamePrefixes are the first words of the core tools' names, which a connection may not have: one
// named "list" with a tool "agents" would be taken for list_agents.
var mcpNamePrefixes = []string{"list", "read", "message", "ask", "start", "stop", "peek", "send", "agent", "call"}

// mcpName is a connection's name when none was given: its host's, without what every host has.
func mcpName(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) != nil {
		return ""
	}
	labels := strings.Split(host, ".")
	for len(labels) > 1 && slices.Contains([]string{"mcp", "api", "www"}, labels[0]) {
		labels = labels[1:]
	}
	if len(labels) > 1 {
		labels = labels[:len(labels)-1]
	}
	return labels[len(labels)-1]
}

var notToolName = regexp.MustCompile(`[^a-z0-9]+`)

// snake writes a name a server chose in lowercase words with underscores: listIssues is list_issues.
func snake(name string) string {
	var b strings.Builder
	rs := []rune(name)
	for i, r := range rs {
		if i > 0 && unicode.IsUpper(r) && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1]) || (i+1 < len(rs) && unicode.IsUpper(rs[i-1]) && unicode.IsLower(rs[i+1]))) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.Trim(notToolName.ReplaceAllString(b.String(), "_"), "_")
}

const maxToolName = 64

// mcpTools names a server's tools for the org. A name that had to change and then matches another's, or is
// too long, ends in a hash of the server's own name for it: a hire's grants are by name, so a tool's name
// must not turn on what else the server lists. taken are the names other extensions' tools have.
func mcpTools(conn string, tools []mcpremote.Tool, taken map[string]bool) []mcpTool {
	prefix := snake(conn) + "_"
	count := map[string]int{}
	for _, t := range tools {
		count[prefix+snake(t.Name)]++
	}
	used, commands := map[string]bool{}, map[string]bool{}
	out := make([]mcpTool, 0, len(tools))
	for _, t := range tools {
		clean := snake(t.Name)
		as := prefix + clean
		sum := sha256.Sum256([]byte(t.Name))
		tail := "_" + hex.EncodeToString(sum[:4])
		if clean == "" || len(as) > maxToolName || taken[as] || (count[as] > 1 && clean != t.Name) {
			as = strings.TrimRight(as[:min(len(as), maxToolName-len(tail))], "_") + tail
		}
		if used[as] || taken[as] {
			continue // the server lists one name twice
		}
		used[as] = true
		mt := mcpTool{Tool: t, as: as}
		// A dotted name is a command under a command: draft.create is "draft create".
		for part := range strings.SplitSeq(t.Name, ".") {
			if p := strings.ReplaceAll(snake(part), "_", "-"); p != "" {
				mt.command = append(mt.command, p)
			}
		}
		odd := func(p string) bool { return !extensionapi.ValidExtensionName(p) }
		if len(mt.command) == 0 || commands[strings.Join(mt.command, " ")] || slices.ContainsFunc(mt.command, odd) {
			// A command's name starts with a letter and has 40 characters at most, as an extension's does.
			word := strings.TrimLeft(strings.ReplaceAll(clean, "_", "-"), "0123456789-")
			mt.command = []string{strings.TrimLeft(strings.TrimRight(word[:min(len(word), 28)], "-")+"-t", "-") + tail[1:]}
		}
		commands[strings.Join(mt.command, " ")] = true
		mt.flags, mt.arg = mcpFlags(t.Input)
		out = append(out, mt)
	}
	return out
}

// jsonSchema is as much of a tool's JSON Schema as commands and types are made from.
type jsonSchema struct {
	Type        any              `json:"type"`
	Description string           `json:"description"`
	Properties  orderedSchemas   `json:"properties"`
	Required    []string         `json:"required"`
	Items       *jsonSchema      `json:"items"`
	Enum        []any            `json:"enum"`
	Default     json.RawMessage  `json:"default"`
	AnyOf       []jsonSchema     `json:"anyOf"`
	OneOf       []jsonSchema     `json:"oneOf"`
	Additional  *json.RawMessage `json:"additionalProperties"`
}

// UnmarshalJSON takes the schemas true and false too, which say nothing of a shape.
func (s *jsonSchema) UnmarshalJSON(b []byte) error {
	if b = bytes.TrimSpace(b); len(b) == 0 || b[0] != '{' {
		*s = jsonSchema{}
		return nil
	}
	type plain jsonSchema
	return json.Unmarshal(b, (*plain)(s))
}

// orderedSchemas are an object's properties, sorted by name.
type orderedSchemas []namedSchema

type namedSchema struct {
	name string
	jsonSchema
}

func (o *orderedSchemas) UnmarshalJSON(b []byte) error {
	var m map[string]jsonSchema
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	*o = nil
	for name, s := range m {
		*o = append(*o, namedSchema{name, s})
	}
	slices.SortFunc(*o, func(a, b namedSchema) int { return strings.Compare(a.name, b.name) })
	return nil
}

// kind is the schema's one type, "" for a union or none given. Null beside one type only says optional.
func (s jsonSchema) kind() string {
	switch t := s.Type.(type) {
	case string:
		return t
	case []any:
		var one string
		for _, v := range t {
			if n, _ := v.(string); n != "null" {
				if one != "" {
					return ""
				}
				one = n
			}
		}
		return one
	}
	if some := s.some(); len(some) == 1 {
		return some[0].kind()
	}
	return ""
}

// some are the shapes the schema is any of, without null.
func (s jsonSchema) some() []jsonSchema {
	var out []jsonSchema
	for _, v := range slices.Concat(s.AnyOf, s.OneOf) {
		if v.Type != "null" {
			out = append(out, v)
		}
	}
	return out
}

func (s jsonSchema) only() jsonSchema {
	if some := s.some(); s.Type == nil && len(some) == 1 {
		return some[0]
	}
	return s
}

// mcpFlags makes a tool's flags from its input's schema: one for each property a flag can say, which
// leaves nested objects and unions to --input.
func mcpFlags(input json.RawMessage) (flags []mcpFlag, arg string) {
	var s jsonSchema
	if len(input) == 0 || json.Unmarshal(input, &s) != nil {
		return nil, ""
	}
	used := map[string]bool{"input": true, "json": true, "help": true}
	var positional []string
	for _, p := range s.Properties {
		f := mcpFlag{prop: p.name, required: slices.Contains(s.Required, p.name), fallback: p.Default}
		shape := p.only()
		switch p.kind() {
		case "string":
			f.Type = "string"
		case "number":
			f.Type, f.number = "string", true
		case "integer":
			f.Type = "int"
		case "boolean":
			f.Type = "bool"
		case "array":
			if shape.Items == nil || shape.Items.kind() != "string" {
				continue
			}
			f.Type = "string_slice"
		default:
			continue
		}
		for _, v := range shape.Enum {
			if v != nil {
				f.enum = append(f.enum, fmt.Sprint(v))
			}
		}
		base := strings.ReplaceAll(snake(p.name), "_", "-")
		if base == "" {
			continue
		}
		f.Name = base
		for n := 2; used[f.Name]; n++ {
			f.Name = base + "-" + strconv.Itoa(n)
		}
		used[f.Name] = true
		f.Description = strings.Join(strings.Fields(p.Description), " ")
		if len(f.enum) > 0 {
			f.Description = strings.TrimSpace(f.Description + " (" + strings.Join(f.enum, ", ") + ")")
		}
		if f.required {
			if len(f.fallback) == 0 {
				f.Description = strings.TrimSpace(f.Description + " (required)")
			}
			if f.Type == "string" && !f.number {
				positional = append(positional, p.name)
			}
		}
		flags = append(flags, f)
	}
	if len(positional) == 1 {
		arg = positional[0]
	}
	return flags, arg
}

// nested are the properties the tool requires that no flag can say, each with its schema.
func (t mcpTool) nested() (names []string, schemas map[string]json.RawMessage) {
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if len(t.Input) == 0 || json.Unmarshal(t.Input, &s) != nil {
		return nil, nil
	}
	for _, name := range s.Required {
		if !slices.ContainsFunc(t.flags, func(f mcpFlag) bool { return f.prop == name }) {
			names = append(names, name)
		}
	}
	return names, s.Properties
}

// mcpInput makes a tool's arguments from its command's: --input, then flags and the positional argument
// over it, then the defaults of what is required and was left out.
func (t mcpTool) mcpInput(args []string, flags map[string]any) (json.RawMessage, error) {
	in := map[string]any{}
	if s, _ := flags["input"].(string); s != "" {
		if err := json.Unmarshal([]byte(s), &in); err != nil || in == nil {
			return nil, pool.Errorf("bad_request", "--input is not a JSON object")
		}
	}
	if len(args) > 0 {
		if t.arg == "" || len(args) > 1 {
			return nil, pool.Errorf("bad_request", "unexpected argument %q", args[len(args)-1])
		}
		in[t.arg] = args[0]
	}
	var missing []string
	for _, f := range t.flags {
		v, given := flags[f.Name]
		if given {
			for _, s := range words(v) {
				if len(f.enum) > 0 && !slices.Contains(f.enum, s) {
					return nil, pool.Errorf("bad_request", "--%s is one of %s, not %q", f.Name, strings.Join(f.enum, ", "), s)
				}
			}
			if f.number {
				s, _ := v.(string)
				if _, err := strconv.ParseFloat(s, 64); err != nil || !json.Valid([]byte(s)) {
					return nil, pool.Errorf("bad_request", "--%s: %q is not a number", f.Name, s)
				}
				v = json.Number(s)
			}
			in[f.prop] = v
		}
		if _, ok := in[f.prop]; !ok && f.required {
			if len(f.fallback) == 0 {
				missing = append(missing, "--"+f.Name)
				continue
			}
			in[f.prop] = f.fallback
		}
	}
	nested, _ := t.nested()
	for _, name := range nested {
		if _, ok := in[name]; !ok {
			missing = append(missing, fmt.Sprintf("%q in --input", name))
		}
	}
	if len(missing) > 0 {
		return nil, pool.Errorf("bad_request", "missing %s", strings.Join(missing, ", "))
	}
	return json.Marshal(in)
}

// words are a flag's values as text, to check against an enum.
func words(v any) []string {
	switch v := v.(type) {
	case []any:
		out := make([]string, len(v))
		for i := range v {
			out[i] = fmt.Sprint(v[i])
		}
		return out
	default:
		return []string{fmt.Sprint(v)}
	}
}

// maxHelpSchema is the longest schema a command's help prints.
const maxHelpSchema = 4000

func (t mcpTool) spec() extensionapi.CommandSpec {
	about := strings.Join(strings.Fields(t.Description), " ")
	short, _, _ := strings.Cut(about, ". ")
	if r := []rune(short); len(r) > 100 {
		short = string(r[:99]) + "…"
	}
	if short == "" {
		short = t.label()
	}
	c := extensionapi.CommandSpec{Name: t.command[len(t.command)-1], Short: short, Long: t.Description}
	about = "the tool's input as a JSON object; flags win over it"
	if names, schemas := t.nested(); len(names) > 0 {
		about += " (required, with " + strings.Join(names, ", ") + ")"
		for _, name := range names {
			var one bytes.Buffer
			if json.Compact(&one, schemas[name]) == nil && one.Len() <= maxHelpSchema {
				c.Long += fmt.Sprintf("\n\n%q in --input: %s", name, one.String())
			}
		}
	}
	if t.arg != "" {
		// Not marked required: --input or the flag may give it.
		c.Args = []extensionapi.ArgSpec{{Name: t.arg}}
	}
	for _, f := range t.flags {
		c.Flags = append(c.Flags, f.FlagSpec)
	}
	c.Flags = append(c.Flags,
		extensionapi.FlagSpec{Name: "input", Type: "string", Description: about},
		extensionapi.FlagSpec{Name: "json", Type: "bool", Description: "print the result as JSON"})
	return c
}

func (t mcpTool) label() string {
	if t.Title != "" {
		return t.Title
	}
	if s := snake(t.Name); s != "" {
		return mcpTitle(strings.ReplaceAll(s, "_", "-"))
	}
	return t.Name
}

func (t mcpTool) capability(conn string) string {
	if t.ReadOnly {
		return conn + ":read"
	}
	return conn + ":write"
}

// mcpManifest is a connection's manifest. Its commands, and its tools for agents on machines, are there
// only once an owner turns machines on.
func mcpManifest(name, title string, tools []mcpTool, machines, oauth bool) extensionapi.Manifest {
	m := extensionapi.Manifest{
		Name: name, Title: title, APIVersion: extensionapi.ManifestAPIVersion, Version: "1.0.0",
		Description: "The tools of an MCP server",
		Features:    []extensionapi.Feature{extensionapi.FeatureTools, extensionapi.FeatureCapabilities, extensionapi.FeatureSummary, extensionapi.FeatureDisconnect, extensionapi.FeatureCommands},
		Capabilities: []extensionapi.CapabilitySpec{
			{Name: name + ":read", Description: "Call " + title + "'s read-only tools."},
			{Name: name + ":write", Description: "Call " + title + "'s other tools.", RequiresOwner: true},
		},
	}
	if oauth {
		m.Features = append(m.Features, extensionapi.FeatureConnect)
	}
	audience := []extensionapi.ToolAudience{extensionapi.AudienceHires}
	if machines {
		audience = append(audience, extensionapi.AudienceAgents)
	}
	for _, t := range tools {
		about := t.Description
		if about == "" {
			about = t.label()
		}
		m.Tools = append(m.Tools, extensionapi.ToolSpec{
			Name: t.as, Label: t.label(), Description: title + ": " + about, InputSchema: t.Input, Audience: audience, Method: t.Name,
			// Whether a tool changes anything is the server's own word, so a hire is given each by an owner.
			Safe: t.ReadOnly, DefaultDenied: true, Capability: t.capability(name),
		})
		for i, c := range m.Capabilities {
			if c.Name == t.capability(name) {
				m.Capabilities[i].Methods = append(c.Methods, t.Name)
			}
		}
		if machines {
			m.Commands = addCommand(m.Commands, t.command, t.spec())
		}
	}
	m.ModTypes = mcpModTypes(name, tools)
	return m
}

// addCommand puts a command at its path in the tree.
func addCommand(tree []extensionapi.CommandSpec, path []string, c extensionapi.CommandSpec) []extensionapi.CommandSpec {
	at := slices.IndexFunc(tree, func(s extensionapi.CommandSpec) bool { return s.Name == path[0] })
	if len(path) == 1 {
		if at < 0 {
			return append(tree, c)
		}
		c.Subcommands = tree[at].Subcommands
		tree[at] = c
		return tree
	}
	if at < 0 {
		tree = append(tree, extensionapi.CommandSpec{Name: path[0], Short: "Commands for " + strings.ReplaceAll(path[0], "-", " ")})
		at = len(tree) - 1
	}
	tree[at].Subcommands = addCommand(tree[at].Subcommands, path[1:], c)
	return tree
}

// mcpModTypes writes the tools as the TypeScript a mod gives cd.ext, each a method of its input.
func mcpModTypes(name string, tools []mcpTool) string {
	var b strings.Builder
	var title strings.Builder
	for part := range strings.SplitSeq(snake(name), "_") {
		title.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	fmt.Fprintf(&b, "export type %sTools = {\n", title.String())
	for _, t := range tools {
		if d := strings.Join(strings.Fields(t.Description), " "); d != "" {
			fmt.Fprintf(&b, "  /** %s */\n", strings.ReplaceAll(d, "*/", "* /"))
		}
		out := "unknown"
		if len(t.Output) > 0 {
			out = tsType(t.Output)
		}
		fmt.Fprintf(&b, "  %s(input: %s): %s\n", quoteTS(t.Name), tsType(t.Input), out)
	}
	b.WriteString("}\n")
	return b.String()
}

func tsType(raw json.RawMessage) string {
	var s jsonSchema
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return "Record<string, unknown>"
	}
	return s.ts(0)
}

func (s jsonSchema) ts(depth int) string {
	if depth > 8 {
		return "unknown"
	}
	if len(s.Enum) > 0 {
		vs := make([]string, len(s.Enum))
		for i, v := range s.Enum {
			vs[i] = literalTS(v)
		}
		return strings.Join(vs, " | ")
	}
	if any := slices.Concat(s.AnyOf, s.OneOf); s.Type == nil && len(any) > 0 {
		vs := make([]string, len(any))
		for i, v := range any {
			vs[i] = v.ts(depth + 1)
		}
		slices.Sort(vs)
		return strings.Join(slices.Compact(vs), " | ")
	}
	one := func(kind string) string {
		switch kind {
		case "string", "boolean", "null":
			return kind
		case "number", "integer":
			return "number"
		case "array":
			if s.Items == nil {
				return "unknown[]"
			}
			return "Array<" + s.Items.ts(depth+1) + ">"
		case "object":
			if len(s.Properties) == 0 {
				return "Record<string, unknown>"
			}
			fields := make([]string, len(s.Properties))
			for i, p := range s.Properties {
				opt := "?"
				if slices.Contains(s.Required, p.name) {
					opt = ""
				}
				fields[i] = quoteTS(p.name) + opt + ": " + p.ts(depth+1)
			}
			return "{ " + strings.Join(fields, "; ") + " }"
		}
		return "unknown"
	}
	switch t := s.Type.(type) {
	case string:
		return one(t)
	case []any:
		vs := make([]string, len(t))
		for i, v := range t {
			k, _ := v.(string)
			vs[i] = one(k)
		}
		return strings.Join(vs, " | ")
	}
	if len(s.Properties) > 0 {
		return one("object")
	}
	return "unknown"
}

func literalTS(v any) string {
	switch v := v.(type) {
	case string:
		return quoteTS(v)
	case []any, map[string]any:
		return "unknown"
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// quoteTS writes a string a server chose as a TypeScript literal: it cannot end the literal or the line.
func quoteTS(s string) string {
	b, _ := json.Marshal(s) // it escapes U+2028 and U+2029 too
	return string(b)
}
