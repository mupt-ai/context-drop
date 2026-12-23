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
	"contextdrop.dev/context-drop/internal/mods"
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

func TestStorageLimits(t *testing.T) {
	databases(t, func(t *testing.T, d *db.DB) {
		s := openStore(t, d)
		set := func(org, mod, key, value string, ttl time.Duration) error {
			_, _, err := s.KV(org, mod, "set", key, json.RawMessage(value), nil, ttl)
			return err
		}
		ok := func(what string, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
		refused := func(what string, err error, want string) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: %v, want %q", what, err, want)
			}
		}
		// leave records that a mod stores all but free bytes of limit, without writing them all.
		leave := func(org, mod string, limit, free int) {
			t.Helper()
			_, err := d.Exec(`INSERT INTO mod_kv_size VALUES (?, ?, ?) ON CONFLICT (org, mod) DO UPDATE SET bytes = excluded.bytes`, org, mod, limit-free)
			ok("record a size", err)
		}
		// together has six writers at once, and returns how many got their value in.
		together := func(write func(i int) error) int {
			var wg sync.WaitGroup
			var stored atomic.Int32
			for i := range 6 {
				wg.Go(func() {
					if write(i) == nil {
						stored.Add(1)
					}
				})
			}
			wg.Wait()
			return int(stored.Load())
		}

		// What a mod is said to store is the bytes of its keys and values, through every kind of write.
		ok("set", set("sized", "board", "a", text(100), 0))
		ok("set again", set("sized", "board", "a", text(50), 0))
		ok("letters of two bytes", set("sized", "board", "é", `"éé"`, 0))
		ok("set", set("sized", "board", "gone", text(100), 0))
		ok("delete", set("sized", "board", "gone", `null`, 0))
		ok("delete what is not there", set("sized", "board", "never", `null`, 0))
		if said, err := s.Stored("sized"); err != nil || said["board"] != 1+50+2+6 {
			t.Fatalf("stored = %v, %v; want 59", said, err)
		}

		refused("a value over 1 MB", set("acme", "board", "k", text(1<<20+1), 0), "1 MB")

		// Writers of different keys at once get only the space that is left.
		leave("acme", "board", mods.StoreLimit, 200)
		if n := together(func(i int) error { return set("acme", "board", "w"+strconv.Itoa(i), text(98), 0) }); n != 2 {
			t.Fatalf("%d values of 100 bytes fit in a mod's last 200", n)
		}
		refused("a full mod", set("acme", "board", "more", `1`, 0), "50 MB")
		ok("another mod of the org", set("acme", "lock", "k", `1`, 0))
		ok("the same mod of another org", set("other", "board", "k", `1`, 0))
		// So do mods writing for the first time, of the space their org has left.
		leave("new", "bench", mods.OrgStoreLimit, 200)
		if n := together(func(i int) error { return set("new", "mod"+strconv.Itoa(i), "k", text(99), 0) }); n != 2 {
			t.Fatalf("%d mods' first 100 bytes fit in an org's last 200", n)
		}
		refused("a full org", set("new", "lock", "more", `1`, 0), "100 MB")

		// An org that is over can still write what takes no more space.
		ok("set", set("over", "lock", "k", text(100), 0))
		leave("over", "bench", mods.OrgStoreLimit, 0)
		refused("more in an org that is over", set("over", "lock", "k", text(101), 0), "100 MB")
		ok("a smaller value in an org that is over", set("over", "lock", "k", text(99), 0))

		// What another of the org's mods stored makes room once it expires.
		ok("set", set("stale", "board", "k", `1`, time.Millisecond))
		leave("stale", "board", mods.OrgStoreLimit, 0)
		time.Sleep(5 * time.Millisecond)
		ok("an org full of expired values", set("stale", "lock", "k", `1`, 0))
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
			// While a release rolls out, a server from before sizes were kept still writes.
			if _, err := s.db.Exec(`INSERT INTO mod_kv (org, mod, key, value) VALUES ('acme', 'late', 'a', '"123"'), ('acme', 'late', 'b', '1')`); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.KV("acme", "late", "set", "a", json.RawMessage(`null`), nil, 0); err != nil {
				t.Fatal(err)
			}
			if stored, err := s.Stored("acme"); err != nil || stored["late"] != int64(len(`b1`)) {
				t.Fatalf("stored = %v, %v; want 2 for late", stored, err)
			}
		}
	})
}
