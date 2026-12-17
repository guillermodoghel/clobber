// Package ship uploads a cell's journal and snapshots to an object store, which is the floor of
// the durability ladder: what an acked command survives when the disk and the AZ are both gone.
//
// The name covers one of three jobs, and the other two surprise everyone who goes by it: this
// package also DELETES local files (the retention half runs at the end of every pass, and it is
// what keeps a 25 GiB volume from filling) and OWNS THE FENCING LEASE (a cell that cannot claim
// its epoch refuses to start, on purpose). Uploading is only the first third.
//
// The cadence and layout come from DECISIONS 2026-08-04 ("Segment shipping has a cadence, so
// the RPO is a number" and "The fencing lock moves to an object-store CAS lease"):
//
//   - Closed segments ship whole the moment rotation is noticed. They are immutable.
//   - The active segment ships as tail chunks: every cadence, only if new bytes exist, the
//     delta since the last chunk, cut at the last complete record (journal.SafeCut makes the
//     cut exact and reports the sequence it lands on, which is what clobber_shipped_seq
//     reads). Restore concatenates chunks into a valid journal prefix and the ordinary torn
//     tail scanner handles the result.
//   - Snapshots ship as they appear.
//   - Everything lives under an epoch prefix. A shipper claims its epoch with a CAS on the
//     lease object at startup, so a fenced predecessor's late uploads land in a dead epoch and
//     restore ignores them by construction. An epoch is self contained: it starts from the
//     newest snapshot the claimant holds, so restore never reads across epochs.
//
// Local retention rides the same loop: segments whose every record is covered by the second
// newest shipped snapshot are deleted locally, which is what keeps a 25 GiB sandbox volume from
// filling while the bucket keeps the long history.
package ship

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/journal"
)

// DefaultCadence is how often the active segment's new bytes ship. The published design target
// (internal until measured): disk-and-AZ-death RPO at most two cadences.
const DefaultCadence = 5 * time.Second

// keepSnapshots is how many snapshots stay on the local disk; older ones are deleted once
// shipped. Two, so a corrupt newest snapshot still leaves a local recovery point. The number is
// journal's, so a cell that ships nowhere and prunes its own keeps the same depth.
const keepSnapshots = journal.KeepSnapshots

// downAfter is how many consecutive failed passes turn the warning into an error. Three passes
// on the default cadence is fifteen seconds of a bucket that cannot be written: past that the
// cell's durability floor is gone, which is not a hiccup.
const downAfter = 3

// heartbeat is how often a healthy shipper says so at info level even when nothing notable
// happened. Chunks ship every cadence and one line per chunk at info would be seventeen
// thousand lines a day; one a minute is enough to tell a live shipper from a dead one, which
// is the question the log could not answer at all before.
const heartbeat = time.Minute

// logger is where this package's lines go. Nil until composition sets one, so the tests and
// the offline drills stay silent.
//
// Before this the package had exactly three log calls and all three were error paths: a
// healthy shipper and a dead one produced identical output, which is to say none. The
// successes are the half that makes the durability floor observable.
var logger atomic.Pointer[clog.Logger]

// SetLogger points the shipper's lines at a logger. Composition only, before Run.
func SetLogger(l clog.Logger) {
	c := l.Component("ship")
	logger.Store(&c)
}

func log() clog.Logger {
	if p := logger.Load(); p != nil {
		return *p
	}
	return clog.Logger{}
}

