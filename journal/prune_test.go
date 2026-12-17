package journal

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// The retention itself, away from any cell: what it deletes, what it reports, and the two cases
// that must never delete anything. CLO-125 is here because nothing deleted a snapshot at all on a
// cell with no bucket, so the failure this file guards against is silence, not a wrong file.

func writeSnaps(t *testing.T, dir string, seqs ...uint64) []string {
	t.Helper()
	sdir := SnapshotDir(dir)
	if err := os.MkdirAll(sdir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	var out []string
	for _, seq := range seqs {
		p := filepath.Join(sdir, fmt.Sprintf("%020d%s", seq, snapshotExt))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("snapshot at %d", seq)), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		out = append(out, p)
	}
	return out
}

func TestPruneSnapshotsKeepsTheNewest(t *testing.T) {
	dir := t.TempDir()
	writeSnaps(t, dir, 10, 20, 30, 40, 50)
	snaps, err := Snapshots(dir)
	if err != nil {
		t.Fatalf("snapshots: %v", err)
	}

	pruned, err := PruneSnapshots(snaps, 2)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(pruned) != 3 {
		t.Fatalf("pruned %d snapshots, want 3", len(pruned))
	}
	// Oldest first, and each one reports what the caller needs to log and account for.
	for i, want := range []uint64{10, 20, 30} {
		if pruned[i].Seq != want {
			t.Errorf("pruned[%d] seq %d, want %d", i, pruned[i].Seq, want)
		}
		if pruned[i].Bytes <= 0 {
			t.Errorf("pruned[%d] bytes %d, want the size it freed", i, pruned[i].Bytes)
		}
	}

	left, err := Snapshots(dir)
	if err != nil {
		t.Fatalf("snapshots after: %v", err)
	}
	if len(left) != 2 {
		t.Fatalf("%d snapshots left, want 2", len(left))
	}
	if got := SnapshotSeq(left[0]); got != 40 {
		t.Errorf("oldest kept is seq %d, want 40", got)
	}
	if got := SnapshotSeq(left[1]); got != 50 {
		t.Errorf("newest kept is seq %d, want 50", got)
	}
}

func TestPruneSnapshotsDeletesNothingUntilThereIsSurplus(t *testing.T) {
	dir := t.TempDir()
	writeSnaps(t, dir, 10, 20)
	snaps, _ := Snapshots(dir)

	// Exactly keep, and fewer than keep: both are no-ops rather than an error or a panic on a
	// negative slice bound.
	for _, keep := range []int{2, 5} {
		pruned, err := PruneSnapshots(snaps, keep)
		if err != nil {
			t.Fatalf("prune keep=%d: %v", keep, err)
		}
		if len(pruned) != 0 {
			t.Fatalf("prune keep=%d deleted %d, want none", keep, len(pruned))
		}
	}
	if left, _ := Snapshots(dir); len(left) != 2 {
		t.Fatalf("%d snapshots left, want both", len(left))
	}
}

func TestPruneSnapshotsToleratesAFileAlreadyGone(t *testing.T) {
	dir := t.TempDir()
	paths := writeSnaps(t, dir, 10, 20, 30)
	if err := os.Remove(paths[0]); err != nil {
		t.Fatalf("remove: %v", err)
	}

	// The list is what the caller saw a moment ago, not what the disk holds now: a snapshot that
	// vanished between the two is not an error, and the pass carries on to the next one.
	pruned, err := PruneSnapshots(paths, 1)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(pruned) != 2 {
		t.Fatalf("pruned %d, want 2 reported even with one already gone", len(pruned))
	}
	if left, _ := Snapshots(dir); len(left) != 1 {
		t.Fatalf("%d snapshots left, want 1", len(left))
	}
}
