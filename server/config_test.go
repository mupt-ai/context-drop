package server

import "testing"

func TestEnvironment(t *testing.T) {
	env := map[string]string{"OWNER_EMAIL": "a@example.org", "DATABASE_URL": "postgres:///org", "GITHUB_CLIENT_ID": "test", "GITHUB_CLIENT_SECRET": "fake"}
	get := func(k string) string { return env[k] }
	for _, v := range []string{"", "http://org.example", "https://u@host", "https://org/path", "https://org?bad", "https://org/#foo"} {
		env["SERVER_URL"] = v
		if _, err := Environment(get); err == nil {
			t.Fatal(v)
		}
	}
	env["SERVER_URL"] = "http://127.0.0.1:8080"
	if c, err := Environment(get); err != nil || c.AllowSignup || len(c.Logins) != 1 {
		t.Fatal(err)
	}
	env["GOOGLE_CLIENT_ID"] = "test"
	if _, err := Environment(get); err == nil {
		t.Fatal("incomplete provider accepted")
	}
}
