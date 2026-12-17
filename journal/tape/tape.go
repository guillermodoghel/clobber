package tape

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
)

const (
	// window is how much of a shipped segment one ranged read fetches. A page walks a segment
	// in windows, so this is also the most of the bucket a request holds in memory.
	window = 1 << 20
	// checkpointEvery is the spacing of the (offset, seq) checkpoints an index pass leaves
	// behind, so a backward page re-decodes at most this much to reach the records it wants.
	checkpointEvery = 1 << 20
	// maxScanBytes bounds the bytes one page decodes in full. A sparse filter over a busy
	// tape stops here and hands back a continuation, rather than reading the day.
	maxScanBytes = 16 << 20
	// maxIndexBytes bounds one request's index pass (checksum plus one varint per record).
	maxIndexBytes = 256 << 20
	// epochTTL is how long the current epoch's listing is trusted before it is re-read; closed
	// epochs never change and are kept for the process's life.
	epochTTL = 5 * time.Second
	leaseTTL = 15 * time.Second
	// maxConcurrent is how many pages may be in flight: each is a goroutine decoding at full
	// speed, and the cell's trading path shares the cores.
	maxConcurrent = 2
	// maxIndexed caps the per-segment indexes kept in memory.
	maxIndexed = 512
	// maxEpochsCached caps the epoch listings kept in memory: a busy epoch lists thousands of
	// chunks, and the box the tape runs on has a gigabyte.
	maxEpochsCached = 6
	// emptyEpochsToStop is how many consecutive objectless epochs end the descent: one can be
	// a claimant that died before shipping, several is the bucket's floor.
	emptyEpochsToStop = 3
	// chunkFetchConcurrency bounds how many ranged GETs a chainReader keeps in flight while
	// walking a shipped segment's parts (a whole object read in windows, or a cold epoch's
	// thousands of ~20 KB tail chunks). See KNOWN-ISSUES 17: one at a time made a cold seek
	// into an old epoch take tens of seconds; this hides most of the per-request latency
	// behind the others without changing the bytes or their order.
	chunkFetchConcurrency = 4
)

var (
	// ErrBusy means the concurrency cap is full; the caller should say so and retry later.
	ErrBusy = errors.New("tape: too many pages in flight")
	// ErrBelowFloor means no readable source holds the requested position anymore: local
	// retention moved it out and the bucket's lifecycle expired it.
	ErrBelowFloor = errors.New("tape: below every readable floor")
)

// Tape reads one cell's command log. dir is the cell's data directory; store and prefix name
// the shipped epochs, and a nil store means local only.
type Tape struct {
	dir    string
	store  blob.Store
	prefix string

	// LastSeq, when set, reports the cell's last applied sequence for Head without a scan.
	LastSeq func() uint64
	// Now is the clock for cache ages; tests pin it.
	Now func() time.Time

	sem chan struct{}

	mu      sync.Mutex
	indexes map[string]*segIndex
	epochs  map[uint64]*epochIndex
	leaseAt time.Time
	epoch   uint64
}

// New builds a reader over dir and, with a store, over the epochs under prefix.
func New(dir string, store blob.Store, prefix string) *Tape {
	return &Tape{
		dir:     dir,
		store:   store,
		prefix:  strings.TrimSuffix(prefix, "/"),
		Now:     time.Now,
		sem:     make(chan struct{}, maxConcurrent),
		indexes: map[string]*segIndex{},
		epochs:  map[uint64]*epochIndex{},
	}
}

func (t *Tape) acquire() error {
	select {
	case t.sem <- struct{}{}:
		return nil
	default:
		return ErrBusy
	}
}

func (t *Tape) release() { <-t.sem }

// segment is one journal file wherever it lives.
type segment struct {
	key    string // local:<first> or e<epoch>:<first>
	source string // local or bucket
	epoch  uint64
	first  uint64
	size   int64
	// live means the segment may still grow: the local active segment, or the current
	// epoch's chunked one. A page that reaches its end reports "nothing more right now"
	// instead of moving on.
	live bool
	open func(ctx context.Context, off int64) (io.ReadCloser, error)
}

type checkpoint struct {
	off int64
	seq uint64
	at  int64 // IssuedAt of the record at off, so a time seek can land near it
}

