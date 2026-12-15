package orgserver

import (
	"context"
	"errors"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

func (h host) AgentIdentity(org, id string) (extensionapi.AgentIdentity, error) {
	machine, _, ok := pool.SplitID(id)
	if !ok || !pool.IsAgentMachine(machine) {
		return extensionapi.AgentIdentity{}, errors.New("not a persistent agent")
	}
	for _, ext := range h.s.Extensions {
		keeper, ok := ext.(interface {
			AgentProfile(org, id string) (name, instance string, err error)
		})
		if !ok {
			continue
		}
		name, instance, err := keeper.AgentProfile(org, id)
		if err != nil {
			return extensionapi.AgentIdentity{}, err
		}
		key := strings.TrimPrefix(machine, pool.AgentPrefix)
		version, err := h.s.store.photoVersionForAgent(org, key, instance)
		if err != nil {
			return extensionapi.AgentIdentity{}, err
		}
		return extensionapi.AgentIdentity{Name: name, Version: version, Icon: func() ([]byte, error) {
			p, found, err := h.s.store.agentPhoto(org, key, instance)
			if err != nil {
				return nil, err
			}
			if !found || p.Version != version {
				return nil, errors.New("agent picture changed")
			}
			return iconOf(p)
		}}, nil
	}
	return extensionapi.AgentIdentity{}, errors.New("persistent agent unavailable")
}

func (h host) CheckName(org, id, name string) error {
	for _, ext := range h.s.Extensions {
		if src, ok := ext.(extensionapi.IdentitySource); ok {
			if err := src.CheckName(org, id, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h host) SyncIdentity(ctx context.Context, org, id string) error {
	var errs []error
	for _, ext := range h.s.Extensions {
		if src, ok := ext.(extensionapi.IdentitySource); ok {
			errs = append(errs, src.SyncIdentity(ctx, org, id))
		}
	}
	return errors.Join(errs...)
}
