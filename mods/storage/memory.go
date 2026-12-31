package storage

import (
	"crypto/rand"
	"slices"
	"strings"
	"sync"

	"contextdrop.dev/context-drop/modkit"
)

type store struct {
	mu     sync.Mutex
	values map[key]record
}

func (s *store) get(ctx modkit.Context, q lookup) (record, error) {
	k, err := private(ctx, q.Key)
	if err != nil {
		return record{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[k], nil
}

func (s *store) set(ctx modkit.Context, q write) (string, error) {
	k, err := private(ctx, q.Key)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v := record{Value: q.Value, Revision: rand.Text()}
	s.values[k] = v
	return v.Revision, nil
}

func (s *store) cas(ctx modkit.Context, q swap) (bool, error) {
	k, err := private(ctx, q.Key)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values[k].Revision != q.Expected {
		return false, nil
	}
	s.values[k] = record{Value: q.Value, Revision: rand.Text()}
	return true, nil
}

func (s *store) remove(ctx modkit.Context, q lookup) (bool, error) {
	k, err := private(ctx, q.Key)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.values[k]
	delete(s.values, k)
	return ok, nil
}

func (s *store) list(ctx modkit.Context, q query) ([]string, error) {
	k, err := private(ctx, q.Prefix)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := []string{}
	for other := range s.values {
		if other.owner == k.owner && strings.HasPrefix(other.name, q.Prefix) {
			keys = append(keys, other.name)
		}
	}
	slices.Sort(keys)
	return keys, nil
}
