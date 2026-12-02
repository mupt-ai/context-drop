package storage

import (
	"context"
	"errors"
	"strings"
	"testing"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
)

func TestNewGCSRequiresBucket(t *testing.T) {
	t.Parallel()
	_, err := NewGCS(context.Background(), "", "")
	if err == nil || !strings.Contains(err.Error(), "gcs bucket is required") {
		t.Fatalf("NewGCS() error = %v", err)
	}
}

func TestIsGCSNotFound(t *testing.T) {
	t.Parallel()
	tests := []struct {
		err  error
		want bool
	}{
		{err: gcs.ErrObjectNotExist, want: true},
		{err: errors.Join(errors.New("wrapper"), gcs.ErrObjectNotExist), want: true},
		{err: &googleapi.Error{Code: 404}, want: true},
		{err: &googleapi.Error{Code: 500}, want: false},
		{err: errors.New("boom"), want: false},
	}
	for _, tt := range tests {
		if got := isGCSNotFound(tt.err); got != tt.want {
			t.Fatalf("isGCSNotFound(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}
