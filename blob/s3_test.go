package blob

import (
	"context"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"
)

// The signature is pinned to the algorithm's own published example (AWS SigV4 documentation,
// GET iam ListUsers, 2015-08-30): a hand written signer is only acceptable with the reference
// vector in the test suite.
func TestSignV4MatchesTheDocumentedExample(t *testing.T) {
	now := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	q := url.Values{}
	q.Set("Action", "ListUsers")
	q.Set("Version", "2010-05-08")
	headers := map[string]string{
		"host":         "iam.amazonaws.com",
		"content-type": "application/x-www-form-urlencoded; charset=utf-8",
		"x-amz-date":   "20150830T123600Z",
	}
	const emptyPayload = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	got := signV4("GET", "/", q, headers, emptyPayload, now,
		"us-east-1", "iam", "AKIDEXAMPLE", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY")

	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, " +
		"SignedHeaders=content-type;host;x-amz-date, " +
		"Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"
	if got != want {
		t.Fatalf("signature mismatch:\n got %s\nwant %s", got, want)
	}
}

// The fake and the driver promise the same semantics; the fake's are cheap to prove.
func TestMemSemantics(t *testing.T) {
	ctx := context.Background()
	m := NewMem()

	if _, err := m.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	etag, err := m.PutIfAbsent(ctx, "k", []byte("one"))
	if err != nil || etag == "" {
		t.Fatalf("put if absent: %q %v", etag, err)
	}
	if _, err := m.PutIfAbsent(ctx, "k", []byte("two")); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("second put if absent: %v", err)
	}
	if _, err := m.PutIfMatch(ctx, "k", []byte("two"), `"wrong"`); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("put if match with a stale etag: %v", err)
	}
	etag2, err := m.PutIfMatch(ctx, "k", []byte("two"), etag)
	if err != nil || etag2 == etag {
		t.Fatalf("put if match: %q %v", etag2, err)
	}
	if data, err := m.Get(ctx, "k"); err != nil || string(data) != "two" {
		t.Fatalf("get: %q %v", data, err)
	}

	m.Put(ctx, "a/1", []byte("x"))
	m.Put(ctx, "a/2", []byte("y"))
	m.Put(ctx, "b/1", []byte("z"))
	objs, err := m.List(ctx, "a/")
	if err != nil || len(objs) != 2 || objs[0].Key != "a/1" || objs[1].Key != "a/2" {
		t.Fatalf("list: %+v %v", objs, err)
	}

	// Retention forbids delete and overwrite until it lapses.
	if err := m.SetRetention(ctx, "a/1", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("set retention: %v", err)
	}
	if err := m.Delete(ctx, "a/1"); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("delete under retention: %v", err)
	}
	if err := m.Put(ctx, "a/1", []byte("clobbered")); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("overwrite under retention: %v", err)
	}
	if err := m.Delete(ctx, "a/2"); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

// The live round trip, opt in: CLOBBER_TEST_S3_BUCKET plus the ordinary credential chain. This
// is what proves the hand written driver against the real service; the restore drill repeats
// the proof with real traffic.
func TestS3LiveRoundTrip(t *testing.T) {
	bucket := os.Getenv("CLOBBER_TEST_S3_BUCKET")
	if bucket == "" {
		t.Skip("set CLOBBER_TEST_S3_BUCKET to run the live S3 round trip")
	}
	region := os.Getenv("CLOBBER_TEST_S3_REGION")
	if region == "" {
		region = "us-east-1"
	}
	ctx := context.Background()
	s := NewS3(bucket, region)
	key := "clobber-blob-test/roundtrip-" + time.Now().UTC().Format("20060102T150405Z")

	if err := s.Put(ctx, key, []byte("hello")); err != nil {
		t.Fatalf("put: %v", err)
	}
	defer s.Delete(ctx, key)
	if data, err := s.Get(ctx, key); err != nil || string(data) != "hello" {
		t.Fatalf("get: %q %v", data, err)
	}
	objs, err := s.List(ctx, "clobber-blob-test/")
	if err != nil || len(objs) == 0 {
		t.Fatalf("list: %+v %v", objs, err)
	}
	if _, err := s.PutIfAbsent(ctx, key, []byte("again")); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("put if absent over an existing object: %v", err)
	}
	lease := key + ".lease"
	etag, err := s.PutIfAbsent(ctx, lease, []byte("epoch 1"))
	if err != nil {
		t.Fatalf("lease claim: %v", err)
	}
	defer s.Delete(ctx, lease)
	if _, err := s.PutIfMatch(ctx, lease, []byte("epoch 2"), `"beefbeefbeefbeefbeefbeefbeefbeef"`); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("stale CAS must lose: %v", err)
	}
	if _, err := s.PutIfMatch(ctx, lease, []byte("epoch 2"), etag); err != nil {
		t.Fatalf("fresh CAS must win: %v", err)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Fatalf("delete: %v", err)
	}
}
