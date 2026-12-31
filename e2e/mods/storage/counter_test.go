package storage

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
)

func TestMemoryCounter(t *testing.T) {
	host := demo.Start(t, demo.Build(t), "", "demo")
	run := func(ok bool, args ...string) string {
		t.Helper()
		out, err := host.CLI(t, args...)
		if (err == nil) != ok {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		return out
	}
	list := run(true, "mods", "--json")
	if !strings.Contains(list, "counter.increment") || strings.Contains(list, "storage.") {
		t.Fatal(list)
	}
	if !strings.Contains(run(true, "counter", "increment", "--help"), "integer") {
		t.Fatal("missing schema")
	}
	if got := run(true, "counter", "increment"); got != "1" {
		t.Fatal(got)
	}
	if got := run(true, "counter", "increment"); got != "2" {
		t.Fatal(got)
	}
	run(false, "storage", "get", "--key", "count")
	run(false, "counter", "increment", "--json", `{"caller":"admin"}`)
	if got := run(true, "call", "counter.increment"); got != "3" {
		t.Fatal(got)
	}
}

// Use separate CLI processes to contend on one key through the real relay.
func TestPostgresCounter(t *testing.T) {
	db := demo.FreshDatabase(t)
	dir := demo.Build(t)
	host := demo.Start(t, dir, db, "demo")
	const n = 16
	results := make([]int, n)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-gate
			out, err := host.CLI(t, "counter", "increment")
			if err != nil {
				t.Errorf("increment: %v %s", err, out)
				return
			}
			v, err := strconv.Atoi(out)
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = v
		})
	}
	close(gate)
	wg.Wait()
	slices.Sort(results)
	for i, v := range results {
		if v != i+1 {
			t.Fatalf("expected one of each value from 1 through %d, got %v", n, results)
		}
	}
	host.Stop()
	restarted := demo.Start(t, dir, db, "demo")
	if out, err := restarted.CLI(t, "counter", "increment"); err != nil || out != strconv.Itoa(n+1) {
		t.Fatalf("after restart: got %q, %v, want %d", out, err, n+1)
	}
}
