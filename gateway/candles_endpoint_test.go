package gateway

import "testing"

// The bucket window, which is arithmetic and therefore testable without a clock or a database.
// The case that matters is the last one: it is the one second per minute that was returning a
// range ending at the previous bucket, so a caller who traded a moment ago got nothing back.
func TestCandleRange(t *testing.T) {
	const minute = int64(60)
	for _, tc := range []struct {
		name             string
		from, to, step   int64
		toDefaulted      bool
		wantFrom, wantTo int64
	}{
		{
			name: "from aligns down to its bucket",
			from: 1000*minute + 17, to: 1005*minute + 30, step: minute,
			wantFrom: 1000 * minute, wantTo: 1006 * minute,
		},
		{
			name: "a bucket that started before to is included whole",
			from: 1000 * minute, to: 1005*minute + 1, step: minute,
			wantFrom: 1000 * minute, wantTo: 1006 * minute,
		},
		{
			name: "an explicit to on a boundary is exclusive, as documented",
			from: 1000 * minute, to: 1005 * minute, step: minute,
			wantFrom: 1000 * minute, wantTo: 1005 * minute,
		},
		{
			name: "the defaulted to reaches the present even on a boundary second",
			from: 1000 * minute, to: 1005 * minute, step: minute, toDefaulted: true,
			wantFrom: 1000 * minute, wantTo: 1006 * minute,
		},
		{
			name: "the defaulted to mid bucket is unchanged",
			from: 1000 * minute, to: 1005*minute + 42, step: minute, toDefaulted: true,
			wantFrom: 1000 * minute, wantTo: 1006 * minute,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotFrom, gotTo := candleRange(tc.from, tc.to, tc.step, tc.toDefaulted)
			if gotFrom != tc.wantFrom || gotTo != tc.wantTo {
				t.Fatalf("candleRange(%d, %d, %d, %v) = [%d, %d), want [%d, %d)",
					tc.from, tc.to, tc.step, tc.toDefaulted, gotFrom, gotTo, tc.wantFrom, tc.wantTo)
			}
		})
	}
}

// Whatever the interval, the forming bucket is in the defaulted range: the hole was one second
// per bucket, so a coarser interval hid it for longer rather than not having it.
func TestCandleRangeReachesTheFormingBucketAtEveryInterval(t *testing.T) {
	for interval, step := range candleIntervals {
		now := int64(1_700_000_000)
		now -= mod(now, step) // exactly on a bucket's opening second, the failing case
		_, to := candleRange(now-10*step, now, step, true)
		if to != now+step {
			t.Fatalf("%s: defaulted range ends at %d, want the forming bucket's end %d", interval, to, now+step)
		}
	}
}
