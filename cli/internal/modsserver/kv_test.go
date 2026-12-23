package modsserver

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/db"
)

// databases runs fn on an empty SQLite database, and on a Postgres one when CONTEXT_DROP_TEST_POSTGRES
// names a server: the two order text and lock rows differently.
func databases(t *testing.T, fn func(t *testing.T, d *db.DB)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, openTestDB(t, "mods.db")) })
	t.Run("postgres", func(t *testing.T) {
		base := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
		if base == "" {
			t.Skip("CONTEXT_DROP_TEST_POSTGRES is not set")
		}
		admin, err := db.Open(base)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { admin.Close() })
		b := make([]byte, 6)
		_, _ = rand.Read(b)
		name := "cdtest_mods_" + hex.EncodeToString(b)
		if _, err := admin.DB.Exec("CREATE DATABASE " + name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.DB.Exec("DROP DATABASE " + name + " WITH (FORCE)") })
		u, _ := url.Parse(base)
		u.Path = "/" + name
		d, err := db.Open(u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		fn(t, d)
	})
}

func openStore(t *testing.T, d *db.DB) *Store {
	t.Helper()
	s, err := OpenStore(d)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// put sets a key of acme's board mod, and get reads one.
func put(t *testing.T, s *Store, key, value string, ttl time.Duration) {
	t.Helper()
	if _, _, err := s.KV("acme", "board", "set", key, json.RawMessage(value), nil, ttl); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
}

func get(t *testing.T, s *Store, key string) string {
	t.Helper()
	v, _, err := s.KV("acme", "board", "get", key, nil, nil, 0)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	return string(v)
}

func listed(t *testing.T, s *Store, in KVList) string {
	t.Helper()
	entries, err := s.ListKV("acme", "board", in)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, e := range entries {
		keys = append(keys, e.Key)
	}
	return strings.Join(keys, " ")
}

func text(bytes int) string { return `"` + strings.Repeat("x", bytes-2) + `"` }

func TestAnExpiredValueReadsAsAbsent(t *testing.T) {
	databases(t, func(t *testing.T, d *db.DB) {
		s := openStore(t, d)
		put(t, s, "claim", `"a"`, time.Millisecond)
		put(t, s, "kept", `"a"`, time.Millisecond)
		put(t, s, "kept", `"b"`, 0) // a write without a ttl keeps the value
		put(t, s, "later", `"a"`, time.Hour)
		time.Sleep(5 * time.Millisecond)

		if v := get(t, s, "claim"); v != "" {
			t.Fatalf("expired value = %s", v)
		}
		if got := listed(t, s, KVList{}); got != "kept later" {
			t.Fatalf("listed %q", got)
		}
		if _, ok, err := s.KV("acme", "board", "cas", "claim", json.RawMessage(`"b"`), json.RawMessage(`"a"`), 0); err != nil || ok {
			t.Fatalf("cas matched the expired value: %v, %v", ok, err)
		}
		if _, ok, err := s.KV("acme", "board", "cas", "claim", json.RawMessage(`"b"`), nil, 0); err != nil || !ok {
			t.Fatalf("cas on an expired key as absent: %v, %v", ok, err)
		}
		if v := get(t, s, "claim"); v != `"b"` {
			t.Fatalf("value written over an expired one = %s", v)
		}
	})
}

func TestListPagesAPrefixInByteOrder(t *testing.T) {
	databases(t, func(t *testing.T, d *db.DB) {
		s := openStore(t, d)
		for _, k := range []string{"a/2", "a-1", "a/10", "a/é", "a", "a0", "B", "a/B", "a/a"} {
			put(t, s, k, `1`, 0)
		}
		if _, _, err := s.KV("other", "board", "set", "a/3", json.RawMessage(`1`), nil, 0); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			in   KVList
			want string
		}{
			{KVList{}, "B a a-1 a/10 a/2 a/B a/a a/é a0"},
			{KVList{Prefix: "a/"}, "a/10 a/2 a/B a/a a/é"},
			{KVList{Prefix: "a/", Limit: 2}, "a/10 a/2"},
			{KVList{Prefix: "a/", Limit: 2, After: "a/2"}, "a/B a/a"},
			{KVList{Prefix: "a/", Limit: 2, Reverse: true}, "a/é a/a"},
			{KVList{Prefix: "a/", Reverse: true, After: "a/a"}, "a/B a/2 a/10"},
		} {
			if got := listed(t, s, tc.in); got != tc.want {
				t.Errorf("list %+v = %q, want %q", tc.in, got, tc.want)
			}
		}
		if _, err := s.ListKV("acme", "board", KVList{Limit: kvListMax + 1}); err == nil {
			t.Error("a page over the maximum was allowed")
		}
	})
}

