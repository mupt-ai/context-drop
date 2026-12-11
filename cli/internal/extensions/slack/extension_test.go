package slack

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions"
)

func TestManifestValidatesAndMatchesContract(t *testing.T) {
	m := ExtensionManifest()
	if err := m.Validate(); err != nil {
		t.Fatalf("Manifest.Validate(): %v", err)
	}
	if m.Name != "slack" || m.APIVersion != extensions.ManifestAPIVersion {
		t.Fatalf("unexpected header: name=%q api=%q", m.Name, m.APIVersion)
	}
	for _, target := range []string{"#deploys", "@alex", "slack:C0123ABCD/1700000000.000100"} {
		if !m.MatchesTarget(target) {
			t.Errorf("manifest does not match required target %q", target)
		}
	}
	if m.MatchesTarget("linear:ENG-123") || m.MatchesTarget("laptop/cc-1234") {
		t.Errorf("manifest matched non-Slack target")
	}

	for _, f := range []extensions.Feature{
		extensions.FeatureSend, extensions.FeatureTools, extensions.FeatureCapabilities,
		extensions.FeatureConnect, extensions.FeatureWebhooks, extensions.FeatureSource,
		extensions.FeatureOverhear, extensions.FeatureAttachments, extensions.FeatureIcons,
		extensions.FeatureCommands,
	} {
		if !m.HasFeature(f) {
			t.Errorf("manifest missing feature %q", f)
		}
	}
	toolAudiences := map[string]extensions.ToolAudience{}
	for _, ts := range m.Tools {
		if len(ts.Audience) > 0 {
			toolAudiences[ts.Name] = ts.Audience[0]
		}
	}
	if toolAudiences["slack_read"] != extensions.AudienceAgents ||
		toolAudiences["message_slack"] != extensions.AudiencePersistent ||
		toolAudiences["read_slack"] != extensions.AudiencePersistent {
		t.Fatalf("unexpected tools/audiences: %+v", toolAudiences)
	}

	// Verify LocalBinding registers cleanly into MemoryRegistry.
	reg := extensions.NewRegistry()
	if err := reg.Register("", extensions.NewLocalBinding(&Ext{}, nil)); err != nil {
		t.Fatalf("registry.Register(LocalBinding): %v", err)
	}
	if _, ok := reg.FindTool("acme", "slack_read", extensions.AudienceAgents); !ok {
		t.Fatalf("slack_read not discoverable for agents")
	}
	if _, ok := reg.FindTool("acme", "message_slack", extensions.AudiencePersistent); !ok {
		t.Fatalf("message_slack not discoverable for persistent agents")
	}
	pub := reg.PublicWebhooks()
	var pubPaths []string
	for _, w := range pub {
		pubPaths = append(pubPaths, w.Webhook.Path)
	}
	for _, want := range []string{"/v1/slack/events/{org}", "/v1/slack/bots/events/{app}", "/v1/slack/icons/{name}"} {
		if !slices.Contains(pubPaths, want) {
			t.Errorf("public webhooks missing %q: %v", want, pubPaths)
		}
	}
	if slices.Contains(pubPaths, "/v1/slack/oauth") {
		t.Errorf("/v1/slack/oauth must not be public on Funnel")
	}
}
