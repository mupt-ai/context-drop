package server

import (
	"context"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/agents"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/console"
	"contextdrop.dev/context-drop/mods/files"
	"contextdrop.dev/context-drop/mods/groups"
	groupapi "contextdrop.dev/context-drop/mods/groups/api"
	"contextdrop.dev/context-drop/mods/harnesses"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/machines"
	"contextdrop.dev/context-drop/mods/messages"
	"contextdrop.dev/context-drop/mods/organizations"
	"contextdrop.dev/context-drop/mods/people"
	"contextdrop.dev/context-drop/mods/permissions"
	"contextdrop.dev/context-drop/mods/storage"
)

// Each organization gets a dedicated database. Keep its namespace stable
// when the operator moves the public URL.
const namespace = "org"

type activity struct {
	expiry time.Time
	parent string
}

type Server struct {
	stopProvision   context.CancelFunc
	workers         sync.WaitGroup
	origin          string
	members         net.Listener
	directoryDomain string
	relay           *core.Runtime
	host            *modkit.Host
	policy          *permissions.Policy
	sockets         sockets
	activityMu      sync.RWMutex
	active          map[string]map[string]activity // principal -> credential -> activity
	credentials     sync.RWMutex
	bootstrap       sync.Mutex
	initialized     bool
}

func New(c Config) (*Server, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	s := &Server{origin: c.PublicURL}
	if c.DirectoryOnly {
		s.directoryDomain = c.OrganizationDomain
	}
	s.policy = permissions.New(permissions.Config{DirectoryOnly: c.DirectoryOnly, Namespace: namespace, Active: s.isActive, Registered: s.registered, Allow: func(id core.Identity, a core.Access) bool {
		if id.Provider {
			for _, b := range c.Bundles {
				if b.Definition.Name == id.ID {
					if a.Action == "http" {
						return true
					}
					// Only messages can emit this recipient-filtered event. The
					// bundle already passed authorization on the sending call.
					if a.Action == "publish" && a.Name == "messages.available" && len(a.Via) > 1 && a.Via[len(a.Via)-1] == a.Owner && slices.Contains(a.Via, id) {
						return true
					}
					// Application methods must be declared by every bundle in
					// the path. Storage is scoped to its immediate caller.
					if a.Action == "invoke" && slices.Contains(a.Via, id) {
						if a.Owner.ID == "storage" && a.Via[len(a.Via)-1] != id {
							return true
						}
						return slices.Contains(b.Definition.Permissions, a.Name)
					}
				}
			}
		}
		return allow(id, a)
	}})
	s.relay = core.New(core.Config{Authenticate: s.authenticate, Authorize: s.authorize})
	s.host = modkit.NewHost(s.relay, namespace)
	schemas := []storage.Schema{
		{Mod: "machines", Migrations: machines.Migrations(), Statements: machines.Statements()},
		{Mod: "agents", Migrations: agents.Migrations(), Statements: agents.Statements()},
		{Mod: "messages", Migrations: messages.Migrations(), Statements: messages.Statements()},
		{Mod: "groups", Migrations: groups.Migrations(), Statements: groups.Statements()},
		{Mod: "files", Migrations: files.Migrations(), Statements: files.Statements()},
		{Mod: "hires", Migrations: hires.Migrations(), Statements: hireStatements(c.Bundles)},
		{Mod: "auth", Migrations: auth.Migrations(), Statements: auth.Statements()},
		{Mod: "people", Migrations: people.Migrations(), Statements: people.Statements()},
		{Mod: "permissions", Migrations: permissions.Migrations(), Statements: permissions.Statements()},
	}
	for _, b := range c.Bundles {
		if len(b.Statements) > 0 || len(b.Migrations) > 0 {
			schemas = append(schemas, storage.Schema{Mod: b.Definition.Name, Migrations: b.Migrations, Statements: b.Statements})
		}
	}
	if c.Provision != nil {
		schemas = append(schemas, storage.Schema{Mod: "organizations", Migrations: organizations.Migrations(), Statements: organizations.Statements()})
	}
	db := storage.Postgres(c.DatabaseURL, namespace, schemas...)
	agentConfig := s.agentConfig()
	agentConfig.Ask = c.Ask
	var members func(context.Context, string) ([]string, error)
	if c.MembershipRoot != "" {
		members = membershipLookup(c.MembershipRoot)
	}
	identity := auth.Mod(auth.Config{Memberships: members,
		GoogleBroker: c.GoogleBroker,
		PublicURL:    c.PublicURL, OwnerEmail: c.OwnerEmail, AllowSignup: c.AllowSignup, DirectoryOnly: c.DirectoryOnly, Logins: c.Logins,
		OnCredentialRevoke: s.revoke,
		OnMachineRevoke: func(ctx context.Context, machine string) error {
			return agentConfig.RevokeMachine(ctx, s.host, machine)
		},
	})
	mail := messages.New(messages.Config{Resolve: groupapi.Resolve})
	mail.Requires["groups"] = "1.0.0"
	mail.Permissions = append(mail.Permissions, groupapi.ExpandMethod)
	var providers []string
	for _, l := range c.Logins {
		if l != nil {
			providers = append(providers, l.Name)
		}
	}
	var installed []modkit.Definition
	for _, b := range c.Bundles {
		installed = append(installed, b.Definition)
	}
	managed := agents.WithHires(agentConfig, s.hireMachine)
	installed = append(installed, managed)
	defs := []modkit.Definition{db, people.Mod(), identity, s.policy.Mod(), console.ForProviders(providers...)}
	if !c.DirectoryOnly {
		defs = append(defs, s.machines(), managed, harnesses.Mod(), groups.Mod(), files.Mod(), mail, hires.WithFeeds(hires.WithMail(s.hires(c.HirePlans), installed...), s.policy.GrantRevision, credentialID, installed...))
	}
	for _, b := range c.Bundles {
		defs = append(defs, b.settingsDefinition())
	}
	if c.Provision != nil {
		defs = append(defs, organizations.Mod(organizations.Config{DomainSuffix: c.OrganizationDomain, VerifiedEmail: func(ctx modkit.Context) (string, error) {
			return auth.VerifiedAccountEmail(ctx, s.host, ctx.Caller().ID)
		}}))
	}
	if err := s.host.Install(defs...); err != nil {
		s.Close()
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.policy.Reload(ctx, s.host); err != nil {
		s.Close()
		return nil, err
	}
	if c.Provision != nil {
		run, stop := context.WithCancel(context.Background())
		s.stopProvision = stop
		s.workers.Go(func() {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-run.Done():
					return
				case <-ticker.C:
					_, err := organizations.ProcessOne(run, s.host, c.Provision)
					if err != nil && run.Err() == nil {
						log.Print("organization provisioning attempt failed; check the queue and operator service")
					}
				}
			}
		})
	}
	if c.MembershipRoot != "" && !c.DirectoryOnly {
		if err := s.listenMemberships(c.MembershipRoot, c.PublicURL); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}