// Shipper watches one cell's data directory and keeps the bucket no more than one cadence
// behind. One shipper per cell; it owns the epoch it claimed.
type Shipper struct {
	dir    string
	store  blob.Store
	prefix string
	epoch  uint64

	cadence time.Duration

	// Tracer roots one span per Tick pass (ship.pass, service clobber-snapshot's neighbour
	// clobber-ship) with children per stage. A nil Tracer is a working no-op (see
	// internal/otlp), so shipping with tracing off pays one nil check per pass; set once by
	// composition before Run, never mutated after (DECISIONS "Observability moves to New Relic's
	// OTLP intake").
	Tracer *otlp.Tracer

	shippedSegs  map[string]bool // segment base name, shipped whole
	shippedSnaps map[string]bool // snapshot base name
	tailBase     string          // active segment being chunked
	tailOffset   int64           // bytes of it already in the bucket
	baseSnapSeq  uint64          // the snapshot this epoch stands on; segments below it never ship

	// keepLocal makes this shipper a shadow (CLO-190): it never deletes local files, because it
	// runs ahead of the bucket's shipper and a segment it holds may not be in the bucket yet;
	// it prunes its own store instead, with the rule pruneLocal applies to the disk.
	keepLocal bool

	// mu guards what the metrics scrape reads while a pass is running.
	mu sync.Mutex
	// shippedSeq is the last journal sequence the bucket is known to hold. Next to
	// clobber_journal_seq it is the RPO, live.
	shippedSeq uint64
	// peakLag is the largest gap a tail cut has closed since the last PeakLag read: the widest
	// point of the sawtooth between two shipping passes. Reset on read, so a 15 second scrape
	// sees the peak of up to three 5 second cadences instead of sampling the sawtooth at
	// whatever phase the scrape happens to land on. Fed by advanceCut alone, never by the
	// snapshot and whole segment backfill, which is catch-up and not a cadence.
	peakLag uint64
	// firstCutDone gates peakLag past the epoch's first tail cut. That cut closes everything
	// the base snapshot and the closed segments did not cover, which is a restart catching up,
	// not a recovery point: on the 2026-08-30 deploy it published 17,040,546 commands, the
	// whole journal, which is the artifact this gauge exists to remove.
	firstCutDone bool
	// Counters since the last heartbeat, plus the consecutive failure run.
	sinceChunks int
	sinceBytes  int64
	lastBeat    time.Time
	consecutive int
	// Lifetime accounting, read by Stats and published as metrics. The log already carried
	// every one of these events one line at a time, which answers "what happened" and not
	// "how much" or "how long ago", and those are the two questions an operator watching a
	// durability floor actually has.
	upSnapshots int64
	upSegments  int64
	upChunks    int64
	upBytes     int64
	upSeconds   float64
	failures    int64
	prunedFiles int64
	prunedBytes int64
	lastUpload  time.Time
	lastPassOK  time.Time
}

// Stats is the shipper's lifetime accounting plus where it stands right now. Taken under the
// same lock the shipping pass holds, so it is one consistent reading rather than eight racing
// ones.
type Stats struct {
	Epoch      uint64
	ShippedSeq uint64

	Snapshots int64 // objects uploaded, lifetime
	Segments  int64
	Chunks    int64
	Bytes     int64   // bytes uploaded, lifetime
	Seconds   float64 // time inside the store's Put, lifetime

	Failures    int64 // failing stages, lifetime
	Consecutive int   // the current failure run, zero when the last pass was clean

	PrunedFiles int64 // local files deleted because the bucket holds them
	PrunedBytes int64

	// Zero until the first one happens. A caller publishing an age has to check.
	LastUpload time.Time // the last successful Put
	LastPassOK time.Time // the last pass where every stage succeeded
}

// Stats reports the shipper's accounting. Safe to call from a metrics scrape while Run is
// shipping.
func (s *Shipper) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{
		Epoch:       s.epoch,
		ShippedSeq:  s.shippedSeq,
		Snapshots:   s.upSnapshots,
		Segments:    s.upSegments,
		Chunks:      s.upChunks,
		Bytes:       s.upBytes,
		Seconds:     s.upSeconds,
		Failures:    s.failures,
		Consecutive: s.consecutive,
		PrunedFiles: s.prunedFiles,
		PrunedBytes: s.prunedBytes,
		LastUpload:  s.lastUpload,
		LastPassOK:  s.lastPassOK,
	}
}

// uploaded folds one successful Put into the accounting. kind is what went up, so the three
// object kinds stay separable: a cell shipping chunks and no snapshots is a different picture
// from one shipping neither.
func (s *Shipper) uploaded(kind string, bytes int, took time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "snapshot":
		s.upSnapshots++
	case "segment":
		s.upSegments++
	case "chunk":
		s.upChunks++
	}
	s.upBytes += int64(bytes)
	s.upSeconds += took.Seconds()
	s.lastUpload = time.Now()
}

// pruned folds one local deletion into the accounting.
func (s *Shipper) pruned(bytes int64) {
	s.mu.Lock()
	s.prunedFiles++
	s.prunedBytes += bytes
	s.mu.Unlock()
}

// lease is the epoch lease object, one per prefix. CAS on it is the fence.
type lease struct {
	Epoch     uint64 `json:"epoch"`
	Holder    string `json:"holder"`
	Behaviour uint32 `json:"behaviour_version"`
	ClaimedAt string `json:"claimed_at"`
}