// segIndex is what a segment's index pass leaves: the format version its header declares,
// checkpoints in offset order (the first is the header, seq first), how far the pass got, and
// the sequence it got to.
type segIndex struct {
	version   byte
	cps       []checkpoint
	scannedTo int64
	seqTo     uint64 // the highest seq the index pass has seen (0 before any)
	atTo      int64  // IssuedAt of the last record the index pass has seen
	firstAt   int64  // IssuedAt of the first record, 0 unknown
}

func (ix *segIndex) lastBelow(seq uint64) (checkpoint, bool) {
	for i := len(ix.cps) - 1; i >= 0; i-- {
		if ix.cps[i].seq < seq {
			return ix.cps[i], true
		}
	}
	return checkpoint{}, false
}

// ---- sources ----

func (t *Tape) localSegments() ([]*segment, error) {
	paths, err := journal.Segments(t.dir)
	if err != nil {
		return nil, err
	}
	out := make([]*segment, 0, len(paths))
	for i, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			continue // rotated out between the listing and the stat
		}
		p := p
		out = append(out, &segment{
			key:    "local:" + strconv.FormatUint(journal.SegmentSeq(p), 10),
			source: "local",
			first:  journal.SegmentSeq(p),
			size:   st.Size(),
			live:   i == len(paths)-1,
			open: func(ctx context.Context, off int64) (io.ReadCloser, error) {
				f, err := os.Open(p)
				if err != nil {
					return nil, err
				}
				if off > 0 {
					if _, err := f.Seek(off, io.SeekStart); err != nil {
						f.Close()
						return nil, err
					}
				}
				return f, nil
			},
		})
	}
	return out, nil
}

type epochIndex struct {
	epoch   uint64
	base    uint64 // the base snapshot's seq, 0 when the epoch has none
	segs    []*segment
	empty   bool
	builtAt time.Time
}

func (t *Tape) currentEpoch(ctx context.Context) (uint64, error) {
	t.mu.Lock()
	if t.epoch != 0 && t.Now().Sub(t.leaseAt) < leaseTTL {
		e := t.epoch
		t.mu.Unlock()
		return e, nil
	}
	t.mu.Unlock()
	e, err := ship.CurrentEpoch(ctx, t.store, t.prefix)
	if err != nil {
		return 0, err
	}
	t.mu.Lock()
	t.epoch, t.leaseAt = e, t.Now()
	t.mu.Unlock()
	return e, nil
}

// epochAt returns the index of one epoch, listing it when it is unknown or, for the current
// epoch, stale.
func (t *Tape) epochAt(ctx context.Context, e, current uint64) (*epochIndex, error) {
	t.mu.Lock()
	ix, ok := t.epochs[e]
	fresh := ok && (e < current || t.Now().Sub(ix.builtAt) < epochTTL)
	t.mu.Unlock()
	if fresh {
		return ix, nil
	}
	ix, err := t.listEpoch(ctx, e)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.epochs[e] = ix
	for len(t.epochs) > maxEpochsCached {
		lowest := e
		for k := range t.epochs {
			if k < lowest {
				lowest = k
			}
		}
		delete(t.epochs, lowest)
	}
	t.mu.Unlock()
	return ix, nil
}

// part is one object of a shipped segment: the whole segment, or one chunk starting at start.
// The key is rebuilt from the position on demand rather than kept, because a busy epoch has
// thousands of chunks and their keys would be the bulk of the index.
type part struct {
	start int64
	size  int64
}

