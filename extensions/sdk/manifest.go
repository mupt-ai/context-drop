package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ManifestAPIVersion is the current extension manifest schema version.
const ManifestAPIVersion = "v1"

// Feature names one capability surface an extension implements.
// Each optional Go interface in extensions.go maps to a Feature so in-process and remote
// extensions declare their surface through the same manifest.
type Feature string

const (
	// FeatureSend maps to Extension.Send and Extension.Owns.
	FeatureSend Feature = "send"
	// FeatureTools declares agent and/or hire tools in Manifest.Tools.
	FeatureTools Feature = "tools"
	// FeatureCapabilities maps to Capable and MethodHandler (mod capabilities and generic methods).
	FeatureCapabilities Feature = "capabilities"
	// FeatureConnect maps to Connecter (one-click OAuth connection from the console).
	FeatureConnect Feature = "connect"
	// FeatureItemConnect maps to ItemConnecter (per-item OAuth connection from the console).
	FeatureItemConnect Feature = "item_connect"
	// FeatureForm maps to Former (dashboard setup form).
	FeatureForm Feature = "form"
	// FeatureSummary maps to Summarizer (dashboard Extensions page status).
	FeatureSummary Feature = "summary"
	// FeatureDisconnect maps to Disconnecter (disconnecting an org from the console or on org deletion).
	FeatureDisconnect Feature = "disconnect"
	// FeatureWebhooks maps to Publisher (inbound webhooks; routes with public:true are exposed on Funnel).
	FeatureWebhooks Feature = "webhooks"
	// FeatureBackground maps to Background (long-running background loop).
	FeatureBackground Feature = "background"
	// FeatureSource maps to Source (hire apps and named places).
	FeatureSource Feature = "source"
	// FeatureFront maps to Fronter (front-agent routing for org app messages).
	FeatureFront Feature = "front"
	// FeatureAddress maps to Addresser (resolving extension-owned agent addresses).
	FeatureAddress Feature = "address"
	// FeatureOverhear maps to Overhearer (channel listeners for unaddressed messages).
	FeatureOverhear Feature = "overhear"
	// FeatureLimit maps to Limiter (constraining which channels/users machines may reach).
	FeatureLimit Feature = "limit"
	// FeatureAttachments maps to Attacher (fetching message attachments for agents).
	FeatureAttachments Feature = "attachments"
	// FeatureWatch maps to Watcher (receiving delivery/read receipts for watched messages).
	FeatureWatch Feature = "watch"
	// FeatureIcons maps to Iconer (changing app icons from the console).
	FeatureIcons Feature = "icons"
	// FeatureAgentIcons maps to AgentIconer (changing a single hire's app icon).
	FeatureAgentIcons Feature = "agent_icons"
	// FeatureCommands declares declarative CLI commands executed on the server.
	FeatureCommands Feature = "commands"
)

// AllFeatures lists every valid extension feature.
var AllFeatures = []Feature{
	FeatureSend,
	FeatureTools,
	FeatureCapabilities,
	FeatureConnect,
	FeatureItemConnect,
	FeatureForm,
	FeatureSummary,
	FeatureDisconnect,
	FeatureWebhooks,
	FeatureBackground,
	FeatureSource,
	FeatureFront,
	FeatureAddress,
	FeatureOverhear,
	FeatureLimit,
	FeatureAttachments,
	FeatureWatch,
	FeatureIcons,
	FeatureAgentIcons,
	FeatureCommands,
}

// KnownFeature reports whether f is a recognized Feature.
func KnownFeature(f Feature) bool { return slices.Contains(AllFeatures, f) }

// Need names a Host API permission a remote extension asks an org owner to approve.
type Need string