func (s *Server) Close() error {
	if s.members != nil {
		s.members.Close()
	}
	if s.stopProvision != nil {
		s.stopProvision()
		s.workers.Wait()
	}
	s.relay.Close()
	return s.host.Close()
}

func (s *Server) isActive(id string) bool {
	s.activityMu.RLock()
	defer s.activityMu.RUnlock()
	now := time.Now()
	for _, a := range s.active[id] {
		if now.Before(a.expiry) {
			return true
		}
	}
	return false
}

func (s *Server) activate(id, credentialID string, expiry time.Time, parent string) {
	s.activityMu.Lock()
	defer s.activityMu.Unlock()
	if s.active == nil {
		s.active = make(map[string]map[string]activity)
	}
	if s.active[id] == nil {
		s.active[id] = make(map[string]activity)
	}
	now := time.Now()
	for key, a := range s.active[id] {
		if !now.Before(a.expiry) {
			delete(s.active[id], key)
		}
	}
	s.active[id][credentialID] = activity{expiry, parent}
}

func (s *Server) deactivate(id, credentialID string) {
	s.activityMu.Lock()
	defer s.activityMu.Unlock()
	delete(s.active[id], credentialID)
	if len(s.active[id]) == 0 {
		delete(s.active, id)
	}
}

func (s *Server) revoke(id, credentialID string) {
	s.credentials.Lock()
	defer s.credentials.Unlock()
	s.deactivate(id, credentialID)
	// Invalidate all children before attempting any fallible cleanup.
	if strings.HasPrefix(id, "machine:") {
		s.activityMu.Lock()
		for principal, entries := range s.active {
			for key, a := range entries {
				if a.parent == credentialID {
					delete(entries, key)
				}
			}
			if len(entries) == 0 {
				delete(s.active, principal)
			}
		}
		s.activityMu.Unlock()
	}
	s.sockets.revoke(credentialID)
}

func (s *Server) initialize(ctx context.Context, c auth.Credential, parent string) error {
	s.activate(c.IdentityID, c.ID, c.ExpiresAt, parent)
	if !c.Owner {
		return nil
	}
	s.bootstrap.Lock()
	defer s.bootstrap.Unlock()
	if s.initialized {
		return nil
	}
	owner := "person:" + c.PersonID
	// A non-session credential may bootstrap its owner, but should not
	// keep the person active after their last browser session ends.
	if owner != c.IdentityID {
		s.activate(owner, c.ID, c.ExpiresAt, "")
		defer s.deactivate(owner, c.ID)
	}
	if err := s.policy.BootstrapOwner(ctx, s.host, owner); err != nil {
		return err
	}
	s.initialized = true
	return nil
}

