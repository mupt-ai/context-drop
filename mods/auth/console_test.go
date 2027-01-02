package auth

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestConsolePinsInput(t *testing.T) {
	for _, tc := range []struct {
		body           string
		status         int
		previous, pins []string
	}{
		{`{"session":"current","previous":[],"pins":["people","a-2"]}`, 200, []string{}, []string{"people", "a-2"}},
		{`{"session":"current","previous":["people"],"pins":[]}`, 200, []string{"people"}, []string{}},
		{`{"session":"previous","previous":[],"pins":[]}`, 409, nil, nil},
		{`{"session":"current","previous":[],"person":"other","pins":[]}`, 400, nil, nil},
		{`{"session":"current","previous":[],"pins":null}`, 400, nil, nil},
		{`{"session":"current","previous":[],"pins":["../people"]}`, 400, nil, nil},
		{`{"session":"current","previous":[],"pins":["auth","auth"]}`, 400, nil, nil},
		{`{"session":"current","previous":[],"pins":["a","b","c","d","e","f","g","h","i"]}`, 400, nil, nil},
		{`{"session":"current","pins":[]}`, 400, nil, nil},
		{`{"session":"current","previous":["auth","auth"],"pins":[]}`, 400, nil, nil},
	} {
		r := httptest.NewRequest("POST", "/auth/console-pins", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		got, status := consolePinsInput(r, "current")
		if status != tc.status || !slices.Equal(got.Previous, tc.previous) || !slices.Equal(got.Pins, tc.pins) {
			t.Errorf("%s: got %d %+v", tc.body, status, got)
		}
	}
}
