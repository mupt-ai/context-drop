package extensionapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Binding is the unified contract for a registered extension, whether bundled in-process
// (LocalBinding) or served over HTTP (RemoteBinding). The org server calls both through
// this single interface.
type Binding interface {
	Manifest() Manifest
	Remote() bool
	URL() string
	// InProcess returns the underlying bundled Extension, or nil for a remote extension.
	InProcess() Extension
	// Owns reports whether this extension owns the send target.
	Owns(target string) bool

	// Core extension calls (carry org in Caller or as parameter):
	Send(ctx context.Context, c Caller, target, text, from, replyTo string) (SendResult, *Error)
	CallMethod(w http.ResponseWriter, r *http.Request, c Caller, method string) bool
	CallTool(ctx context.Context, c Caller, tool string, args json.RawMessage) (string, error)
	RunCommand(ctx context.Context, req CommandRequest) (CommandResponse, error)
	Summary(ctx context.Context, org string) (Summary, bool)
	Disconnect(ctx context.Context, org string) (bool, error)
	ConnectURL(ctx context.Context, org, state string) (string, bool)
	FinishConnect(r *http.Request, org, by, code, state string) error
	SetupForm(ctx context.Context, org, by string, values map[string]string) error
	SetIcon(ctx context.Context, org, app string, image []byte) error
	SetAgentIcon(ctx context.Context, org, agent, app string, image []byte) error
	ForwardWebhook(w http.ResponseWriter, r *http.Request, org, path string) bool
}

// BoundTool associates a ToolSpec with the extension Binding that provides it.
type BoundTool struct {
	Extension string
	Binding   Binding
	Tool      ToolSpec
}

// BoundWebhook associates a WebhookSpec with the extension Binding and scope ("" for server-wide, or org).
type BoundWebhook struct {
	Org       string
	Extension string
	Binding   Binding
	Webhook   WebhookSpec
}

// SendTargetInfo describes one connected send-capable extension for MCP `send` tool wording.
type SendTargetInfo struct {
	Name        string       `json:"name"`
	Title       string       `json:"title"`
	Targets     []TargetSpec `json:"targets,omitempty"`
	SendWording *SendWording `json:"send_wording,omitempty"`
}

// RegisteredTool is a tool entry returned by the org server's extension catalog / Host API.
type RegisteredTool struct {
	Extension string   `json:"extension"`
	Connected bool     `json:"connected"`
	Tool      ToolSpec `json:"tool"`
}

// Registry tracks all bundled (server-wide) and remote (org-scoped or server-wide) extensions
// registered in an org server, fed exclusively by Manifests.
type Registry interface {
	// Register adds a binding for org ("" means server-wide, available to every org).
	Register(org string, b Binding) error
	// Unregister removes a binding by name from org ("" for server-wide).
	Unregister(org, name string) bool
	// Get returns the effective binding named name for org (checking org-scoped, then server-wide).
	Get(org, name string) (Binding, bool)
	// All returns all effective bindings for org in deterministic order (server-wide first, then org-scoped).
	All(org string) []Binding
	// Global returns all server-wide bindings in registration order.
	Global() []Binding
	// Owns returns the effective binding for org that owns send target.
	Owns(org, target string) (Binding, bool)
	// Capabilities returns all deduplicated mod capabilities declared for org.
	Capabilities(org string) []CapabilitySpec
	// CapabilityNames returns all deduplicated mod capability names declared for org.
	CapabilityNames(org string) []string
	// Tools returns all declared tools for org matching audience (empty audience returns all).
	Tools(org string, audience ToolAudience) []BoundTool
	// FindTool finds a tool by name for org matching audience (empty audience matches any).
	FindTool(org, toolName string, audience ToolAudience) (BoundTool, bool)
	// PublicWebhooks returns every webhook with Public=true across server-wide and org-scoped extensions.
	PublicWebhooks() []BoundWebhook
	// ModTypes returns extension name -> TypeScript declarations for extensions in org that ship ModTypes.
	ModTypes(org string) map[string]string
}

// MemoryRegistry is a thread-safe in-memory implementation of Registry.
type MemoryRegistry struct {
	mu     sync.RWMutex
	global []Binding            // registration order for server-wide extensions
	byGlob map[string]Binding   // name -> binding
	byOrg  map[string][]Binding // org -> bindings (sorted by name)
	// servers are the orgs' MCP servers (sorted by name). They are kept apart because one may have the
	// name of another extension: the two then share it, and the extension wins where both have a thing.
	servers map[string][]Binding
}

