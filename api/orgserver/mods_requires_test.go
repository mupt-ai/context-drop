package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/mods"
)

func TestModRequiresAndExtensionImportMapTypes(t *testing.T) {
	o := withMods(t)
	c := o.join(&fakeMachine{name: "laptop"})

	version := "1.0.0"
	connected := false
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest":
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.Manifest{
				Name:       "pagerduty",
				APIVersion: extensionapi.ManifestAPIVersion,
				Version:    version,
				Title:      "PagerDuty",
				Features:   []extensionapi.Feature{extensionapi.FeatureCapabilities, extensionapi.FeatureSummary},
				Capabilities: []extensionapi.CapabilitySpec{
					{Name: "pagerduty", Methods: []string{"status"}},
				},
				ModTypes: `export type PDStatus = { ok: boolean; service: string }
export function formatPD(s: PDStatus): string { return s.service + ":" + (s.ok ? "up" : "down") }`,
			})
		case "/summary":
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.Summary{Title: "PagerDuty", Connected: connected})
		case "/call/status":
			extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "payments"})
		default:
			extensionapi.WriteError(w, http.StatusNotFound, "unknown_method", "nope")
		}
	}))
	defer remote.Close()

	modSrc := `
import { mod } from "@contextdrop/mod"
import { formatPD, type PDStatus } from "@contextdrop/ext/pagerduty"

export default mod({
  name: "pd-check",
  description: "Check PagerDuty status using extension types",
  can: ["pagerduty"],
  requires: { pagerduty: "^1.2.0" },
  async run(_input, cd) {
    const st = await cd.ext("pagerduty").call<PDStatus>("status", {})
    return formatPD(st)
  },
})
`

	// 1. Not installed -> rejected at deploy.
	err := c.Post(context.Background(), "mods/deploy", map[string]any{"source": modSrc}, nil)
	if err == nil {
		t.Fatal("expected deploy to fail when pagerduty is not installed")
	}

	// 2. Installed at v1.0.0 (fails ^1.2.0) -> rejected with version mismatch.
	if err := c.Post(context.Background(), "extensions/add", map[string]string{"url": remote.URL, "secret": "s1"}, nil); err != nil {
		t.Fatalf("add v1.0.0: %v", err)
	}
	err = c.Post(context.Background(), "mods/deploy", map[string]any{"source": modSrc}, nil)
	if err == nil || !strings.Contains(err.Error(), "but 1.0.0 is installed") {
		t.Fatalf("expected version mismatch error, got %v", err)
	}

	// 3. Upgrade to v1.3.0, still disconnected -> rejected with not connected.
	version = "1.3.0"
	if err := c.Post(context.Background(), "extensions/add", map[string]string{"url": remote.URL, "secret": "s1"}, nil); err != nil {
		t.Fatalf("add v1.3.0: %v", err)
	}
	err = c.Post(context.Background(), "mods/deploy", map[string]any{"source": modSrc}, nil)
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("expected not-connected error, got %v", err)
	}

	// 4. Connect PagerDuty -> deploy succeeds, `mods` lists Requires, and calling the mod runs using @contextdrop/ext/pagerduty!
	connected = true
	var deployed mods.Summary
	if err := c.Post(context.Background(), "mods/deploy", map[string]any{"source": modSrc}, &deployed); err != nil {
		t.Fatalf("deploy when connected: %v", err)
	}
	if deployed.Requires["pagerduty"] != "^1.2.0" {
		t.Fatalf("deployed.Requires = %+v", deployed.Requires)
	}

	var list []mods.Summary
	if err := c.Post(context.Background(), "mods", struct{}{}, &list); err != nil {
		t.Fatalf("list mods: %v", err)
	}
	if len(list) != 1 || list[0].Requires["pagerduty"] != "^1.2.0" {
		t.Fatalf("listed mods = %+v", list)
	}

	var callOut struct {
		Output json.RawMessage `json:"output"`
	}
	if err := c.Post(context.Background(), "mods/pd-check/call", map[string]any{"input": map[string]any{}}, &callOut); err != nil {
		t.Fatalf("call pd-check: %v", err)
	}
	if string(callOut.Output) != `"payments:up"` {
		t.Fatalf("pd-check output = %s, want \"payments:up\"", callOut.Output)
	}
}
