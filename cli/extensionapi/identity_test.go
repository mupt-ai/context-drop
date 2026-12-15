package extensionapi

import (
	"context"
	"encoding/json"
	"testing"
)

type nameStore struct {
	Host
	leases map[string][]byte
}

func (s nameStore) Update(_ context.Context, key, org string, v any, fn func() error) error {
	if data := s.leases[org]; data != nil {
		if err := json.Unmarshal(data, v); err != nil {
			return err
		}
	}
	if err := fn(); err != nil {
		return err
	}
	data, err := json.Marshal(v)
	s.leases[org] = data
	return err
}
func TestNameChangesExcludeOtherWritersInSameOrg(t *testing.T) {
	h := nameStore{leases: map[string][]byte{}}
	release, err := LockAgentNames(h, "lab")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockAgentNames(h, "lab"); err == nil {
		t.Fatal("concurrent app link during rename")
	}
	other, err := LockAgentNames(h, "another")
	if err != nil {
		t.Fatal(err)
	}
	other()
	release()
	next, err := LockAgentNames(h, "lab")
	if err != nil {
		t.Fatal(err)
	}
	defer next()
	release()
	if _, err := LockAgentNames(h, "lab"); err == nil {
		t.Fatal("old release cleared new lease")
	}
}
