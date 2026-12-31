package files

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/files/api"
)

type local struct{ modkit.Context }

func (local) Caller() modkit.Identity { return modkit.Identity{Namespace: "org", ID: "person:a"} }
func (local) Self() modkit.Identity {
	return modkit.Identity{Namespace: "org", ID: "files", Provider: true}
}

func TestRejectBeforeStorage(t *testing.T) {
	if _, err := modkit.Define(Mod()); err != nil {
		t.Fatal(err)
	}
	for _, in := range []api.UploadInput{
		{Name: "../x", To: "agent:b", Data: "YQ=="},
		{Name: "a\\b", To: "agent:b", Data: "YQ=="},
		{Name: "a\x00b", To: "agent:b", Data: "YQ=="},
		{Name: strings.Repeat("é", 128), To: "agent:b", Data: "YQ=="},
		{Name: "x", To: "group:bad", Data: "YQ=="},
		{Name: "x", To: "all", Data: "YQ=="},
	} {
		_, err := upload(local{}, in)
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != "invalid_input" {
			t.Errorf("%q %q: %v", in.Name, in.To, err)
		}
	}
}

func TestBase64Limits(t *testing.T) {
	for _, data := range []string{"", "YQ", "YQ==\n", "YR==", "****", base64.StdEncoding.EncodeToString(make([]byte, api.MaxBytes+1))} {
		if _, err := decode(data); err == nil {
			t.Errorf("accepted invalid input of length %d", len(data))
		}
	}
	for _, n := range []int{1, api.MaxBytes} {
		if b, err := decode(base64.StdEncoding.EncodeToString(make([]byte, n))); err != nil || len(b) != n {
			t.Fatal(n, err)
		}
	}
}
