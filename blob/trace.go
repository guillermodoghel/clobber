package blob

// Tracing for the object store. Every call that leaves the process gets a client span with the
// bucket and the key on it, which is what puts S3 on the map as something the cell talks to
// rather than leaving the shipper's time unexplained (DECISIONS 2026-08-31, "Datadog comes out").
//
// The span is a child of whatever the context carries, so it inherits the sampling decision of
// the pass or request that caused it: on an unsampled pass the parent is nil, Child returns nil,
// and every call here is a handful of nil checks.

import (
	"context"
	"time"

	"github.com/clobberhq/clobber/internal/otlp"
)

// peered is the optional interface a driver implements to name itself. The S3 driver does; the
// in-memory fake does not, and then the span carries the operation without a peer.
type peered interface {
	Peer() (host, bucket string)
}

// Traced wraps a store so every operation emits a client span. A nil inner store is returned
// unchanged, as is a store wrapped twice.
func Traced(inner Store) Store {
	if inner == nil {
		return nil
	}
	if _, already := inner.(*traced); already {
		return inner
	}
	t := &traced{inner: inner}
	if p, ok := inner.(peered); ok {
		t.host, t.bucket = p.Peer()
	}
	return t
}

type traced struct {
	inner  Store
	host   string
	bucket string
}

// start opens the client span for one operation. method is the HTTP verb the driver will use,
// which is what makes the call read as an external in a trace view.
func (t *traced) start(ctx context.Context, op, method, key string) *otlp.Span {
	s := otlp.SpanFrom(ctx).Child("s3."+op, otlp.KindClient)
	if s == nil {
		return nil
	}
	s.Set(otlp.String("resource.name", op),
		otlp.String("rpc.system", "aws-api"),
		otlp.String("rpc.service", "S3"),
		otlp.String("rpc.method", op),
		otlp.String("http.request.method", method))
	if t.host != "" {
		s.Set(otlp.String("server.address", t.host), otlp.String("peer.service", t.bucket),
			otlp.String("aws.s3.bucket", t.bucket))
	}
	if key != "" {
		s.Set(otlp.String("aws.s3.key", key))
	}
	return s
}

// end closes the span, marking it failed when the call was. ErrNotFound and ErrPrecondition are
// answers rather than faults (a missing lease, a lost race), so they do not colour a span red.
func end(s *otlp.Span, err error) {
	if err != nil && err != ErrNotFound && err != ErrPrecondition {
		s.Error(err.Error())
	}
	s.End()
}

func (t *traced) Put(ctx context.Context, key string, data []byte) error {
	s := t.start(ctx, "Put", "PUT", key)
	s.Set(otlp.Int("http.request.body.size", int64(len(data))))
	err := t.inner.Put(ctx, key, data)
	end(s, err)
	return err
}

func (t *traced) Get(ctx context.Context, key string) ([]byte, error) {
	s := t.start(ctx, "Get", "GET", key)
	b, err := t.inner.Get(ctx, key)
	s.Set(otlp.Int("http.response.body.size", int64(len(b))))
	end(s, err)
	return b, err
}

func (t *traced) GetRange(ctx context.Context, key string, off, n int64) ([]byte, error) {
	s := t.start(ctx, "GetRange", "GET", key)
	s.Set(otlp.Int("range.offset", off), otlp.Int("range.length", n))
	b, err := t.inner.GetRange(ctx, key, off, n)
	end(s, err)
	return b, err
}

func (t *traced) List(ctx context.Context, prefix string) ([]Object, error) {
	s := t.start(ctx, "List", "GET", prefix)
	objs, err := t.inner.List(ctx, prefix)
	s.Set(otlp.Int("objects", int64(len(objs))))
	end(s, err)
	return objs, err
}

func (t *traced) Delete(ctx context.Context, key string) error {
	s := t.start(ctx, "Delete", "DELETE", key)
	err := t.inner.Delete(ctx, key)
	end(s, err)
	return err
}

func (t *traced) PutIfAbsent(ctx context.Context, key string, data []byte) (string, error) {
	s := t.start(ctx, "PutIfAbsent", "PUT", key)
	etag, err := t.inner.PutIfAbsent(ctx, key, data)
	end(s, err)
	return etag, err
}

func (t *traced) PutIfMatch(ctx context.Context, key string, data []byte, etag string) (string, error) {
	s := t.start(ctx, "PutIfMatch", "PUT", key)
	next, err := t.inner.PutIfMatch(ctx, key, data, etag)
	end(s, err)
	return next, err
}

func (t *traced) SetRetention(ctx context.Context, key string, until time.Time) error {
	s := t.start(ctx, "SetRetention", "PUT", key)
	err := t.inner.SetRetention(ctx, key, until)
	end(s, err)
	return err
}