func TestAModStoresAtMostItsLimit(t *testing.T) {
	databases(t, func(t *testing.T, d *db.DB) {
		s := openStore(t, d)
		// Many writers of different keys at once: only as many as fit get in.
		var stored atomic.Int32
		var wg sync.WaitGroup
		for i := range 14 {
			wg.Go(func() {
				if _, ok, err := s.KV("acme", "board", "set", "k"+strconv.Itoa(i), json.RawMessage(text(1<<20)), nil, 0); err == nil && ok {
					stored.Add(1)
				}
			})
		}
		wg.Wait()
		if stored.Load() != 9 { // nine and their keys; a tenth is over by its key
			t.Fatalf("%d values of 1 MB were stored in 10 MB", stored.Load())
		}
		if _, _, err := s.KV("acme", "board", "set", "more", json.RawMessage(text(2<<20)), nil, 0); err == nil || !strings.Contains(err.Error(), "10 MB") {
			t.Fatalf("a write past the limit: %v", err)
		}
		// Another org's mod of the same name has its own space.
		if _, _, err := s.KV("other", "board", "set", "k", json.RawMessage(text(2<<20)), nil, 0); err != nil {
			t.Fatal(err)
		}
		// Writing over a value and deleting one give their space back.
		for _, k := range strings.Fields(listed(t, s, KVList{})) {
			put(t, s, k, `null`, 0)
		}
		put(t, s, "big", text(9<<20), 0)
		put(t, s, "big", text(9<<20), 0)
		put(t, s, "big", text(8<<20), time.Millisecond)
		time.Sleep(5 * time.Millisecond)
		// So does an expired one, before it is swept.
		put(t, s, "next", text(9<<20), 0)
		// Text counts in bytes, not characters.
		if _, _, err := s.KV("acme", "accents", "set", "a", json.RawMessage(`"`+strings.Repeat("é", 3<<20)+`"`), nil, 0); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.KV("acme", "accents", "set", "b", json.RawMessage(text(5<<20)), nil, 0); err == nil {
			t.Fatal("6 MB of two-byte letters and 5 MB more fit in 10 MB")
		}
	})
}

func TestSweepDeletesOnlyWhatExpired(t *testing.T) {
	databases(t, func(t *testing.T, d *db.DB) {
		s := openStore(t, d)
		put(t, s, "old", `1`, time.Millisecond)
		put(t, s, "later", `1`, time.Hour)
		put(t, s, "kept", `1`, 0)
		if _, _, err := s.KV("other", "lock", "set", "old", json.RawMessage(`1`), nil, time.Millisecond); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		if n, err := s.SweepKV(t.Context()); err != nil || n != 2 {
			t.Fatalf("swept %d, %v; want 2", n, err)
		}
		var left int
		if err := d.QueryRow(`SELECT COUNT(*) FROM mod_kv`).Scan(&left); err != nil || left != 2 {
			t.Fatalf("%d rows left, %v; want 2", left, err)
		}
	})
}

// A database from before values could expire keeps its data, for good, and what is there counts.
func TestDataFromBeforeExpiryIsKeptAndCounted(t *testing.T) {
	databases(t, func(t *testing.T, d *db.DB) {
		if err := d.Migrate(`CREATE TABLE mod_kv (org TEXT NOT NULL, mod TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY (org, mod, key))`); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`INSERT INTO mod_kv VALUES ('acme', 'board', 'old', ?)`, text(9<<20)); err != nil {
			t.Fatal(err)
		}
		// Copied to a mods service's own database, and upgraded in place.
		copied := openStore(t, openTestDB(t, "copied.db"))
		if n, err := copied.MigrateFrom(t.Context(), d); err != nil || n != 1 {
			t.Fatalf("copied %d rows, %v", n, err)
		}
		for _, s := range []*Store{copied, openStore(t, d)} {
			if got := get(t, s, "old"); len(got) != 9<<20 {
				t.Fatalf("old value has %d bytes", len(got))
			}
			if _, _, err := s.KV("acme", "board", "set", "new", json.RawMessage(text(2<<20)), nil, 0); err == nil {
				t.Fatal("what was already stored did not count toward the limit")
			}
		}
	})
}
