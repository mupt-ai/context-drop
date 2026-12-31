package storage

import (
	"context"
	"errors"
	"io"

	"contextdrop.dev/context-drop/legacy/shared/files"
)

var ErrNotFound = errors.New("not found")

const (
	filePrefix   = "files"
	legacyPrefix = "drops" // Old uploads are no longer served, but must still expire.
)

type Store interface {
	Put(ctx context.Context, meta files.Metadata, body io.Reader) error
	GetMeta(ctx context.Context, id string) (files.Metadata, error)
	GetBlob(ctx context.Context, meta files.Metadata) (io.ReadCloser, error)
}