// New claims the next epoch and returns a shipper ready to Run. holder names this process in
// the lease (host name and pid make a fine default at the call site).
func New(ctx context.Context, store blob.Store, prefix, dir, holder string) (*Shipper, error) {
	s := &Shipper{
		dir:          dir,
		store:        store,
		prefix:       strings.TrimSuffix(prefix, "/"),
		cadence:      DefaultCadence,
		shippedSegs:  map[string]bool{},
		shippedSnaps: map[string]bool{},
	}
	if err := s.claimEpoch(ctx, holder); err != nil {
		log().Error().Err(err).Str("path", s.prefix).Str("holder", holder).
			Msg("🚨 shipping could not claim an epoch, this cell has no durability floor")
		return nil, err
	}
	log().Info().Uint64("epoch", s.epoch).Str("path", s.prefix).Str("dir", dir).
		Str("holder", holder).Uint32("behaviour_version", engine.BehaviourVersion).
		Msg("📤 shipping epoch claimed")
	return s, nil
}

// claimEpoch bumps the lease. A lost CAS means another claimant moved first; the claim retries
// on top of what it read, and gives up only on a store that keeps refusing.
func (s *Shipper) claimEpoch(ctx context.Context, holder string) error {
	for attempt := 0; attempt < 5; attempt++ {
		cur, err := s.store.Get(ctx, s.leaseKey())
		next := lease{
			Epoch:     1,
			Holder:    holder,
			Behaviour: engine.BehaviourVersion,
			ClaimedAt: time.Now().UTC().Format(time.RFC3339),
		}
		switch {
		case err == nil:
			var have lease
			if jerr := json.Unmarshal(cur, &have); jerr == nil {
				next.Epoch = have.Epoch + 1
			}
			body, _ := json.Marshal(next)
			// CAS against the exact bytes read: re-Get inside the loop keeps this honest.
			objs, lerr := s.store.List(ctx, s.leaseKey())
			if lerr != nil || len(objs) == 0 {
				return fmt.Errorf("ship: reading the lease's etag: %v", lerr)
			}
			if _, cerr := s.store.PutIfMatch(ctx, s.leaseKey(), body, objs[0].ETag); cerr == nil {
				s.epoch = next.Epoch
				return nil
			} else if !errors.Is(cerr, blob.ErrPrecondition) {
				return cerr
			}
		case errors.Is(err, blob.ErrNotFound):
			body, _ := json.Marshal(next)
			if _, cerr := s.store.PutIfAbsent(ctx, s.leaseKey(), body); cerr == nil {
				s.epoch = 1
				return nil
			} else if !errors.Is(cerr, blob.ErrPrecondition) {
				return cerr
			}
		default:
			return err
		}
	}
	return fmt.Errorf("ship: could not claim an epoch after 5 attempts: the lease keeps moving")
}

func (s *Shipper) leaseKey() string { return s.prefix + "/lease" }

func (s *Shipper) epochPrefix() string {
	return fmt.Sprintf("%s/e%010d", s.prefix, s.epoch)
}

// Epoch reports the claimed epoch, for the operator's log.
func (s *Shipper) Epoch() uint64 { return s.epoch }

// ShadowCadence is how often the shadow copy of a journal ships by default: one second, so
// instance death on an NVMe cell costs at most a cadence of acked commands (the contract states
// two, the same margin the bucket's RPO carries). Not less, because every chunk is one object
// and a restore lists them all: 86,400 a day at one second, ten times that at a tenth.
const ShadowCadence = time.Second

// SetCadence changes how often the active segment's new bytes ship. Composition only, before
// Run; the bucket's shipper keeps DefaultCadence, the shadow's takes ShadowCadence.
func (s *Shipper) SetCadence(d time.Duration) {
	if d > 0 {
		s.cadence = d
	}
}

// Cadence reports how often this shipper cuts, for the operator's log.
func (s *Shipper) Cadence() time.Duration { return s.cadence }

// KeepLocal turns this shipper into a shadow: the copy of the journal that lives on a volume
// of the same box (CLO-190). A shadow ships the same objects as the bucket's shipper, faster,
// and never deletes a local file, because it runs ahead of the bucket and the file it would
// delete may not be in the bucket yet. It prunes its own store instead: what the newest two
// snapshots make redundant goes, so a one second cadence of chunks does not fill the volume.
func (s *Shipper) KeepLocal() { s.keepLocal = true }

// The shipping routine: three stages, and a trigger that says which of the four things that can
// start a pass did. internal/clog/routine.go is the vocabulary.
//
//	1 snapshots  every local snapshot the epoch does not hold yet, oldest first
//	2 segments   closed segments whole, then the active one as a tail chunk
//	3 prune      local files the bucket already holds, past the keep count
//
// The counter answers a different question here from the snapshot's or the sweep's. A pass runs
// every five seconds and almost always says nothing, so its lines are not a sequence anybody
// watches go by: the fraction is there to say WHICH stage produced a line, because "snapshot
// shipped" and "local snapshot pruned" are two stages of one pass and used to read as two
// unrelated events. The announce is at debug for the reason the heartbeat is (DECISIONS
// 2026-08-26): 17,280 passes a day at info is the noise that makes the useful lines unreadable.
const shipSteps = 3

