package modsserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/legacy/mods"
)

// A running mod calls the org server back with a token. The org server takes it while this instance heartbeats
// and the call has not been revoked, so the service tracks its running calls and tells the org server of them.

// DefaultHeartbeatEvery is how often a mods-service instance heartbeats to the org server while
// calls are running so the org server can detect a crashed/SIGKILLed instance quickly.
const DefaultHeartbeatEvery = 10 * time.Second

const controlRetries = 3

var controlHTTPClient = &http.Client{Timeout: 5 * time.Second}

// liveCall tracks an in-flight Deno execution so Shutdown can cancel it and revoke its token.
type liveCall struct {
	cancel  context.CancelFunc
	apiBase string
	expires time.Time
}

// registerCall records a call as running; it is false once the service is shutting down.
func (s *Service) registerCall(callID string, lc liveCall) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.shuttingDown {
		return false
	}
	s.liveCalls[callID] = lc
	s.wg.Add(1)
	return true
}

// IsCallLive reports whether a mod invocation with callID is currently executing.
func (s *Service) IsCallLive(callID string) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	_, ok := s.liveCalls[callID]
	return ok
}

// endCall forgets a call that registerCall recorded, and revokes its token unless Shutdown did already.
func (s *Service) endCall(callID string) {
	defer s.wg.Done()
	s.liveMu.Lock()
	lc, ok := s.liveCalls[callID]
	delete(s.liveCalls, callID)
	s.liveMu.Unlock()
	if ok && lc.apiBase != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.revoke(ctx, callID, lc)
	}
}

// Shutdown stops accepting new calls, cancels all running Deno child processes, revokes every
// in-flight call's token and marks this instance stopped on the org server, and waits for children
// to exit, all bounded by ctx.
func (s *Service) Shutdown(ctx context.Context) {
	s.liveMu.Lock()
	s.shuttingDown = true
	inFlight := s.liveCalls
	s.liveCalls = map[string]liveCall{}
	s.liveMu.Unlock()
	s.beatMu.Lock()
	beaten := slices.Collect(maps.Keys(s.lastBeat))
	s.beatMu.Unlock()

	var notices sync.WaitGroup
	for callID, lc := range inFlight {
		lc.cancel()
		if lc.apiBase != "" {
			notices.Go(func() { s.revoke(ctx, callID, lc) })
		}
	}
	for _, apiBase := range beaten {
		notices.Go(func() { _ = s.beat(ctx, apiBase, true) })
	}

	done := make(chan struct{})
	go func() {
		notices.Wait()
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// ensureHeartbeat heartbeats to the org server unless it took one just now.
func (s *Service) ensureHeartbeat(ctx context.Context, apiBase string) error {
	if apiBase == "" {
		return nil
	}
	s.beatMu.Lock()
	last := s.lastBeat[apiBase]
	s.beatMu.Unlock()
	if time.Since(last) < s.HeartbeatEvery/2 {
		return nil
	}
	return s.beat(ctx, apiBase, false)
}

// keepBeating heartbeats until ctx ends. A failed beat is logged, and tried again on the next tick.
func (s *Service) keepBeating(ctx context.Context, apiBase string) {
	t := time.NewTicker(s.HeartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = s.ensureHeartbeat(ctx, apiBase)
		}
	}
}

// beat tells the org server that this instance is running, or has stopped.
func (s *Service) beat(ctx context.Context, apiBase string, stopped bool) error {
	err := s.tellOrgServer(ctx, apiBase, "/v1/mods/heartbeat", map[string]any{"instance_id": s.InstanceID, "stopped": stopped})
	if err == nil && !stopped {
		s.beatMu.Lock()
		s.lastBeat[apiBase] = time.Now()
		s.beatMu.Unlock()
	}
	return err
}

// revoke has the org server refuse a call's token from now on.
func (s *Service) revoke(ctx context.Context, callID string, lc liveCall) {
	_ = s.tellOrgServer(ctx, lc.apiBase, "/v1/mods/revoke", map[string]any{"call_id": callID, "expires": lc.expires.UnixMilli()})
}

// tellOrgServer posts payload to the org server, trying controlRetries times, and logs each failure.
func (s *Service) tellOrgServer(ctx context.Context, apiBase, path string, payload map[string]any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		err := s.postOnce(ctx, strings.TrimRight(apiBase, "/")+path, body)
		if err == nil {
			return nil
		}
		s.log.Warn("org server not told", "path", path, "payload", payload, "attempt", attempt, "err", err)
		if attempt == controlRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 75 * time.Millisecond):
		}
	}
}

func (s *Service) postOnce(ctx context.Context, endpoint string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(mods.SecretHeader, s.Secret)
	res, err := controlHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("HTTP %d: %s", res.StatusCode, bytes.TrimSpace(snippet))
	}
	return nil
}
