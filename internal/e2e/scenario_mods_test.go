package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensionapi/remote"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/api/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
)

func runScenarioMods(t *testing.T, s *e2eStack) {
	trace := newTraceRecorder(
		"mods-service",
		"Mods-as-a-service end-to-end: owner-approved deploy, CLI/MCP/HTTP execution, concurrent lock CAS on context-drop-mods, cdx_ token isolation, outage degradation & recovery, and extension requires gating.",
		[]string{"cdrop", "context-drop-server", "context-drop-mods", "deno", "metrics-ext"},
	)

	owner := s.signInOwner(t, logintest.Person{ID: "101", Email: "ada@mods.test", Name: "Ada", Verified: true})
	inv := owner.createOrgAndMachineInvite("mods-org")
	laptop, _ := s.joinMachine(t, inv, "laptop", "cc-11111111")
	inv2 := owner.createOrgAndMachineInvite("mods-org-peer") // separate org for cross-org token check
	_, _ = s.joinMachine(t, inv2, "peer-box", "cc-99999999")

	// Join a second machine into mods-org for concurrent lock contention.
	var invDesktop struct {
		Token string `json:"token"`
	}
	if st, body := owner.api(http.MethodPost, "invite?org=mods-org", nil, &invDesktop); st != http.StatusCreated {
		t.Fatalf("invite desktop: %d %s", st, body)
	}
	desktop, desktopLocal := s.joinMachine(t, invDesktop.Token, "desktop", "cc-22222222")

	t.Run("review-queue", func(t *testing.T) { testReviewMod(t, owner, laptop, desktop) })

	// 1. Deploy a custom mod through owner approval.
	echoModPath := filepath.Join(t.TempDir(), "echo-who.ts")
	echoModSrc := `import { mod, z } from "@contextdrop/mod"
export default mod({
  name: "echo-who",
  description: "Echo message with caller identity",
  input: z.object({ msg: z.string() }),
  can: ["list"],
  async run({ msg }, cd) {
    const agents = await cd.list()
    const who = cd.caller.kind === "agent" ? cd.caller.agent : cd.caller.machine
    return { msg, who, agents: agents.length }
  },
})
`
	if err := os.WriteFile(echoModPath, []byte(echoModSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	out, stderr, code, err := laptop.runWithOwnerApproval(owner, "deploy", echoModPath)
	if err != nil {
		t.Fatalf("cdrop deploy echo-who: %v\nstdout: %s\nstderr: %s", err, out, stderr)
	}
	if code == "" {
		t.Fatalf("expected owner approval prompt on deploy; stderr=%q", stderr)
	}
	trace.record(TraceEvent{
		Phase: "deploy", Actor: "cdrop(laptop)", Target: "context-drop-server -> context-drop-mods",
		Action: "deploy_mod", Method: "POST", Path: "/v1/mods-org/mods/deploy", Status: "ok",
		Summary: "Deployed echo-who after owner approval",
		Detail:  map[string]any{"mod": "echo-who", "approval_code": code},
	})

	// 2. Call echo-who via CLI, MCP tool, and raw HTTP.
	cliOut, cliErr, err := laptop.run("echo-who", "--msg", "hello-cli", "--print-json")
	if err != nil {
		t.Fatalf("cdrop echo-who: %v\nstdout: %s\nstderr: %s", err, cliOut, cliErr)
	}
	if !strings.Contains(cliOut, `"hello-cli"`) || !strings.Contains(cliOut, `"laptop"`) {
		t.Fatalf("unexpected CLI mod output: %s", cliOut)
	}
	trace.record(TraceEvent{
		Phase: "invoke", Actor: "cdrop(laptop)", Target: "context-drop-mods",
		Action: "call_cli", Status: "ok", Summary: "Called echo-who via cdrop CLI",
		Detail: map[string]any{"output": strings.TrimSpace(cliOut)},
	})

	mcp := laptop.startMCP()
	tools := mcp.listTools()
	if !slices.Contains(tools, "echo-who") {
		t.Fatalf("expected echo-who in MCP tools/list, got %v", tools)
	}
	mcpText, isErr := mcp.callTool("echo-who", map[string]any{"msg": "hello-mcp"})
	if isErr || !strings.Contains(mcpText, `"hello-mcp"`) {
		t.Fatalf("MCP call echo-who failed: isErr=%v text=%q", isErr, mcpText)
	}
	trace.record(TraceEvent{
		Phase: "invoke", Actor: "cdrop-mcp(laptop)", Target: "context-drop-mods",
		Action: "call_mcp", Status: "ok", Summary: "Called echo-who as an MCP tool",
		Detail: map[string]any{"output": strings.TrimSpace(mcpText)},
	})

	httpCall := func(cl *cdropClient, modName string, input map[string]any) (int, []byte) {
		raw, _ := json.Marshal(map[string]any{"input": input})
		req, _ := http.NewRequest(http.MethodPost, s.coreURL+"/v1/"+cl.membership.Org+"/mods/"+modName+"/call", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+cl.membership.Credential)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("HTTP call %s: %v", modName, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	if st, body := httpCall(laptop, "echo-who", map[string]any{"msg": "hello-http"}); st != http.StatusOK || !strings.Contains(string(body), `"hello-http"`) {
		t.Fatalf("HTTP call echo-who = %d %s", st, body)
	}
	trace.record(TraceEvent{
		Phase: "invoke", Actor: "http-client(laptop)", Target: "context-drop-server -> context-drop-mods",
		Action: "call_http", Method: "POST", Path: "/v1/mods-org/mods/echo-who/call", Status: "200",
		Summary: "Called echo-who over raw HTTP",
	})

	// 3. Deploy the real examples/lock.ts mod and exercise concurrent KV CAS claims across machines!
	lockPath, err := filepath.Abs(filepath.Join("..", "modsserver", "examples", "lock.ts"))
	if err != nil {
		t.Fatal(err)
	}
	out, stderr, lockCode, err := laptop.runWithOwnerApproval(owner, "deploy", lockPath)
	if err != nil || lockCode == "" {
		t.Fatalf("cdrop deploy lock.ts: err=%v code=%q\nstdout: %s\nstderr: %s", err, lockCode, out, stderr)
	}
	trace.record(TraceEvent{
		Phase: "lock-cas", Actor: "cdrop(laptop)", Target: "context-drop-mods",
		Action: "deploy_lock_example", Status: "ok", Summary: "Deployed examples/lock.ts with owner approval",
		Detail: map[string]any{"approval_code": lockCode},
	})

	// Race concurrent lock claims on the same path from laptop (agent cc-11111111) and desktop (agent cc-22222222).
	type claimResult struct {
		who    string
		status int
		body   string
	}
	claimers := []struct {
		cl    *cdropClient
		agent string
		label string
	}{
		{laptop, "cc-11111111", "laptop/cc-11111111"},
		{desktop, "cc-22222222", "desktop/cc-22222222"},
		{laptop, "cc-11111111", "laptop/cc-11111111"},
		{desktop, "cc-22222222", "desktop/cc-22222222"},
	}
	results := make([]claimResult, len(claimers))
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	for i, clm := range claimers {
		wg.Add(1)
		go func(idx int, cl *cdropClient, ag, label string) {
			defer wg.Done()
			<-startGate
			raw, _ := json.Marshal(map[string]any{
				"input": map[string]any{"path": "src/parser", "note": "claimed by " + label},
				"agent": ag,
			})
			req, _ := http.NewRequest(http.MethodPost, s.coreURL+"/v1/mods-org/mods/lock/call", bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer "+cl.membership.Credential)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results[idx] = claimResult{who: label, status: 0, body: err.Error()}
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			results[idx] = claimResult{who: label, status: resp.StatusCode, body: string(b)}
		}(i, clm.cl, clm.agent, clm.label)
	}
	close(startGate)
	wg.Wait()

	winners := map[string]bool{}
	rejected := 0
	for _, r := range results {
		if r.status == http.StatusOK {
			winners[r.who] = true
		} else if strings.Contains(r.body, "is held by") {
			rejected++
		} else {
			t.Fatalf("unexpected lock race result for %s: status=%d body=%s", r.who, r.status, r.body)
		}
	}
	if len(winners) != 1 || rejected < 2 {
		t.Fatalf("concurrent lock CAS failed: winners=%v rejected=%d results=%+v", winners, rejected, results)
	}
	var winner string
	for w := range winners {
		winner = w
	}
	// List locks via CLI and verify exactly one lock is held by winner.
	lockListOut, lockListErr, err := laptop.run("lock", "--print-json")
	if err != nil {
		t.Fatalf("cdrop lock list: %v\nstderr=%s", err, lockListErr)
	}
	if !strings.Contains(lockListOut, winner) || !strings.Contains(lockListOut, "src/parser") {
		t.Fatalf("cdrop lock list = %s, want holder %s on src/parser", lockListOut, winner)
	}
	trace.record(TraceEvent{
		Phase: "lock-cas", Actor: "laptop+desktop", Target: "context-drop-mods(/v1/mods-org/kv)",
		Action: "concurrent_kv_cas", Status: "ok",
		Summary: fmt.Sprintf("4 concurrent claims resolved cleanly via mods-service KV CAS; single winner %s, %d rival claims refused", winner, rejected),
		Detail:  map[string]any{"winner": winner, "refused": rejected},
	})

	// 4. Tampered and cross-org cdx_ tokens are refused by BOTH core and mods service.
	validTok, err := mods.SignGrant(testModsSecret, mods.Grant{
		Org: "mods-org", Mod: "lock", Can: map[string]bool{"kv": true, "list": true},
	}, time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	otherOrgTok, err := mods.SignGrant(testModsSecret, mods.Grant{
		Org: "mods-org-peer", Mod: "lock", Can: map[string]bool{"kv": true, "list": true},
	}, time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	tamperedTok := validTok[:len(validTok)-1]
	if validTok[len(validTok)-1] == 'A' {
		tamperedTok += "B"
	} else {
		tamperedTok += "A"
	}

	probeToken := func(urlStr, tok string, body any) int {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, urlStr, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("probe %s: %v", urlStr, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for _, tc := range []struct {
		name string
		tok  string
	}{
		{"tampered", tamperedTok},
		{"other-org", otherOrgTok},
	} {
		if st := probeToken(s.coreURL+"/v1/mods-org/list", tc.tok, map[string]any{}); st != http.StatusUnauthorized {
			t.Fatalf("core accepted %s cdx_ token: status=%d, want 401", tc.name, st)
		}
		if st := probeToken(s.modsURL+"/v1/mods-org/kv", tc.tok, map[string]any{"op": "get", "key": "locks"}); st != http.StatusUnauthorized {
			t.Fatalf("mods service accepted %s cdx_ token: status=%d, want 401", tc.name, st)
		}
	}
	trace.record(TraceEvent{
		Phase: "security", Actor: "attacker", Target: "context-drop-server + context-drop-mods",
		Action: "reject_bad_cdx_tokens", Status: "401",
		Summary: "Tampered and other-org cdx_ tokens rejected with 401 on both org server and mods KV endpoint",
	})

	// 5. Kill context-drop-mods -> core keeps working, mod tools degrade cleanly, recover on restart.
	s.modsProc.Kill()
	trace.record(TraceEvent{
		Phase: "outage", Actor: "chaos", Target: "context-drop-mods",
		Action: "kill_service", Status: "down", Summary: "Killed context-drop-mods process",
	})

	// Core list & agent-to-agent send MUST keep working while mods service is down!
	listOut, listErr, err := laptop.run("list", "--json")
	if err != nil || !strings.Contains(listOut, "desktop/cc-22222222") {
		t.Fatalf("core cdrop list failed during mods outage: err=%v stdout=%s stderr=%s", err, listOut, listErr)
	}
	if _, err := laptop.poolClient.Send(context.Background(), pool.SendRequest{
		Target: pool.Selector{ID: "desktop/cc-22222222"}, Text: "core alive while mods down", Agent: "cc-11111111",
	}); err != nil {
		t.Fatalf("core Send failed during mods outage: %v", err)
	}
	poll(t, 5*time.Second, "desktop receives core message during mods outage", func() bool {
		for _, m := range desktopLocal.deliveries() {
			if strings.Contains(m.Text, "core alive while mods down") {
				return true
			}
		}
		return false
	})

	// Mod call degrades cleanly with 503 unavailable (HTTP) and isError=true (MCP).
	if st, body := httpCall(laptop, "echo-who", map[string]any{"msg": "while-down"}); st != http.StatusServiceUnavailable {
		t.Fatalf("HTTP mod call during outage = %d %s, want 503", st, body)
	}
	degradedText, degradedErr := mcp.callTool("echo-who", map[string]any{"msg": "while-down"})
	if !degradedErr || degradedText == "" {
		t.Fatalf("expected MCP mod tool error during outage, got isErr=%v text=%q", degradedErr, degradedText)
	}
	trace.record(TraceEvent{
		Phase: "outage", Actor: "cdrop(laptop)", Target: "context-drop-server",
		Action: "verify_graceful_degradation", Status: "degraded",
		Summary: "Core list and agent-to-agent send succeeded while mods calls returned 503 / MCP isError",
	})

	// Restart context-drop-mods and verify recovery + persisted SQLite KV state.
	if err := s.modsProc.Start(t); err != nil {
		t.Fatalf("restart context-drop-mods: %v", err)
	}
	poll(t, 10*time.Second, "mods service recovers after restart", func() bool {
		st, body := httpCall(laptop, "echo-who", map[string]any{"msg": "after-restart"})
		return st == http.StatusOK && strings.Contains(string(body), `"after-restart"`)
	})
	lockAfterRestart, _, err := laptop.run("lock", "--print-json")
	if err != nil || !strings.Contains(lockAfterRestart, winner) {
		t.Fatalf("lock KV state lost across mods restart: err=%v out=%s", err, lockAfterRestart)
	}
	trace.record(TraceEvent{
		Phase: "recovery", Actor: "cdrop(laptop)", Target: "context-drop-mods",
		Action: "restart_and_recover", Status: "ok",
		Summary: "context-drop-mods restarted; echo-who recovered and lock KV state survived in SQLite",
	})

	// 6. Mod with `requires` an unconnected extension fails with a clear message, then works once connected.
	var metricsConnected atomic.Bool
	metricsManifest := extensionapi.Manifest{
		Name:         "metrics",
		APIVersion:   extensionapi.ManifestAPIVersion,
		Version:      "1.2.0",
		Title:        "Metrics",
		Features:     []extensionapi.Feature{extensionapi.FeatureCapabilities, extensionapi.FeatureSummary},
		Capabilities: []extensionapi.CapabilitySpec{{Name: "metrics", Methods: []string{"status"}}},
		ModTypes:     `export type MetricStatus = { ok: boolean; service: string }; export function fmtMetric(m: MetricStatus): string { return m.service + "=" + (m.ok ? "healthy" : "down") }`,
	}
	metricsSDK, err := remote.New(metricsManifest, remote.WithSecret("metrics-secret"))
	if err != nil {
		t.Fatal(err)
	}
	metricsSDK.OnSummary(func(_ *remote.Context, _ string) (extensionapi.Summary, error) {
		return extensionapi.Summary{Title: "Metrics", Connected: metricsConnected.Load()}, nil
	}).OnCall("status", func(_ *remote.Context, _ extensionapi.Caller, _ json.RawMessage) (any, error) {
		return map[string]any{"ok": true, "service": "checkout"}, nil
	})
	metricsSrv := httptest.NewServer(metricsSDK)
	t.Cleanup(metricsSrv.Close)

	if out, stderr, addCode, err := laptop.runWithOwnerApproval(owner, "extension", "add", metricsSrv.URL, "--secret", "metrics-secret"); err != nil || addCode == "" {
		t.Fatalf("cdrop extension add metrics: err=%v code=%q out=%s stderr=%s", err, addCode, out, stderr)
	}

	reqModPath := filepath.Join(t.TempDir(), "metrics-check.ts")
	reqModSrc := `import { mod } from "@contextdrop/mod"
import { fmtMetric, type MetricStatus } from "@contextdrop/ext/metrics"
export default mod({
  name: "metrics-check",
  description: "Check checkout metrics",
  can: ["metrics"],
  requires: { metrics: "^1.0.0" },
  async run(_input, cd) {
    const st = await cd.ext("metrics").call<MetricStatus>("status", {})
    return fmtMetric(st)
  },
})
`
	if err := os.WriteFile(reqModPath, []byte(reqModSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unconnected -> deploy fails with a clear message before approval.
	failOut, failErr, err := laptop.run("deploy", reqModPath)
	if err == nil || !strings.Contains(failOut+failErr, "not connected") {
		t.Fatalf("expected clear not-connected error deploying mod requiring unconnected extension, got err=%v out=%q stderr=%q", err, failOut, failErr)
	}
	trace.record(TraceEvent{
		Phase: "requires", Actor: "cdrop(laptop)", Target: "context-drop-server",
		Action: "deploy_requires_unconnected", Status: "400",
		Summary: "Mod requiring unconnected metrics extension rejected with clear not-connected message",
		Detail:  map[string]any{"error": strings.TrimSpace(failErr)},
	})

	// Connect metrics -> deploy through owner approval succeeds and calling the mod returns "checkout=healthy".
	metricsConnected.Store(true)
	if out, stderr, reqCode, err := laptop.runWithOwnerApproval(owner, "deploy", reqModPath); err != nil || reqCode == "" {
		t.Fatalf("deploy metrics-check after connecting: err=%v code=%q out=%s stderr=%s", err, reqCode, out, stderr)
	}
	checkOut, checkErr, err := laptop.run("metrics-check")
	if err != nil || strings.TrimSpace(checkOut) != "checkout=healthy" {
		t.Fatalf("cdrop metrics-check: err=%v out=%q stderr=%q", err, checkOut, checkErr)
	}
	trace.record(TraceEvent{
		Phase: "requires", Actor: "cdrop(laptop)", Target: "context-drop-mods -> metrics-ext",
		Action: "deploy_and_call_connected", Status: "ok",
		Summary: "After connecting metrics extension, mod deployed and executed using @contextdrop/ext/metrics",
		Detail:  map[string]any{"output": strings.TrimSpace(checkOut)},
	})

	trace.persist(t, "trace-mods.json")
}
