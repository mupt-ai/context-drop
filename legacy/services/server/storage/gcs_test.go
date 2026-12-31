package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	gcs "cloud.google.com/go/storage"
	"contextdrop.dev/context-drop/legacy/shared/files"
	"google.golang.org/api/googleapi"
)

func TestNewGCSRequiresBucket(t *testing.T) {
	t.Parallel()
	_, err := NewGCS(context.Background(), "", "")
	if err == nil || !strings.Contains(err.Error(), "gcs bucket is required") {
		t.Fatalf("NewGCS() error = %v", err)
	}
}

func TestGCSStoreRejectsInvalidIDBeforeClientUse(t *testing.T) {
	t.Parallel()
	store := &GCSStore{}
	meta := files.Metadata{ID: "../bad"}
	if err := store.Put(context.Background(), meta, strings.NewReader("x")); err == nil {
		t.Fatal("Put() error = nil")
	}
	if _, err := store.GetMeta(context.Background(), meta.ID); err == nil {
		t.Fatal("GetMeta() error = nil")
	}
	if _, err := store.GetBlob(context.Background(), meta); err == nil {
		t.Fatal("GetBlob() error = nil")
	}
}

func TestGCSObjectName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		store  GCSStore
		id     string
		object string
		want   string
	}{
		{name: "no prefix blob", store: GCSStore{}, id: "ABCDEFGHIJKLMNOP", object: files.BlobName, want: "files/ABCDEFGHIJKLMNOP/blob"},
		{name: "with prefix metadata", store: GCSStore{prefix: "prefix"}, id: "ABCDEFGHIJKLMNOP", object: files.MetaName, want: "prefix/files/ABCDEFGHIJKLMNOP/meta.json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.store.objectName(tt.id, tt.object); got != tt.want {
				t.Fatalf("objectName() = %q, want %q", got, tt.want)
			}
		})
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

func TestDeleteLifecycleCoversCurrentAndLegacyUploads(t *testing.T) {
	week := 7 * 24 * time.Hour
	store := GCSStore{prefix: "ctx"}
	rule := func(age int64, prefixes ...string) gcs.Lifecycle {
		return gcs.Lifecycle{Rules: []gcs.LifecycleRule{{
			Action:    gcs.LifecycleAction{Type: gcs.DeleteAction},
			Condition: gcs.LifecycleCondition{AgeInDays: age, MatchesPrefix: prefixes},
		}}}
	}
	cases := []struct {
		name string
		lc   gcs.Lifecycle
		want bool
	}{
		{"none", gcs.Lifecycle{}, false},
		{"8 days", rule(8), true},
		{"90 days", rule(90), false},
		{"matching prefix", rule(8, "ctx/"), true},
		{"both upload prefixes", rule(8, "ctx/files/", "ctx/drops/"), true},
		{"separate rules", gcs.Lifecycle{Rules: append(rule(8, "ctx/files/").Rules, rule(8, "ctx/drops/").Rules...)}, true},
		{"new uploads only", rule(8, "ctx/files/"), false},
		{"old uploads only", rule(8, "ctx/drops/"), false},
		{"other prefix", rule(8, "logs/"), false},
		{"noncurrent only", gcs.Lifecycle{Rules: []gcs.LifecycleRule{{
			Action:    gcs.LifecycleAction{Type: gcs.DeleteAction},
			Condition: gcs.LifecycleCondition{AgeInDays: 8, Liveness: gcs.Archived},
		}}}, false},
		{"suffix only", gcs.Lifecycle{Rules: []gcs.LifecycleRule{{
			Action:    gcs.LifecycleAction{Type: gcs.DeleteAction},
			Condition: gcs.LifecycleCondition{AgeInDays: 8, MatchesSuffix: []string{".log"}},
		}}}, false},
	}
	for _, c := range cases {
		if got := store.deletesUploadsWithin(c.lc, week); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
