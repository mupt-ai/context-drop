package runner

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/hires/internal/workerkey"
)

func TestRelayHandoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	old, next := "cda_"+strings.Repeat("a", 43), "cda_"+strings.Repeat("b", 43)
	if err := workerkey.Replace(path, old); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer " + old:
			if err := workerkey.Replace(path, next); err != nil {
				t.Error(err)
			}
			w.WriteHeader(401)
		case "Bearer " + next:
			fmt.Fprint(w, `{"op":"result","result":true}`)
		default:
			t.Error("unexpected credential")
		}
	}))
	defer s.Close()
	relay := fileRelay{t.Context(), s.URL, path}
	if _, err := relay.Invoke("hires.finish", nil); err != nil {
		t.Fatal(err)
	}
}
