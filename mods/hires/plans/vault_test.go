package plans

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const fixtureSecret = "fixture-token-never-public"

// Exercise the actual executable/stdin/stdout boundary without a production
// injection hook, a network service, a JS installation or real credentials.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "plans-test-adapter" {
		adapterFixture()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func adapterFixture() {
	var in request
	if json.NewDecoder(os.Stdin).Decode(&in) != nil {
		os.Exit(2)
	}
	dir := filepath.Dir(os.Args[0])
	trace, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(3)
	}
	fmt.Fprintln(trace, in.Op) // Operation names only; never log request bodies.
	trace.Close()
	if os.Getenv("PLANS_TEST_AMBIENT_SECRET") != "" {
		os.Exit(4)
	}
	emit := func(value any) { _ = json.NewEncoder(os.Stdout).Encode(value) }
	credentials := func(provider, token string, expiry time.Time) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"provider": provider, "token": token, "expiresAt": expiry.UTC().Format(time.RFC3339Nano)})
		return raw
	}
	var credential struct{ Provider, Token string }
	_ = json.Unmarshal(in.Credentials, &credential)
	switch in.Op {
	case "providers":
		providers := []Provider{}
		for _, id := range []string{"test", "rotate", "retire", "broken", "slow", "invalid", "overflow", "fail"} {
			providers = append(providers, Provider{ID: id, Name: "Test " + id})
		}
		emit(response{Providers: providers})
	case "start":
		emit(response{State: in.Provider + ":initial:" + fixtureSecret, URL: "https://example.com/device", Code: "ABCD-EFGH", Interval: 1})
	case "finish":
		parts := strings.Split(in.State, ":")
		if len(parts) != 3 || parts[2] != fixtureSecret {
			os.Exit(5)
		}
		provider := parts[0]
		if parts[1] == "initial" {
			emit(response{Status: "pending", State: provider + ":ready:" + fixtureSecret, Interval: 1})
			return
		}
		expiry := time.Now().Add(time.Hour)
		if provider == "rotate" || provider == "retire" || provider == "broken" {
			expiry = time.Now().Add(-time.Minute)
		}
		if provider == "invalid" {
			provider = "other-provider"
		}
		emit(response{Status: "connected", Credentials: credentials(provider, fixtureSecret, expiry), Models: []string{"model/one", "model:two"}})
	case "refresh":
		if credential.Token != fixtureSecret {
			os.Exit(6) // A rotated token must not be refreshed again while fresh.
		}
		models := []string{"model/one", "model:two"}
		if credential.Provider == "retire" {
			models = []string{}
		}
		if credential.Provider == "broken" {
			models = []string{"not a model"}
		}
		emit(response{Credentials: credentials(credential.Provider, "rotated-"+fixtureSecret, time.Now().Add(time.Hour)), Models: models})
	case "complete":
		if len(in.Messages) != 1 || in.Messages[0].Role != "user" || in.Messages[0].Content != "hello" || in.Model != "model/one" {
			os.Exit(7)
		}
		switch credential.Provider {
		case "rotate":
			if credential.Token != "rotated-"+fixtureSecret {
				os.Exit(8)
			}
		case "slow":
			_ = os.WriteFile(filepath.Join(dir, "entered"), nil, 0600)
			for {
				if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		case "overflow":
			_, _ = io.Copy(os.Stdout, strings.NewReader(strings.Repeat("x", maxOutput+1)))
			return
		case "fail":
			fmt.Fprint(os.Stdout, fixtureSecret)
			fmt.Fprint(os.Stderr, fixtureSecret)
			os.Exit(9)
		}
		emit(response{Text: "hello from fixture"})
	default:
		os.Exit(10)
	}
}

type fixture struct {
	v               *Vault
	dir, executable string
	key             []byte
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(t.TempDir(), "plans-test-adapter")
	if err := os.Symlink(bin, executable); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "vault")
	key := bytes.Repeat([]byte{0x35}, 32)
	v, err := New(dir, executable, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return fixture{v: v, dir: dir, executable: executable, key: key}
}

// Only accelerate the clock-dependent poll gate. All provider transitions,
// account persistence and credential rotation run through the public API.
func ready(t *testing.T, v *Vault, id string) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	a := v.attempts[id]
	if a == nil {
		t.Fatal("missing attempt")
	}
	a.next = time.Time{}
}

