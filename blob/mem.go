package blob

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"time"
)

// Mem is the in-memory Store for tests: same semantics, same errors, plus a couple of knobs a
// test needs (retention is recorded and enforced, and operations can be made to fail).
type Mem struct {
	mu      sync.Mutex
	objects map[string]memObject
	// FailPut, when set, makes writes fail with the given error until cleared: the shipper's
	// retry behaviour has to be testable without a network.
	FailPut error
}

type memObject struct {
	data      []byte
	etag      string
	retainTil time.Time
}

// NewMem returns an empty in-memory store.
func NewMem() *Mem {
	return &Mem{objects: make(map[string]memObject)}
}

func memETag(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func (m *Mem) Put(ctx context.Context, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailPut != nil {
		return m.FailPut
	}
	if o, ok := m.objects[key]; ok && time.Now().Before(o.retainTil) {
		return ErrPrecondition
	}
	m.objects[key] = memObject{data: append([]byte(nil), data...), etag: memETag(data)}
	return nil
}

func (m *Mem) Get(ctx context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), o.data...), nil
}

func (m *Mem) GetRange(ctx context.Context, key string, off, n int64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, ErrNotFound
	}
	if n <= 0 || off >= int64(len(o.data)) {
		return []byte{}, nil
	}
	end := off + n
	if end > int64(len(o.data)) {
		end = int64(len(o.data))
	}
	return append([]byte(nil), o.data[off:end]...), nil
}

func (m *Mem) List(ctx context.Context, prefix string) ([]Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Object
	for k, o := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, Object{Key: k, Size: int64(len(o.data)), ETag: o.etag})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *Mem) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o, ok := m.objects[key]; ok && time.Now().Before(o.retainTil) {
		return ErrPrecondition
	}
	delete(m.objects, key)
	return nil
}

func (m *Mem) PutIfAbsent(ctx context.Context, key string, data []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailPut != nil {
		return "", m.FailPut
	}
	if _, ok := m.objects[key]; ok {
		return "", ErrPrecondition
	}
	o := memObject{data: append([]byte(nil), data...), etag: memETag(data)}
	m.objects[key] = o
	return o.etag, nil
}

func (m *Mem) PutIfMatch(ctx context.Context, key string, data []byte, etag string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailPut != nil {
		return "", m.FailPut
	}
	o, ok := m.objects[key]
	if !ok {
		return "", ErrNotFound
	}
	if o.etag != etag {
		return "", ErrPrecondition
	}
	n := memObject{data: append([]byte(nil), data...), etag: memETag(data), retainTil: o.retainTil}
	m.objects[key] = n
	return n.etag, nil
}

func (m *Mem) SetRetention(ctx context.Context, key string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return ErrNotFound
	}
	if until.After(o.retainTil) {
		o.retainTil = until
		m.objects[key] = o
	}
	return nil
}
