package db

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// freshPostgres is a new, empty database on CONTEXT_DROP_TEST_POSTGRES, dropped when the test ends.
func freshPostgres(t *testing.T) string {
	t.Helper()
	base := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if base == "" {
		t.Skip("CONTEXT_DROP_TEST_POSTGRES is not set")
	}
	admin, err := Open(base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "cdtest_db_" + hex.EncodeToString(b)
	if _, err := admin.DB.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if a, err := Open(base); err == nil {
			_, _ = a.DB.Exec("DROP DATABASE " + name + " WITH (FORCE)")
			a.Close()
		}
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// A schema like the server's: tables, an index, and columns added to them later.
const testSchema = `
CREATE TABLE IF NOT EXISTS a (id TEXT PRIMARY KEY, n INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS a_n ON a(n);
CREATE TABLE IF NOT EXISTS b (id TEXT PRIMARY KEY, a TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS c (org TEXT NOT NULL, name TEXT NOT NULL, PRIMARY KEY (org, name))`

func migrateTest(d *DB) error {
	return d.Migrating(func(m Migration) error {
		if err := m.Exec(testSchema); err != nil {
			return err
		}
		for _, col := range []string{"x", "y", "z"} {
			if err := m.AddColumn("b", col, "TEXT NOT NULL DEFAULT ''"); err != nil {
				return fmt.Errorf("add b.%s: %w", col, err)
			}
		}
		return nil
	})
}

// Servers that start together on a new database all migrate it, and none of them fails.
func TestServersMigratingAtOnceAllSucceed(t *testing.T) {
	addr := freshPostgres(t)
	const servers = 8
	var wg sync.WaitGroup
	errs := make(chan error, servers)
	start := make(chan struct{})
	for range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := Open(addr)
			if err != nil {
				errs <- err
				return
			}
			defer d.Close()
			<-start
			errs <- migrateTest(d)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a server failed to migrate: %v", err)
		}
	}
	d, err := Open(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var cols int
	if err := d.QueryRow(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'b'`).Scan(&cols); err != nil || cols != 5 {
		t.Fatalf("b has %d columns (%v), want 5", cols, err)
	}
	// The lock is let go: another migration runs straight after.
	if err := migrateTest(d); err != nil {
		t.Fatal(err)
	}
}

// A server allowed one connection (CONTEXT_DROP_DATABASE_CONNS=1) migrates on the one that holds the lock.
func TestMigratingWithOneConnection(t *testing.T) {
	d, err := Open(freshPostgres(t))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.SetMaxOpenConns(1)
	done := make(chan error, 1)
	go func() { done <- migrateTest(d) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("migrating with one connection never finished")
	}
}

func TestMigratingOnSQLite(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for range 2 {
		if err := migrateTest(d); err != nil {
			t.Fatal(err)
		}
	}
}