func (t *Tape) listEpoch(ctx context.Context, e uint64) (*epochIndex, error) {
	pre := ship.EpochPrefix(t.prefix, e)
	ix := &epochIndex{epoch: e, builtAt: t.Now()}
	snaps, err := t.store.List(ctx, pre+"/snapshots/")
	if err != nil {
		return nil, err
	}
	if len(snaps) > 0 {
		ix.base = journal.SnapshotSeq(path.Base(snaps[0].Key))
	}
	whole, err := t.store.List(ctx, pre+"/segments/")
	if err != nil {
		return nil, err
	}
	chunks, err := t.store.List(ctx, pre+"/chunks/")
	if err != nil {
		return nil, err
	}
	if len(snaps) == 0 && len(whole) == 0 && len(chunks) == 0 {
		ix.empty = true
		return ix, nil
	}
	parts := map[string][]part{}
	isWhole := map[string]bool{}
	for _, o := range whole {
		parts[path.Base(o.Key)] = []part{{start: 0, size: o.Size}}
		isWhole[path.Base(o.Key)] = true
	}
	byName := map[string][]blob.Object{}
	for _, o := range chunks {
		rest := strings.TrimPrefix(o.Key, pre+"/chunks/")
		name, _, ok := strings.Cut(rest, "/")
		if !ok {
			continue
		}
		if _, whole := parts[name]; whole {
			continue // a whole copy supersedes its chunks
		}
		byName[name] = append(byName[name], o)
	}
	for name, list := range byName {
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		var chain []part
		var at int64
		ok := true
		for _, o := range list {
			off, perr := strconv.ParseInt(path.Base(o.Key), 10, 64)
			if perr != nil || off != at {
				ok = false // a chunk expired or never landed: the segment is not readable
				break
			}
			chain = append(chain, part{start: off, size: o.Size})
			at = off + o.Size
		}
		if ok && len(chain) > 0 {
			parts[name] = chain
		}
	}
	for name, chain := range parts {
		var total int64
		for _, p := range chain {
			total += p.size
		}
		chain := chain
		store := t.store
		keyOf := func(pt part) string {
			if isWhole[name] {
				return pre + "/segments/" + name
			}
			return fmt.Sprintf("%s/chunks/%s/%020d", pre, name, pt.start)
		}
		ix.segs = append(ix.segs, &segment{
			key:    fmt.Sprintf("e%d:%d", e, journal.SegmentSeq(name)),
			source: "bucket",
			epoch:  e,
			first:  journal.SegmentSeq(name),
			size:   total,
			open: func(ctx context.Context, off int64) (io.ReadCloser, error) {
				return &chainReader{ctx: ctx, store: store, parts: chain, keyOf: keyOf, total: total, pos: off}, nil
			},
		})
	}
	sort.Slice(ix.segs, func(i, j int) bool { return ix.segs[i].first < ix.segs[j].first })
	// Only the epoch's last segment can still grow, and only in the current epoch; the flag is
	// set by the caller that knows which epoch is current.
	return ix, nil
}

// fetchUnit is one ranged GET the chain would issue, reading sequentially from the position it
// was opened at: at most one window of one part. Precomputing the whole list once (the chunk
// list of the KNOWN-ISSUES 17 fix) is what lets the reads run ahead of the caller.
type fetchUnit struct {
	key string
	off int64
	n   int64
}

// planFetches lays out, in order, the same GETs the original one-at-a-time reader issued
// starting from pos: each unit stays inside one part and reads at most one window.
func planFetches(parts []part, keyOf func(part) string, pos, total int64) []fetchUnit {
	var units []fetchUnit
	for pos < total {
		var cur part
		for _, pt := range parts {
			if pos >= pt.start && pos < pt.start+pt.size {
				cur = pt
				break
			}
		}
		if cur.size == 0 {
			break
		}
		n := cur.start + cur.size - pos
		if n > window {
			n = window
		}
		units = append(units, fetchUnit{key: keyOf(cur), off: pos - cur.start, n: n})
		pos += n
	}
	return units
}

type fetchResult struct {
	data []byte
	err  error
}

// chainReader streams a shipped segment (one whole object, or its chunks in order) through
// ranged reads of at most one window each. The fetches for the whole plan are dispatched up
// front with at most chunkFetchConcurrency in flight, so a cold segment's thousands of small
// tail chunks (KNOWN-ISSUES 17) overlap their network latency instead of paying it once per
// chunk; Read still hands the caller the same bytes in the same order, one unit at a time.
// Close is a no-op: nothing is held open, though in-flight fetches for units the caller never
// reached are abandoned rather than awaited.
type chainReader struct {
	ctx   context.Context
	store blob.Store
	parts []part
	keyOf func(part) string
	total int64
	pos   int64
	buf   []byte

	once    sync.Once
	units   []fetchUnit
	results []chan fetchResult
	next    int
}

func (c *chainReader) start() {
	c.units = planFetches(c.parts, c.keyOf, c.pos, c.total)
	c.results = make([]chan fetchResult, len(c.units))
	for i := range c.results {
		c.results[i] = make(chan fetchResult, 1)
	}
	sem := make(chan struct{}, chunkFetchConcurrency)
	go func() {
		for i, u := range c.units {
			sem <- struct{}{}
			i, u := i, u
			go func() {
				defer func() { <-sem }()
				data, err := c.store.GetRange(c.ctx, u.key, u.off, u.n)
				c.results[i] <- fetchResult{data: data, err: err}
			}()
		}
	}()
}

