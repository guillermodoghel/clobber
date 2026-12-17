package ship

// Whitebox: PeakLag's max-since-last-read-then-reset behaviour, exercised directly against the
// two watermark movers rather than through a full shipping pass, so the assertion is exact
// instead of at the mercy of segment rotation and chunking timing.

import "testing"

func TestPeakLagIsMaxSinceLastReadThenResets(t *testing.T) {
	s := &Shipper{}

	// Before any upload, PeakLag is not a sample at all: a "lag" here would be the whole
	// journal, which is a restart, not a durability floor moving.
	if lag, ok := s.PeakLag(); ok || lag != 0 {
		t.Fatalf("PeakLag before any upload = (%d, %v), want (0, false)", lag, ok)
	}

	// One upload marks lastUpload, the gate PeakLag checks. Nothing else about it matters
	// here: the cuts are what peakLag actually tracks.
	s.uploaded("chunk", 1, 0)

	// The epoch's first cut is a baseline, not a lag: it closes whatever the base snapshot and
	// the closed segments left, which is a restart catching up. On the 2026-08-30 deploy this
	// was 17,040,546 commands, and publishing it was the bug this guard exists for.
	s.advanceCut(17_040_546)
	if lag, ok := s.PeakLag(); !ok || lag != 0 {
		t.Fatalf("PeakLag after the epoch's first cut = (%d, %v), want (0, true)", lag, ok)
	}

	// Backfill never records a peak either: a snapshot or a whole segment covers whatever the
	// epoch had left, on no cadence at all.
	s.advance(17_050_000)
	if lag, ok := s.PeakLag(); !ok || lag != 0 {
		t.Fatalf("PeakLag after a backfill advance = (%d, %v), want (0, true)", lag, ok)
	}

	// Cadence cuts, with gaps of 5, 1, 14, 1: the peak is the widest one, not the sum and not
	// the last.
	s.advanceCut(17_050_005)
	s.advanceCut(17_050_006)
	s.advanceCut(17_050_020)
	s.advanceCut(17_050_021)

	lag, ok := s.PeakLag()
	if !ok || lag != 14 {
		t.Fatalf("PeakLag = (%d, %v), want (14, true)", lag, ok)
	}

	// Reads reset it: a scrape with nothing new since the last one sees no peak, not the one
	// it already reported.
	lag2, ok2 := s.PeakLag()
	if !ok2 || lag2 != 0 {
		t.Fatalf("second PeakLag = (%d, %v), want (0, true): it must reset on read", lag2, ok2)
	}

	// A cut that does not move the watermark (a re-read of an already shipped object)
	// contributes no gap and no peak.
	s.advanceCut(17_050_021)
	if lag3, ok3 := s.PeakLag(); !ok3 || lag3 != 0 {
		t.Fatalf("PeakLag after a non-advancing cut = (%d, %v), want (0, true)", lag3, ok3)
	}
}