func allow(id core.Identity, a core.Access) bool {
	if id.Provider {
		switch a.Action {
		case "http":
			return id.ID == "auth" || id.ID == "console"
		case "service":
			return id.ID == "organizations" || id.ID == "auth" || id.ID == "agents" || id.ID == "machines" || id.ID == "hires"
		case "publish":
			return (id.ID == "messages" || id.ID == "hires") && a.Name == "messages.available"
		case "invoke":
			if id.ID == "hires" && (hires.FeedMethod(a.Name) || hires.MachineTool(a.Name) || hires.ProviderTool(a.Name) || a.Name == "hires.send" || a.Name == "hires.history" || a.Name == "messages.send") {
				return true
			}
			if a.Owner.ID == "groups" && (id.ID == "files" || id.ID == "messages") {
				return true
			}
			if a.Owner.ID == "storage" {
				return len(a.Via) > 0
			}
			if id.ID == "agents" && a.Name == "machines.get" {
				return true
			}
			return id.ID == "auth" && (a.Name == "people.get" || a.Name == "people.update" || a.Name == "people.create" || a.Name == "auth.revoke")
		}
		return false
	}
	if a.Name == "messages.available" {
		return a.Action == "subscribe" || a.Action == "publish" && len(a.Via) > 0
	}
	if a.Action != "invoke" {
		return false
	}
	if a.Owner.ID == "hires" {
		if a.Name == "hires.planComplete" || a.Name == "hires.claim" || a.Name == "hires.renew" || a.Name == "hires.finish" || a.Name == "hires.tool" {
			return strings.HasPrefix(id.ID, "agent:")
		}
		return strings.HasPrefix(id.ID, "person:") || a.Name == "hires.send" || a.Name == "hires.history" || a.Name == "hires.get" || a.Name == "hires.list" || a.Name == "hires.activity" || a.Name == "hires.steer"
	}
	if !strings.HasPrefix(id.ID, "key:") && (a.Owner.ID == "messages" || a.Owner.ID == "groups" || a.Owner.ID == "files") {
		return true
	}
	switch a.Name {
	case "agents.list", "agents.get", "agents.read", "harnesses.list":
		return true
	case "agents.stop":
		return strings.HasPrefix(id.ID, "agent:") || strings.HasPrefix(id.ID, "person:")
	case "agents.ask":
		return strings.HasPrefix(id.ID, "person:") || strings.HasPrefix(id.ID, "machine:")
	case "agents.start":
		return strings.HasPrefix(id.ID, "person:")
	}
	if strings.HasPrefix(id.ID, "machine:") {
		switch a.Name {
		case "agents.register", "agents.poll", "agents.report":
			return true
		}
		switch a.Name {
		case "machines.get", "machines.register", "machines.heartbeat":
			return true
		}
	}
	if strings.HasPrefix(id.ID, "person:") {
		switch a.Name {
		case "machines.get", "machines.list", "machines.register", "machines.rename", "machines.revoke":
			return true
		}
		switch a.Name {
		case "people.list", "people.get", "auth.listCredentials", "auth.createKey", "auth.revoke":
			return true
		}
	}
	return false
}

func (s *Server) authorize(ctx context.Context, id core.Identity, a core.Access) bool {
	if a.Name == "messages.available" && a.Action == "publish" {
		if len(a.Via) == 0 || a.Via[len(a.Via)-1] != a.Owner {
			return false
		}
	}
	// Recheck at admission, not when an admitted tool writes its receipt.
	if len(a.Via) == 0 && !s.requestActive(ctx, a.Caller.ID) {
		return false
	}
	if strings.HasPrefix(a.Caller.ID, "agent:") && len(a.Via) == 0 {
		switch a.Name {
		case "hires.planComplete", "hires.claim", "hires.renew", "hires.finish", "hires.tool":
		default:
			if !s.machineAgent(ctx, a.Caller.ID) {
				return false
			}
		}
	}
	return s.policy.Authorize(ctx, id, a)
}

// A principal's other live sessions cannot authorize this request. Fan-out
// checks other principals using the publisher's context.
func (s *Server) requestActive(ctx context.Context, caller string) bool {
	request, _ := ctx.Value(requestCredential{}).(*requestCredential)
	if request == nil || request.principal != caller {
		return true
	}
	s.activityMu.RLock()
	defer s.activityMu.RUnlock()
	return time.Now().Before(s.active[caller][request.id].expiry)
}

// Require positive machine provenance for ordinary agent privileges. During
// event fan-out the request credential belongs to the publisher instead.
func (s *Server) machineAgent(ctx context.Context, caller string) bool {
	request, _ := ctx.Value(requestCredential{}).(*requestCredential)
	s.activityMu.RLock()
	defer s.activityMu.RUnlock()
	for id, entry := range s.active[caller] {
		if request != nil && request.principal == caller && request.id != id {
			continue
		}
		if entry.parent != "" && time.Now().Before(entry.expiry) {
			return true
		}
	}
	return false
}

func (s *Server) registered(ctx context.Context, id string) bool {
	if strings.HasPrefix(id, "machine:") || strings.HasPrefix(id, "agent:") {
		c, err := auth.ByIdentity(ctx, s.host, id)
		if err != nil {
			return false
		}
		_, err = s.validateMachine(ctx, &c)
		return err == nil
	}
	return auth.Registered(ctx, s.host, id)
}