func (c *chainReader) Read(p []byte) (int, error) {
	if len(c.buf) == 0 {
		c.once.Do(c.start)
		if c.next >= len(c.units) {
			return 0, io.EOF
		}
		res := <-c.results[c.next]
		c.next++
		if res.err != nil {
			return 0, res.err
		}
		if len(res.data) == 0 {
			return 0, io.EOF
		}
		c.buf = res.data
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	c.pos += int64(n)
	return n, nil
}

func (c *chainReader) Close() error { return nil }

// locate finds the segment holding seq: the local disk when the sequence is still there,
// otherwise the newest epoch that has a segment starting at or below it. Newest wins on
// purpose: a successor's whole-shipped segment carries what it restored plus what it did
// next, and a dead claimant's late chunks stay dead. nil, nil when nothing holds it.
func (t *Tape) locate(ctx context.Context, seq uint64) (*segment, error) {
	locals, err := t.localSegments()
	if err != nil {
		return nil, err
	}
	if s := lastAtOrBelow(locals, seq); s != nil {
		return s, nil
	}
	if t.store == nil {
		return nil, nil
	}
	cur, err := t.currentEpoch(ctx)
	if err != nil {
		return nil, err
	}
	empties := 0
	for e := cur; e >= 1 && empties < emptyEpochsToStop; e-- {
		ix, err := t.epochAt(ctx, e, cur)
		if err != nil {
			return nil, err
		}
		if ix.empty {
			empties++
			continue
		}
		empties = 0
		if s := lastAtOrBelow(ix.segs, seq); s != nil {
			s.live = e == cur && s == ix.segs[len(ix.segs)-1]
			return s, nil
		}
	}
	return nil, nil
}

// segByKey resolves a cursor's segment.
func (t *Tape) segByKey(ctx context.Context, key string) (*segment, error) {
	src, rest, ok := strings.Cut(key, ":")
	if !ok {
		return nil, fmt.Errorf("tape: bad cursor segment %q", key)
	}
	first, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("tape: bad cursor segment %q", key)
	}
	if src == "local" {
		locals, err := t.localSegments()
		if err != nil {
			return nil, err
		}
		for _, s := range locals {
			if s.first == first {
				return s, nil
			}
		}
		return nil, nil
	}
	if t.store == nil || !strings.HasPrefix(src, "e") {
		return nil, fmt.Errorf("tape: bad cursor segment %q", key)
	}
	e, err := strconv.ParseUint(src[1:], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("tape: bad cursor segment %q", key)
	}
	cur, err := t.currentEpoch(ctx)
	if err != nil {
		return nil, err
	}
	ix, err := t.epochAt(ctx, e, cur)
	if err != nil {
		return nil, err
	}
	for i, s := range ix.segs {
		if s.first == first {
			s.live = e == cur && i == len(ix.segs)-1
			return s, nil
		}
	}
	return nil, nil
}

func lastAtOrBelow(segs []*segment, seq uint64) *segment {
	var pick *segment
	for _, s := range segs {
		if s.first <= seq {
			pick = s
		}
	}
	return pick
}

// ---- indexes ----

func (t *Tape) index(seg *segment) *segIndex {
	t.mu.Lock()
	defer t.mu.Unlock()
	ix, ok := t.indexes[seg.key]
	if !ok {
		if len(t.indexes) >= maxIndexed {
			for k := range t.indexes {
				delete(t.indexes, k)
				break
			}
		}
		ix = &segIndex{}
		t.indexes[seg.key] = ix
	}
	return ix
}

// openAt opens a segment for reading at off. Offset zero reads the header and records the
// format version on the index; any other offset resumes with the version the index holds.
func (t *Tape) openAt(ctx context.Context, seg *segment, off int64) (*journal.SegmentReader, io.Closer, error) {
	ix := t.index(seg)
	t.mu.Lock()
	version := ix.version
	t.mu.Unlock()
	if off != 0 && version == 0 {
		off = 0 // nothing known about this segment yet: start from the header
	}
	rc, err := seg.open(ctx, off)
	if err != nil {
		return nil, nil, err
	}
	if off == 0 {
		rd, err := journal.NewSegmentReader(rc)
		if err != nil {
			rc.Close()
			return nil, nil, err
		}
		t.mu.Lock()
		if ix.version == 0 {
			ix.version = rd.Version()
			ix.cps = []checkpoint{{off: journal.HeaderSize, seq: rd.FirstSeq()}}
			ix.scannedTo = journal.HeaderSize
		}
		t.mu.Unlock()
		return rd, rc, nil
	}
	return journal.ResumeSegmentReader(rc, version, off), rc, nil
}

