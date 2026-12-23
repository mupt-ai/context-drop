package orgserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
)

const orgExtensionsSchema = `
CREATE TABLE IF NOT EXISTS org_extensions (
	org TEXT NOT NULL,
	name TEXT NOT NULL,
	url TEXT NOT NULL,
	manifest TEXT NOT NULL,
	secret_sealed TEXT NOT NULL DEFAULT '',
	host_token_hash TEXT NOT NULL DEFAULT '',
	needs TEXT NOT NULL DEFAULT '[]',
	added_by TEXT NOT NULL DEFAULT '',
	added_at TEXT NOT NULL,
	PRIMARY KEY (org, name)
);
CREATE INDEX IF NOT EXISTS org_extensions_host_token ON org_extensions(host_token_hash)`

// StoredOrgExtension is a persisted remote extension added to an org via `cdrop extension add`.
type StoredOrgExtension struct {
	Org           string
	Name          string
	URL           string
	Manifest      extensionapi.Manifest
	SecretSealed  string
	HostTokenHash string
	Needs         []extensionapi.Need
	AddedBy       string
	AddedAt       time.Time
}

// PutOrgExtension stores or replaces a remote extension for an org.
func (s *Store) PutOrgExtension(rec StoredOrgExtension) error {
	mJSON, err := json.Marshal(rec.Manifest)
	if err != nil {
		return err
	}
	needsJSON, err := json.Marshal(rec.Needs)
	if err != nil {
		return err
	}
	at := rec.AddedAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	_, err = s.db.Exec(`INSERT INTO org_extensions (org, name, url, manifest, secret_sealed, host_token_hash, needs, added_by, added_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (org, name) DO UPDATE SET url = excluded.url, manifest = excluded.manifest,
			secret_sealed = excluded.secret_sealed, host_token_hash = excluded.host_token_hash,
			needs = excluded.needs, added_by = excluded.added_by, added_at = excluded.added_at`,
		rec.Org, rec.Name, rec.URL, string(mJSON), rec.SecretSealed, rec.HostTokenHash, string(needsJSON), rec.AddedBy, at.Format(time.RFC3339Nano))
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

// DeleteOrgExtension removes one remote extension from an org.
func (s *Store) DeleteOrgExtension(org, name string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM org_extensions WHERE org = ? AND name = ?`, org, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.changed.Store(true)
	}
	return n > 0, nil
}

// DeleteOrgExtensions removes all remote extensions belonging to an org.
func (s *Store) DeleteOrgExtensions(org string) error {
	_, err := s.db.Exec(`DELETE FROM org_extensions WHERE org = ?`, org)
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

// AllOrgExtensions returns every persisted remote extension across all orgs.
func (s *Store) AllOrgExtensions() ([]StoredOrgExtension, error) {
	rows, err := s.db.Query(`SELECT org, name, url, manifest, secret_sealed, host_token_hash, needs, added_by, added_at FROM org_extensions ORDER BY org, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrgExtensions(rows)
}

// OrgExtensions returns the persisted remote extensions for one org.
func (s *Store) OrgExtensions(org string) ([]StoredOrgExtension, error) {
	rows, err := s.db.Query(`SELECT org, name, url, manifest, secret_sealed, host_token_hash, needs, added_by, added_at FROM org_extensions WHERE org = ? ORDER BY name`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOrgExtensions(rows)
}

// AuthenticateExtensionToken resolves a static org extension Host API token (`cdet_...`) to its grant.
func (s *Store) AuthenticateExtensionToken(token string) (extensionapi.HostGrant, bool, error) {
	if !strings.HasPrefix(token, "cdet_") {
		return extensionapi.HostGrant{}, false, nil
	}
	var org, name, needsJSON string
	err := s.db.QueryRow(`SELECT org, name, needs FROM org_extensions WHERE host_token_hash = ?`, hash(token)).Scan(&org, &name, &needsJSON)
	if db.NoRows(err) {
		return extensionapi.HostGrant{}, false, nil
	}
	if err != nil {
		return extensionapi.HostGrant{}, false, err
	}
	var needs []extensionapi.Need
	_ = json.Unmarshal([]byte(needsJSON), &needs)
	return extensionapi.HostGrant{Org: org, Extension: name, Needs: needs}, true, nil
}

type rowScanner interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

func scanOrgExtensions(rows rowScanner) ([]StoredOrgExtension, error) {
	var out []StoredOrgExtension
	for rows.Next() {
		var rec StoredOrgExtension
		var mJSON, needsJSON, at string
		if err := rows.Scan(&rec.Org, &rec.Name, &rec.URL, &mJSON, &rec.SecretSealed, &rec.HostTokenHash, &needsJSON, &rec.AddedBy, &at); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(mJSON), &rec.Manifest); err != nil {
			continue
		}
		_ = json.Unmarshal([]byte(needsJSON), &rec.Needs)
		rec.AddedAt, _ = time.Parse(time.RFC3339Nano, at)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ExtensionInfo is one row returned by `POST /v1/{org}/extensions` (`cdrop extension list`).
type ExtensionInfo struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Remote      bool   `json:"remote"`
	// Kind is "mcp" for an MCP server, which may share its name with another extension.
	Kind      string                     `json:"kind,omitempty"`
	URL       string                     `json:"url,omitempty"`
	Connected bool                       `json:"connected"`
	Detail    string                     `json:"detail,omitempty"`
	Features  []extensionapi.Feature     `json:"features,omitempty"`
	Needs     []extensionapi.Need        `json:"needs,omitempty"`
	Targets   []extensionapi.TargetSpec  `json:"targets,omitempty"`
	Commands  []extensionapi.CommandSpec `json:"commands,omitempty"`
	Tools     []extensionapi.ToolSpec    `json:"tools,omitempty"`
}

// ExtensionCatalog is returned by `POST /v1/{org}/extensions/catalog` for MCP servers and agents.
type ExtensionCatalog struct {
	// Tools are the active tools for the requested audience whose owning extension is connected.
	Tools []extensionapi.RegisteredTool `json:"tools"`
	// SendTargets describes every connected send-capable extension for building the MCP `send` tool.
	SendTargets []extensionapi.SendTargetInfo `json:"send_targets"`
	// AllToolNames lists every tool name declared by registered extensions for the audience,
	// connected or not, so harnesses like Muse Code can allow-list them from the tool list.
	AllToolNames []string `json:"all_tool_names"`
}

// registry returns the server's extension Registry, lazily initializing an empty MemoryRegistry if needed.
func (s *Server) registry() *extensionapi.MemoryRegistry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Registry == nil {
		s.Registry = extensionapi.NewRegistry()
	}
	return s.Registry
}

// extSigningSecret returns the HMAC secret used for stateless `cde_` Host API tokens.
func (s *Server) extSigningSecret() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ExtSecret != "" {
		return s.ExtSecret
	}
	if s.ModsSecret != "" {
		sum := sha256.Sum256([]byte("context-drop-ext-host:" + s.ModsSecret))
		s.ExtSecret = hex.EncodeToString(sum[:])
		return s.ExtSecret
	}
	buf := make([]byte, 32)
	_, _ = rand.Read(buf)
	s.ExtSecret = hex.EncodeToString(buf)
	return s.ExtSecret
}

