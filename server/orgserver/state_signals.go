package orgserver

import "sync"

// stateSignals fans out hints to read committed state. It does not hold the state itself.
type stateSignals struct {
	mu      sync.Mutex
	waiters map[string]map[chan struct{}]struct{}
}

func (s *stateSignals) watch(topic string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	if s.waiters == nil {
		s.waiters = make(map[string]map[chan struct{}]struct{})
	}
	if s.waiters[topic] == nil {
		s.waiters[topic] = make(map[chan struct{}]struct{})
	}
	s.waiters[topic][ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.waiters[topic], ch)
		if len(s.waiters[topic]) == 0 {
			delete(s.waiters, topic)
		}
	}
}

func (s *stateSignals) wake(topic string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if topic != "" {
		signalWaiters(s.waiters[topic])
		return
	}
	for _, set := range s.waiters {
		signalWaiters(set)
	}
}

func signalWaiters(set map[chan struct{}]struct{}) {
	for ch := range set {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