// ensureIndex extends a segment's checkpoints until stop says the pass has gone far enough
// (given the last record's sequence and stamp) or the readable data ends, within the index
// budget. The pass decodes headers only: checksum, sequence, stamp.
func (t *Tape) ensureIndex(ctx context.Context, seg *segment, stop func(seq uint64, at int64) bool) (*segIndex, error) {
	ix := t.index(seg)
	t.mu.Lock()
	done := ix.version != 0 && ((ix.seqTo > 0 && stop(ix.seqTo, ix.atTo)) || (ix.scannedTo >= seg.size && !seg.live))
	start := ix.scannedTo
	t.mu.Unlock()
	if done {
		return ix, nil
	}
	rd, closer, err := t.openAt(ctx, seg, start)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	t.mu.Lock()
	lastCp := ix.cps[len(ix.cps)-1]
	t.mu.Unlock()
	begin := rd.Offset()
	for rd.Offset()-begin < maxIndexBytes {
		off := rd.Offset()
		seq, at, ok, err := rd.NextHeader()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		t.mu.Lock()
		if lastCp.at == 0 && len(ix.cps) == 1 && off == lastCp.off {
			ix.cps[0].at = at
			lastCp = ix.cps[0]
		}
		if off-lastCp.off >= checkpointEvery {
			lastCp = checkpoint{off: off, seq: seq, at: at}
			ix.cps = append(ix.cps, lastCp)
		}
		if seq > ix.seqTo {
			ix.seqTo = seq
		}
		ix.atTo = at
		ix.scannedTo = rd.Offset()
		t.mu.Unlock()
		if stop(seq, at) {
			break
		}
	}
	return ix, nil
}

func stopAtSeq(upTo uint64) func(uint64, int64) bool {
	return func(seq uint64, _ int64) bool { return seq >= upTo }
}

func stopAtTime(want int64) func(uint64, int64) bool {
	return func(_ uint64, at int64) bool { return at >= want }
}

// firstAt reads the IssuedAt of a segment's first record, cached.
func (t *Tape) firstAt(ctx context.Context, seg *segment) (int64, bool, error) {
	ix := t.index(seg)
	t.mu.Lock()
	known := ix.firstAt
	t.mu.Unlock()
	if known != 0 {
		return known, true, nil
	}
	rd, closer, err := t.openAt(ctx, seg, 0)
	if err != nil {
		return 0, false, err
	}
	defer closer.Close()
	cmd, ok, err := rd.Next()
	if err != nil || !ok {
		return 0, false, err
	}
	t.mu.Lock()
	ix.firstAt = cmd.IssuedAt
	t.mu.Unlock()
	return cmd.IssuedAt, true, nil
}

// ---- pages ----

// Page is one answer. Forward pages carry NextCursor (and NextFrom, the same position as a
// sequence) to continue; backward pages carry ResumeBefore. Exhausted says the source ran
// out: forward, nothing more is durable right now; backward, the floor of every source.
type Page struct {
	Data         []Record `json:"data"`
	Source       string   `json:"source,omitempty"`
	Epoch        uint64   `json:"epoch,omitempty"`
	NextCursor   string   `json:"next_cursor,omitempty"`
	NextFrom     uint64   `json:"next_from,omitempty"`
	ResumeBefore uint64   `json:"resume_before,omitempty"`
	Exhausted    bool     `json:"exhausted"`
	Scanned      int      `json:"scanned"`
}

// Cursor names a byte position in a segment, plus the format version needed to resume there.
type Cursor struct {
	Key     string
	Off     int64
	Version byte
}

func (c Cursor) String() string {
	return fmt.Sprintf("%s:%d:%d", c.Key, c.Off, c.Version)
}