var _ Registry = (*MemoryRegistry)(nil)

// NewRegistry returns an empty MemoryRegistry.
func NewRegistry() *MemoryRegistry {
	return &MemoryRegistry{
		byGlob: map[string]Binding{},
		byOrg:  map[string][]Binding{},

		servers: map[string][]Binding{},
	}
}

func (r *MemoryRegistry) Register(org string, b Binding) error {
	if b == nil {
		return errors.New("nil extension binding")
	}
	m := b.Manifest()
	if err := m.Validate(); err != nil {
		return fmt.Errorf("extension %q manifest: %w", m.Name, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if org == "" {
		if _, exists := r.byGlob[m.Name]; exists {
			for i, prev := range r.global {
				if prev.Manifest().Name == m.Name {
					r.global[i] = b
					break
				}
			}
		} else {
			r.global = append(r.global, b)
		}
		r.byGlob[m.Name] = b
		return nil
	}
	if _, shadowed := r.byGlob[m.Name]; shadowed {
		return fmt.Errorf("extension name %q is already provided by a server-wide extension", m.Name)
	}
	r.byOrg[org] = putBinding(r.byOrg[org], b)
	return nil
}

// putBinding returns a copy of list with b in it by name, in place of the one that had its name.
func putBinding(list []Binding, b Binding) []Binding {
	name := b.Manifest().Name
	list = slices.DeleteFunc(slices.Clone(list), func(prev Binding) bool { return prev.Manifest().Name == name })
	list = append(list, b)
	sort.Slice(list, func(i, j int) bool { return list[i].Manifest().Name < list[j].Manifest().Name })
	return list
}

// RegisterServer adds an org's MCP server, which may have the name of another extension.
func (r *MemoryRegistry) RegisterServer(org string, b Binding) error {
	m := b.Manifest()
	if err := m.Validate(); err != nil {
		return fmt.Errorf("MCP server %q: %w", m.Name, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.servers[org] = putBinding(r.servers[org], b)
	return nil
}

// UnregisterServer removes an org's MCP server.
func (r *MemoryRegistry) UnregisterServer(org, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := slices.DeleteFunc(slices.Clone(r.servers[org]), func(b Binding) bool { return b.Manifest().Name == name })
	if len(list) == 0 {
		delete(r.servers, org)
		return
	}
	r.servers[org] = list
}

// Servers returns an org's MCP servers.
func (r *MemoryRegistry) Servers(org string) []Binding {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.servers[org])
}

// Server returns an org's MCP server named name.
func (r *MemoryRegistry) Server(org, name string) (Binding, bool) {
	for _, b := range r.Servers(org) {
		if b.Manifest().Name == name {
			return b, true
		}
	}
	return nil, false
}

// Named returns every binding of the org that has the name, the extension before the MCP server.
func (r *MemoryRegistry) Named(org, name string) []Binding {
	var out []Binding
	for _, b := range r.All(org) {
		if b.Manifest().Name == name {
			out = append(out, b)
		}
	}
	return out
}

func (r *MemoryRegistry) Unregister(org, name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if org == "" {
		if _, ok := r.byGlob[name]; !ok {
			return false
		}
		delete(r.byGlob, name)
		r.global = slices.DeleteFunc(r.global, func(b Binding) bool { return b.Manifest().Name == name })
		return true
	}
	list := r.byOrg[org]
	n := len(list)
	list = slices.DeleteFunc(list, func(b Binding) bool { return b.Manifest().Name == name })
	if len(list) == n {
		return false
	}
	if len(list) == 0 {
		delete(r.byOrg, org)
	} else {
		r.byOrg[org] = list
	}
	return true
}

func (r *MemoryRegistry) Get(org, name string) (Binding, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if org != "" {
		for _, b := range r.byOrg[org] {
			if b.Manifest().Name == name {
				return b, true
			}
		}
	}
	if b, ok := r.byGlob[name]; ok {
		return b, true
	}
	for _, b := range r.servers[org] {
		if b.Manifest().Name == name {
			return b, true
		}
	}
	return nil, false
}

func (r *MemoryRegistry) Global() []Binding {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.global)
}

func (r *MemoryRegistry) All(org string) []Binding {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Binding, 0, len(r.global)+len(r.byOrg[org]))
	out = append(out, r.global...)
	if org != "" {
		out = append(out, r.byOrg[org]...)
		out = append(out, r.servers[org]...)
	}
	return out
}

func (r *MemoryRegistry) Owns(org, target string) (Binding, bool) {
	for _, b := range r.All(org) {
		if b.Owns(target) {
			return b, true
		}
	}
	return nil, false
}

func (r *MemoryRegistry) Capabilities(org string) []CapabilitySpec {
	var out []CapabilitySpec
	seen := map[string]bool{}
	for _, b := range r.All(org) {
		for _, c := range b.Manifest().Capabilities {
			if !seen[c.Name] {
				seen[c.Name] = true
				out = append(out, c)
			}
		}
	}
	return out
}

func (r *MemoryRegistry) CapabilityNames(org string) []string {
	specs := r.Capabilities(org)
	out := make([]string, len(specs))
	for i, c := range specs {
		out[i] = c.Name
	}
	return out
}

func (r *MemoryRegistry) Tools(org string, audience ToolAudience) []BoundTool {
	var out []BoundTool
	for _, b := range r.All(org) {
		m := b.Manifest()
		for _, t := range m.Tools {
			if audience == "" || t.HasAudience(audience) {
				out = append(out, BoundTool{Extension: m.Name, Binding: b, Tool: t})
			}
		}
	}
	return out
}

func (r *MemoryRegistry) FindTool(org, toolName string, audience ToolAudience) (BoundTool, bool) {
	for _, bt := range r.Tools(org, audience) {
		if bt.Tool.Name == toolName {
			return bt, true
		}
	}
	return BoundTool{}, false
}

func (r *MemoryRegistry) PublicWebhooks() []BoundWebhook {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []BoundWebhook
	for _, b := range r.global {
		m := b.Manifest()
		for _, wh := range m.Webhooks {
			if wh.Public {
				out = append(out, BoundWebhook{Extension: m.Name, Binding: b, Webhook: wh})
			}
		}
	}
	orgs := make([]string, 0, len(r.byOrg))
	for org := range r.byOrg {
		orgs = append(orgs, org)
	}
	sort.Strings(orgs)
	for _, org := range orgs {
		for _, b := range r.byOrg[org] {
			m := b.Manifest()
			for _, wh := range m.Webhooks {
				if wh.Public {
					out = append(out, BoundWebhook{Org: org, Extension: m.Name, Binding: b, Webhook: wh})
				}
			}
		}
	}
	return out
}

func (r *MemoryRegistry) ModTypes(org string) map[string]string {
	out := map[string]string{}
	for _, b := range r.All(org) {
		m := b.Manifest()
		if strings.TrimSpace(m.ModTypes) != "" {
			out[m.Name] = strings.TrimPrefix(out[m.Name]+"\n"+m.ModTypes, "\n")
		}
	}
	return out
}

// LocalBinding adapts a bundled in-process Extension to the Binding interface so in-process
// and remote extensions execute through the same registry and call path.
type LocalBinding struct {
	ext      Extension
	manifest Manifest
}

var _ Binding = (*LocalBinding)(nil)

// NewLocalBinding wraps an in-process Extension in a LocalBinding, deriving its Manifest via ManifestOf
// unless override is non-nil.
func NewLocalBinding(ext Extension, override *Manifest) *LocalBinding {
	m := ManifestOf(ext)
	if override != nil {
		m = *override
		if m.Name == "" {
			m.Name = ext.Name()
		}
		if m.APIVersion == "" {
			m.APIVersion = ManifestAPIVersion
		}
		if m.Version == "" {
			m.Version = "1.0.0"
		}
		for _, f := range FeaturesOf(ext) {
			if !slices.Contains(m.Features, f) {
				m.Features = append(m.Features, f)
			}
		}
	}
	return &LocalBinding{ext: ext, manifest: m}
}

func (b *LocalBinding) Manifest() Manifest   { return b.manifest }
func (b *LocalBinding) Remote() bool         { return false }
func (b *LocalBinding) URL() string          { return "" }
func (b *LocalBinding) InProcess() Extension { return b.ext }

func (b *LocalBinding) Owns(target string) bool {
	if b.ext != nil && b.ext.Owns(target) {
		return true
	}
	return b.manifest.MatchesTarget(target)
}

func (b *LocalBinding) Send(ctx context.Context, c Caller, target, text, from, replyTo string) (SendResult, *Error) {
	return b.ext.Send(ctx, c, target, text, from, replyTo)
}

func (b *LocalBinding) CallMethod(w http.ResponseWriter, r *http.Request, c Caller, method string) bool {
	if mh, ok := b.ext.(MethodHandler); ok && mh.HandleMethod(w, r, c, method) {
		return true
	}
	return false
}

func (b *LocalBinding) CallTool(ctx context.Context, c Caller, tool string, args json.RawMessage) (string, error) {
	if th, ok := b.ext.(ToolHandler); ok {
		return th.CallTool(ctx, c, tool, args)
	}
	// Fall back to invoking the tool's mapped method via CallMethod.
	method := tool
	for _, ts := range b.manifest.Tools {
		if ts.Name == tool {
			method = ts.EffectiveMethod()
			break
		}
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+c.Org+"/ext/"+b.manifest.Name+"/"+method, bytes.NewReader(args))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if !b.CallMethod(rec, req, c, method) {
		return "", fmt.Errorf("extension %q has no tool or method %q", b.manifest.Name, tool)
	}
	return decodeMethodResponse(rec.Code, rec.Body.Bytes())
}

func (b *LocalBinding) RunCommand(ctx context.Context, req CommandRequest) (CommandResponse, error) {
	if ch, ok := b.ext.(CommandHandler); ok {
		return ch.HandleCommand(ctx, req)
	}
	return CommandResponse{}, Errorf("unsupported", "extension %q does not support declarative commands", b.manifest.Name)
}

func (b *LocalBinding) Summary(ctx context.Context, org string) (Summary, bool) {
	s, ok := b.ext.(Summarizer)
	if !ok {
		return Summary{}, false
	}
	sum := s.Summary(ctx, org)
	sum.Name = b.manifest.Name
	if sum.Title == "" {
		sum.Title = b.manifest.DisplayTitle()
	}
	return sum, true
}

func (b *LocalBinding) Disconnect(ctx context.Context, org string) (bool, error) {
	d, ok := b.ext.(Disconnecter)
	if !ok {
		return false, nil
	}
	return d.Disconnect(ctx, org)
}

func (b *LocalBinding) ConnectURL(_ context.Context, org, state string) (string, bool) {
	c, ok := b.ext.(Connecter)
	if !ok {
		return "", false
	}
	return c.ConnectURL(org, state)
}

func (b *LocalBinding) FinishConnect(r *http.Request, org, by, code, _ string) error {
	c, ok := b.ext.(Connecter)
	if !ok {
		return Errorf("unsupported", "extension %q does not support console connect", b.manifest.Name)
	}
	return c.FinishConnect(r, org, by, code)
}

func (b *LocalBinding) SetupForm(ctx context.Context, org, by string, values map[string]string) error {
	f, ok := b.ext.(Former)
	if !ok {
		return Errorf("unsupported", "extension %q does not support form setup", b.manifest.Name)
	}
	return f.SetupForm(ctx, org, by, values)
}

func (b *LocalBinding) SetIcon(ctx context.Context, org, app string, image []byte) error {
	ic, ok := b.ext.(Iconer)
	if !ok {
		return Errorf("unsupported", "extension %q does not support app icons", b.manifest.Name)
	}
	return ic.SetIcon(ctx, org, app, image)
}

func (b *LocalBinding) SetAgentIcon(ctx context.Context, org, agent, app string, image []byte) error {
	ic, ok := b.ext.(AgentIconer)
	if !ok {
		return Errorf("unsupported", "extension %q does not support agent app icons", b.manifest.Name)
	}
	return ic.SetAgentIcon(ctx, org, agent, app, image)
}

func (b *LocalBinding) ForwardWebhook(_ http.ResponseWriter, _ *http.Request, _, _ string) bool {
	// In-process extensions register their own webhook routes via Register / Publisher.Public.
	return false
}

// decodeMethodResponse turns an HTTP status + JSON body from a method handler into formatted text or an error.
func decodeMethodResponse(status int, body []byte) (string, error) {
	if status >= 300 {
		var fail struct {
			Error *Error `json:"error"`
		}
		if json.Unmarshal(body, &fail) == nil && fail.Error != nil && fail.Error.Message != "" {
			return "", fail.Error
		}
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = http.StatusText(status)
		}
		return "", errors.New(msg)
	}
	// If it's a JSON string, return unquoted text; otherwise pretty-print JSON.
	var s string
	if json.Unmarshal(body, &s) == nil {
		return s, nil
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, bytes.TrimSpace(body), "", "  ") == nil {
		return pretty.String(), nil
	}
	return strings.TrimSpace(string(body)), nil
}