const (
	NeedFollowUp Need = "follow_up"
	// NeedDeliver permits delivering messages (and watched messages) into agents' sessions.
	NeedDeliver Need = "deliver"
	// NeedAsk permits asking a copy of an agent a question without interrupting it.
	NeedAsk Need = "ask"
	// NeedAddress permits resolving agent addresses (such as hire names) to full IDs.
	NeedAddress Need = "address"
	// NeedAgentName permits reading agent display names and machine photo URLs.
	NeedAgentName Need = "agent_name"
	// NeedApprovals permits requesting owner approvals for privileged actions.
	NeedApprovals Need = "approvals"
	// NeedEntries permits appending, reading, and trimming the extension's own per-org logs.
	NeedEntries Need = "entries"
	// NeedState permits reading/writing the extension's own per-org state, claims, and dedupe keys.
	NeedState Need = "state"
	// NeedRouting permits querying front agents, channel listeners, reach limits, and machine ownership.
	NeedRouting Need = "routing"
)

// AllNeeds lists every valid Host API permission.
var AllNeeds = []Need{
	NeedFollowUp,
	NeedDeliver,
	NeedAsk,
	NeedAddress,
	NeedAgentName,
	NeedApprovals,
	NeedEntries,
	NeedState,
	NeedRouting,
}

// KnownNeed reports whether n is a recognized Host API permission.
func KnownNeed(n Need) bool { return slices.Contains(AllNeeds, n) }

// ToolAudience identifies which agent runtime exposes a tool.
type ToolAudience string

const (
	// AudienceAgents exposes a tool to coding-agent sessions over `cdrop mcp`.
	AudienceAgents ToolAudience = "agents"
	// AudienceHires exposes a tool to server-hosted hires.
	AudienceHires ToolAudience = "hires"
)

// UnmarshalJSON reads "persistent", what hires were called when older manifests were written, as
// AudienceHires.
func (a *ToolAudience) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if s == "persistent" {
		s = string(AudienceHires)
	}
	*a = ToolAudience(s)
	return nil
}

// TargetSpec describes a send target pattern an extension owns.
type TargetSpec struct {
	// Prefix matches targets starting with this string (e.g. "#", "@", "chat:").
	Prefix string `json:"prefix,omitempty"`
	// Regex matches targets against a Go regular expression.
	Regex string `json:"regex,omitempty"`
	// Example is an illustrative target shown in help and tool descriptions (e.g. "linear:ENG-123").
	Example string `json:"example,omitempty"`
	// Description explains what sending to this target does.
	Description string `json:"description,omitempty"`
}

// Matches reports whether target matches this TargetSpec.
func (t TargetSpec) Matches(target string) bool {
	if target == "" {
		return false
	}
	if t.Prefix != "" && strings.HasPrefix(target, t.Prefix) {
		return true
	}
	if t.Regex != "" {
		re, err := regexp.Compile(t.Regex)
		if err == nil && re.MatchString(target) {
			return true
		}
	}
	return false
}

// SendWording describes how the MCP `send` tool advertises this extension while it is connected.
type SendWording struct {
	// Place is the human-readable name shown in "or to people on the org's <Place>" (defaults to Title or Name).
	Place string `json:"place,omitempty"`
	// Usage explains target syntax for the send tool description (e.g. "on Linear, linear:ENG-123 comments on that issue").
	Usage string `json:"usage,omitempty"`
	// TargetHint is appended to the `id` parameter description (e.g. "a Linear issue: linear:ENG-123").
	TargetHint string `json:"target_hint,omitempty"`
	// ReplyHint explains how replies come back (e.g. "later comments on that issue").
	ReplyHint string `json:"reply_hint,omitempty"`
	// Format names the markup format for messages (e.g. "Markdown").
	Format string `json:"format,omitempty"`
}