// ParseCursor reads what String wrote.
func ParseCursor(s string) (Cursor, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 4 {
		return Cursor{}, fmt.Errorf("tape: bad cursor %q", s)
	}
	off, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || off < journal.HeaderSize {
		return Cursor{}, fmt.Errorf("tape: bad cursor %q", s)
	}
	v, err := strconv.ParseUint(parts[3], 10, 8)
	if err != nil || v == 0 {
		return Cursor{}, fmt.Errorf("tape: bad cursor %q", s)
	}
	return Cursor{Key: parts[0] + ":" + parts[1], Off: off, Version: byte(v)}, nil
}

// Forward reads up to limit matching commands from a sequence onward.
func (t *Tape) Forward(ctx context.Context, from uint64, limit int, f Filter) (*Page, error) {
	if err := t.acquire(); err != nil {
		return nil, err
	}
	defer t.release()
	seg, err := t.locate(ctx, from)
	if err != nil {
		return nil, err
	}
	if seg == nil {
		locals, lerr := t.localSegments()
		if lerr == nil && len(locals) == 0 && t.store == nil {
			return &Page{Data: []Record{}, Exhausted: true}, nil
		}
		return nil, ErrBelowFloor
	}
	return t.forward(ctx, seg, 0, from, limit, f)
}

// Continue reads the next page after a cursor a previous page handed back.
func (t *Tape) Continue(ctx context.Context, c Cursor, limit int, f Filter) (*Page, error) {
	if err := t.acquire(); err != nil {
		return nil, err
	}
	defer t.release()
	seg, err := t.segByKey(ctx, c.Key)
	if err != nil {
		return nil, err
	}
	if seg == nil {
		return nil, ErrBelowFloor
	}
	ix := t.index(seg)
	t.mu.Lock()
	if ix.version == 0 {
		ix.version = c.Version
		ix.cps = []checkpoint{{off: journal.HeaderSize, seq: seg.first}}
		ix.scannedTo = journal.HeaderSize
	}
	t.mu.Unlock()
	return t.forward(ctx, seg, c.Off, 0, limit, f)
}

func (t *Tape) forward(ctx context.Context, seg *segment, off int64, from uint64, limit int, f Filter) (*Page, error) {
	page := &Page{Data: []Record{}, Source: seg.source, Epoch: seg.epoch}
	rd, closer, err := t.openAt(ctx, seg, off)
	if err != nil {
		return nil, err
	}
	var budget int64 = maxScanBytes
	var lastSeq uint64
	finish := func(at int64) {
		closer.Close()
		page.NextCursor = Cursor{Key: seg.key, Off: at, Version: rd.Version()}.String()
		if lastSeq > 0 {
			page.NextFrom = lastSeq + 1
		} else if from > 0 {
			page.NextFrom = from
		} else {
			page.NextFrom = seg.first
		}
	}
	for {
		before := rd.Offset()
		cmd, ok, err := rd.Next()
		if err != nil {
			closer.Close()
			return nil, err
		}
		if !ok {
			if seg.live {
				page.Exhausted = true
				finish(before)
				return page, nil
			}
			// A closed segment ends where its successor begins: move on, skipping any
			// sequence already seen (the next segment may be another epoch's copy).
			next, err := t.locate(ctx, lastSeq+1)
			if err != nil || next == nil || next.key == seg.key {
				page.Exhausted = err == nil
				finish(before)
				return page, err
			}
			closer.Close()
			if lastSeq > 0 {
				from = lastSeq + 1
			}
			seg = next
			page.Source, page.Epoch = seg.source, seg.epoch
			rd, closer, err = t.openAt(ctx, seg, 0)
			if err != nil {
				return nil, err
			}
			continue
		}
		budget -= rd.Offset() - before
		page.Scanned++
		t.noteCheckpoint(seg, before, cmd.Seq, cmd.IssuedAt, rd.Offset())
		if cmd.Seq < from {
			continue
		}
		lastSeq = cmd.Seq
		if f.Match(cmd) {
			page.Data = append(page.Data, Encode(cmd))
			if len(page.Data) >= limit {
				finish(rd.Offset())
				return page, nil
			}
		}
		if budget <= 0 {
			finish(rd.Offset())
			return page, nil
		}
	}
}

