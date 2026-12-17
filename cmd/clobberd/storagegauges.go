package main

import (
	"sync"
	"time"

	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
)

// What the cell's storage is doing, as series.
//
// The durability numbers the cell already published are sequences: clobber_journal_seq against
// clobber_shipped_seq is the recovery point, and clobber_snapshot_age_seconds is how much replay
// a restart costs. Both are about the log's position and neither is about the disk the log sits
// on, which is the other way this process dies. Every OOM and every full volume in this cell's
// history was diagnosed afterwards, out of a shell, by listing the directory and reading the
// kernel log. These are the same questions asked continuously, cheaply, from inside:
//
//	how much disk does each kind of file hold, and how much is left
//	how old is the oldest thing we are still keeping, per kind
//	how much went to the bucket, how long it spent going, and when it last succeeded
//	how much local disk the bucket bought back
//
// Cost. The directory survey is one walk with a stat per file and no reads, shared by every
// family behind a short cache, so a scrape costs one walk rather than fifteen. The shipper's
// accounting is a struct copy under the lock the shipping pass already takes.
//
// An empty group publishes counts and bytes (zero is a true reading) and publishes no age at
// all. A group with no files has no oldest file, and rendering that as a zero age would put a
// brand new segment on the dashboard every time the shipper pruned the last one.

// surveyTTL is how stale a shared directory reading may be. The push cadence is 15 seconds and
// the admin listener is scraped by hand on top of it, so a few seconds of sharing turns a burst
// of scrapes into one walk without ever showing a reading from a previous minute.
const surveyTTL = 5 * time.Second

// surveyCache holds the last directory reading and hands it to every family that asks within
// the TTL.
type surveyCache struct {
	dir string

	mu   sync.Mutex
	at   time.Time
	last journal.Survey
	ok   bool
}

// get returns the current reading, or ok false when the directory could not be surveyed at all.
// A failed walk publishes nothing rather than zeros: a scrape that cannot see the disk must not
// report an empty one.
func (c *surveyCache) get() (journal.Survey, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ok && time.Since(c.at) < surveyTTL {
		return c.last, true
	}
	s, err := journal.SurveyDir(c.dir)
	if err != nil {
		c.ok = false
		return journal.Survey{}, false
	}
	c.last, c.at, c.ok = s, time.Now(), true
	return s, true
}

// registerStorageGauges wires the data directory's shape onto a cell's metrics.
func registerStorageGauges(m *gateway.Metrics, dir string) {
	cache := &surveyCache{dir: dir}

	// count and bytes for a group, and the age of its oldest and newest file. Four families
	// per kind, one closure each, all reading the one cached survey.
	group := func(prefix, what string, pick func(journal.Survey) journal.Group) {
		m.AddGauge("clobber_"+prefix+"_files",
			"Number of "+what+" on the cell's disk.",
			func() []gateway.Sample {
				s, ok := cache.get()
				if !ok {
					return nil
				}
				return []gateway.Sample{{Value: float64(pick(s).Count)}}
			})
		m.AddGauge("clobber_"+prefix+"_bytes",
			"Disk held by "+what+".",
			func() []gateway.Sample {
				s, ok := cache.get()
				if !ok {
					return nil
				}
				return []gateway.Sample{{Value: float64(pick(s).Bytes)}}
			})
		m.AddGauge("clobber_"+prefix+"_oldest_age_seconds",
			"Age of the oldest of the "+what+". No sample means there are none.",
			func() []gateway.Sample {
				s, ok := cache.get()
				if !ok {
					return nil
				}
				g := pick(s)
				if g.Count == 0 || g.Oldest.IsZero() {
					return nil
				}
				return []gateway.Sample{{Value: time.Since(g.Oldest).Seconds()}}
			})
		m.AddGauge("clobber_"+prefix+"_newest_age_seconds",
			"Age of the newest of the "+what+". No sample means there are none.",
			func() []gateway.Sample {
				s, ok := cache.get()
				if !ok {
					return nil
				}
				g := pick(s)
				if g.Count == 0 || g.Newest.IsZero() {
					return nil
				}
				return []gateway.Sample{{Value: time.Since(g.Newest).Seconds()}}
			})
	}

	group("journal_segments", "journal segments the cell can still replay from",
		func(s journal.Survey) journal.Group { return s.Segments })
	group("local_snapshots", "snapshots kept on the local disk",
		func(s journal.Survey) journal.Group { return s.Snapshots })
	group("sealed_segments", "segments sealed away at a behaviour version boundary",
		func(s journal.Survey) journal.Group { return s.Sealed })
	// Temps are the one group whose healthy reading is zero. A .tmp that survives is a write
	// that died mid flight, and this cell has one on disk from exactly that (a snapshot killed
	// at the stop timeout), found by hand months after it happened.
	group("stray_temp", "unfinished writes left behind as .tmp files",
		func(s journal.Survey) journal.Group { return s.Temps })
	group("data_dir", "files under the cell's data directory, of every kind",
		func(s journal.Survey) journal.Group { return s.Total })

	m.AddGauge("clobber_disk_total_bytes",
		"Size of the filesystem the cell's data directory sits on.",
		func() []gateway.Sample {
			s, ok := cache.get()
			if !ok || s.DiskTotalBytes == 0 {
				return nil
			}
			return []gateway.Sample{{Value: float64(s.DiskTotalBytes)}}
		})
	m.AddGauge("clobber_disk_free_bytes",
		"Space left on the filesystem the cell's data directory sits on. A cell whose volume fills stops accepting commands.",
		func() []gateway.Sample {
			s, ok := cache.get()
			if !ok || s.DiskTotalBytes == 0 {
				return nil
			}
			return []gateway.Sample{{Value: float64(s.DiskFreeBytes)}}
		})
}

