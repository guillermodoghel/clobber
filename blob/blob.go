// Package blob is the thin object store seam the shipping and fencing designs stand on.
//
// It is deliberately an interface with one real driver (S3) and one in-memory fake for tests,
// not a cloud abstraction layer: DECISIONS 2026-08-04, "Cloud portability is a documented seam".
// The operations are exactly the ones those designs need, conditional writes included, because
// the fencing lease cannot be built without them and gocloud.dev does not portably expose them.
package blob

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound reports a key that is not there. Get and PutIfMatch return it.
var ErrNotFound = errors.New("blob: not found")

// ErrPrecondition reports a conditional write that lost: the object existed when PutIfAbsent
// ran, or its ETag moved under PutIfMatch. The fencing lease turns this into "somebody else
// holds the epoch".
var ErrPrecondition = errors.New("blob: precondition failed")

// Object is one listing row.
type Object struct {
	Key  string
	Size int64
	ETag string
}

// Store is the seam. Keys are plain paths; the caller owns their layout.
type Store interface {
	// Put writes an object, unconditionally.
	Put(ctx context.Context, key string, data []byte) error
	// Get reads a whole object, ErrNotFound when it is not there.
	Get(ctx context.Context, key string) ([]byte, error)
	// GetRange reads n bytes of an object starting at off, fewer when the object ends first.
	// It is what lets a reader walk a 64 MiB shipped segment in windows instead of holding it
	// whole, which matters on a cell with a gigabyte of memory. ErrNotFound when the key is
	// not there; an offset at or past the end returns an empty slice and no error.
	GetRange(ctx context.Context, key string, off, n int64) ([]byte, error)
	// List returns every object under prefix, lexically ordered, however many pages that takes.
	List(ctx context.Context, prefix string) ([]Object, error)
	// Delete removes an object. Deleting what is not there is not an error.
	Delete(ctx context.Context, key string) error
	// PutIfAbsent writes only if the key does not exist and returns the new ETag.
	PutIfAbsent(ctx context.Context, key string, data []byte) (string, error)
	// PutIfMatch overwrites only while the object's ETag still matches and returns the new one.
	PutIfMatch(ctx context.Context, key string, data []byte, etag string) (string, error)
	// SetRetention forbids deleting or overwriting the object until the given time, where the
	// backend supports it (S3 object lock). A backend without lock support reports an error;
	// the caller decides whether that is fatal.
	SetRetention(ctx context.Context, key string, until time.Time) error
}