// noteCheckpoint lets a full decode pass leave the same checkpoints an index pass would.
func (t *Tape) noteCheckpoint(seg *segment, off int64, seq uint64, at int64, end int64) {
	ix := t.index(seg)
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(ix.cps) == 0 {
		return
	}
	last := ix.cps[len(ix.cps)-1]
	if off > last.off && off-last.off >= checkpointEvery && off == ix.scannedTo {
		ix.cps = append(ix.cps, checkpoint{off: off, seq: seq, at: at})
	}
	if off == ix.scannedTo {
		if len(ix.cps) == 1 && ix.cps[0].off == off {
			ix.cps[0].at = at
		}
		ix.scannedTo = end
		ix.atTo = at
		if seq > ix.seqTo {
			ix.seqTo = seq
		}
	}
}

// Backward reads up to limit matching commands strictly below before, newest first.
func (t *Tape) Backward(ctx context.Context, before uint64, limit int, f Filter) (*Page, error) {
	if err := t.acquire(); err != nil {
		return nil, err
	}
	defer t.release()
	page := &Page{Data: []Record{}}
	if before <= 1 {
		page.Exhausted = true
		return page, nil
	}
	end := before
	var budget int64 = maxScanBytes
	for len(page.Data) < limit && budget > 0 {
		seg, err := t.locate(ctx, end-1)
		if err != nil {
			return nil, err
		}
		if seg == nil {
			page.Exhausted = true
			break
		}
		ix, err := t.ensureIndex(ctx, seg, stopAtSeq(end-1))
		if err != nil {
			return nil, err
		}
		t.mu.Lock()
		cp, ok := ix.lastBelow(end)
		t.mu.Unlock()
		if !ok {
			// The segment starts at or past end, which locate said it does not: the file
			// changed under us. Treat as the floor rather than loop.
			page.Exhausted = true
			break
		}
		window, scanned, decoded, err := t.window(ctx, seg, cp, end, f)
		if err != nil {
			return nil, err
		}
		budget -= scanned
		page.Scanned += decoded
		for i := len(window) - 1; i >= 0; i-- {
			page.Data = append(page.Data, window[i])
		}
		if page.Source == "" && len(window) > 0 {
			page.Source, page.Epoch = seg.source, seg.epoch
		}
		end = cp.seq
		if end <= 1 {
			page.Exhausted = true
			break
		}
	}
	if len(page.Data) > limit {
		page.Data = page.Data[:limit]
		page.ResumeBefore = page.Data[limit-1].Seq
		page.Exhausted = false
	} else if !page.Exhausted {
		page.ResumeBefore = end
	}
	return page, nil
}

// window decodes from a checkpoint up to (excluding) seq end, returning the matches in
// ascending order, the bytes it read and the records it decoded.
func (t *Tape) window(ctx context.Context, seg *segment, cp checkpoint, end uint64, f Filter) ([]Record, int64, int, error) {
	rd, closer, err := t.openAt(ctx, seg, cp.off)
	if err != nil {
		return nil, 0, 0, err
	}
	defer closer.Close()
	var out []Record
	begin := rd.Offset()
	decoded := 0
	for {
		cmd, ok, err := rd.Next()
		if err != nil {
			return nil, 0, 0, err
		}
		if !ok || cmd.Seq >= end {
			break
		}
		decoded++
		if f.Match(cmd) {
			out = append(out, Encode(cmd))
		}
	}
	return out, rd.Offset() - begin, decoded, nil
}

// SeekTime finds the first sequence issued at or after at. It walks sources newest first and
// one at a time (the disk, then each epoch as it is needed, never the whole bucket up front),
// reads each segment's first stamp (one small read, cached), and inside the segment that
// contains the moment it stands on the time-stamped checkpoints, so a second seek near the
// same moment costs one window. A time past the end resolves to one past the last sequence, a
// time before the floor to the floor; ok is false only when there is nothing readable at all.
func (t *Tape) SeekTime(ctx context.Context, at time.Time) (seq uint64, ok bool, err error) {
	if err := t.acquire(); err != nil {
		return 0, false, err
	}
	defer t.release()
	want := at.UnixNano()
	var oldest *segment
	found := false
	err = t.walkSegmentsDescending(ctx, func(seg *segment) (bool, error) {
		first, has, err := t.firstAt(ctx, seg)
		if err != nil || !has {
			return false, err
		}
		oldest = seg
		if first > want {
			return false, nil
		}
		seq, err = t.seekInSegment(ctx, seg, want)
		found = err == nil
		return true, err
	})
	if err != nil {
		return 0, false, err
	}
	if found {
		return seq, true, nil
	}
	if oldest != nil {
		// Everything readable is newer than at: the answer is the oldest record there is.
		return oldest.first, true, nil
	}
	return 0, false, nil
}

