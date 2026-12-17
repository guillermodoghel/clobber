package blob

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The FS store keeps the semantics the shipper and restore rely on: the same errors as Mem and
// S3, a listing in key order under a prefix, and conditional writes that see each other.
func TestFSSemantics(t *testing.T) {
	ctx := context.Background()
	f, err := NewFS(filepath.Join(t.TempDir(), "shadow"))
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	if _, err := f.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	if _, err := f.GetRange(ctx, "missing", 0, 4); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get range missing: %v", err)
	}
	etag, err := f.PutIfAbsent(ctx, "cells/drill/lease", []byte("one"))
	if err != nil || etag == "" {
		t.Fatalf("put if absent: %q %v", etag, err)
	}
	if _, err := f.PutIfAbsent(ctx, "cells/drill/lease", []byte("two")); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("second put if absent: %v", err)
	}
	if _, err := f.PutIfMatch(ctx, "cells/drill/lease", []byte("two"), `"wrong"`); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("put if match with a stale etag: %v", err)
	}
	if _, err := f.PutIfMatch(ctx, "cells/nope/lease", []byte("two"), etag); !errors.Is(err, ErrNotFound) {
		t.Fatalf("put if match on a missing key: %v", err)
	}
	etag2, err := f.PutIfMatch(ctx, "cells/drill/lease", []byte("two"), etag)
	if err != nil || etag2 == etag {
		t.Fatalf("put if match: %q %v", etag2, err)
	}
	if data, err := f.Get(ctx, "cells/drill/lease"); err != nil || string(data) != "two" {
		t.Fatalf("get: %q %v", data, err)
	}
	// The listing of an exact key is that key with the etag PutIfMatch will accept: this is
	// how the shipper's claimEpoch reads the lease's tag.
	objs, err := f.List(ctx, "cells/drill/lease")
	if err != nil || len(objs) != 1 || objs[0].Key != "cells/drill/lease" || objs[0].ETag != etag2 || objs[0].Size != 3 {
		t.Fatalf("list exact key: %+v %v (want etag %s)", objs, err, etag2)
	}

	f.Put(ctx, "a/1", []byte("x"))
	f.Put(ctx, "a/2", []byte("yy"))
	f.Put(ctx, "a/sub/3", []byte("zzz"))
	f.Put(ctx, "b/1", []byte("w"))
	objs, err = f.List(ctx, "a/")
	if err != nil || len(objs) != 3 || objs[0].Key != "a/1" || objs[1].Key != "a/2" || objs[2].Key != "a/sub/3" {
		t.Fatalf("list: %+v %v", objs, err)
	}
	if objs[1].Size != 2 {
		t.Fatalf("size: %+v", objs[1])
	}
	if objs, err := f.List(ctx, "nothing/here/"); err != nil || len(objs) != 0 {
		t.Fatalf("list of a missing prefix: %+v %v", objs, err)
	}

	if got, err := f.GetRange(ctx, "a/sub/3", 1, 10); err != nil || string(got) != "zz" {
		t.Fatalf("get range past the end: %q %v", got, err)
	}
	if got, err := f.GetRange(ctx, "a/sub/3", 5, 10); err != nil || len(got) != 0 {
		t.Fatalf("get range at the end: %q %v", got, err)
	}

	if err := f.SetRetention(ctx, "a/1", time.Now().Add(time.Hour)); err == nil {
		t.Fatal("set retention on a filesystem must report that there is no lock")
	}
	if err := f.Delete(ctx, "a/sub/3"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := f.Delete(ctx, "a/sub/3"); err != nil {
		t.Fatalf("delete of what is not there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.Root(), "a", "sub")); !os.IsNotExist(err) {
		t.Fatalf("an emptied directory should go with its last object: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.Root(), "a")); err != nil {
		t.Fatalf("a directory with objects left must stay: %v", err)
	}

	// Keys cannot climb out of the root.
	for _, bad := range []string{"", "/abs", "a/../../etc", "a//b", "./a"} {
		if err := f.Put(ctx, bad, []byte("x")); err == nil {
			t.Fatalf("key %q was accepted", bad)
		}
	}
}

// A Put that fails half way leaves the previous object, and a listing never shows the temp
// file a Put writes first.
func TestFSPutIsAtomicAndHidesTempFiles(t *testing.T) {
	ctx := context.Background()
	f, err := NewFS(t.TempDir())
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if err := f.Put(ctx, "k/obj", []byte("first")); err != nil {
		t.Fatalf("put: %v", err)
	}
	// A stray temp file, as a crash mid-Put would leave it.
	stray := filepath.Join(f.Root(), "k", tmpPrefix+"stray")
	if err := os.WriteFile(stray, []byte("half"), 0o644); err != nil {
		t.Fatalf("stray: %v", err)
	}
	objs, err := f.List(ctx, "k/")
	if err != nil || len(objs) != 1 || objs[0].Key != "k/obj" {
		t.Fatalf("list shows the temp file: %+v %v", objs, err)
	}
	if data, _ := f.Get(ctx, "k/obj"); string(data) != "first" {
		t.Fatalf("the object changed: %q", data)
	}
	if err := f.Put(ctx, "k/obj", []byte("second")); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if data, _ := f.Get(ctx, "k/obj"); string(data) != "second" {
		t.Fatalf("overwrite lost: %q", data)
	}
	entries, _ := os.ReadDir(filepath.Join(f.Root(), "k"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tmpPrefix) && e.Name() != tmpPrefix+"stray" {
			t.Fatalf("a Put left its temp file behind: %s", e.Name())
		}
	}
}
