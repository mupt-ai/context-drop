package orgserver

import "contextdrop.dev/context-drop/cloud"

var cloudName = cloud.MachineName

const cloudSchema = cloud.Schema

type cloudView = cloud.View

// Only local extensions can issue credentials. Remote tools never see grants.
func (s *Server) connectCloud() {
	grants := cloud.Grants{Member: host{s: s}.Member, Issuer: func() cloud.Issuer {
		var issuer cloud.Issuer
		for _, binding := range s.registry().Global() {
			if ext, ok := binding.InProcess().(cloud.Issuer); ok {
				if issuer != nil {
					return nil
				}
				issuer = ext
			}
		}
		return issuer
	}}
	s.cloud = cloud.Service{
		Store: s.store, Manager: s.cloud.Manager, Log: s.log,
		PublicURL: func() string { return s.PublicURL },
		Agents:    s.agents, Disconnect: s.disconnect,
		Start: s.startDaemon, Call: s.callDaemon,
		Grant: grants.Credentials, Hash: hash, NotFound: ErrNotFound, MaxText: maxAPIText,
	}
}
