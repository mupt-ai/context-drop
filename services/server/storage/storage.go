package storage

import (
	"context"
	"errors"
	"io"

	"contextdrop.dev/context-drop/core/files"
)

var ErrNotFound = errors.New("not found")

type Store interface {
	Put(ctx context.Context, meta files.Metadata, body io.Reader) error
	GetMeta(ctx context.Context, id string) (files.Metadata, error)
	GetBlob(ctx context.Context, meta files.Metadata) (io.ReadCloser, error)
}