func (s *Server) hostBaseURL() string {
	if s.Loopback != "" {
		return strings.TrimRight(s.Loopback, "/")
	}
	if s.PublicURL != "" {
		return strings.TrimRight(s.PublicURL, "/")
	}
	return ""
}

func (s *Server) newRemoteBinding(url, extSecret string, m extensionapi.Manifest, approvedNeeds []extensionapi.Need) *extensionapi.RemoteBinding {
	return extensionapi.NewRemoteBinding(extensionapi.RemoteConfig{
		URL:           url,
		Manifest:      m,
		Secret:        extSecret,
		ApprovedNeeds: slices.Clone(approvedNeeds),
		HostURL:       s.hostBaseURL,
		MintHostToken: func(org string) (string, error) {
			return extensionapi.SignHostGrant(s.extSigningSecret(), extensionapi.HostGrant{
				Org:       org,
				Extension: m.Name,
				Needs:     slices.Clone(approvedNeeds),
				Exp:       time.Now().Add(15 * time.Minute).Unix(),
			})
		},
		Client: s.ExtHTTP,
	})
}

// RegisterRemoteExtension registers a server-wide remote extension service in the extension
// registry. Call before Register so its webhooks are available on the server mux and PublicHandler.
func (s *Server) RegisterRemoteExtension(url, extSecret string, m extensionapi.Manifest, approvedNeeds []extensionapi.Need) error {
	if strings.TrimSpace(extSecret) == "" {
		return errors.New("remote extension requires a signing secret")
	}
	if extensionapi.CoreName(m.Name) {
		return fmt.Errorf("extension name %q is reserved", m.Name)
	}
	rb := s.newRemoteBinding(url, extSecret, m, approvedNeeds)
	return s.registry().Register("", rb)
}

