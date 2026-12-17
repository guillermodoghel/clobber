package gateway

import "time"

// The journal's own scrape-time samples: the group commit, measured.
//
// DECISIONS 2026-08-03 settled that the commit window is not a timer. The batch is whatever
// arrives during the in-flight fsync, so the window IS one fsync latency and the storage sets
// it. That was a measurement, taken once and written down; a measurement that is never taken
// again is a claim. clobber_fsync_seconds makes it a live series, so a disk that got slower
// shows up as a shape change on a dashboard instead of as a support ticket about acks.
//
// The journal keeps a real histogram (journal.FsyncStats, the same bucket shape as
// clobber_ack_seconds), and Metrics.AddHistogram renders it exactly like clobber_ack_seconds:
// cumulative le-labelled buckets, then _sum and _count. The two counters below stay as gauges
// because they answer a different question than the histogram's own _sum/_count: fsyncs_total
// is the fsync count and group_commit_commands_total is what those fsyncs made durable, and
// dividing the second by the first is the group commit batch size, the other half of the same
// claim.
//
// Cost per scrape: three FsyncStats calls, each one mutex and a 13 element copy.

// registerJournalGauges wires the journal's samplers onto a cell's metrics. Called once at
// composition, from registerEngineGauges.
func (g *Gateway) registerJournalGauges() {
	g.metrics.AddHistogram("clobber_fsync_seconds",
		"Journal fsync latency: one group commit, journal-append through disk-durable.",
		func() Histogram {
			s := g.fsyncStats()
			return Histogram{Bounds: s.Bounds, Counts: s.Counts, Sum: s.Sum, Count: s.Count}
		})
	g.metrics.AddGauge("clobber_fsyncs_total",
		"Journal fsyncs, lifetime. One per group commit batch.",
		func() []Sample {
			return []Sample{{Value: float64(g.fsyncStats().Count)}}
		})
	g.metrics.AddGauge("clobber_group_commit_commands_total",
		"Commands made durable by those fsyncs, lifetime. Over clobber_fsyncs_total it is the batch size, which is the group commit window measured rather than asserted.",
		func() []Sample {
			return []Sample{{Value: float64(g.fsyncStats().Commands)}}
		})
}

// fsyncBatchSaturationCeiling is the group commit batch size the M5.5 trigger normalises
// against: "EBS batching saturates near 8x on both volume types" (PERFORMANCE.md section 4,
// "The journal and the disks"), the figure that generalises across gp3 (~7x) and io2 (~8x), the
// two catalog tiers. It is a rough normaliser, not a hard limit: a box on APFS or NVMe batches
// 20-25x under the same load per the same table, so a saturation reading above 1 there is
// expected and fine, not an alert.
const fsyncBatchSaturationCeiling = 8.0

// fsyncWindowSpan is how far back fsyncBatchSaturation looks for its rate: the card's "over the
// last minute".
const fsyncWindowSpan = time.Minute

// fsyncWinSample is one snapshot of the journal's lifetime fsync counters, timestamped so the
// window can be pruned and a rate taken between two points in it.
type fsyncWinSample struct {
	at       time.Time
	count    uint64
	commands uint64
}

// fsyncBatchSaturation turns journal.FsyncStats' lifetime counters (Count fsyncs, Commands made
// durable) into "commands per fsync over the last minute", divided by fsyncBatchSaturationCeiling.
// FsyncStats itself is cumulative since process start, the right shape for the lifetime
// clobber_fsyncs_total / clobber_group_commit_commands_total pair above but the wrong shape for a
// live rate, so this keeps its own rolling window: every call samples the current counters,
// prunes anything older than fsyncWindowSpan, and reads the ratio between the oldest sample still
// in the window and the newest (now). Driven by whichever caller asks first (a /healthz request,
// a /metrics scrape): no dedicated goroutine or ticker, the pull-only shape every other gauge in
// this file already has.
//
// Fewer than two samples in the window, or no fsyncs between them, reports 0: an idle cell has an
// undefined batch size, and 0 is the honest reading, not NaN or a stale number left over from
// before the window opened.
func (g *Gateway) fsyncBatchSaturation() float64 {
	s := g.fsyncStats()
	now := time.Now()
	sample := fsyncWinSample{at: now, count: s.Count, commands: s.Commands}

	g.fsyncWinMu.Lock()
	defer g.fsyncWinMu.Unlock()
	g.fsyncWin = append(g.fsyncWin, sample)
	cutoff := now.Add(-fsyncWindowSpan)
	i := 0
	for i < len(g.fsyncWin) && g.fsyncWin[i].at.Before(cutoff) {
		i++
	}
	// Keep one sample at or before the cutoff when one exists, so the window always has a floor
	// to measure from instead of shrinking to nothing right after every prune.
	if i > 0 {
		i--
	}
	g.fsyncWin = g.fsyncWin[i:]

	oldest := g.fsyncWin[0]
	deltaFsyncs := sample.count - oldest.count
	if deltaFsyncs == 0 {
		return 0
	}
	deltaCommands := sample.commands - oldest.commands
	batchSize := float64(deltaCommands) / float64(deltaFsyncs)
	return batchSize / fsyncBatchSaturationCeiling
}
