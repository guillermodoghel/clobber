package journal

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// Determinism is guaranteed for a given binary and for nothing else. These tests cover the one
// mechanism that says so out loud, added for docs/KNOWN-ISSUES.md issue 9: the behaviour version
// stamped in every segment header, and the refusal to replay a log written by a different one.
//
// The bug being prevented has no symptom of its own. The records parse, every checksum passes, the
// sequences line up, and the state that comes out is simply not the state customers were told
// about. There is no file to inspect afterwards and no error to read, which is why the check has to
// exist at the moment the log is opened rather than being caught later by a hash comparison that
// only runs at failover.

func appendOne(t *testing.T, j *Journal, ref string) {
	t.Helper()
	if _, err := j.Append(engine.Command{
		Tenant:   "t1",
		IssuedAt: 1,
		ID:       engine.CommandID(ref),
		Body:     engine.CreateAccount{Account: engine.AccountID(ref), Reference: ref},
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
}

// rewriteBehaviour edits the behaviour version in place in every segment header, which is the only
// way to produce a log from another version without shipping a second binary. The format version
// and every record are left exactly as they were, so what the test exercises is a file that is
// correct in every respect except the one being checked.
func rewriteBehaviour(t *testing.T, dir string, to uint32) {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	if err != nil || len(entries) == 0 {
		t.Fatalf("no segments in %s: %v", dir, err)
	}
	for _, path := range entries {
		f, err := os.OpenFile(path, os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], to)
		if _, err := f.WriteAt(buf[:], int64(len(magic)+1)); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSegmentHeaderCarriesTheBehaviourVersion(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	appendOne(t, j, "a")
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	segments, _ := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	if len(segments) != 1 {
		t.Fatalf("expected one segment, got %d", len(segments))
	}
	raw, err := os.ReadFile(segments[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := binary.LittleEndian.Uint32(raw[len(magic)+1:]); got != engine.BehaviourVersion {
		t.Fatalf("segment header says behaviour version %d, this build is %d",
			got, engine.BehaviourVersion)
	}
}

func TestReplayRefusesALogFromAnotherBehaviourVersion(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"a", "b", "c"} {
		appendOne(t, j, ref)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	rewriteBehaviour(t, dir, engine.BehaviourVersion+1)

	// Open itself scans the last segment to find the truncation point, so the refusal lands here,
	// before a single command has been handed to anybody. That is the right place: a cell that
	// cannot legitimately replay its log should not come up at all.
	j2, err := Open(dir)
	if err == nil {
		j2.Close()
		t.Fatal("a log from another behaviour version opened without complaint")
	}
	if !errors.Is(err, ErrBehaviourMismatch) {
		t.Fatalf("the error should be ErrBehaviourMismatch, got %v", err)
	}
	for _, want := range []string{"snapshot", "boundary"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error should tell an operator what to do instead, missing %q: %v",
				want, err)
		}
	}
}

// A log written by an OLDER behaviour version is refused just as firmly as a newer one. The
// temptation is to allow it, on the grounds that the new build is the better one, and it is exactly
// backwards: the old engine is the one that answered those commands, and its answers are what the
// customers were told.
func TestReplayRefusesAnOlderBehaviourVersionToo(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	appendOne(t, j, "a")
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	rewriteBehaviour(t, dir, engine.BehaviourVersion-1)

	if _, err := Open(dir); !errors.Is(err, ErrBehaviourMismatch) {
		t.Fatalf("a log from an older behaviour version was accepted, got %v", err)
	}
}

// The two versions are independent questions and the errors have to say which one failed, because
// the remedies are completely different: a format mismatch means the bytes cannot be parsed and
// somebody needs a different binary, a behaviour mismatch means they parse fine and the answer
// would be wrong.
func TestFormatAndBehaviourMismatchesAreDistinguishable(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	appendOne(t, j, "a")
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	segments, _ := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	f, err := os.OpenFile(segments[0], os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{formatVersion + 1}, int64(len(magic))); err != nil {
		t.Fatal(err)
	}
	f.Close()

	_, err = Open(dir)
	if err == nil {
		t.Fatal("a segment with an unknown format version opened")
	}
	if errors.Is(err, ErrBehaviourMismatch) {
		t.Fatalf("a format mismatch was reported as a behaviour mismatch: %v", err)
	}
	if !strings.Contains(err.Error(), "format version") {
		t.Fatalf("the error should name the format version: %v", err)
	}
}

// The ordinary case, kept next to the refusals so that a change which makes everything fail cannot
// look like a pass.
func TestReplayAcceptsItsOwnBehaviourVersion(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"a", "b", "c"} {
		appendOne(t, j, ref)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("a log this build wrote would not open: %v", err)
	}
	defer j2.Close()

	n := 0
	if err := j2.Replay(0, func(engine.Command) error {
		n++
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n != 3 {
		t.Fatalf("replayed %d commands, wrote 3", n)
	}
}