// registerExtensions mounts the extension registry routes, registers bundled in-process extensions
// through the same manifest path as remote ones, and loads persisted org remote extensions.
func (s *Server) registerExtensions(mux *http.ServeMux) {
	reg := s.registry()
	for _, e := range s.Extensions {
		if err := e.Register(mux, host{s: s, ext: e.Name()}); err != nil {
			s.log.Error("extension is off", "extension", e.Name(), "err", err)
			continue
		}
		b := extensionapi.NewLocalBinding(e, nil)
		if err := reg.Register("", b); err != nil {
			s.log.Error("extension manifest invalid", "extension", e.Name(), "err", err)
		}
	}
	// Load persisted org-scoped remote extensions into the registry.
	if stored, err := s.store.AllOrgExtensions(); err != nil {
		s.log.Warn("load org extensions", "err", err)
	} else {
		for _, rec := range stored {
			sec := ""
			if rec.SecretSealed != "" {
				if plain, err := s.store.Unseal(rec.SecretSealed); err == nil {
					sec = plain
				} else {
					s.log.Warn("could not unseal remote extension secret", "org", rec.Org, "extension", rec.Name, "err", err)
				}
			}
			rb := s.newRemoteBinding(rec.URL, sec, rec.Manifest, rec.Needs)
			if err := reg.Register(rec.Org, rb); err != nil {
				s.log.Warn("skip persisted remote extension", "org", rec.Org, "extension", rec.Name, "err", err)
			}
		}
	}

	mux.HandleFunc("POST /v1/{org}/extensions", s.authed(s.handleExtensionsList))
	mux.HandleFunc("POST /v1/{org}/extensions/add", s.authed(s.handleExtensionsAdd))
	mux.HandleFunc("POST /v1/{org}/extensions/remove", s.authed(s.handleExtensionsRemove))
	mux.HandleFunc("POST /v1/{org}/extensions/refresh", s.authed(s.handleMCPRefresh))
	mux.HandleFunc("POST /v1/{org}/extensions/edit", s.authed(s.handleMCPEdit))
	mux.HandleFunc("GET "+mcpClientPath, s.handleMCPClient)
	mux.HandleFunc("POST /v1/{org}/extensions/catalog", s.authed(s.handleExtensionsCatalog))
	mux.HandleFunc("POST /v1/{org}/extensions/tools/{tool}/call", s.authed(s.handleExtensionToolCall))
	mux.HandleFunc("POST /v1/{org}/extensions/{name}/command", s.authed(s.handleExtCommand))
	mux.HandleFunc("GET /ext/oauth/{name}", s.handleExtOAuthCallback)
	// Remote extension webhook forwarding (private & public routes).
	mux.HandleFunc("/ext/webhooks/global/{name}/{path...}", s.handleRemoteWebhook(false, true))
	mux.HandleFunc("/ext/webhooks/org/{org}/{name}/{path...}", s.handleRemoteWebhook(false, false))

	// Extension -> Core Host API over HTTP.
	s.registerExtHostAPI(mux)

	// Wire per-org extension TypeScript types into the mods runtime import map if supported.
	s.wireModTypes()
}

