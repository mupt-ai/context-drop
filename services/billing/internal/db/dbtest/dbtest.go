// Package dbtest gives tests a database of their own.
package dbtest

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"contextdrop.dev/billing/internal/db"
)

// Open is a database for a test: SQLite, or a fresh Postgres database on the server
// BILLING_TEST_POSTGRES names, as billing's CI job sets.
func Open(t testing.TB) *db.DB {
	t.Helper()
	addr := filepath.Join(t.TempDir(), "billing.db")
	if base := os.Getenv("BILLING_TEST_POSTGRES"); base != "" {
		admin, err := db.Open(base)
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()
		name := fmt.Sprintf("cdbilling_%d", time.Now().UnixNano())
		if _, err := admin.DB.Exec("CREATE DATABASE " + name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if a, err := db.Open(base); err == nil {
				_, _ = a.DB.Exec("DROP DATABASE " + name + " WITH (FORCE)")
				a.Close()
			}
		})
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		addr = u.String()
	}
	d, err := db.Open(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}
