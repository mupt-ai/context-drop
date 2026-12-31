package harness

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// FreshDatabase provisions and cleans up a disposable database for one test.
func FreshDatabase(t *testing.T) string {
	t.Helper()
	base := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if base == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to run with Postgres")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("expected a Postgres test URL")
	}
	name := "cd_test_native_" + strings.ToLower(rand.Text())
	u.Path = "/" + name
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil || cfg.Database != name {
		t.Fatal("cannot select isolated test database")
	}
	admin, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })
	if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	return u.String()
}