func (s *Server) wireModTypes() {
	if s.Mods == nil {
		return
	}
	if setter, ok := s.Mods.(interface {
		SetExtensionTypesProvider(func(org string) map[string]string)
	}); ok {
		setter.SetExtensionTypesProvider(s.modTypesForOrg)
	}
}

func (s *Server) modTypesForOrg(org string) map[string]string {
	if org != "" {
		s.syncOrgExtensions(org)
	}
	return s.registry().ModTypes(org)
}

func (s *Server) describeModForOrg(ctx context.Context, org, source string) (mods.Meta, error) {
	caps := s.modCapabilitiesFor(org)
	if typed, ok := s.Mods.(interface {
		DescribeWithTypes(ctx context.Context, source string, capabilities []string, extTypes map[string]string) (mods.Meta, error)
	}); ok {
		return typed.DescribeWithTypes(ctx, source, caps, s.modTypesForOrg(org))
	}
	return s.Mods.Describe(ctx, source, caps)
}

// checkModRequires validates a mod's `requires: {ext: range}` against the org's installed extensions:
// each required extension must be installed, match the semver range, and be connected for org.
func (s *Server) checkModRequires(ctx context.Context, org string, req map[string]string) error {
	if len(req) == 0 {
		return nil
	}
	s.syncOrgExtensions(org)
	names := make([]string, 0, len(req))
	for name := range req {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		verRange := strings.TrimSpace(req[name])
		b, ok := s.registry().Get(org, name)
		if !ok {
			return &mods.Error{Code: "bad_request", Message: fmt.Sprintf("mod requires extension %q (%s), which is not installed", name, verRange)}
		}
		m := b.Manifest()
		match, err := extensionapi.MatchSemverRange(m.Version, verRange)
		if err != nil {
			return &mods.Error{Code: "bad_request", Message: fmt.Sprintf("mod requires extension %q with invalid version range %q: %v", name, verRange, err)}
		}
		if !match {
			return &mods.Error{Code: "bad_request", Message: fmt.Sprintf("mod requires extension %q %s, but %s is installed", name, verRange, m.Version)}
		}
		if sum, hasSummary := b.Summary(ctx, org); hasSummary && !sum.Connected {
			return &mods.Error{Code: "bad_request", Message: fmt.Sprintf("mod requires extension %q, which is not connected for org %s", name, org)}
		}
	}
	return nil
}

// syncOrgExtensions refreshes one org's remote extensions from the database into the in-memory registry
// (keeps multi-replica servers consistent when another server adds/removes an extension).
func (s *Server) syncOrgExtensions(org string) {
	if org == "" || s.store == nil {
		return
	}
	defer s.syncMCP(org) // after the extensions, whose tools' names it keeps clear of
	stored, err := s.store.OrgExtensions(org)
	if err != nil {
		return
	}
	reg := s.registry()
	keep := map[string]bool{}
	for _, rec := range stored {
		keep[rec.Name] = true
		if existing, ok := reg.Get(org, rec.Name); ok && existing.Remote() && existing.URL() == rec.URL && existing.Manifest().Version == rec.Manifest.Version {
			continue
		}
		sec := ""
		if rec.SecretSealed != "" {
			if plain, err := s.store.Unseal(rec.SecretSealed); err == nil {
				sec = plain
			}
		}
		_ = reg.Register(org, s.newRemoteBinding(rec.URL, sec, rec.Manifest, rec.Needs))
	}
	for _, b := range reg.All(org) {
		if _, server := b.(*mcpBinding); server {
			continue
		}
		if b.Remote() && !keep[b.Manifest().Name] {
			// Only unregister if it's org-scoped (not server-wide).
			if _, isGlobal := reg.Get("", b.Manifest().Name); !isGlobal {
				reg.Unregister(org, b.Manifest().Name)
			}
		}
	}
}