// ToolSpec declares an MCP and/or hire tool provided by an extension.
type ToolSpec struct {
	// Name is what the model calls it by. One for hires called send_to_ and the extension's name is no tool of its own but
	// leave to send there: the hire's send tool, whose description ends with this one's, then takes the extension's
	// send targets.
	Name        string          `json:"name"`
	Label       string          `json:"label,omitempty"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	// Audience is who sees this tool: "agents", "hires", or both. Empty defaults to ["agents"].
	Audience []ToolAudience `json:"audience,omitempty"`
	// Method is the extension method invoked for this tool via POST /v1/{org}/ext/{ext}/{method}.
	// Empty defaults to Name.
	Method string `json:"method,omitempty"`
	// Safe reports whether the tool is read-only / idempotent (hires may retry it after a restart).
	Safe bool `json:"safe,omitempty"`
	// HireDefault includes this tool in a new hire’s initial permissions. Only compiled
	// extensions can set it; remote manifests cannot grant their own tools.
	HireDefault bool `json:"-"`
	// DefaultDenied marks high-privilege tools (such as writes) that hires must opt into explicitly.
	DefaultDenied bool `json:"default_denied,omitempty"`
	// Capability is an optional capability guard required to invoke the tool (e.g. "github:write").
	Capability string `json:"capability,omitempty"`
	// RequiresRepos adds a host-enforced prerequisite. It grants no access and defines no UI.
	RequiresRepos bool `json:"requires_repos,omitempty"`
	// FollowUpRead opts into follow-ups and names the safe tool to reauthorize before reading.
	FollowUpRead string `json:"follow_up_read,omitempty"`
	// Sends says that a call that succeeds sent people one message, so the server counts it as one where
	// it counts messages (see the server guide's telemetry). A tool that only reads leaves it unset.
	Sends bool `json:"sends,omitempty"`
}

// HasAudience reports whether t targets audience. An empty Audience defaults to AudienceAgents.
func (t ToolSpec) HasAudience(a ToolAudience) bool {
	if len(t.Audience) == 0 {
		return a == AudienceAgents
	}
	return slices.Contains(t.Audience, a)
}

// EffectiveMethod returns the method name invoked when this tool is called.
func (t ToolSpec) EffectiveMethod() string {
	if t.Method != "" {
		return t.Method
	}
	return t.Name
}

// CapabilitySpec declares a mod capability an extension grants and the methods it authorizes.
type CapabilitySpec struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Methods     []string `json:"methods,omitempty"`
	// RequiresOwner keeps a mod without this capability from using it through a mod it calls.
	RequiresOwner bool `json:"requires_owner,omitempty"`
}

// WebhookSpec declares an inbound webhook route served for an extension.
type WebhookSpec struct {
	// Path is the webhook path relative to /v1/ext/{name}/webhooks (e.g. "/events"),
	// or an absolute /v1/... path for bundled extensions.
	Path        string   `json:"path"`
	Methods     []string `json:"methods,omitempty"` // default ["POST"]
	Public      bool     `json:"public,omitempty"`  // true exposes the route on Tailscale Funnel / PublicHandler
	Description string   `json:"description,omitempty"`
}

// EffectiveMethods returns the HTTP methods accepted by this webhook (default POST).
func (w WebhookSpec) EffectiveMethods() []string {
	if len(w.Methods) == 0 {
		return []string{"POST"}
	}
	return w.Methods
}

// CommandSpec declares a CLI command or subcommand tree rendered by `cdrop` and executed on the server.
type CommandSpec struct {
	Name        string        `json:"name"`
	Use         string        `json:"use,omitempty"`
	Short       string        `json:"short"`
	Long        string        `json:"long,omitempty"`
	Args        []ArgSpec     `json:"args,omitempty"`
	Flags       []FlagSpec    `json:"flags,omitempty"`
	Subcommands []CommandSpec `json:"subcommands,omitempty"`
	// Hidden leaves the command out of help. It still runs.
	Hidden bool `json:"hidden,omitempty"`
}

// ArgSpec describes one positional argument of a declarative CLI command.
type ArgSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Variadic    bool   `json:"variadic,omitempty"`
}

// FlagSpec describes one flag of a declarative CLI command.
type FlagSpec struct {
	Name        string `json:"name"`
	Short       string `json:"short,omitempty"`
	Type        string `json:"type,omitempty"` // "string" (default), "int", "bool", "string_slice"
	Default     string `json:"default,omitempty"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Secret      bool   `json:"secret,omitempty"`
}