func connect(t *testing.T, f fixture, owner, provider string) Account {
	t.Helper()
	challenge, err := f.v.Start(context.Background(), owner, provider, "Personal")
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"pending", "connected"} {
		ready(t, f.v, challenge.Attempt)
		progress, err := f.v.Finish(context.Background(), owner, challenge.Attempt)
		if err != nil || progress.Status != status {
			t.Fatalf("finish: status %q, error %v", progress.Status, err)
		}
	}
	catalog, err := f.v.List(context.Background(), owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range catalog.Accounts {
		if account.Provider == provider {
			return account
		}
	}
	t.Fatal("connected account absent")
	return Account{}
}

func alias(account Account) string { return "plan:" + account.ID + ":model/one" }

func complete(v *Vault, ctx context.Context, owner string, account Account) (string, error) {
	return v.Complete(ctx, owner, alias(account), []Message{{Role: "user", Content: "hello"}})
}

func calls(t *testing.T, f fixture, op string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(f.executable), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), op+"\n")
}

func TestLifecycleOwnerIsolationAndLocalValidation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	t.Setenv("PLANS_TEST_AMBIENT_SECRET", fixtureSecret)
	challenge, err := f.v.Start(ctx, "alice", "test", "Personal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.Finish(ctx, "bob", challenge.Attempt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign attempt: %v", err)
	}
	progress, err := f.v.Finish(ctx, "alice", challenge.Attempt)
	if err != nil || progress.Status != "pending" || progress.Interval != 1 || calls(t, f, "finish") != 0 {
		t.Fatalf("poll throttling: %+v %v", progress, err)
	}
	for _, status := range []string{"pending", "connected", "connected"} {
		ready(t, f.v, challenge.Attempt)
		progress, err = f.v.Finish(ctx, "alice", challenge.Attempt)
		if err != nil || progress.Status != status {
			t.Fatalf("finish: %+v %v", progress, err)
		}
	}
	if calls(t, f, "finish") != 2 {
		t.Fatal("connected retry invoked provider again")
	}
	catalog, err := f.v.List(ctx, "alice")
	if err != nil || len(catalog.Accounts) != 1 {
		t.Fatalf("catalog: %+v %v", catalog, err)
	}
	a := catalog.Accounts[0]
	public, _ := json.Marshal([]any{challenge, progress, catalog})
	if bytes.Contains(public, []byte(fixtureSecret)) || bytes.Contains(public, []byte("credentials")) || bytes.Contains(public, []byte("state")) {
		t.Fatal("public metadata contains private fields")
	}
	other, err := f.v.List(ctx, "bob")
	if err != nil || len(other.Accounts) != 0 || other.Accounts == nil {
		t.Fatalf("foreign catalog: %+v %v", other, err)
	}
	for name, err := range map[string]error{
		"validate": f.v.Validate(ctx, "bob", alias(a)),
		"rename":   f.v.Rename(ctx, "bob", a.ID, "Stolen"),
		"remove":   f.v.Remove(ctx, "bob", a.ID),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("foreign %s: %v", name, err)
		}
	}
	if text, err := complete(f.v, ctx, "bob", a); !errors.Is(err, ErrNotFound) || text != "" {
		t.Fatalf("foreign completion: %q %v", text, err)
	}
	if err := f.v.Rename(ctx, "alice", a.ID, "Renamed"); err != nil {
		t.Fatal(err)
	}
	text, err := complete(f.v, ctx, "alice", a)
	if err != nil || text != "hello from fixture" {
		t.Fatalf("completion: %q %v", text, err)
	}
	// Local validation must work even when the adapter no longer exists.
	if err := os.Remove(f.executable); err != nil {
		t.Fatal(err)
	}
	if err := f.v.Validate(ctx, "alice", alias(a)); err != nil {
		t.Fatal(err)
	}
	if err := f.v.Validate(ctx, "alice", "plan:"+a.ID+":model:two"); err != nil {
		t.Fatalf("colon model: %v", err)
	}
	if err := f.v.Validate(ctx, "alice", "plan:"+a.ID+":unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown model: %v", err)
	}
	if err := f.v.Remove(ctx, "alice", a.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.v.Validate(ctx, "alice", alias(a)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed plan still usable: %v", err)
	}
}

