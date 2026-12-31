package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"contextdrop.dev/context-drop/legacy/shared/files"
	"google.golang.org/api/googleapi"
)

type GCSStore struct {
	client *storage.Client
	bucket string
	prefix string
}

func NewGCS(ctx context.Context, bucket, prefix string) (*GCSStore, error) {
	if bucket == "" {
		return nil, fmt.Errorf("gcs bucket is required")
	}
	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, err
	}
	return &GCSStore{client: client, bucket: bucket, prefix: strings.Trim(prefix, "/")}, nil
}

func (s *GCSStore) Put(ctx context.Context, meta files.Metadata, body io.Reader) error {
	if !files.ValidID(meta.ID) {
		return fmt.Errorf("invalid file id")
	}
	bucket := s.client.Bucket(s.bucket)

	blobWriter := bucket.Object(s.objectName(meta.ID, files.BlobName)).NewWriter(ctx)
	if meta.PrivateOrg != "" {
		blobWriter.CacheControl = "private, no-store"
	}
	blobWriter.ContentType = meta.ContentType
	blobWriter.Metadata = map[string]string{
		"filename":   meta.Filename,
		"expires_at": meta.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	if _, err := io.Copy(blobWriter, body); err != nil {
		_ = blobWriter.Close()
		return err
	}
	if err := blobWriter.Close(); err != nil {
		return err
	}

	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	metaWriter := bucket.Object(s.objectName(meta.ID, files.MetaName)).NewWriter(ctx)
	if meta.PrivateOrg != "" {
		metaWriter.CacheControl = "private, no-store"
	}
	metaWriter.ContentType = "application/json"
	if _, err := io.Copy(metaWriter, bytes.NewReader(data)); err != nil {
		_ = metaWriter.Close()
		return err
	}
	return metaWriter.Close()
}

func (s *GCSStore) GetMeta(ctx context.Context, id string) (files.Metadata, error) {
	if !files.ValidID(id) {
		return files.Metadata{}, fmt.Errorf("invalid file id")
	}
	r, err := s.client.Bucket(s.bucket).Object(s.objectName(id, files.MetaName)).NewReader(ctx)
	if err != nil {
		if isGCSNotFound(err) {
			return files.Metadata{}, ErrNotFound
		}
		return files.Metadata{}, err
	}
	defer r.Close()
	var meta files.Metadata
	if err := json.NewDecoder(r).Decode(&meta); err != nil {
		return files.Metadata{}, err
	}
	return meta, nil
}

func (s *GCSStore) GetBlob(ctx context.Context, meta files.Metadata) (io.ReadCloser, error) {
	if !files.ValidID(meta.ID) {
		return nil, fmt.Errorf("invalid file id")
	}
	r, err := s.client.Bucket(s.bucket).Object(s.objectName(meta.ID, files.BlobName)).NewReader(ctx)
	if err != nil {
		if isGCSNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return r, nil
}

// objectName names a file's object.
func (s *GCSStore) objectName(id, name string) string {
	return s.objectKey(filePrefix + "/" + id + "/" + name)
}

func isGCSNotFound(err error) bool {
	if errors.Is(err, storage.ErrObjectNotExist) {
		return true
	}
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == 404
}

// HasDeleteLifecycle reports whether the bucket's lifecycle rules delete uploads
// under both the current and legacy prefixes within a day of maxTTL.
func (s *GCSStore) HasDeleteLifecycle(ctx context.Context, maxTTL time.Duration) (bool, error) {
	attrs, err := s.client.Bucket(s.bucket).Attrs(ctx)
	if err != nil {
		return false, err
	}
	return s.deletesUploadsWithin(attrs.Lifecycle, maxTTL), nil
}

func (s *GCSStore) deletesUploadsWithin(lc storage.Lifecycle, maxTTL time.Duration) bool {
	return deletesWithin(lc, s.objectKey(filePrefix+"/"), maxTTL) &&
		deletesWithin(lc, s.objectKey(legacyPrefix+"/"), maxTTL)
}

// deletesWithin checks the rules that cover objects under prefix.
func deletesWithin(lc storage.Lifecycle, prefix string, maxTTL time.Duration) bool {
	limit := int64(maxTTL.Hours()/24) + 2 // GCS ages are whole days
	for _, rule := range lc.Rules {
		if rule.Action.Type != storage.DeleteAction {
			continue
		}
		c := rule.Condition
		if c.AgeInDays <= 0 || c.AgeInDays > limit || narrowed(c) {
			continue
		}
		if len(c.MatchesPrefix) == 0 {
			return true
		}
		for _, p := range c.MatchesPrefix {
			if strings.HasPrefix(prefix, p) {
				return true
			}
		}
	}
	return false
}

// narrowed reports whether a rule condition limits it to some objects beyond
// prefix and age, so it cannot be relied on to delete every expired file.
func narrowed(c storage.LifecycleCondition) bool {
	return c.Liveness == storage.Archived || c.NumNewerVersions > 0 ||
		c.DaysSinceNoncurrentTime > 0 || !c.NoncurrentTimeBefore.IsZero() ||
		c.DaysSinceCustomTime > 0 || !c.CustomTimeBefore.IsZero() || !c.CreatedBefore.IsZero() ||
		len(c.MatchesSuffix) > 0 || len(c.MatchesStorageClasses) > 0
}

// PutState uploads a local file as a state object.
func (s *GCSStore) PutState(ctx context.Context, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return s.write(ctx, "state/"+name, "application/octet-stream", f)
}

// GetState downloads a state object to a local file; it reports false when there is none.
func (s *GCSStore) GetState(ctx context.Context, name, path string) (bool, error) {
	r, err := s.client.Bucket(s.bucket).Object(s.objectKey("state/" + name)).NewReader(ctx)
	if isGCSNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer r.Close()
	tmp := path + ".download"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, path)
}