func shipRoutine() *clog.Routine {
	return &clog.Routine{
		Name:  "ship",
		Steps: shipSteps,
		Mark:  "📤",
		Glyphs: map[string]string{
			"snapshots": "📤",
			"segments":  "📤",
			"prune":     "🧹",
		},
		Log: log(),
	}
}

// Run ships on the cadence until ctx ends. The first pass runs immediately, so a fresh epoch
// is restorable within one round trip of starting.
func (s *Shipper) Run(ctx context.Context) {
	t := time.NewTicker(s.cadence)
	defer t.Stop()
	// The first pass is "boot" and the rest are "cadence": the same work, but the boot pass is
	// the one that ships a whole backlog and takes seconds where the others take milliseconds,
	// so a reader wondering why one pass was slow has the answer on its lines.
	trigger := "boot"
	for {
		s.tick(ctx, trigger)
		trigger = "cadence"
		select {
		case <-ctx.Done():
			// One last cut, so a graceful drain ships its tail.
			s.tick(context.Background(), "drain")
			return
		case <-t.C:
		}
	}
}

// Tick is one shipping pass: snapshots, closed segments, the active tail, local retention.
// Exported because the drill and the tests drive it directly.
//
// One root span per pass, its own APM service (clobber-ship), with seq.from and seq.to so a
// request trace can be pivoted to the pass that shipped it: seq.from is where the bucket stood
// when the pass started, seq.to is where it stands when it ends. A nil s.Tracer makes every
// span in this pass a no-op (internal/otlp), which is the whole cost of tracing being off.
//
// It runs on the "direct" trigger, because a pass driven by hand is exactly a pass nothing
// scheduled; Run owns the cadence and names the passes it starts.
func (s *Shipper) Tick(ctx context.Context) { s.tick(ctx, "direct") }

// tick is Tick with the trigger named, so every line the pass writes says what started it.
func (s *Shipper) tick(ctx context.Context, trigger string) {
	pass := s.Tracer.Start("ship.pass", otlp.KindInternal).SetService("clobber-ship")
	// The bucket's own spans hang off this pass: the object store decorator (blob/trace.go)
	// reads the parent out of the context, so every PUT and GET of the pass is attributed to
	// it without a span being threaded through the stages by hand.
	ctx = otlp.WithSpan(ctx, pass)
	run := shipRoutine().Start(trigger)
	run.AnnounceAt(clog.LevelDebug, "a pass over %s every %s: snapshots, then segments, then the local files the bucket already holds",
		s.dir, s.cadence)
	seqFrom := s.ShippedSeq()
	failed := false
	if err := s.shipSnapshots(ctx, pass, run.At(1, "snapshots")); err != nil {
		s.failed(run, "snapshots", err)
		failed = true
	}
	if err := s.shipSegments(ctx, pass, run.At(2, "segments")); err != nil {
		s.failed(run, "segments", err)
		failed = true
	}
	if s.keepLocal {
		if err := s.pruneStore(ctx, pass, run.At(3, "prune")); err != nil {
			s.failed(run, "shadow retention", err)
			failed = true
		}
	} else if err := s.pruneLocal(pass, run.At(3, "prune")); err != nil {
		s.failed(run, "local retention", err)
		failed = true
	}
	if !failed {
		s.succeeded()
	}
	s.beat()
	pass.Set(otlp.Int("epoch", int64(s.epoch)), otlp.Int("seq.from", int64(seqFrom)),
		otlp.Int("seq.to", int64(s.ShippedSeq())))
	if failed {
		pass.Error("shipping pass failed, see the stage spans and the log")
	}
	pass.End()
}

// failed accounts one failing stage. The first failures are warnings, because the next pass
// retries by construction (the shipped sets only advance on success); a run of them is an
// error, because at that point the bucket is not holding what an acked command was promised.
func (s *Shipper) failed(run *clog.Run, stage string, err error) {
	s.mu.Lock()
	s.consecutive++
	s.failures++
	n := s.consecutive
	s.mu.Unlock()
	lv := clog.LevelWarn
	msg := "shipping pass failed, retrying next cadence"
	if n >= downAfter {
		lv, msg = clog.LevelError, "shipping is down: the bucket has not accepted an upload for several passes"
	}
	// Not Fail: a stage that failed does not end the pass (the next two stages still run, and
	// the next pass retries by construction), and the first failures are warnings. The prefix
	// is still worth having, because it says which of the three stages the bucket refused.
	run.Send(run.Event(lv).Err(err).Str("stage", stage).Uint64("epoch", s.epoch).
		Int("consecutive", n), "%s", msg)
}