func TestEncryptedPersistenceAndIntegrity(t *testing.T) {
	f := newFixture(t)
	a := connect(t, f, "alice", "test")
	ctx := context.Background()
	if err := f.v.Rename(ctx, "alice", a.ID, "Saved label"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(f.dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("vault files: %v %v", entries, err)
	}
	path := filepath.Join(f.dir, entries[0].Name())
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{fixtureSecret, "alice", "Saved label", "model/one"} {
		if bytes.Contains(data, []byte(private)) {
			t.Fatal("plaintext stored in vault")
		}
	}
	for path, want := range map[string]os.FileMode{f.dir: 0700, path: 0600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("private file mode: %v %v", info, err)
		}
	}
	_ = f.v.Close()
	reopened, err := New(f.dir, f.executable, f.key)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	catalog, err := reopened.List(ctx, "alice")
	if err != nil || len(catalog.Accounts) != 1 || catalog.Accounts[0].Label != "Saved label" {
		t.Fatalf("restart: %+v %v", catalog, err)
	}
	wrong, err := New(f.dir, f.executable, bytes.Repeat([]byte{0x36}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := wrong.Validate(ctx, "alice", alias(a)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("wrong operator key: %v", err)
	}
	_ = wrong.Close()
	// Copying encrypted bytes to another owner's slot cannot transfer access.
	foreign := filepath.Join(f.dir, fileName("bob", a.ID))
	if err := os.WriteFile(foreign, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Validate(ctx, "bob", alias(a)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("owner binding: %v", err)
	}
	changed := append([]byte{}, data...)
	changed[len(changed)-1] ^= 1
	if err := os.WriteFile(path, changed, 0600); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Validate(ctx, "alice", alias(a)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("modified encrypted record: %v", err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Validate(ctx, "alice", alias(a)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("exposed record: %v", err)
	}
}

func TestRefreshRotationSerializedAndDurable(t *testing.T) {
	f := newFixture(t)
	a := connect(t, f, "alice", "rotate")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if text, err := complete(f.v, context.Background(), "alice", a); err != nil || text != "hello from fixture" {
				t.Errorf("complete: %q %v", text, err)
			}
		}()
	}
	wg.Wait()
	if calls(t, f, "refresh") != 1 {
		t.Fatal("concurrent callers reused stale refresh credentials")
	}
	_ = f.v.Close()
	reopened, err := New(f.dir, f.executable, f.key)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if text, err := complete(reopened, context.Background(), "alice", a); err != nil || text != "hello from fixture" {
		t.Fatalf("restart lost rotation: %q %v", text, err)
	}
	if calls(t, f, "refresh") != 1 {
		t.Fatal("persisted refresh token not reused")
	}
}

func TestRefreshPersistsRotationWhenModelsUnavailable(t *testing.T) {
	for _, provider := range []string{"retire", "broken"} {
		t.Run(provider, func(t *testing.T) {
			f := newFixture(t)
			a := connect(t, f, "alice", provider)
			if text, err := complete(f.v, context.Background(), "alice", a); err == nil || text != "" {
				t.Fatal("completion allowed unavailable refreshed model")
			}
			stored, err := f.v.load("alice", a.ID)
			if err != nil || !bytes.Contains(stored.Credentials, []byte("rotated-"+fixtureSecret)) || len(stored.Models) != 0 {
				t.Fatal("rotation was not persisted fail-closed")
			}
			if calls(t, f, "complete") != 0 {
				t.Fatal("provider completion ran after model removal")
			}
		})
	}
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("adapter did not reach completion")
}

func TestAccountLockCancellationAndRemovalFence(t *testing.T) {
	f := newFixture(t)
	slow := connect(t, f, "alice", "slow")
	fast := connect(t, f, "alice", "test")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { _, err := complete(f.v, ctx, "alice", slow); finished <- err }()
	waitFile(t, filepath.Join(filepath.Dir(f.executable), "entered"))
	check, end := context.WithTimeout(ctx, time.Second)
	defer end()
	if err := f.v.Validate(check, "alice", alias(slow)); err != nil {
		t.Fatalf("model validation blocked by inference: %v", err)
	}
	for name, operation := range map[string]func(context.Context) error{
		"rename": func(ctx context.Context) error { return f.v.Rename(ctx, "alice", slow.ID, "Blocked") },
		"remove": func(ctx context.Context) error { return f.v.Remove(ctx, "alice", slow.ID) },
	} {
		deadline, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
		err := operation(deadline)
		stop()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s did not wait cancellably: %v", name, err)
		}
	}
	deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, err := complete(f.v, deadline, "alice", fast); err != nil {
		t.Fatalf("unrelated account blocked: %v", err)
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("gateway cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled gateway did not stop")
	}
	if err := f.v.Remove(context.Background(), "alice", slow.ID); err != nil {
		t.Fatalf("cancelled waiter left account locked: %v", err)
	}
	if _, err := complete(f.v, context.Background(), "alice", slow); !errors.Is(err, ErrNotFound) {
		t.Fatalf("completion resurrected removed account: %v", err)
	}
}

func TestAttemptBoundsExpiryAndProviderValidation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.v.Start(ctx, "alice", "unsupported", "Personal"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown provider: %v", err)
	}
	if calls(t, f, "start") != 0 {
		t.Fatal("unvalidated provider invoked")
	}
	var first string
	for range maxOwnerAttempts {
		challenge, err := f.v.Start(ctx, "alice", "test", "Personal")
		if err != nil {
			t.Fatal(err)
		}
		first = challenge.Attempt
	}
	if _, err := f.v.Start(ctx, "alice", "test", "Personal"); !errors.Is(err, ErrBusy) {
		t.Fatalf("attempt bound: %v", err)
	}
	if _, err := f.v.Start(ctx, "bob", "test", "Personal"); err != nil {
		t.Fatalf("one owner exhausted another's capacity: %v", err)
	}
	f.v.mu.Lock()
	f.v.attempts[first].expires = time.Now().Add(-time.Second)
	f.v.mu.Unlock()
	if _, err := f.v.Finish(ctx, "alice", first); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired attempt: %v", err)
	}
	if _, err := f.v.Start(ctx, "alice", "test", "Personal"); err != nil {
		t.Fatalf("expired capacity not reclaimed: %v", err)
	}
	challenge, err := f.v.Start(ctx, "charlie", "invalid", "Personal")
	if err != nil {
		t.Fatal(err)
	}
	ready(t, f.v, challenge.Attempt)
	if _, err := f.v.Finish(ctx, "charlie", challenge.Attempt); err != nil {
		t.Fatal(err)
	}
	ready(t, f.v, challenge.Attempt)
	if _, err := f.v.Finish(ctx, "charlie", challenge.Attempt); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("credential provider mismatch: %v", err)
	}
	catalog, err := f.v.List(ctx, "charlie")
	if err != nil || len(catalog.Accounts) != 0 {
		t.Fatal("invalid provider credentials persisted")
	}
}

