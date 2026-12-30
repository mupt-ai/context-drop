package orgserver

import "contextdrop.dev/context-drop/core/plugin"

var builtins = plugin.Register(plugin.New("console", "Console", "navigation"), extensionsPlugin, modsPlugin)

func (s *Server) pluginHost(org, actor string) plugin.Host {
	return plugin.Host{Registry: builtins, Call: plugin.Call{Org: org, Actor: actor}, Publish: s.PluginEvent, Audit: func(e plugin.Event, err error) {
		s.log.Info("plugin action", "org", e.Org, "actor", e.Actor, "plugin", e.Plugin, "action", e.Action, "success", err == nil)
	}}
}