// CommandRequest is sent to an extension to run a declarative CLI command.
type CommandRequest struct {
	Org          string            `json:"org"`
	Caller       Caller            `json:"caller"`
	Command      []string          `json:"command"`
	Args         []string          `json:"args,omitempty"`
	Flags        map[string]any    `json:"flags,omitempty"`
	FormValues   map[string]string `json:"form_values,omitempty"`
	Continuation string            `json:"continuation,omitempty"`
	Poll         bool              `json:"poll,omitempty"`
}

// Flag is a flag of the command as text, trimmed: "" when it was not given.
func (r CommandRequest) Flag(name string) string {
	if v := r.Flags[name]; v != nil {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	return ""
}

// CommandStepKind identifies what the CLI should render or prompt for in a CommandResponse.
type CommandStepKind string

const (
	StepText        CommandStepKind = "text"
	StepTable       CommandStepKind = "table"
	StepJSON        CommandStepKind = "json"
	StepLink        CommandStepKind = "link"
	StepOpenAndWait CommandStepKind = "open_and_wait"
	StepForm        CommandStepKind = "form"
)

// TableData is tabular output returned by a declarative CLI command.
type TableData struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

// CommandStep is one output or interactive step returned by a declarative CLI command.
type CommandStep struct {
	Kind         CommandStepKind `json:"kind"`
	Text         string          `json:"text,omitempty"`
	Table        *TableData      `json:"table,omitempty"`
	JSON         json.RawMessage `json:"json,omitempty"`
	URL          string          `json:"url,omitempty"`
	Label        string          `json:"label,omitempty"`
	Open         bool            `json:"open,omitempty"`
	Continuation string          `json:"continuation,omitempty"`
	PollSeconds  int             `json:"poll_seconds,omitempty"`
	TimeoutSec   int             `json:"timeout_seconds,omitempty"`
	Done         bool            `json:"done,omitempty"`
	Title        string          `json:"title,omitempty"`
	Note         string          `json:"note,omitempty"`
	Fields       []Field         `json:"fields,omitempty"`
}

// CommandResponse is the ordered list of steps returned by executing a declarative CLI command.
type CommandResponse struct {
	Steps []CommandStep `json:"steps"`
	Done  bool          `json:"done,omitempty"`
}

// TextResponse is the answer of a command that is done, and prints lines.
func TextResponse(lines ...string) CommandResponse {
	return StepResponse(CommandStep{Kind: StepText, Text: strings.Join(lines, "\n")})
}

// StepResponse is the answer of a command that is done, and shows steps.
func StepResponse(steps ...CommandStep) CommandResponse {
	return CommandResponse{Steps: steps, Done: true}
}

// SummaryDescriptor describes static defaults for the console Extensions page.
type SummaryDescriptor struct {
	Title     string `json:"title,omitempty"`
	Icon      string `json:"icon,omitempty"`
	Setup     string `json:"setup,omitempty"`
	SetupNote string `json:"setup_note,omitempty"`
}

// ConnectDescriptor describes how an owner connects an org on the console Extensions page.
type ConnectDescriptor struct {
	Kind         string  `json:"kind,omitempty"` // "oauth", "form", "command", "none"
	CallbackPath string  `json:"callback_path,omitempty"`
	Form         []Field `json:"form,omitempty"`
	FormNote     string  `json:"form_note,omitempty"`
	FormLink     string  `json:"form_link,omitempty"`
	Command      string  `json:"command,omitempty"`
}

// Manifest declares everything an extension is, owns, exposes, and requires from the host.
// Both bundled in-process extensions and remote HTTP extensions register via a Manifest.
type Manifest struct {
	Triggers     []TriggerSpec      `json:"triggers,omitempty"`
	Name         string             `json:"name"`
	APIVersion   string             `json:"api_version"`
	Version      string             `json:"version"`
	Title        string             `json:"title,omitempty"`
	Description  string             `json:"description,omitempty"`
	Targets      []TargetSpec       `json:"targets,omitempty"`
	SendWording  *SendWording       `json:"send_wording,omitempty"`
	Features     []Feature          `json:"features,omitempty"`
	Tools        []ToolSpec         `json:"tools,omitempty"`
	Capabilities []CapabilitySpec   `json:"capabilities,omitempty"`
	Commands     []CommandSpec      `json:"commands,omitempty"`
	Webhooks     []WebhookSpec      `json:"webhooks,omitempty"`
	Summary      *SummaryDescriptor `json:"summary,omitempty"`
	Connect      *ConnectDescriptor `json:"connect,omitempty"`
	Needs        []Need             `json:"needs,omitempty"`
	// ModTypes is optional TypeScript definitions or helper code exposed to mods in the Deno
	// import map under "@contextdrop/ext/<name>".
	ModTypes string `json:"mod_types,omitempty"`
}

// Manifested is implemented by in-process extensions that declare their own Manifest.
type Manifested interface {
	Manifest() Manifest
}

// CommandHandler is implemented by in-process extensions that handle declarative CLI commands.
type CommandHandler interface {
	HandleCommand(ctx context.Context, req CommandRequest) (CommandResponse, error)
}

// ToolHandler is implemented by in-process extensions that handle named tool invocations directly
// and return formatted text for the agent. Extensions without ToolHandler dispatch tools via MethodHandler.
type ToolHandler interface {
	CallTool(ctx context.Context, c Caller, tool string, args json.RawMessage) (string, error)
}

var (
	extNameRE  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	toolNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	capNameRE  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}(:[a-z][a-z0-9_-]{0,39})?$`)
)

// ValidExtensionName reports whether name is a valid extension identifier.
func ValidExtensionName(name string) bool { return extNameRE.MatchString(name) }

// coreNames are the names the server's own approvals, commands and state go by. An extension an org adds
// asks approval for "<its name>.<action>", so one named "mod" could ask an owner to approve "mod.deploy".
var coreNames = []string{"mod", "mods", "machine", "machines", "agent", "agents", "hire", "hires", "extension", "extensions", "ext", "org", "orgs", "api", "app", "browser"}

// CoreName reports whether name is one of the server's own, which no extension an org adds may take.
func CoreName(name string) bool { return slices.Contains(coreNames, name) }

// HasFeature reports whether m declares feature f.
func (m Manifest) HasFeature(f Feature) bool { return slices.Contains(m.Features, f) }

// HasNeed reports whether m requests Host API permission n.
func (m Manifest) HasNeed(n Need) bool { return slices.Contains(m.Needs, n) }

// DisplayTitle returns the manifest's human-readable title, falling back to Summary.Title or Name.
func (m Manifest) DisplayTitle() string {
	if m.Title != "" {
		return m.Title
	}
	if m.Summary != nil && m.Summary.Title != "" {
		return m.Summary.Title
	}
	return m.Name
}

// MatchesTarget reports whether any TargetSpec in m matches target.
func (m Manifest) MatchesTarget(target string) bool {
	for _, t := range m.Targets {
		if t.Matches(target) {
			return true
		}
	}
	return false
}

// Validate checks that m is well-formed and internally consistent.
func (m Manifest) Validate() error {
	if !ValidExtensionName(m.Name) {
		return fmt.Errorf("invalid extension name %q (use lowercase letters, digits, dashes, starting with a letter)", m.Name)
	}
	if m.APIVersion == "" {
		return errors.New("manifest api_version is required")
	}
	if m.APIVersion != ManifestAPIVersion {
		return fmt.Errorf("unsupported manifest api_version %q (want %q)", m.APIVersion, ManifestAPIVersion)
	}
	if m.Version == "" {
		return errors.New("manifest version is required (semver, e.g. 1.0.0)")
	}
	if _, err := ParseSemver(m.Version); err != nil {
		return fmt.Errorf("invalid manifest version %q: %w", m.Version, err)
	}
	for _, f := range m.Features {
		if !KnownFeature(f) {
			return fmt.Errorf("unknown feature %q", f)
		}
	}
	for _, n := range m.Needs {
		if !KnownNeed(n) {
			return fmt.Errorf("unknown host permission need %q", n)
		}
	}
	for i, t := range m.Targets {
		if t.Prefix == "" && t.Regex == "" {
			return fmt.Errorf("targets[%d]: prefix or regex is required", i)
		}
		if t.Regex != "" {
			if _, err := regexp.Compile(t.Regex); err != nil {
				return fmt.Errorf("targets[%d]: invalid regex %q: %w", i, t.Regex, err)
			}
		}
	}
	seenTriggers := map[string]bool{}
	for _, t := range m.Triggers {
		if (t.DefaultOn && !t.Routed) || (t.Routed && t.ReadTool != "") || !ValidExtensionName(t.Name) || seenTriggers[t.Name] || strings.TrimSpace(t.Label) == "" {
			return fmt.Errorf("invalid or duplicate trigger %q", t.Name)
		}
		seenTriggers[t.Name] = true
		if t.ReadTool != "" && !slices.ContainsFunc(m.Tools, func(tool ToolSpec) bool {
			return tool.Name == t.ReadTool && tool.Safe && tool.HasAudience(AudienceHires)
		}) {
			return fmt.Errorf("invalid trigger read tool %q", t.ReadTool)
		}
	}
	seenTools := map[string]bool{}
	for _, tool := range m.Tools {
		if !toolNameRE.MatchString(tool.Name) {
			return fmt.Errorf("invalid tool name %q", tool.Name)
		}
		if seenTools[tool.Name] {
			return fmt.Errorf("duplicate tool %q", tool.Name)
		}
		seenTools[tool.Name] = true
		if strings.TrimSpace(tool.Description) == "" {
			return fmt.Errorf("tool %q: description is required", tool.Name)
		}
		if len(tool.InputSchema) > 0 && !json.Valid(tool.InputSchema) {
			return fmt.Errorf("tool %q: input_schema is not valid JSON", tool.Name)
		}
		for _, a := range tool.Audience {
			if a != AudienceAgents && a != AudienceHires {
				return fmt.Errorf("tool %q: unknown audience %q", tool.Name, a)
			}
		}
	}
	seenCaps := map[string]bool{}
	for _, cap := range m.Capabilities {
		if !capNameRE.MatchString(cap.Name) {
			return fmt.Errorf("invalid capability name %q", cap.Name)
		}
		if seenCaps[cap.Name] {
			return fmt.Errorf("duplicate capability %q", cap.Name)
		}
		seenCaps[cap.Name] = true
	}
	for i, wh := range m.Webhooks {
		if !strings.HasPrefix(wh.Path, "/") {
			return fmt.Errorf("webhooks[%d]: path %q must start with /", i, wh.Path)
		}
		for _, method := range wh.Methods {
			if method == "" {
				return fmt.Errorf("webhooks[%d]: empty HTTP method", i)
			}
		}
	}
	for _, cmd := range m.Commands {
		if err := validateCommandSpec(cmd); err != nil {
			return err
		}
	}
	if m.Connect != nil && m.Connect.Kind != "" {
		switch m.Connect.Kind {
		case "oauth", "form", "command", "none":
		default:
			return fmt.Errorf("unknown connect.kind %q (use oauth, form, command, or none)", m.Connect.Kind)
		}
	}
	return nil
}

func validateCommandSpec(c CommandSpec) error {
	if !extNameRE.MatchString(c.Name) {
		return fmt.Errorf("invalid command name %q", c.Name)
	}
	for _, f := range c.Flags {
		if f.Name == "" {
			return fmt.Errorf("command %q: flag name is required", c.Name)
		}
		switch f.Type {
		case "", "string", "int", "bool", "string_slice":
		default:
			return fmt.Errorf("command %q flag --%s: unknown type %q", c.Name, f.Name, f.Type)
		}
	}
	for _, sub := range c.Subcommands {
		if err := validateCommandSpec(sub); err != nil {
			return err
		}
	}
	return nil
}

// FeaturesOf inspects an in-process Extension and returns the Features corresponding to every
// optional Go interface it implements.
func FeaturesOf(e Extension) []Feature {
	if e == nil {
		return nil
	}
	var out []Feature
	add := func(f Feature) {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	if _, ok := e.(Capable); ok {
		add(FeatureCapabilities)
	}
	if _, ok := e.(MethodHandler); ok {
		add(FeatureCapabilities)
	}
	if _, ok := e.(Publisher); ok {
		add(FeatureWebhooks)
	}
	if _, ok := e.(Summarizer); ok {
		add(FeatureSummary)
	}
	if _, ok := e.(Disconnecter); ok {
		add(FeatureDisconnect)
	}
	if _, ok := e.(Connecter); ok {
		add(FeatureConnect)
	}
	if _, ok := e.(ItemConnecter); ok {
		add(FeatureItemConnect)
	}
	if _, ok := e.(Former); ok {
		add(FeatureForm)
	}
	if _, ok := e.(Iconer); ok {
		add(FeatureIcons)
	}
	if _, ok := e.(AgentIconer); ok {
		add(FeatureAgentIcons)
	}
	if _, ok := e.(Source); ok {
		add(FeatureSource)
	}
	if _, ok := e.(Background); ok {
		add(FeatureBackground)
	}
	if _, ok := e.(Fronter); ok {
		add(FeatureFront)
	}
	if _, ok := e.(Addresser); ok {
		add(FeatureAddress)
	}
	if _, ok := e.(Overhearer); ok {
		add(FeatureOverhear)
	}
	if _, ok := e.(Limiter); ok {
		add(FeatureLimit)
	}
	if _, ok := e.(Attacher); ok {
		add(FeatureAttachments)
	}
	if _, ok := e.(Watcher); ok {
		add(FeatureWatch)
	}
	if _, ok := e.(CommandHandler); ok {
		add(FeatureCommands)
	}
	if _, ok := e.(ToolHandler); ok {
		add(FeatureTools)
	}
	return out
}

// ManifestOf returns the Manifest for an in-process Extension. If e implements Manifested, its
// Manifest is returned (with missing APIVersion/Version defaulted and implemented Go interface
// features merged); otherwise a manifest is synthesized from e's implemented Go interfaces.
func ManifestOf(e Extension) Manifest {
	if e == nil {
		return Manifest{}
	}
	var m Manifest
	if mf, ok := e.(Manifested); ok {
		m = mf.Manifest()
	} else {
		m = Manifest{
			Name:       e.Name(),
			APIVersion: ManifestAPIVersion,
			Version:    "1.0.0",
		}
		if cap, ok := e.(Capable); ok {
			for _, name := range cap.Capabilities() {
				m.Capabilities = append(m.Capabilities, CapabilitySpec{Name: name})
			}
		}
	}
	if m.Name == "" {
		m.Name = e.Name()
	}
	if m.APIVersion == "" {
		m.APIVersion = ManifestAPIVersion
	}
	if m.Version == "" {
		m.Version = "1.0.0"
	}
	for _, f := range FeaturesOf(e) {
		if !slices.Contains(m.Features, f) {
			m.Features = append(m.Features, f)
		}
	}
	if len(m.Targets) > 0 && !slices.Contains(m.Features, FeatureSend) {
		m.Features = append(m.Features, FeatureSend)
	}
	if len(m.Tools) > 0 && !slices.Contains(m.Features, FeatureTools) {
		m.Features = append(m.Features, FeatureTools)
	}
	if len(m.Capabilities) > 0 && !slices.Contains(m.Features, FeatureCapabilities) {
		m.Features = append(m.Features, FeatureCapabilities)
	}
	if len(m.Commands) > 0 && !slices.Contains(m.Features, FeatureCommands) {
		m.Features = append(m.Features, FeatureCommands)
	}
	if len(m.Webhooks) > 0 && !slices.Contains(m.Features, FeatureWebhooks) {
		m.Features = append(m.Features, FeatureWebhooks)
	}
	return m
}