// handleExtensionsList handles POST /v1/{org}/extensions.
func (s *Server) handleExtensionsList(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	s.syncOrgExtensions(c.org)
	list := s.registry().All(c.org)
	out := make([]ExtensionInfo, 0, len(list))
	for _, b := range list {
		m := b.Manifest()
		sum, _ := b.Summary(r.Context(), c.org)
		kind := ""
		if _, server := b.(*mcpBinding); server {
			kind = "mcp"
		}
		// Two that share a name are one command, so each says the commands of both.
		commands := []extensionapi.CommandSpec{}
		for _, same := range s.registry().Named(c.org, m.Name) {
			for _, cmd := range same.Manifest().Commands {
				if !slices.ContainsFunc(commands, func(have extensionapi.CommandSpec) bool { return have.Name == cmd.Name }) {
					commands = append(commands, cmd)
				}
			}
		}
		out = append(out, ExtensionInfo{
			Name:        m.Name,
			Kind:        kind,
			Version:     m.Version,
			Title:       m.DisplayTitle(),
			Description: m.Description,
			Remote:      b.Remote(),
			URL:         b.URL(),
			Connected:   sum.Connected,
			Detail:      sum.Detail,
			Features:    m.Features,
			Needs:       m.Needs,
			Targets:     m.Targets,
			Commands:    commands,
			Tools:       m.Tools,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleExtensionsAdd handles POST /v1/{org}/extensions/add.
// Fetches the remote manifest, validates it, requires owner approval of the manifest and its `needs`,
// then persists and registers the extension for the org.
func (s *Server) handleExtensionsAdd(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in struct {
		mcpAdd
		Secret string `json:"secret"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.onlyMCP() && in.Secret == "" {
		s.addMCP(w, r, c, in.mcpAdd, nil)
		return
	}
	given := in.mcpAdd
	in.URL = strings.TrimRight(strings.TrimSpace(in.URL), "/")
	if in.URL == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "extension url is required")
		return
	}
	m, err := extensionapi.FetchManifest(r.Context(), s.ExtHTTP, in.URL, in.Secret)
	if err != nil && in.Secret == "" {
		s.addMCP(w, r, c, given, err)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if _, shadowed := s.registry().Get("", m.Name); shadowed {
		writeError(w, http.StatusConflict, "exists", fmt.Sprintf("extension %q is already provided by this server", m.Name))
		return
	}
	if slices.Contains(mods.Reserved, m.Name) || extensionapi.CoreName(m.Name) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("extension name %q is reserved", m.Name))
		return
	}

	for _, b := range s.registry().Servers(c.org) {
		if b.Manifest().Name == m.Name {
			writeError(w, http.StatusConflict, "exists", fmt.Sprintf("%s has an MCP server named %q; remove it first", c.org, m.Name))
			return
		}
		for _, name := range b.(*mcpBinding).names() {
			if slices.ContainsFunc(m.Tools, func(t extensionapi.ToolSpec) bool { return t.Name == name }) {
				writeError(w, http.StatusConflict, "exists", fmt.Sprintf("the MCP server %q has a tool named %s already", b.Manifest().Name, name))
				return
			}
		}
	}

	// Build a human-readable approval subject showing name, version, URL, and requested `needs`,
	// and bind the approval to a hash of URL + canonical manifest so any tampering requires re-approval.
	subject := formatExtensionApprovalSubject(m, in.URL)
	canonicalManifest, _ := json.Marshal(m)
	binding := hash(in.URL + "\n" + string(canonicalManifest))
	if !s.approved(w, r, c.org, c.machine, change{action: actExtensionAdd, subject: subject, binding: binding}) {
		return
	}

	extSecret := in.Secret
	generatedSecret := false
	if extSecret == "" {
		extSecret = "cdes_" + secret()
		generatedSecret = true
	}
	sealedSecret := ""
	if extSecret != "" {
		if sealed, err := s.store.Seal(extSecret); err == nil {
			sealedSecret = sealed
		} else {
			// On a server with no token key configured, store unsigned secret only if explicit? No: fail clearly.
			writeError(w, http.StatusInternalServerError, "failed", "cannot store extension secret: "+err.Error())
			return
		}
	}
	hostToken := "cdet_" + secret()
	rec := StoredOrgExtension{
		Org:           c.org,
		Name:          m.Name,
		URL:           in.URL,
		Manifest:      m,
		SecretSealed:  sealedSecret,
		HostTokenHash: hash(hostToken),
		Needs:         slices.Clone(m.Needs),
		AddedBy:       c.machine,
		AddedAt:       time.Now().UTC(),
	}
	if err := s.store.PutOrgExtension(rec); err != nil {
		storeError(w, err)
		return
	}
	rb := s.newRemoteBinding(in.URL, extSecret, m, m.Needs)
	if err := s.registry().Register(c.org, rb); err != nil {
		writeError(w, http.StatusConflict, "exists", err.Error())
		return
	}
	s.record(r, c.org, Event{Event: evChanged, Actor: c.machine, Target: "extension " + m.Name, Detail: "added " + in.URL})
	resp := map[string]any{
		"name":       m.Name,
		"version":    m.Version,
		"title":      m.DisplayTitle(),
		"url":        in.URL,
		"needs":      m.Needs,
		"host_token": hostToken,
	}
	if generatedSecret {
		resp["signing_secret"] = extSecret
	}
	writeJSON(w, http.StatusOK, resp)
}

func formatExtensionApprovalSubject(m extensionapi.Manifest, url string) string {
	s := fmt.Sprintf("%s v%s (%s)", m.Name, m.Version, url)
	if len(m.Needs) > 0 {
		parts := make([]string, len(m.Needs))
		for i, n := range m.Needs {
			parts[i] = string(n)
		}
		s += " [needs: " + strings.Join(parts, ", ") + "]"
	} else {
		s += " [needs: none]"
	}
	return s
}

// handleExtensionsRemove handles POST /v1/{org}/extensions/remove.
func (s *Server) handleExtensionsRemove(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "extension name is required")
		return
	}
	s.syncOrgExtensions(c.org)
	b, ok := s.registry().Server(c.org, name)
	if !ok {
		b, ok = s.registry().Get(c.org, name)
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("org %s has no extension named %q", c.org, name))
		return
	}
	if !b.Remote() {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%q is a bundled server extension and cannot be removed", name))
		return
	}
	if !s.approved(w, r, c.org, c.machine, change{action: actExtensionRemove, subject: name}) {
		return
	}
	if m, server := b.(*mcpBinding); server {
		if _, err := m.Disconnect(r.Context(), c.org); err != nil {
			storeError(w, err)
			return
		}
		s.record(r, c.org, Event{Event: evDisconnected, Actor: c.machine, Target: m.row.Title})
		writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
		return
	}
	if _, err := b.Disconnect(r.Context(), c.org); err != nil {
		s.log.Warn("disconnect remote extension on remove", "org", c.org, "extension", name, "err", err)
	}
	if _, err := s.store.DeleteOrgExtension(c.org, name); err != nil {
		storeError(w, err)
		return
	}
	s.registry().Unregister(c.org, name)
	s.record(r, c.org, Event{Event: evChanged, Actor: c.machine, Target: "extension " + name, Detail: "removed"})
	writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
}

// handleExtensionsCatalog handles POST /v1/{org}/extensions/catalog.
// Returns the currently connected extensions' tools (for the requested audience), send target
// descriptions, and all declared tool names (connected or not) for Muse Code allow-listing.
func (s *Server) handleExtensionsCatalog(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		Audience extensionapi.ToolAudience `json:"audience"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Audience == "" {
		in.Audience = extensionapi.AudienceAgents
	}
	s.syncOrgExtensions(c.org)
	cat := s.extensionCatalog(r.Context(), c.org, in.Audience)
	writeJSON(w, http.StatusOK, cat)
}

func (s *Server) extensionCatalog(ctx context.Context, org string, audience extensionapi.ToolAudience) ExtensionCatalog {
	cat := ExtensionCatalog{
		Tools:        []extensionapi.RegisteredTool{},
		SendTargets:  []extensionapi.SendTargetInfo{},
		AllToolNames: []string{},
	}
	for _, b := range s.registry().All(org) {
		m := b.Manifest()
		sum, hasSummary := b.Summary(ctx, org)
		// Extensions without a Summary (no connect lifecycle) count as connected if they declare tools.
		connected := !hasSummary || sum.Connected
		for _, t := range m.Tools {
			if audience != "" && !t.HasAudience(audience) {
				continue
			}
			cat.AllToolNames = append(cat.AllToolNames, t.Name)
			if connected {
				cat.Tools = append(cat.Tools, extensionapi.RegisteredTool{
					Extension: m.Name,
					Connected: true,
					Tool:      t,
				})
			}
		}
		if connected && (len(m.Targets) > 0 || m.HasFeature(extensionapi.FeatureSend)) && (len(m.Targets) > 0 || m.SendWording != nil) {
			cat.SendTargets = append(cat.SendTargets, extensionapi.SendTargetInfo{
				Name:        m.Name,
				Title:       m.DisplayTitle(),
				Targets:     m.Targets,
				SendWording: m.SendWording,
			})
		}
	}
	return cat
}

// handleExtensionToolCall handles POST /v1/{org}/extensions/tools/{tool}/call.
func (s *Server) handleExtensionToolCall(w http.ResponseWriter, r *http.Request, c caller) {
	toolName := r.PathValue("tool")
	var in struct {
		Args  json.RawMessage `json:"args"`
		Agent string          `json:"agent"`
	}
	if !decode(w, r, &in) {
		return
	}
	s.syncOrgExtensions(c.org)
	if bt, ok := s.registry().FindTool(c.org, toolName, ""); ok && !mayCall(w, bt.Binding, c) {
		return
	}
	extCaller := c.ext()
	if in.Agent != "" && c.mod == nil {
		if _, _, ok := pool.SplitID(c.machine + "/" + in.Agent); ok {
			extCaller.ReplyTo = c.machine + "/" + in.Agent
		}
	}
	text, err := s.callExtensionTool(r.Context(), c.org, extCaller, toolName, in.Args)
	if err != nil {
		var perr *pool.Error
		if errors.As(err, &perr) {
			writeError(w, extensionapi.StatusFor(perr), perr.Code, perr.Message)
			return
		}
		writeError(w, http.StatusUnprocessableEntity, "tool", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

func (s *Server) callExtensionTool(ctx context.Context, org string, c extensionapi.Caller, toolName string, args json.RawMessage) (string, error) {
	s.syncOrgExtensions(org)
	bt, ok := s.registry().FindTool(org, toolName, "")
	if !ok {
		return "", pool.Errorf("not_found", "no extension tool named %q", toolName)
	}
	if bt.Tool.Capability != "" && !c.May(bt.Tool.Capability) {
		return "", pool.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, bt.Tool.Capability)
	}
	c.FollowUpRef = ""
	if bt.Tool.FollowUpRead != "" {
		if c.Org != org {
			return "", pool.Errorf("forbidden", "wrong follow-up org")
		}
		ref, err := (host{s: s, ext: bt.Extension}).bindFollowUp(c, bt, args)
		if err != nil {
			return "", err
		}
		c.FollowUpRef = ref
	}
	text, err := bt.Binding.CallTool(ctx, c, toolName, args)
	// Only an extension built into the server is taken at its word that a tool sends people a message.
	if err == nil && bt.Tool.Sends && s.via(bt.Extension) != viaExtension {
		from := partyUnknown
		switch {
		case c.Mod != "":
			from = partyMod
		case c.ReplyTo != "":
			from = partyAgent
		}
		s.trackSent(ctx, sentMessage{org: org, from: from, to: partyHuman, via: bt.Extension, reached: 1})
	}
	return text, err
}

// handleExtCommand handles POST /v1/{org}/ext/{name}/command for declarative CLI commands.
func (s *Server) handleExtCommand(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	name := r.PathValue("name")
	s.syncOrgExtensions(c.org)
	named := s.registry().Named(c.org, name)
	if len(named) == 0 {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no extension named %q", name))
		return
	}
	var in struct {
		Command      []string          `json:"command"`
		Args         []string          `json:"args"`
		Flags        map[string]any    `json:"flags"`
		FormValues   map[string]string `json:"form_values"`
		Continuation string            `json:"continuation"`
		Poll         bool              `json:"poll"`
	}
	if !decode(w, r, &in) {
		return
	}
	b := named[0]
	for _, same := range named {
		if len(in.Command) > 0 && slices.ContainsFunc(same.Manifest().Commands, func(cmd extensionapi.CommandSpec) bool { return cmd.Name == in.Command[0] }) {
			b = same
			break
		}
	}
	if !mayCall(w, b, c) {
		return
	}
	ctx := extensionapi.WithApprovalHeader(r.Context(), r.Header.Get(pool.ApprovalHeader))
	resp, err := b.RunCommand(ctx, extensionapi.CommandRequest{
		Org:          c.org,
		Caller:       c.ext(),
		Command:      in.Command,
		Args:         in.Args,
		Flags:        in.Flags,
		FormValues:   in.FormValues,
		Continuation: in.Continuation,
		Poll:         in.Poll,
	})
	if err != nil {
		var perr *pool.Error
		if errors.As(err, &perr) {
			status := extensionapi.StatusFor(perr)
			switch perr.Code {
			case "approval_required":
				status = http.StatusForbidden
			case "rate_limited":
				status = http.StatusTooManyRequests
			case "expired":
				status = http.StatusGone
			}
			writeJSON(w, status, map[string]*pool.Error{"error": perr})
			return
		}
		writeError(w, http.StatusUnprocessableEntity, "failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleExtOAuthCallback forwards a console-initiated OAuth redirect for a remote extension to HandOff.
func (s *Server) handleExtOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if s.handOff(w, r) {
		return
	}
	writeError(w, http.StatusBadRequest, "bad_request", "missing or invalid OAuth state")
}

// handleRemoteWebhook forwards an incoming webhook to a registered remote extension,
// enforcing manifest webhook declarations (and `public: true` when publicOnly is set for Funnel).
func (s *Server) handleRemoteWebhook(publicOnly, global bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		org := ""
		if !global {
			org = r.PathValue("org")
		}
		name := r.PathValue("name")
		path := "/" + strings.TrimPrefix(r.PathValue("path"), "/")
		if org != "" {
			s.syncOrgExtensions(org)
		}
		b, ok := s.registry().Get(org, name)
		if !ok || !b.Remote() {
			http.NotFound(w, r)
			return
		}
		matched := false
		for _, wh := range b.Manifest().Webhooks {
			if webhookPathMatches(wh.Path, path) && slices.Contains(wh.EffectiveMethods(), r.Method) {
				if publicOnly && !wh.Public {
					continue
				}
				matched = true
				break
			}
		}
		if !matched {
			http.NotFound(w, r)
			return
		}
		if !b.ForwardWebhook(w, r, org, path) {
			http.NotFound(w, r)
		}
	}
}

func webhookPathMatches(pattern, actual string) bool {
	pattern = "/" + strings.Trim(pattern, "/")
	actual = "/" + strings.Trim(actual, "/")
	if pattern == actual {
		return true
	}
	pParts := strings.Split(strings.Trim(pattern, "/"), "/")
	aParts := strings.Split(strings.Trim(actual, "/"), "/")
	if len(pParts) != len(aParts) {
		return false
	}
	for i := range pParts {
		if strings.HasPrefix(pParts[i], "{") && strings.HasSuffix(pParts[i], "}") {
			continue
		}
		if pParts[i] != aParts[i] {
			return false
		}
	}
	return true
}

// modCapabilitiesFor returns all mod capabilities allowed for org: core capabilities plus every
// capability declared by extensions registered for org.
func (s *Server) modCapabilitiesFor(org string) []string {
	s.syncOrgExtensions(org)
	out := slices.Clone(mods.CoreCapabilities)
	for _, c := range s.registry().CapabilityNames(org) {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// capabilityRequiresOwner reports whether any capability requested by a mod requires the org
// to have an owner (e.g. github:write).
func (s *Server) capabilityRequiresOwner(org string, requested []string) (string, bool) {
	specs := s.registry().Capabilities(org)
	for _, capName := range requested {
		for _, spec := range specs {
			if spec.Name == capName && spec.RequiresOwner {
				return capName, true
			}
		}
	}
	return "", false
}
