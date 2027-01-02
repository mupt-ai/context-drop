package auth

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestConsolePinsInput(t *testing.T) {
	for _, tc := range []struct {
		body   string
		status int
		pins   []string
	}{
		{`{"session":"current","pins":["people","a-2"]}`, 200, []string{"people", "a-2"}},
		{`{"session":"current","pins":[]}`, 200, []string{}},
		{`{"session":"previous","pins":[]}`, 409, nil},
		{`{"session":"current","person":"other","pins":[]}`, 400, nil},
		{`{"session":"current","pins":null}`, 400, nil},
		{`{"session":"current","pins":["../people"]}`, 400, nil},
		{`{"session":"current","pins":["auth","auth"]}`, 400, nil},
		{`{"session":"current","pins":["a","b","c","d","e","f","g","h","i"]}`, 400, nil},
	} {
		r := httptest.NewRequest("POST", "/auth/console-pins", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		if pins, status := consolePinsInput(r, "current"); status != tc.status || !slices.Equal(pins, tc.pins) {
			t.Errorf("%s: got %d %v", tc.body, status, pins)
		}
	}
}
