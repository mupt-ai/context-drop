package orgserver

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// apiCalls are the API's own calls, as registerAPI names them.
func apiCalls(t *testing.T) (calls []string) {
	t.Helper()
	source, err := os.ReadFile("api.go")
	requiretest.NoError(t, err)
	for _, m := range regexp.MustCompile(`"([A-Z]+ /v1/[^"]+)":`).FindAllStringSubmatch(string(source), -1) {
		calls = append(calls, m[1])
	}
	requiretest.That(t, len(calls) > 0, "found none of the API's calls")
	return calls
}

// The API reference is generated from docs/openapi.json, which lists the API's own calls, and docs/api.mdx the ones
// that are the console's.
func TestTheAPIReferenceListsEveryCall(t *testing.T) {
	data, err := os.ReadFile("../../../docs/openapi.json")
	requiretest.NoError(t, err)
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	requiretest.NoError(t, json.Unmarshal(data, &spec))
	var told []string
	for path, calls := range spec.Paths {
		for method := range calls {
			told = append(told, strings.ToUpper(method)+" "+path)
		}
	}
	served := apiCalls(t)
	slices.Sort(served)
	slices.Sort(told)
	requiretest.Slice(t, told, served)

	page, err := os.ReadFile("../../../docs/api.mdx")
	requiretest.NoError(t, err)
	for _, route := range consoleRoutes {
		method, path, _ := strings.Cut(route.api, " ")
		row := regexp.MustCompile("(?m)^\\| `" + regexp.QuoteMeta(path) + "` \\|.*$").FindString(string(page))
		if !strings.Contains(row, "`"+method+"`") {
			t.Errorf("docs/api.mdx does not list %s", route.api)
		}
	}
}