// seekInSegment answers SeekTime inside one segment whose first record is at or before want.
func (t *Tape) seekInSegment(ctx context.Context, seg *segment, want int64) (uint64, error) {
	ix, err := t.ensureIndex(ctx, seg, stopAtTime(want))
	if err != nil {
		return 0, err
	}
	t.mu.Lock()
	start := ix.cps[0]
	for _, cp := range ix.cps {
		if cp.at != 0 && cp.at < want {
			start = cp
		}
	}
	t.mu.Unlock()
	rd, closer, err := t.openAt(ctx, seg, start.off)
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	var last uint64
	for {
		seq, at, ok, err := rd.NextHeader()
		if err != nil {
			return 0, err
		}
		if !ok {
			return last + 1, nil
		}
		last = seq
		if at >= want {
			return seq, nil
		}
	}
}

// walkSegmentsDescending visits readable segments newest first, the disk then the epochs,
// listing each epoch only when the walk reaches it. fn returns true to stop.
func (t *Tape) walkSegmentsDescending(ctx context.Context, fn func(*segment) (bool, error)) error {
	locals, err := t.localSegments()
	if err != nil {
		return err
	}
	for i := len(locals) - 1; i >= 0; i-- {
		if stop, err := fn(locals[i]); err != nil || stop {
			return err
		}
	}
	if t.store == nil {
		return nil
	}
	cur, err := t.currentEpoch(ctx)
	if err != nil {
		return err
	}
	floor := uint64(0)
	if len(locals) > 0 {
		floor = locals[0].first
	}
	empties := 0
	for e := cur; e >= 1 && empties < emptyEpochsToStop; e-- {
		ix, err := t.epochAt(ctx, e, cur)
		if err != nil {
			return err
		}
		if ix.empty {
			empties++
			continue
		}
		empties = 0
		for i := len(ix.segs) - 1; i >= 0; i-- {
			s := ix.segs[i]
			if floor > 0 && s.first >= floor {
				continue // the local disk already covers it
			}
			s.live = e == cur && i == len(ix.segs)-1
			if stop, err := fn(s); err != nil || stop {
				return err
			}
		}
	}
	return nil
}

// Head is where the tape stands: floors, the last sequence, what is on the disk and which
// epoch the bucket is on.
type Head struct {
	LastSeq          uint64         `json:"last_seq"`
	LocalFloorSeq    uint64         `json:"local_floor_seq"`
	BehaviourVersion uint32         `json:"behaviour_version"`
	Segments         []SegmentInfo  `json:"segments"`
	Snapshots        []SnapshotInfo `json:"snapshots"`
	Bucket           *BucketInfo    `json:"bucket,omitempty"`
}

type SegmentInfo struct {
	FirstSeq uint64 `json:"first_seq"`
	Bytes    int64  `json:"bytes"`
}

type SnapshotInfo struct {
	Seq   uint64 `json:"seq"`
	Bytes int64  `json:"bytes"`
}

type BucketInfo struct {
	Prefix string `json:"prefix"`
	Epoch  uint64 `json:"epoch"`
}

// Head reports the tape's position. It never scans: the last sequence comes from the cell.
func (t *Tape) Head(ctx context.Context) (*Head, error) {
	h := &Head{BehaviourVersion: engine.BehaviourVersion, Segments: []SegmentInfo{}, Snapshots: []SnapshotInfo{}}
	if t.LastSeq != nil {
		h.LastSeq = t.LastSeq()
	}
	locals, err := t.localSegments()
	if err != nil {
		return nil, err
	}
	for i, s := range locals {
		if i == 0 {
			h.LocalFloorSeq = s.first
		}
		h.Segments = append(h.Segments, SegmentInfo{FirstSeq: s.first, Bytes: s.size})
	}
	snaps, err := journal.Snapshots(t.dir)
	if err != nil {
		return nil, err
	}
	for _, p := range snaps {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		h.Snapshots = append(h.Snapshots, SnapshotInfo{Seq: journal.SnapshotSeq(p), Bytes: st.Size()})
	}
	if t.store != nil {
		e, err := t.currentEpoch(ctx)
		if err != nil {
			return nil, err
		}
		h.Bucket = &BucketInfo{Prefix: t.prefix, Epoch: e}
	}
	return h, nil
}
