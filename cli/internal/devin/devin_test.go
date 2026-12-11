package devin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestCredentialsFileAndEnvironment(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if _, err := LoadCredentials(home, getenv); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v", err)
	}
	if err := SaveCredentials(home, Credentials{OrgID: "org-file", APIKey: "cog_file"}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(CredentialsFile(home)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, %v", info.Mode(), err)
	}
	if c, err := LoadCredentials(home, getenv); err != nil || c.OrgID != "org-file" || c.APIKey != "cog_file" {
		t.Fatalf("from file = %+v, %v", c, err)
	}
	env["DEVIN_API_KEY"] = "cog_env"
	if c, _ := LoadCredentials(home, getenv); c.APIKey != "cog_env" || c.OrgID != "org-file" {
		t.Fatalf("environment did not win: %+v", c)
	}
}

// A refusal says what Devin answered and never the key.
func TestAPIErrorHidesKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"detail":"Forbidden"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	err := New(Credentials{OrgID: "org-x", APIKey: "cog_topsecret", BaseURL: srv.URL}).Check(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("err = %v", err)
	}
}
