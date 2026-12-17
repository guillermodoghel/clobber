package journal

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The survey is read by a metrics scrape, so its failure modes are the ones that matter: a kind
// counted twice, a kind counted nowhere, and a race with the shipper turning a healthy directory
// into an error.

func TestSurveyDirCountsEachKindOnce(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string, size int, age time.Duration) {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}

	write("00000000000000000001.jrnl", 100, 3*time.Hour)
	write("00000000000000000500.jrnl", 200, time.Hour)
	write("snapshots/00000000000000000400.snap", 4000, 30*time.Minute)
	write("snapshots/00000000000000000450.snap.tmp", 7, 5*time.Minute)
	write("sealed-bv2/00000000000000000001.jrnl", 50, 96*time.Hour)
	write("lease.json", 3, time.Minute)

	s, err := SurveyDir(dir)
	if err != nil {
		t.Fatalf("SurveyDir: %v", err)
	}

	if s.Segments.Count != 2 || s.Segments.Bytes != 300 {
		t.Errorf("segments: got %d files, %d bytes, want 2 and 300", s.Segments.Count, s.Segments.Bytes)
	}
	// The sealed segment is history, not a live segment, and the snapshot's temp is a write
	// that did not finish, not a snapshot. Counting either in its lookalike group would make
	// the two numbers an operator reads during an upgrade lie in the same direction.
	if s.Snapshots.Count != 1 || s.Snapshots.Bytes != 4000 {
		t.Errorf("snapshots: got %d files, %d bytes, want 1 and 4000", s.Snapshots.Count, s.Snapshots.Bytes)
	}
	if s.Sealed.Count != 1 || s.Sealed.Bytes != 50 {
		t.Errorf("sealed: got %d files, %d bytes, want 1 and 50", s.Sealed.Count, s.Sealed.Bytes)
	}
	if s.Temps.Count != 1 || s.Temps.Bytes != 7 {
		t.Errorf("temps: got %d files, %d bytes, want 1 and 7", s.Temps.Count, s.Temps.Bytes)
	}
	// Total counts everything, including the lease this package does not classify, so a file
	// kind that stops being recognised shows up as a gap between total and the parts rather
	// than disappearing.
	if s.Total.Count != 6 || s.Total.Bytes != 4360 {
		t.Errorf("total: got %d files, %d bytes, want 6 and 4360", s.Total.Count, s.Total.Bytes)
	}

	if age := time.Since(s.Segments.Oldest); age < 2*time.Hour {
		t.Errorf("oldest segment reads %s old, want about three hours", age)
	}
	if age := time.Since(s.Segments.Newest); age > 2*time.Hour {
		t.Errorf("newest segment reads %s old, want about one hour", age)
	}
	if s.Sealed.Oldest.After(s.Segments.Oldest) {
		t.Error("the sealed history should be older than the live segments")
	}
	if s.DiskTotalBytes == 0 || s.DiskFreeBytes == 0 {
		t.Error("statfs answered nothing for a directory that exists")
	}
	if s.Taken.IsZero() {
		t.Error("the survey does not say when it was taken")
	}
}

func TestSurveyDirEmptyDirectoryIsNotAnError(t *testing.T) {
	s, err := SurveyDir(t.TempDir())
	if err != nil {
		t.Fatalf("SurveyDir on an empty directory: %v", err)
	}
	if s.Total.Count != 0 {
		t.Errorf("got %d files in an empty directory", s.Total.Count)
	}
	// Zero times, not 1970 rendered as a fifty year old segment. Every caller has to check
	// Count before publishing an age, and this is the reading that makes the rule visible.
	if !s.Segments.Newest.IsZero() || !s.Segments.Oldest.IsZero() {
		t.Error("an empty group carries a modification time")
	}
}

func TestSurveyDirMissingDirectoryIsAnError(t *testing.T) {
	if _, err := SurveyDir(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("surveying a directory that does not exist returned no error")
	}
}
