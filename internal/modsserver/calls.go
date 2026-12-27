package modsserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/mods"
)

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

func (s *Service) heartbeatInterval() time.Duration {
	if s.HeartbeatEvery > 0 {
		return s.HeartbeatEvery
	}
	return DefaultHeartbeatEvery
}

func (s *Service) registerCall(callID string, lc liveCall) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.shuttingDown {
		return false
	}
	if s.liveCalls == nil {
		s.liveCalls = map[string]liveCall{}
	}
	s.liveCalls[callID] = lc
	s.wg.Add(1)
	return true
}

// IsCallLive reports whether a mod invocation with callID is currently executing.
func (s *Service) IsCallLive(callID string) bool {
	if callID == "" {
		return false
	}
	s.liveMu.Lock()
	_, ok := s.liveCalls[callID]
	s.liveMu.Unlock()
	return ok
}

func (s *Service) isShuttingDown() bool {
	s.liveMu.Lock()
	down := s.shuttingDown
	s.liveMu.Unlock()
	return down
}

func (s *Service) endCall(callID string) {
	s.liveMu.Lock()
	lc, ok := s.liveCalls[callID]
	if ok {
		delete(s.liveCalls, callID)
	}
	s.liveMu.Unlock()
	if !ok {
		return // already drained and revoked by Shutdown
	}
	if lc.apiBase != "" && s.Secret != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.revokeOnOrgServer(ctx, lc.apiBase, callID, lc.expires)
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

	for _, lc := range inFlight {
		if lc.cancel != nil {
			lc.cancel()
		}
	}

	// Collect every org-server base URL this instance has talked to so we mark ourselves stopped.
	bases := map[string]struct{}{}
	if s.APIBase != "" {
		bases[s.APIBase] = struct{}{}
	}
	for _, lc := range inFlight {
		if lc.apiBase != "" {
			bases[lc.apiBase] = struct{}{}
		}
	}
	s.beatMu.Lock()
	for base := range s.lastBeat {
		bases[base] = struct{}{}
	}
	s.beatMu.Unlock()

	var notifyWG sync.WaitGroup
	if s.Secret != "" {
		for callID, lc := range inFlight {
			if lc.apiBase == "" {
				continue
			}
			notifyWG.Add(1)
			go func(id, apiBase string, exp time.Time) {
				defer notifyWG.Done()
				_ = s.revokeOnOrgServer(ctx, apiBase, id, exp)
			}(callID, lc.apiBase, lc.expires)
		}
		if s.InstanceID != "" {
			for base := range bases {
				notifyWG.Add(1)
				go func(apiBase string) {
					defer notifyWG.Done()
					_ = s.beatOnOrgServer(ctx, apiBase, true)
				}(base)
			}
		}
	}

	done := make(chan struct{})
	go func() {
		notifyWG.Wait()
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Service) ensureHeartbeat(ctx context.Context, apiBase string) error {
	if apiBase == "" || s.Secret == "" {
		return nil
	}
	if s.InstanceID == "" {
		return errors.New("mods service instance ID is empty")
	}
	every := s.heartbeatInterval()
	s.beatMu.Lock()
	last := s.lastBeat[apiBase]
	s.beatMu.Unlock()
	if !last.IsZero() && time.Since(last) < every/2 {
		return nil
	}
	return s.beatOnOrgServer(ctx, apiBase, false)
}

func (s *Service) runCallHeartbeat(ctx context.Context, apiBase string) {
	if apiBase == "" || s.Secret == "" || s.InstanceID == "" {
		return
	}
	every := s.heartbeatInterval()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// ensureHeartbeat logs warnings/errors on failure; keep ticking so transient
			// org-server errors recover on the next interval.
			_ = s.ensureHeartbeat(ctx, apiBase)
		}
	}
}

func (s *Service) beatOnOrgServer(parent context.Context, apiBase string, stopped bool) error {
	payload := map[string]any{
		"instance_id": s.InstanceID,
		"stopped":     stopped,
	}
	err := s.postControl(parent, apiBase, "/v1/mods/heartbeat", payload, controlRetries,
		"mods instance heartbeat", "instance", s.InstanceID, "stopped", stopped)
	if err != nil {
		return err
	}
	if !stopped {
		s.beatMu.Lock()
		if s.lastBeat == nil {
			s.lastBeat = map[string]time.Time{}
		}
		s.lastBeat[apiBase] = time.Now()
		s.beatMu.Unlock()
	}
	return nil
}

func (s *Service) revokeOnOrgServer(parent context.Context, apiBase, callID string, expires time.Time) error {
	payload := map[string]any{
		"call_id": callID,
		"expires": expires.UnixMilli(),
	}
	return s.postControl(parent, apiBase, "/v1/mods/revoke", payload, controlRetries,
		"mod call token revocation", "call_id", callID)
}

func (s *Service) postControl(parent context.Context, apiBase, path string, payload any, attempts int, what string, attrs ...any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		s.log.Error("marshaling "+what, append(attrs, "err", err)...)
		return err
	}
	cl := s.HTTP
	if cl == nil {
		cl = controlHTTPClient
	}
	endpoint := strings.TrimRight(apiBase, "/") + path
	var lastErr error
	for attempt := range attempts {
		if err := parent.Err(); err != nil {
			lastErr = err
			break
		}
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			cancel()
			s.log.Error("building "+what+" request", append(attrs, "err", err)...)
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(mods.SecretHeader, s.Secret)
		res, err := cl.Do(req)
		if err == nil {
			snippet, readErr := io.ReadAll(io.LimitReader(res.Body, 512))
			_ = res.Body.Close()
			cancel()
			if res.StatusCode >= 200 && res.StatusCode < 300 {
				return nil
			}
			msg := strings.TrimSpace(string(snippet))
			if readErr != nil && msg == "" {
				msg = readErr.Error()
			}
			lastErr = fmt.Errorf("HTTP %d: %s", res.StatusCode, msg)
			s.log.Warn(what+" failed", append(attrs, "status", res.StatusCode, "body", msg, "attempt", attempt+1)...)
		} else {
			cancel()
			lastErr = err
			s.log.Warn(what+" failed", append(attrs, "err", err, "attempt", attempt+1)...)
		}
		if attempt+1 < attempts {
			backoff := time.Duration(attempt+1) * 75 * time.Millisecond
			select {
			case <-parent.Done():
				lastErr = parent.Err()
				s.log.Error(what+" failed after retries", append(attrs, "attempts", attempt+1, "err", lastErr)...)
				return lastErr
			case <-time.After(backoff):
			}
		}
	}
	s.log.Error(what+" failed after retries", append(attrs, "attempts", attempts, "err", lastErr)...)
	return lastErr
}
