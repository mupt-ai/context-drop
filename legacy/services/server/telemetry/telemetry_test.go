package telemetry_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/services/server/telemetry"
	"contextdrop.dev/context-drop/legacy/services/server/telemetry/telemetrytest"
)

// A server sends nothing unless its environment names PostHog or Sentry, and a half-written address
// stops it from starting rather than sending somewhere else.
func TestTelemetryIsOffUnlessConfigured(t *testing.T) {
	c, err := telemetry.New(telemetry.Config{})
	if c != nil || err != nil {
		t.Fatalf("New with nothing configured = %v, %v; want nil, nil", c, err)
	}
	// Everything a server calls works on the nil client and sends nothing.
	c.Capture("org_created", "", "org_x", nil)
	c.ConsoleError([]byte(`{"type":"TypeError"}`))
	c.Close(context.Background())
	if c.Analytics() || c.Errors() || c.Pseudonym("org", "acme") != "" {
		t.Fatal("a nil client says it sends")
	}
	for _, cfg := range []telemetry.Config{
		{SentryDSN: "https://sentry.example.com/42"},                 // no key
		{SentryDSN: "https://key@sentry.example.com/"},               // no project
		{SentryDSN: "key@sentry.example.com/42"},                     // no scheme
		{PostHogKey: "phc_x", Salt: "s", PostHogHost: "us.posthog"},  // not a URL
		{PostHogKey: "phc_x", Salt: "s", PostHogHost: "ftp://x.com"}, // not HTTP
		{PostHogKey: "phc_x"},                                        // no secret to hash IDs with
	} {
		if _, err := telemetry.New(cfg); err == nil {
			t.Errorf("New(%+v) took a bad address", cfg)
		}
	}
}

// Every way data reaches PostHog or Sentry, fed synthetic names, emails, tokens and private
// addresses: what arrives at the collectors carries none of them, and only the allowed fields.
func TestOnlyAllowedFieldsLeaveTheServer(t *testing.T) {
	col := telemetrytest.New(t)
	c, err := telemetry.New(telemetry.Config{PostHogKey: "phc_test", PostHogHost: col.PostHogHost, SentryDSN: col.SentryDSN,
		Environment: "test", Release: "context-drop-00042", Salt: "salt"})
	if err != nil {
		t.Fatal(err)
	}
	person, org := c.Pseudonym("person", "u_alice@northwind.com"), c.Pseudonym("org", "northwind")
	c.Capture("console_viewed", person, org, map[string]string{"view": "agents"})
	c.Capture("org_created", "", org, map[string]string{"via": "console"})

	// The browser's error, with a message the browser wrote and frames from everywhere.
	c.ConsoleError([]byte(`{"type":"TypeError","extra":"sk-live-secret",
		"message":"Cannot read properties of undefined (reading 'name') at https://console.example.com/?org=northwind for alice@northwind.com with cds_abcdef1234567890abcdef",
		"frames":[{"function":"render","file":"app.js","line":10,"col":2},
			{"function":"steal","file":"https://evil.example/x.js","line":1,"col":1},
			{"function":"x; alert(1)","file":"chat.js","line":3,"col":4}]}`))
	// A plain Error carries what the server said, which may name anything.
	c.ConsoleError([]byte(`{"type":"Error","message":"no org named northwind","frames":[]}`))

	log := slog.New(c.Handler(slog.NewTextHandler(io.Discard, nil)))
	log.Info("joined", "org", "northwind")
	log.Error("could not reach the worker", "org", "northwind",
		"err", fmt.Errorf("post https://worker.internal/run?token=sekret123456789abcdef for alice@northwind.com: %w", context.DeadlineExceeded))

	panics := func(h http.HandlerFunc) {
		defer func() { _ = recover() }()
		c.Recover(h).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/state?org=northwind", nil))
	}
	panics(func(http.ResponseWriter, *http.Request) {
		var rows []string
		_ = rows[len("northwind")]
	})
	panics(func(http.ResponseWriter, *http.Request) { panic("no machine named alice-laptop in northwind") })

	c.Close(context.Background())

	raw := col.Raw()
	for _, secret := range []string{"northwind", "alice", "sekret", "cds_abcdef", "worker.internal", "console.example.com", "evil.example", "alert", "sk-live"} {
		if strings.Contains(raw, secret) {
			t.Errorf("%q left the server:\n%s", secret, raw)
		}
	}

	events := col.Events()
	if len(events) != 2 {
		t.Fatalf("PostHog got %d events, want 2: %v", len(events), events)
	}
	for _, e := range events {
		if keys := sortedKeys(e); !slices.Equal(keys, []string{"api_key", "distinct_id", "event", "properties", "timestamp"}) {
			t.Errorf("PostHog event fields %v", keys)
		}
		props := e["properties"].(map[string]any)
		for k := range props {
			if !slices.Contains([]string{"$lib", "$geoip_disable", "$process_person_profile", "$groups", "org", "view", "via"}, k) {
				t.Errorf("PostHog property %q is not allowed", k)
			}
		}
		if props["$geoip_disable"] != true || props["org"] != org {
			t.Errorf("PostHog properties %v", props)
		}
	}
	if events[0]["distinct_id"] != person || !strings.HasPrefix(person, "person_") || events[0]["properties"].(map[string]any)["$process_person_profile"] != nil {
		t.Errorf("a person's event: %v", events[0])
	}
	if events[1]["distinct_id"] != org || events[1]["properties"].(map[string]any)["$process_person_profile"] != false {
		t.Errorf("an org's event makes a person: %v", events[1])
	}

	errs, auth := col.Errors()
	if len(errs) != 5 {
		t.Fatalf("Sentry got %d events, want 5: %v", len(errs), errs)
	}
	for i, e := range errs {
		for k := range e {
			if !slices.Contains([]string{"event_id", "timestamp", "platform", "level", "logger", "environment", "release", "exception", "tags", "sdk"}, k) {
				t.Errorf("Sentry field %q is not allowed", k)
			}
		}
		if e["environment"] != "test" || e["release"] != "context-drop-00042" || !strings.Contains(auth[i], "sentry_key=publickey") {
			t.Errorf("Sentry event %v sent with %q", e, auth[i])
		}
	}
	console := exception(errs[0])
	if console["type"] != "TypeError" || !strings.HasPrefix(console["value"].(string), "Cannot read properties of undefined (reading 'name') at <url>") {
		t.Errorf("console error = %v", console)
	}
	if got := frames(console); !slices.Equal(got, []string{"chat.js::3", "app.js:render:10"}) {
		t.Errorf("console frames = %v, want only the console's own scripts", got)
	}
	if plain := exception(errs[1]); plain["type"] != "Error" || plain["value"] != "" {
		t.Errorf("a plain console Error kept its message: %v", plain)
	}
	logged := exception(errs[2])
	tags := errs[2]["tags"].(map[string]any)
	if logged["value"] != "could not reach the worker" || logged["type"] != "context.deadlineExceededError" ||
		tags["attrs"] != "org,err" || tags["cause"] != "context.DeadlineExceeded" || tags["error_chain"] != "*fmt.wrapError > context.deadlineExceededError" {
		t.Errorf("logged error = %v, tags %v", logged, tags)
	}
	if f := frames(logged); len(f) == 0 || !strings.Contains(f[len(f)-1], "TestOnlyAllowedFieldsLeaveTheServer") {
		t.Errorf("logged error's innermost frame is not where it was logged: %v", f)
	}
	if p := exception(errs[3]); p["type"] != "runtime.boundsError" || !strings.Contains(p["value"].(string), "index out of range") {
		t.Errorf("runtime panic = %v", p)
	}
	if p := exception(errs[4]); p["type"] != "string" || p["value"] != "" || errs[4]["tags"].(map[string]any)["method"] != "GET" {
		t.Errorf("a panic with text kept it: %v", errs[4])
	}
}

