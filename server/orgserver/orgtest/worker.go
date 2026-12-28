package orgtest

import (
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/server/hires"
	"contextdrop.dev/context-drop/server/orgserver/workertest"
)

var fakeWorkers sync.Map // by URL

// NewAgents creates a hires.Ext backed by a fake worker, which FakeWorkerOf returns.
func NewAgents(t *testing.T, postTool, readTool string) *hires.Ext {
	t.Helper()
	w := workertest.NewFakeWorker(t, postTool, readTool)
	fakeWorkers.Store(w.URL, w)
	return &hires.Ext{
		Every:       20 * time.Millisecond,
		Retry:       20 * time.Millisecond,
		Worker:      w.URL,
		WorkerToken: workertest.WorkerSecret,
		E2BKey:      "e2b-server-key",
	}
}

func FakeWorkerOf(t *testing.T, ext *hires.Ext) *workertest.FakeWorker {
	t.Helper()
	w, ok := fakeWorkers.Load(ext.Worker)
	if !ok {
		t.Fatalf("no stand-in worker at %s", ext.Worker)
	}
	return w.(*workertest.FakeWorker)
}