func TestAliasesAndSanitizedGatewayFailures(t *testing.T) {
	f := newFixture(t)
	a := connect(t, f, "alice", "test")
	for _, model := range []string{
		"other:" + a.ID + ":model/one",
		"plan:../outside:model/one",
		"plan:" + a.ID + ":",
		"plan:" + a.ID + ":model with spaces",
		"plan:" + a.ID + ":" + strings.Repeat("a", 87),
		"plan:" + a.ID + ":model\nname",
	} {
		if err := f.v.Validate(context.Background(), "alice", model); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid alias accepted: %v", err)
		}
	}
	// 42-byte prefix + 86-byte provider model is exactly the 128-byte limit.
	if err := f.v.Validate(context.Background(), "alice", "plan:"+a.ID+":"+strings.Repeat("a", 86)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("maximum-length alias was not parsed: %v", err)
	}
	for _, provider := range []string{"fail", "overflow"} {
		t.Run(provider, func(t *testing.T) {
			a := connect(t, f, "alice", provider)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			text, err := complete(f.v, ctx, "alice", a)
			if !errors.Is(err, ErrUnavailable) || text != "" || strings.Contains(err.Error(), fixtureSecret) {
				t.Fatal("gateway failure was not bounded and sanitized")
			}
		})
	}
}

func TestPrivateDirectoryAndConfiguration(t *testing.T) {
	f := newFixture(t)
	if _, err := New(filepath.Join(t.TempDir(), "invalid"), f.executable, []byte("short")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("operator key length: %v", err)
	}
	if _, err := New(filepath.Join(t.TempDir(), "invalid"), "relative-adapter", f.key); !errors.Is(err, ErrInvalid) {
		t.Fatalf("relative executable: %v", err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir, f.executable, f.key); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("public directory: %v", err)
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(f.dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := New(link, f.executable, f.key); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("symlink directory: %v", err)
	}
}