// succeeded closes a failure run, and says so: a recovery nobody is told about is an incident
// that stays open in somebody's head.
func (s *Shipper) succeeded() {
	s.mu.Lock()
	n := s.consecutive
	s.consecutive = 0
	s.lastPassOK = time.Now()
	s.mu.Unlock()
	if n > 0 {
		log().Info().Uint64("epoch", s.epoch).Int("failed_passes", n).
			Msg("✅ shipping recovered")
	}
}

// beat is the periodic proof of life: what went up since the last one and where the bucket
// stands. Silent when nothing shipped, so an idle cell stays quiet. Debug, not info: one line
// a minute for "still alive" is 1,440 lines a day saying what clobber_shipped_seq already says
// continuously; info is for what changes (an epoch, a snapshot, a whole segment, a failure).
func (s *Shipper) beat() {
	now := time.Now()
	s.mu.Lock()
	if s.lastBeat.IsZero() {
		s.lastBeat = now
	}
	due := now.Sub(s.lastBeat) >= heartbeat && s.sinceChunks > 0
	chunks, bytes, seq := s.sinceChunks, s.sinceBytes, s.shippedSeq
	since := now.Sub(s.lastBeat)
	if due {
		s.sinceChunks, s.sinceBytes, s.lastBeat = 0, 0, now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	log().Debug().Uint64("epoch", s.epoch).Int("chunks", chunks).Int64("bytes", bytes).
		Uint64("shipped_seq", seq).Float64("duration_ms", clog.MS(since)).
		Msgf("shipping: %d chunks, %s, bucket at seq %d", chunks, human(bytes), seq)
}

// advance moves the shipped watermark forward. Only ever forward: a pass that re-reads an
// older object must not walk the RPO backwards.
//
// This is the backfill path: snapshots and whole closed segments. It moves the watermark and
// records no peak, because the distance it covers is whatever the epoch had left to catch up
// on, not a gap the shipping cadence let open. advanceCut is the other one.
func (s *Shipper) advance(seq uint64) {
	s.mu.Lock()
	if seq > s.shippedSeq {
		s.shippedSeq = seq
	}
	s.mu.Unlock()
}

// advanceCut moves the watermark for a tail chunk, the cut that happens once per cadence, and
// folds the gap it closed into peakLag. That gap is the lag a live dashboard would have read an
// instant before the cut: shippedSeq stood still since the last one while the journal kept
// growing. It is the sawtooth's peak up to whatever arrived while the cut itself was being read
// and uploaded, so it understates by that much and never overstates.
//
// The epoch's first cut is skipped, and skipping it is the whole point: a shipper that has just
// claimed an epoch has a watermark sitting at its base snapshot, so its first cut closes a
// restart's worth of catch-up rather than a cadence's worth of writes. Measured on the
// 2026-08-30 deploy, before this guard existed: 17,040,546 commands, the whole journal, exactly
// the spike the gauge was built to stop drawing (DECISIONS "Segment shipping has a cadence, so
// the RPO is a number").
func (s *Shipper) advanceCut(seq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq <= s.shippedSeq {
		return
	}
	if s.firstCutDone {
		if jump := seq - s.shippedSeq; jump > s.peakLag {
			s.peakLag = jump
		}
	}
	s.firstCutDone = true
	s.shippedSeq = seq
}

// ShippedSeq is the last journal sequence the bucket is known to hold. Zero until the first
// successful upload of this epoch.
func (s *Shipper) ShippedSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shippedSeq
}

// PeakLag reports the largest recovery point lag observed since the last call, then resets it
// to zero: the maximum since the last scrape, not the instantaneous value, because the 15
// second metrics push samples the 5 second shipping sawtooth at a fixed phase and would
// otherwise read a near constant number instead of the real 1 to 32 command range.
//
// ok is false before the first successful upload of this epoch, the same shape
// clobber_ship_last_upload_age_seconds already uses: before any upload, the "lag" would be the
// whole journal, which is not a durability floor moving, it is a restart, and a restart must
// not draw a spike the size of the whole log.
func (s *Shipper) PeakLag() (lag uint64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastUpload.IsZero() {
		s.peakLag = 0
		return 0, false
	}
	lag = s.peakLag
	s.peakLag = 0
	return lag, true
}

