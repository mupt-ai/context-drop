package agents

import (
	"context"
	"sync"
	"time"
)

// PaneCache keeps what rex said about its panes from one scan to the next, so that a daemon listing
// agents every few seconds does not run rex once for every block each time: reading every pane is one
// rex call per session and one per block.
//
// A process stays in the pane it started in for as long as it runs, so a pane found for an agent
// holds while the process does. The cache keeps the process each pane runs (its shell, or the
// command the pane was opened with) by PID and start time, and finds an agent by walking up its
// parents to one of them, as a fresh read would. A pane's process that has since ended, or a PID
// now held by another process, no longer matches. An agent the cache does not place is looked up by
// reading every pane again; one that read placed in no pane is not looked up again until Every has
// passed, when every pane is read again anyway, so windows and labels that changed show then.
//
// Use it only to list agents. Typing into a pane, reading its screen and closing it read every
// pane afresh (an Env without Panes).
type PaneCache struct {
	// Every is how long a read of every pane is used before it is read again (default 1m).
	Every time.Duration
	now   func() time.Time

	mu    sync.Mutex
	read  time.Time        // when every pane was last read afresh; zero before the first read
	whole bool             // rex answered for every pane then
	panes map[int]paneProc // the processes rex reported for each pane, by PID
	none  map[procKey]bool // agents placed in no pane since read
}

type paneProc struct {
	start time.Time
	loc   Location
}

type procKey struct {
	pid   int
	start time.Time
}

// NewPaneCache returns an empty cache that reads every pane at most once a minute, unless an agent
// it cannot place appears.
func NewPaneCache() *PaneCache { return &PaneCache{} }

const paneCacheEvery = time.Minute

func (c *PaneCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *PaneCache) every() time.Duration {
	if c.Every > 0 {
		return c.Every
	}
	return paneCacheEvery
}

// locate finds the rex pane pid runs in, reading every pane only when the cache cannot say.
func (c *PaneCache) locate(ctx context.Context, env *Env, pid int) (Location, bool) {
	procs, _ := env.Procs(ctx)
	p, known := procs[pid]
	if !known {
		// Without its start time nothing can be kept about it: look it up as a fresh read would.
		return ancestorPane(ctx, env, pid, env.rexPanes(ctx))
	}
	key := procKey{pid, p.Start}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.read.IsZero() || c.clock().Sub(c.read) >= c.every() {
		if !c.refresh(ctx, env, procs) {
			return Location{}, false
		}
	}
	if loc, ok := c.walk(procs, pid); ok {
		return loc, true
	}
	if c.none[key] {
		return Location{}, false
	}
	// Nothing known places it: a pane opened since the last read, or an agent outside rex. Rex is
	// read at most once an Env, so other agents this scan cannot place cost nothing more.
	if !c.refresh(ctx, env, procs) {
		return Location{}, false
	}
	if loc, ok := c.walk(procs, pid); ok {
		return loc, true
	}
	// A pane rex did not answer for may hold it: ask again next time.
	if c.whole {
		c.none[key] = true
	}
	return Location{}, false
}

// refresh replaces the panes with a read of every pane. It changes nothing when rex did not answer,
// and keeps the panes already known when only some answered, so a timeout forgets nothing.
func (c *PaneCache) refresh(ctx context.Context, env *Env, procs map[int]Process) bool {
	read := env.rexPanes(ctx)
	if !env.rexRead {
		return false
	}
	panes := make(map[int]paneProc, len(read))
	for pid, loc := range read {
		// A process that is gone already cannot place anything.
		if p, ok := procs[pid]; ok {
			panes[pid] = paneProc{start: p.Start, loc: loc}
		}
	}
	// Keep what was known about the panes rex did not answer for this time, and only those: a pane
	// that answered is as this read found it, and one rex no longer lists has closed. An entry for a
	// process that has since ended, or whose PID another process took, matches nothing (walk checks the
	// start time).
	for pid, pp := range c.panes {
		if _, ok := panes[pid]; !ok && (env.rexMissed[pp.loc.Pane] || env.rexMissed[pp.loc.scope]) {
			panes[pid] = pp
		}
	}
	if c.none == nil || c.read.IsZero() || c.clock().Sub(c.read) >= c.every() {
		c.read, c.none = c.clock(), map[procKey]bool{}
	}
	c.panes, c.whole = panes, env.rexWhole
	return true
}

// walk follows pid and its parents to a pane's process that is still the one rex reported.
func (c *PaneCache) walk(procs map[int]Process, pid int) (Location, bool) {
	for seen := 0; pid > 1 && seen < 64; seen++ {
		p, ok := procs[pid]
		if !ok {
			break
		}
		if pp, ok := c.panes[pid]; ok && pp.start.Equal(p.Start) {
			return pp.loc, true
		}
		pid = p.PPID
	}
	return Location{}, false
}
