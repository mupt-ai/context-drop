package orgtest

import (
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/api/orgserver/orgtest/workertransport"
	"contextdrop.dev/context-drop/internal/hires"
)

type FakeWorker = workertransport.FakeWorker
type WorkerTurn = workertransport.WorkerTurn

const WorkerSecret = workertransport.WorkerSecret

func NewFakeWorker(t *testing.T, post, read string) *FakeWorker {
	return workertransport.NewFakeWorker(t, post, read)
}

var fakeWorkers sync.Map

// NewAgents creates a hires.Ext backed by a FakeWorker.
func NewAgents(t *testing.T, postTool, readTool string) *hires.Ext {
	t.Helper()
	w := NewFakeWorker(t, postTool, readTool)
	fakeWorkers.Store(w.URL, w)
	return &hires.Ext{
		Every:       20 * time.Millisecond,
		Retry:       20 * time.Millisecond,
		Worker:      w.URL,
		WorkerToken: WorkerSecret,
		E2BKey:      "e2b-server-key",
	}
}

func FakeWorkerOf(t *testing.T, ext *hires.Ext) *FakeWorker {
	t.Helper()
	w, ok := fakeWorkers.Load(ext.Worker)
	if !ok {
		t.Fatalf("no stand-in worker at %s", ext.Worker)
	}
	return w.(*FakeWorker)
}

type WorkerImage = workertransport.WorkerImage
