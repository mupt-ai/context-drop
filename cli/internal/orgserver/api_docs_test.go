package orgserver

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The API reference is generated from docs/openapi.json, so it lists the calls the server answers.
func TestTheAPIReferenceListsEveryCall(t *testing.T) {
	source, err := os.ReadFile("api.go")
	if err != nil {
		t.Fatal(err)
	}
	var served []string
	for _, m := range regexp.MustCompile(`HandleFunc\("([A-Z]+ /v1/[^"]+)"`).FindAllStringSubmatch(string(source), -1) {
		served = append(served, m[1])
	}
	data, err := os.ReadFile("../../../docs/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	var told []string
	for path, calls := range spec.Paths {
		for method := range calls {
			told = append(told, strings.ToUpper(method)+" "+path)
		}
	}
	slices.Sort(served)
	slices.Sort(told)
	if len(served) == 0 || !slices.Equal(served, told) {
		t.Errorf("the server answers %q; docs/openapi.json lists %q", served, told)
	}
}
