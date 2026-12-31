package slack

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

func TestManifestValidatesAndMatchesContract(t *testing.T) {
	m := ExtensionManifest()
	if err := m.Validate(); err != nil {
		t.Fatalf("Manifest.Validate(): %v", err)
	}
	if m.Name != "slack" || m.APIVersion != sdk.ManifestAPIVersion {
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

	for _, f := range []sdk.Feature{
		sdk.FeatureSend, sdk.FeatureTools, sdk.FeatureCapabilities,
		sdk.FeatureConnect, sdk.FeatureWebhooks, sdk.FeatureSource,
		sdk.FeatureOverhear, sdk.FeatureAttachments, sdk.FeatureIcons,
		sdk.FeatureCommands,
	} {
		if !m.HasFeature(f) {
			t.Errorf("manifest missing feature %q", f)
		}
	}
	toolAudiences := map[string]sdk.ToolAudience{}
	for _, ts := range m.Tools {
		if len(ts.Audience) > 0 {
			toolAudiences[ts.Name] = ts.Audience[0]
		}
	}
	if toolAudiences["slack_read"] != sdk.AudienceAgents ||
		toolAudiences["send_to_slack"] != sdk.AudienceHires ||
		toolAudiences["read_slack"] != sdk.AudienceHires {
		t.Fatalf("unexpected tools/audiences: %+v", toolAudiences)
	}

	// Verify LocalBinding registers cleanly into MemoryRegistry.
	reg := sdk.NewRegistry()
	if err := reg.Register("", sdk.NewLocalBinding(&Ext{}, nil)); err != nil {
		t.Fatalf("registry.Register(LocalBinding): %v", err)
	}
	if _, ok := reg.FindTool("acme", "slack_read", sdk.AudienceAgents); !ok {
		t.Fatalf("slack_read not discoverable for agents")
	}
	if _, ok := reg.FindTool("acme", "send_to_slack", sdk.AudienceHires); !ok {
		t.Fatalf("send_to_slack not discoverable for hires")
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
