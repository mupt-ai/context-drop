package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Trace is a structured, ordered recording of calls and events across the live multi-binary stack
// written under cli/internal/e2e/testdata/trace-*.json for showcase replay.
type Trace struct {
	Scenario    string       `json:"scenario"`
	Description string       `json:"description"`
	Services    []string     `json:"services"`
	Events      []TraceEvent `json:"events"`
}

// TraceEvent is one observed call, state transition, or delivery in a scenario trace.
type TraceEvent struct {
	Seq     int            `json:"seq"`
	AtMs    int64          `json:"at_ms"`
	Phase   string         `json:"phase"`
	Actor   string         `json:"actor"`
	Target  string         `json:"target"`
	Action  string         `json:"action"`
	Method  string         `json:"method,omitempty"`
	Path    string         `json:"path,omitempty"`
	Status  string         `json:"status"`
	Summary string         `json:"summary"`
	Detail  map[string]any `json:"detail,omitempty"`
}

type traceRecorder struct {
	mu      sync.Mutex
	started time.Time
	trace   Trace
}

func newTraceRecorder(scenario, description string, services []string) *traceRecorder {
	return &traceRecorder{
		started: time.Now(),
		trace: Trace{
			Scenario:    scenario,
			Description: description,
			Services:    services,
			Events:      []TraceEvent{},
		},
	}
}

func (r *traceRecorder) record(ev TraceEvent) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ev.Seq = len(r.trace.Events) + 1
	ev.AtMs = time.Since(r.started).Milliseconds()
	r.trace.Events = append(r.trace.Events, ev)
}

func (r *traceRecorder) snapshot() Trace {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.trace
	out.Events = append([]TraceEvent(nil), r.trace.Events...)
	return out
}

// persist writes the trace JSON to testdata/<filename> when CONTEXT_DROP_WRITE_TRACES=1 or when the
// file does not yet exist, and validates that the recorded trace serializes cleanly.
func (r *traceRecorder) persist(t *testing.T, filename string) {
	t.Helper()
	snap := r.snapshot()
	if len(snap.Events) == 0 {
		t.Fatalf("trace %s recorded 0 events", filename)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		t.Fatalf("marshal trace %s: %v", filename, err)
	}
	raw := buf.Bytes()
	path := filepath.Join("testdata", filename)
	writeFile := os.Getenv("CONTEXT_DROP_WRITE_TRACES") == "1"
	if !writeFile {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			writeFile = true
		}
	}
	if writeFile {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir testdata: %v", err)
		}
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatalf("write trace %s: %v", path, err)
		}
	}
}