// A loop of failures sends a minute's budget and no more, and a flood of console errors leaves the
// server's own budget alone.
func TestErrorsAreLimitedPerMinute(t *testing.T) {
	col := telemetrytest.New(t)
	c, err := telemetry.New(telemetry.Config{SentryDSN: col.SentryDSN})
	if err != nil {
		t.Fatal(err)
	}
	for range 40 {
		c.ConsoleError([]byte(`{"type":"TypeError","message":"x is not a function"}`))
	}
	for range 40 {
		c.Report(telemetry.Exception{Platform: "go", Logger: "slog", Type: "log", Value: "relay failed"})
	}
	c.Close(context.Background())
	errs, _ := col.Errors()
	byPlatform := map[any]int{}
	for _, e := range errs {
		byPlatform[e["platform"]]++
	}
	if byPlatform["javascript"] != 10 || byPlatform["go"] != 30 {
		t.Fatalf("Sentry got %v in a minute, want 10 console errors and 30 of the server's", byPlatform)
	}
	if c.Analytics() || len(col.Events()) != 0 {
		t.Fatal("Sentry alone turned analytics on")
	}
}

func TestScrubTakesOutData(t *testing.T) {
	for in, want := range map[string]string{
		"open /Users/alice/work/app/.env: no such file":               "open <path>: no such file",
		"dial tcp 10.1.2.3:5432: connect: connection refused":         "dial tcp <ip>: connect: connection refused",
		"get https://api.example.com/v1/orgs?token=abc: 500":          "get <url> 500",
		`parsing "alice-laptop": invalid syntax`:                      `parsing "…": invalid syntax`,
		"Cannot read properties of null (reading 'textContent')":      "Cannot read properties of null (reading 'textContent')",
		"bad credential cdm_9f8e7d6c5b4a39281706 for bob@example.org": "bad credential <id> for <email>",
		"order 1234567 failed after 3 tries":                          "order <n> failed after 3 tries",
		"index out of range [5] with length 3":                        "index out of range [5] with length 3",
		"listen on [2001:db8::1]:8080 failed":                         "listen on <ip> failed",
	} {
		if got := telemetry.Scrub(in); got != want {
			t.Errorf("Scrub(%q) = %q, want %q", in, got, want)
		}
	}
	if got := telemetry.Scrub(strings.Repeat("word ", 200)); len([]rune(got)) > 301 {
		t.Errorf("Scrub kept %d characters", len([]rune(got)))
	}
}

// The CLI runs on people's own machines and sends nothing: it must not even link the package.
func TestTheCLIDoesNotLinkTelemetry(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "contextdrop.dev/context-drop/legacy/cmd/cdrop").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	if slices.Contains(strings.Fields(string(out)), "contextdrop.dev/context-drop/legacy/services/server/telemetry") {
		t.Fatal("cmd/cdrop links services/server/telemetry")
	}
}

func sortedKeys(m map[string]any) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func exception(e map[string]any) map[string]any {
	return e["exception"].(map[string]any)["values"].([]any)[0].(map[string]any)
}

// frames are an exception's frames as file:function:line, outermost first, as Sentry lists them.
func frames(ex map[string]any) []string {
	st, _ := ex["stacktrace"].(map[string]any)
	list, _ := st["frames"].([]any)
	var out []string
	for _, f := range list {
		m := f.(map[string]any)
		fn, _ := m["function"].(string)
		out = append(out, fmt.Sprintf("%v:%s:%v", m["filename"], fn, m["lineno"]))
	}
	return out
}