// registerShippingGauges wires the shipper's lifetime accounting onto a cell's metrics. Called
// only when shipping is on, next to clobber_shipped_seq. current answers the shipper, or nil
// before it exists: the gauges are registered before the listeners serve and the shipper is
// started after them (CLO-157), and in between every gauge here samples nothing.
func registerShippingGauges(m *gateway.Metrics, current func() *ship.Shipper) {
	stats := func() (ship.Stats, bool) {
		s := current()
		if s == nil {
			return ship.Stats{}, false
		}
		return s.Stats(), true
	}
	one := func(name, help string, pick func(ship.Stats) float64) {
		m.AddGauge(name, help, func() []gateway.Sample {
			st, ok := stats()
			if !ok {
				return nil
			}
			return []gateway.Sample{{Value: pick(st)}}
		})
	}

	one("clobber_ship_epoch", "The shipping epoch this process claimed. A change means a cell restarted or was fenced.",
		func(s ship.Stats) float64 { return float64(s.Epoch) })
	one("clobber_ship_snapshots_total", "Snapshots uploaded to the bucket, lifetime.",
		func(s ship.Stats) float64 { return float64(s.Snapshots) })
	one("clobber_ship_segments_total", "Closed journal segments uploaded whole, lifetime.",
		func(s ship.Stats) float64 { return float64(s.Segments) })
	one("clobber_ship_chunks_total", "Tail chunks of the active segment uploaded, lifetime. One per cadence that had new bytes.",
		func(s ship.Stats) float64 { return float64(s.Chunks) })
	one("clobber_ship_bytes_total", "Bytes uploaded to the bucket, lifetime. This is the egress the bucket bills for.",
		func(s ship.Stats) float64 { return float64(s.Bytes) })
	one("clobber_ship_seconds_total", "Time spent inside the object store's Put, lifetime. Over the upload counts it is the mean upload.",
		func(s ship.Stats) float64 { return s.Seconds })
	one("clobber_ship_failures_total", "Shipping stages that failed, lifetime. Alert on the rate, not the total.",
		func(s ship.Stats) float64 { return float64(s.Failures) })
	one("clobber_ship_consecutive_failures", "The current run of failing passes, zero when the last pass was clean. This is the one to page on.",
		func(s ship.Stats) float64 { return float64(s.Consecutive) })
	one("clobber_ship_pruned_files_total", "Local files deleted because the bucket holds them, lifetime.",
		func(s ship.Stats) float64 { return float64(s.PrunedFiles) })
	one("clobber_ship_pruned_bytes_total", "Local disk reclaimed because the bucket holds it, lifetime.",
		func(s ship.Stats) float64 { return float64(s.PrunedBytes) })

	// The two ages. Absent until the first one happens, for the same reason an empty file
	// group publishes no age: a shipper that has never succeeded is not a shipper that
	// succeeded at the epoch.
	m.AddGauge("clobber_ship_last_upload_age_seconds",
		"Seconds since the last object the bucket accepted. No sample means this shipper has never uploaded one.",
		func() []gateway.Sample {
			st, ok := stats()
			if !ok {
				return nil
			}
			if st.LastUpload.IsZero() {
				return nil
			}
			return []gateway.Sample{{Value: time.Since(st.LastUpload).Seconds()}}
		})
	m.AddGauge("clobber_ship_last_clean_pass_age_seconds",
		"Seconds since a shipping pass where every stage succeeded. No sample means none has.",
		func() []gateway.Sample {
			st, ok := stats()
			if !ok {
				return nil
			}
			if st.LastPassOK.IsZero() {
				return nil
			}
			return []gateway.Sample{{Value: time.Since(st.LastPassOK).Seconds()}}
		})

	// The recovery point lag, at its peak rather than its instant: the 15 second push samples
	// the 5 second shipping sawtooth at a fixed phase (three cadences per scrape), so the
	// instantaneous journal_seq minus shipped_seq reads a near constant number instead of the
	// real 1 to 32 command range. The shipper records the peak at every cut; this only reads
	// it and resets it, so consecutive scrapes never double count. No sample until the
	// first upload of the epoch, for the same reason clobber_ship_last_upload_age_seconds has
	// none: before that, "lag" is the whole journal, which is a restart, not a durability floor
	// moving.
	m.AddGauge("clobber_ship_lag_commands",
		"Peak recovery point lag since the last scrape: how far the journal got ahead of the bucket at the widest point of the shipping sawtooth. No sample means this shipper has never uploaded.",
		func() []gateway.Sample {
			shipper := current()
			if shipper == nil {
				return nil
			}
			lag, ok := shipper.PeakLag()
			if !ok {
				return nil
			}
			return []gateway.Sample{{Value: float64(lag)}}
		})
}
