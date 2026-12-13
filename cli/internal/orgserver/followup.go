package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// Separate authenticated encryption domain: ordinary extension state cannot
// be presented as an origin, even if an extension can seal arbitrary strings.
var followUpPurpose = []byte("context-drop/follow-up/v1")

type followUp struct {
	Org, Extension, Agent, Tool, Read, Resource, Install string
	Repos                                                bool
}

type followUpAuthorizer interface {
	AuthorizeFollowUp(org, agent, fingerprint, repo string, tool, read extensionapi.ToolSpec) bool
}

func (h host) bindFollowUp(c extensionapi.Caller, bt extensionapi.BoundTool, args json.RawMessage) (string, error) {
	machine, _, ok := pool.SplitID(c.ReplyTo)
	if !ok || machine != c.Machine || !pool.IsAgentMachine(machine) || c.Mod != "" || c.OriginHost == "" {
		return "", pool.Errorf("forbidden", "only a persistent agent can request follow-up")
	}
	var in struct{ Repo, Resource string }
	if json.Unmarshal(args, &in) != nil {
		return "", pool.Errorf("bad_request", "missing follow-up resource")
	}
	f := followUp{Org: c.Org, Extension: h.ext, Agent: c.ReplyTo, Tool: bt.Tool.Name, Read: bt.Tool.FollowUpRead, Repos: bt.Tool.RequiresRepos, Resource: in.Resource}
	if f.Repos {
		repo, err := h.NormalizeRepo(in.Repo)
		if err != nil {
			return "", err
		}
		f.Resource = repo
	}
	if !h.allowedFollowUp(&f, c.OriginHost, bt.Binding) {
		return "", pool.Errorf("forbidden", "follow-up not permitted")
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	return h.s.store.seal(string(raw), followUpPurpose)
}

func (h host) allowedFollowUp(f *followUp, fingerprint string, b extensionapi.Binding) bool {
	if strings.TrimSpace(f.Resource) == "" || f.Resource == "*" {
		return false
	}
	reg := h.s.registry()
	m := b.Manifest()
	if m.Name != f.Extension {
		return false
	}
	var tool, read extensionapi.ToolSpec
	for _, t := range m.Tools {
		if !t.HasAudience(extensionapi.AudiencePersistent) {
			continue
		}
		if t.Name == f.Tool {
			tool = t
		}
		if t.Name == f.Read {
			read = t
		}
	}
	if tool.FollowUpRead != f.Read || !read.Safe || tool.RequiresRepos != f.Repos || read.RequiresRepos != f.Repos {
		return false
	}
	install := ""
	if b.Remote() {
		remote, ok := b.(*extensionapi.RemoteBinding)
		if !ok || !remote.Approved(extensionapi.NeedFollowUp) {
			return false
		}
		install = b.URL()
		if global, _ := reg.Get("", h.ext); global != b {
			records, err := h.s.store.OrgExtensions(f.Org)
			if err != nil {
				return false
			}
			install = ""
			for _, rec := range records {
				if rec.Name == h.ext && rec.URL == b.URL() && slices.Contains(rec.Needs, extensionapi.NeedFollowUp) {
					install = rec.HostTokenHash
				}
			}
			if install == "" {
				return false
			}
		}
	}
	if fingerprint != "" {
		f.Install = install
	} else if f.Install != install {
		return false
	}
	repo := ""
	if f.Repos {
		repo = f.Resource
	}
	for _, e := range h.s.Extensions {
		if a, ok := e.(followUpAuthorizer); ok {
			return a.AuthorizeFollowUp(f.Org, f.Agent, fingerprint, repo, tool, read)
		}
	}
	return false
}

func (h host) FollowUp(ctx context.Context, in extensionapi.FollowUpRequest) error {
	return h.redeem(ctx, in, false)
}

func (h host) redeem(ctx context.Context, in extensionapi.FollowUpRequest, remote bool) error {
	raw, err := h.s.store.unseal(in.Ref, followUpPurpose)
	var f followUp
	if err != nil || json.Unmarshal([]byte(raw), &f) != nil || f.Org != in.Org || f.Extension != h.ext || f.Read != in.Action || f.Resource != in.Resource {
		return pool.Errorf("forbidden", "invalid follow-up")
	}
	h.s.syncOrgExtensions(f.Org)
	// Resolve the sealed owner, not the first extension with a matching tool name.
	for _, b := range h.s.registry().All(f.Org) {
		if b.Remote() != remote || b.Manifest().Name != f.Extension || !h.allowedFollowUp(&f, "", b) {
			continue
		}
		if in.Text != "" {
			if perr := h.Deliver(ctx, f.Org, f.Agent, in.Text, h.ext); perr != nil {
				return perr
			}
		}
		return nil
	}
	return pool.Errorf("forbidden", "follow-up no longer permitted")
}

func (s *Server) handleFollowUp(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in extensionapi.FollowUpRequest
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	in.Org = org
	if err := (host{s: s, ext: g.Extension}).redeem(r.Context(), in, true); err != nil {
		extensionapi.Fail(w, pool.AsError(err))
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
