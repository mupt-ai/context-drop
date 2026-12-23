package modsserver

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	if in.Limit == 0 {
		in.Limit = 100
	}
	page, err := s.ListKV("acme", "board", in)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, e := range page.Entries {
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

// fill stores MB values of 1 MB each for a mod, one row at a time, past the checks KV makes.
func fill(t *testing.T, d *db.DB, org, mod string, mb int, expires time.Time) {
	t.Helper()
	var at int64
	if !expires.IsZero() {
		at = expires.UnixMilli()
	}
	for i := range mb {
		if _, err := d.Exec(`INSERT INTO mod_kv (org, mod, key, value, expires_at) VALUES (?, ?, ?, ?, ?)`, org, mod, fmt.Sprintf("%03d", i), text(1<<20-3), at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(sizeUncounted); err != nil {
		t.Fatal(err)
	}
}

func TestStorageLimits(t *testing.T) {
	databases(t, func(t *testing.T, d *db.DB) {
		s := openStore(t, d)
		set := func(org, mod, key, value string) error {
			_, _, err := s.KV(org, mod, "set", key, json.RawMessage(value), nil, 0)
			return err
		}
		refused := func(what string, err error, want string) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: %v, want %q", what, err, want)
			}
		}
		refused("a value over 1 MB", set("acme", "board", "k", text(1<<20+1)), "1 MB")

		// Many writers of different keys at once get only the space that is left: 2 MB, for 2 values.
		fill(t, d, "acme", "board", 48, time.Time{})
		var stored atomic.Int32
		var wg sync.WaitGroup
		for i := range 6 {
			wg.Go(func() {
				if set("acme", "board", "w"+strconv.Itoa(i), text(1<<20-2)) == nil {
					stored.Add(1)
				}
			})
		}
		wg.Wait()
		if stored.Load() != 2 {
			t.Fatalf("%d of 6 values fit in the last 2 MB", stored.Load())
		}
		refused("a full mod", set("acme", "board", "more", `1`), "50 MB")
		// Writing over a value and deleting one do not need, or give back, their space.
		put(t, s, "000", text(1<<20-3), 0)
		put(t, s, "000", `null`, 0)
		put(t, s, "new", text(1<<20-3), 0)
		// Text counts in bytes, not characters.
		put(t, s, "new", `null`, 0)
		refused("two-byte letters", set("acme", "board", "é", `"`+strings.Repeat("é", 1<<19-1)+`"`), "50 MB")

		// The org's other mods have what is left of 100 MB, and another org its own.
		fill(t, d, "acme", "lock", 50, time.Now().Add(-time.Second))
		fill(t, d, "acme", "land", 1, time.Time{})
		if err := set("acme", "land", "k", text(1<<20)); err != nil {
			t.Fatalf("an org full of expired values: %v", err)
		}
		fill(t, d, "acme", "bench", 48, time.Time{})
		refused("a full org", set("acme", "land", "k2", text(1<<20)), "100 MB")
		if err := set("other", "land", "k2", text(1<<20)); err != nil {
			t.Fatal(err)
		}

		// An org that is over, as one from before the limits may be, can still write what takes no more space.
		fill(t, d, "over", "lock", 101, time.Time{})
		refused("more in an org that is over", set("over", "board", "k", `1`), "100 MB")
		if err := set("over", "lock", "000", `"released"`); err != nil {
			t.Fatalf("a smaller value in an org that is over: %v", err)
		}
		// Mods writing for the first time, at once, also get only the space that is left.
		fill(t, d, "new", "bench", 99, time.Time{})
		stored.Store(0)
		for i := range 6 {
			wg.Go(func() {
				if set("new", "mod"+strconv.Itoa(i), "k", text(1<<20-1)) == nil {
					stored.Add(1)
				}
			})
		}
		wg.Wait()
		if stored.Load() != 1 {
			t.Fatalf("%d of 6 mods' first values fit in the org's last 1 MB", stored.Load())
		}

		// What each mod is said to store is what it does.
		said, err := s.Stored("acme")
		if err != nil {
			t.Fatal(err)
		}
		for _, mod := range []string{"board", "lock", "land", "bench"} {
			var bytes int64
			if err := d.QueryRow(`SELECT COALESCE(SUM(OCTET_LENGTH(key) + OCTET_LENGTH(value)), 0) FROM mod_kv WHERE org = 'acme' AND mod = ?`, mod).Scan(&bytes); err != nil {
				t.Fatal(err)
			}
			if said[mod] != bytes {
				t.Errorf("%s is said to store %d bytes, and stores %d", mod, said[mod], bytes)
			}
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
		if _, err := d.Exec(`INSERT INTO mod_kv VALUES ('acme', 'board', 'old', '"kept"')`); err != nil {
			t.Fatal(err)
		}
		// Copied to a mods service's own database, and upgraded in place.
		copied := openStore(t, openTestDB(t, "copied.db"))
		if n, err := copied.MigrateFrom(t.Context(), d); err != nil || n != 1 {
			t.Fatalf("copied %d rows, %v", n, err)
		}
		for _, s := range []*Store{copied, openStore(t, d)} {
			if v := get(t, s, "old"); v != `"kept"` {
				t.Fatalf("old value = %s", v)
			}
			if stored, err := s.Stored("acme"); err != nil || stored["board"] != int64(len(`old"kept"`)) {
				t.Fatalf("stored = %v, %v", stored, err)
			}
		}
	})
}