// shipSnapshots uploads every local snapshot the epoch does not hold yet, oldest first, and
// pins the epoch's base on the first pass: segments wholly below the newest snapshot at claim
// time are covered by it and never ship.
func (s *Shipper) shipSnapshots(ctx context.Context, parent *otlp.Span, run *clog.Run) (err error) {
	span := parent.Child("ship.snapshot", otlp.KindInternal).SetService("clobber-ship")
	var bytes int64
	defer func() {
		span.Set(otlp.Int("epoch", int64(s.epoch)), otlp.Int("bytes", bytes))
		if err != nil {
			span.Error(err.Error())
		}
		span.End()
	}()
	snaps, err := journal.Snapshots(s.dir)
	if err != nil {
		return err
	}
	if s.baseSnapSeq == 0 && len(snaps) > 0 {
		s.baseSnapSeq = journal.SnapshotSeq(snaps[len(snaps)-1])
	}
	for _, path := range snaps {
		base := filepath.Base(path)
		if s.shippedSnaps[base] {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		key := s.epochPrefix() + "/snapshots/" + base
		start := time.Now()
		if err := s.store.Put(ctx, key, data); err != nil {
			return err
		}
		s.uploaded("snapshot", len(data), time.Since(start))
		bytes += int64(len(data))
		s.shippedSnaps[base] = true
		s.advance(journal.SnapshotSeq(base))
		run.Send(run.Info().Uint64("epoch", s.epoch).Str("snapshot", base).
			Uint64("seq", journal.SnapshotSeq(base)).Int("bytes", len(data)).
			Float64("duration_ms", clog.MS(time.Since(start))).Str("key", key),
			"snapshot shipped: %s (seq %d, %s in %.1f s)", base, journal.SnapshotSeq(base),
			human(int64(len(data))), time.Since(start).Seconds())
	}
	return nil
}

// shipSegments uploads closed segments whole and the active segment as chunks. Segments whose
// every record predates the epoch's base snapshot are skipped: the snapshot covers them.
func (s *Shipper) shipSegments(ctx context.Context, parent *otlp.Span, run *clog.Run) (err error) {
	span := parent.Child("ship.segment", otlp.KindInternal).SetService("clobber-ship")
	var bytes int64
	defer func() {
		span.Set(otlp.Int("epoch", int64(s.epoch)), otlp.Int("bytes", bytes))
		if err != nil {
			span.Error(err.Error())
		}
		span.End()
	}()
	segs, err := journal.Segments(s.dir)
	if err != nil {
		return err
	}
	if len(segs) == 0 {
		return nil
	}
	for i, path := range segs {
		base := filepath.Base(path)
		active := i == len(segs)-1
		if !active {
			if s.shippedSegs[base] {
				continue
			}
			// Covered check: every record in this segment is below the next segment's first,
			// so the segment is fully below the base snapshot when its successor starts at or
			// below it.
			if next := segFirst(segs[i+1]); s.baseSnapSeq > 0 && next <= s.baseSnapSeq+1 {
				s.shippedSegs[base] = true
				s.advance(s.baseSnapSeq)
				run.Send(run.Debug().Uint64("epoch", s.epoch).Str("segment", base).
					Uint64("snapshot_seq", s.baseSnapSeq),
					"segment covered by the epoch's base snapshot, not shipped")
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			key := s.epochPrefix() + "/segments/" + base
			start := time.Now()
			if err := s.store.Put(ctx, key, data); err != nil {
				return err
			}
			s.uploaded("segment", len(data), time.Since(start))
			bytes += int64(len(data))
			s.shippedSegs[base] = true
			s.advance(segFirst(segs[i+1]) - 1)
			run.Send(run.Info().Uint64("epoch", s.epoch).Str("segment", base).Int("bytes", len(data)).
				Uint64("from_seq", segFirst(path)).Uint64("to_seq", segFirst(segs[i+1])-1).
				Float64("duration_ms", clog.MS(time.Since(start))).Str("key", key),
				"segment shipped whole: %s (seq %d to %d, %s in %.1f s)", base,
				segFirst(path), segFirst(segs[i+1])-1, human(int64(len(data))),
				time.Since(start).Seconds())
			continue
		}

		// The active segment. Rotation shows up as a changed name; the closed predecessor was
		// handled above as a whole segment, superseding its chunks. Always the last element,
		// so returning here is the same as falling through to the loop's end.
		return s.shipActiveTail(ctx, parent, run, path, base)
	}
	return nil
}

// shipActiveTail chunks and uploads the new safe bytes of the active segment since the last
// chunk, under its own ship.chunk child span (epoch, bytes, and the sequence the cut landed
// on, which is exactly what advance turns into clobber_shipped_seq). Nothing to upload since
// the last cut opens no span at all: it did no work worth a trace.
func (s *Shipper) shipActiveTail(ctx context.Context, parent *otlp.Span, run *clog.Run, path, base string) (err error) {
	if s.tailBase != base {
		s.tailBase = base
		s.tailOffset = 0
	}
	safe, cutSeq, err := journal.SafeCut(path)
	if err != nil {
		return err
	}
	if safe <= s.tailOffset {
		return nil
	}
	span := parent.Child("ship.chunk", otlp.KindInternal).SetService("clobber-ship")
	defer func() {
		if err != nil {
			span.Error(err.Error())
		}
		span.End()
	}()
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	chunk := make([]byte, safe-s.tailOffset)
	_, rerr := f.ReadAt(chunk, s.tailOffset)
	f.Close()
	if rerr != nil {
		return rerr
	}
	key := fmt.Sprintf("%s/chunks/%s/%020d", s.epochPrefix(), base, s.tailOffset)
	start := time.Now()
	if err = s.store.Put(ctx, key, chunk); err != nil {
		return err
	}
	s.uploaded("chunk", len(chunk), time.Since(start))
	run.Send(run.Debug().Uint64("epoch", s.epoch).Str("segment", base).
		Int64("offset", s.tailOffset).Int("bytes", len(chunk)).Uint64("seq", cutSeq).
		Float64("duration_ms", clog.MS(time.Since(start))).Str("key", key),
		"tail chunk shipped")
	s.tailOffset = safe
	s.advanceCut(cutSeq)
	s.mu.Lock()
	s.sinceChunks++
	s.sinceBytes += int64(len(chunk))
	s.mu.Unlock()
	span.Set(otlp.Int("epoch", int64(s.epoch)), otlp.Int("bytes", int64(len(chunk))),
		otlp.Int("seq", int64(cutSeq)))
	return nil
}

// pruneLocal deletes what the bucket alone can restore: segments fully covered by the second
// newest shipped snapshot, and local snapshots beyond the newest two. Sealed directories from
// behaviour upgrades are the operator's and are not touched.
func (s *Shipper) pruneLocal(parent *otlp.Span, run *clog.Run) (err error) {
	span := parent.Child("ship.prune", otlp.KindInternal).SetService("clobber-ship")
	var totalBytes int64
	defer func() {
		span.Set(otlp.Int("epoch", int64(s.epoch)), otlp.Int("bytes", totalBytes))
		if err != nil {
			span.Error(err.Error())
		}
		span.End()
	}()
	snaps, err := journal.Snapshots(s.dir)
	if err != nil {
		return err
	}
	var shipped []string
	for _, p := range snaps {
		if s.shippedSnaps[filepath.Base(p)] {
			shipped = append(shipped, p)
		}
	}
	if len(shipped) < keepSnapshots {
		return nil
	}
	cover := journal.SnapshotSeq(shipped[len(shipped)-keepSnapshots])

	segs, err := journal.Segments(s.dir)
	if err != nil {
		return err
	}
	for i, path := range segs {
		if i == len(segs)-1 {
			break // never the active segment
		}
		if segFirst(segs[i+1]) <= cover+1 && s.coveredShipped(filepath.Base(path)) {
			var bytes int64
			if fi, ferr := os.Stat(path); ferr == nil {
				bytes = fi.Size()
			}
			if err := os.Remove(path); err != nil {
				return err
			}
			s.pruned(bytes)
			totalBytes += bytes
			run.Send(run.Info().Str("segment", filepath.Base(path)).Int64("bytes", bytes).
				Uint64("covered_seq", cover),
				"local segment pruned, the bucket holds it: %s (%s, covered to seq %d)",
				filepath.Base(path), human(bytes), cover)
		}
	}
	// Old local snapshots: the newest two stay, shipped older ones go. Only the shipped list is
	// offered, which is what keeps a snapshot the bucket has never seen on this disk.
	pruned, perr := journal.PruneSnapshots(shipped, keepSnapshots)
	for _, ps := range pruned {
		s.pruned(ps.Bytes)
		totalBytes += ps.Bytes
		run.Send(run.Info().Str("snapshot", filepath.Base(ps.Path)).Int64("bytes", ps.Bytes).
			Uint64("seq", ps.Seq),
			"local snapshot pruned, the bucket holds it: %s (%s)", filepath.Base(ps.Path), human(ps.Bytes))
	}
	return perr
}

// pruneStore is the shadow's third stage, the store's own retention. It reads the store, not
// the disk, so it does not depend on what the bucket's shipper has already pruned locally:
// chunks of a segment the store holds whole go at once (restore prefers the whole copy), whole
// segments the second newest snapshot covers go, and snapshots beyond the newest two go. Never
// the active segment's chunks, which are the only copy of the last second of acks.
func (s *Shipper) pruneStore(ctx context.Context, parent *otlp.Span, run *clog.Run) (err error) {
	span := parent.Child("ship.prune", otlp.KindInternal).SetService("clobber-ship")
	var objects int
	defer func() {
		span.Set(otlp.Int("epoch", int64(s.epoch)), otlp.Int("objects", int64(objects)))
		if err != nil {
			span.Error(err.Error())
		}
		span.End()
	}()
	del := func(key string) error {
		if err := s.store.Delete(ctx, key); err != nil {
			return err
		}
		objects++
		return nil
	}

	segObjs, err := s.store.List(ctx, s.epochPrefix()+"/segments/")
	if err != nil {
		return err
	}
	whole := make([]string, 0, len(segObjs))
	for _, o := range segObjs {
		whole = append(whole, filepath.Base(o.Key))
	}
	// Chunks of a segment the store holds whole: redundant the moment the whole copy landed.
	for _, base := range whole {
		chunks, err := s.store.List(ctx, s.epochPrefix()+"/chunks/"+base+"/")
		if err != nil {
			return err
		}
		for _, o := range chunks {
			if err := del(o.Key); err != nil {
				return err
			}
		}
		if len(chunks) > 0 {
			run.Send(run.Debug().Str("segment", base).Int("chunks", len(chunks)),
				"shadow chunks pruned, the store holds the segment whole: %s (%d chunks)", base, len(chunks))
		}
	}

	snapObjs, err := s.store.List(ctx, s.epochPrefix()+"/snapshots/")
	if err != nil {
		return err
	}
	if len(snapObjs) < keepSnapshots {
		return nil
	}
	sort.Slice(snapObjs, func(i, j int) bool {
		return journal.SnapshotSeq(snapObjs[i].Key) < journal.SnapshotSeq(snapObjs[j].Key)
	})
	cover := journal.SnapshotSeq(snapObjs[len(snapObjs)-keepSnapshots].Key)

	// Whole segments the second newest snapshot covers. A segment's last record is the next
	// segment's first minus one; the next one in the store is at or after the true successor,
	// so a gap in the store only ever delays a prune, never advances it. The newest whole
	// segment is judged against the active segment on disk, when there is one past it.
	var activeFirst uint64
	if segs, serr := journal.Segments(s.dir); serr == nil && len(segs) > 0 {
		activeFirst = segFirst(segs[len(segs)-1])
	}
	for i, base := range whole {
		var next uint64
		switch {
		case i+1 < len(whole):
			next = segFirst(whole[i+1])
		case activeFirst > segFirst(base):
			next = activeFirst
		default:
			continue
		}
		if next > cover+1 {
			continue
		}
		if err := del(s.epochPrefix() + "/segments/" + base); err != nil {
			return err
		}
		run.Send(run.Info().Str("segment", base).Uint64("covered_seq", cover),
			"shadow segment pruned, the newest snapshots cover it: %s (covered to seq %d)", base, cover)
	}
	for _, o := range snapObjs[:len(snapObjs)-keepSnapshots] {
		if err := del(o.Key); err != nil {
			return err
		}
		run.Send(run.Info().Str("snapshot", filepath.Base(o.Key)).Uint64("seq", journal.SnapshotSeq(o.Key)),
			"shadow snapshot pruned, two newer ones exist: %s", filepath.Base(o.Key))
	}
	return nil
}

// coveredShipped reports whether a segment is safe to delete locally: either it shipped whole
// in this epoch, or the epoch's base snapshot covers it (it was skipped as covered).
func (s *Shipper) coveredShipped(base string) bool { return s.shippedSegs[base] }

func segFirst(path string) uint64 {
	base := strings.TrimSuffix(filepath.Base(path), ".jrnl")
	v, _ := strconv.ParseUint(base, 10, 64)
	return v
}

// sortedKeys is a test convenience: the shipped sets in a stable order.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CurrentEpoch reads the lease and reports the epoch it names, which is the newest epoch the
// bucket holds. Zero and no error when nothing has ever shipped under prefix.
func CurrentEpoch(ctx context.Context, store blob.Store, prefix string) (uint64, error) {
	raw, err := store.Get(ctx, strings.TrimSuffix(prefix, "/")+"/lease")
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	var l lease
	if err := json.Unmarshal(raw, &l); err != nil {
		return 0, fmt.Errorf("ship: the lease under %s does not parse: %w", prefix, err)
	}
	return l.Epoch, nil
}

// EpochPrefix is where one epoch's objects live: <prefix>/e<epoch, ten digits>.
func EpochPrefix(prefix string, epoch uint64) string {
	return fmt.Sprintf("%s/e%010d", strings.TrimSuffix(prefix, "/"), epoch)
}

// human renders a byte count the way an operator reads a log line: KB, MB, GB with one
// decimal. The exact number stays in the bytes field next to it.
func human(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
