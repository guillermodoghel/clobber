package engine

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"sort"

	"github.com/clobberhq/clobber/internal/wire"
)

// Snapshots: the whole engine state, written out so a restart does not have to replay from the
// beginning of time.
//
// A snapshot is taken at a known journal sequence. Recovery is: load the snapshot, then replay
// every command after that sequence. Since the engine is deterministic, the result is the state
// the cell had when it died, and the state hash proves it. The same two pieces are what a tenant
// migration ships between cells, and what a standby loads before it starts following.
//
// Everything is written in a fixed order, sorted by id, because a snapshot that depends on map
// iteration would hash differently every time it was taken and would be useless as a verification.
//
// Since version 13 both directions are streamed: the writer spills to its io.Writer at record
// boundaries and the reader decodes through a bounded window, so neither end ever holds the
// whole file. The bytes and their meaning are identical to a buffered write; only when they move
// changes. KNOWN-ISSUES 15 is the incident this design answers.

const (
	snapshotMagic = "CLBRSNAP"
	// Version 2 added integrity: a checksum over the body and the ledger hash as a trailer.
	// Version 3 added the retirement queue, which decides which finished orders get evicted and
	// therefore has to survive a restore, or a restored cell would evict different ones than the
	// cell it replaced.
	// Version 5 added the behaviour version of the engine that wrote it, so a restore can say
	// which build produced this state rather than leaving it to be inferred.
	// Version 6 added the tenant's API keys, appended at the end of each tenant record.
	// Version 7 added the tenant's idempotency records, appended at the end of each tenant
	// record, keys sorted, each holding the request hash and the events the command produced:
	// the contract's replay window has to migrate with the tenant, so it lives in the snapshot.
	// Version 8 added the tenant's configured currencies, appended at the end of each tenant
	// record, codes sorted: scale drives every decimal conversion at the edge, so a restored or
	// migrated tenant has to read amounts exactly as the cell it replaced did.
	// Version 9 gave each idempotency record its IssuedAt and switched their serialisation from
	// sorted keys to recording order, because expiry drains them in that order and a restored
	// standby must evict the identical set at the identical points as its primary.
	// Version 10 added the order's expires_at. It is also where backward decoding begins:
	// version 9 is still restorable, because the first deployed cell wrote version 9 snapshots
	// and the upgrade path stands on restoring the previous build's shutdown snapshot. Before a
	// deployment existed, every bump could refuse the past; now the floor moves only when no
	// deployed cell could still hold a snapshot below it.
	// Version 11 added the market's last trade price and the per account position basis,
	// appended to each market record: what the positions endpoint marks and averages against.
	// Restores from older versions leave both empty, which reads as "no basis known": positions
	// that predate the upgrade show an avg_price of zero until they close, recorded in
	// DECISIONS rather than fabricated.
	// Version 12 added the tenant's webhook registrations, appended at the end of each tenant
	// record.
	// Version 13 moved the body checksum from the header to a trailer after the ledger hash, so
	// the writer can stream: a leading checksum forces the whole body into memory first, which
	// is what OOMed the sandbox (KNOWN-ISSUES 15). The header keeps magic, format version and
	// behaviour version, which is everything the deploy check and the standby check read. The
	// body bytes and their order are unchanged from version 12.
	//
	// Version 14 writes an idempotency key as the 32 byte hash the engine now stores instead of
	// the plaintext key it used to. Nothing else moved: the same records, in the same queue
	// order, carrying the same events. A version 13 snapshot still opens, its plaintext keys
	// hashed on the way in, which is what lets a cell take the new binary without a migration.
	// The behaviour version does not move with it: the same commands still get the same
	// answers, which is the only thing that one tracks.
	//
	// Version 15 writes, per idempotency record, whether the events are still held: a record
	// past the hot window (idemHotNanos) keeps its key, request hash and time and carries no
	// events, which is what took a busy tenant's snapshot from 243 MB to a few tens. A version
	// 14 snapshot still opens: every record it carries comes back hot and the next command's
	// sweep cools the ones that are due, at the same points a cell that never restarted
	// would have. The behaviour version does not move: same commands, same answers.
	snapshotVersion    = 15
	minSnapshotVersion = 9

	// snapshotHeaderLen is magic, format version, behaviour version. The behaviour version sits
	// in the header rather than in the body so a tool can read it without decoding the state,
	// which is what the deploy check and the standby check both need. Versions 9 to 12 carried
	// 4 more header bytes: the body checksum, which version 13 moved to the trailer.
	snapshotHeaderLen      = len(snapshotMagic) + 1 + 4
	snapshotOldChecksumLen = 4

	// snapshotFlushSize is the writer's spill threshold: the encoder hands its buffer to the
	// io.Writer whenever a record boundary finds it past this size. The bound on writer memory
	// is this plus one record, and the largest record is a market's resting order id list,
	// which spills inside its own loop.
	snapshotFlushSize = 1 << 20
)

// crcTable is Castagnoli, the same polynomial the journal uses for its records. There is no reason
// for the two formats to disagree about how they checksum.
var crcTable = crc32.MakeTable(crc32.Castagnoli)

// A snapshot carries two independent checks, because they catch different things.
//
// The checksum says the bytes are the bytes that were written. It catches a bad disk, a truncated
// copy, a transfer that went wrong on the way to another cell.
//
// The ledger hash says the state that came out of the decoder is the state that went into the
// encoder. It catches something the checksum never could: a codec bug. A field written and read
// back in the wrong order produces a perfectly intact file that decodes into different money, and
// the only way to notice is to compare the meaning rather than the bytes.
//
// Both are cheap and neither replaces the other.

// snapshotWriter carries the encoder, the destination and the running checksum through the
// encode walk. spill is called at record boundaries; the first write error sticks and later
// flushes drop their bytes, so an encode over a dead writer stays bounded too.
type snapshotWriter struct {
	e   wire.Encoder
	w   io.Writer
	crc uint32
	err error
}

func (sw *snapshotWriter) spill() {
	if len(sw.e.B) >= snapshotFlushSize {
		sw.flush()
	}
}

func (sw *snapshotWriter) flush() {
	if sw.err == nil && len(sw.e.B) > 0 {
		sw.crc = crc32.Update(sw.crc, crcTable, sw.e.B)
		if _, err := sw.w.Write(sw.e.B); err != nil {
			sw.err = err
		}
	}
	sw.e.B = sw.e.B[:0]
}

// Snapshot writes the full state to w, tagged with the journal sequence it reflects. It streams:
// w sees the header, then body chunks of about snapshotFlushSize, then the checksum trailer, and
// nothing here ever holds more than one chunk.
func (s *State) Snapshot(w io.Writer, seq uint64) error {
	hdr := make([]byte, 0, snapshotHeaderLen)
	hdr = append(hdr, snapshotMagic...)
	hdr = append(hdr, snapshotVersion)
	hdr = binary.LittleEndian.AppendUint32(hdr, BehaviourVersion)
	if _, err := w.Write(hdr); err != nil {
		return fmt.Errorf("engine: writing snapshot: %w", err)
	}

	sw := &snapshotWriter{w: w}
	sw.e.B = make([]byte, 0, snapshotFlushSize+(64<<10))
	sw.e.Uint(seq)

	tenants := make([]TenantID, 0, len(s.tenants))
	for id := range s.tenants {
		tenants = append(tenants, id)
	}
	sort.Slice(tenants, func(i, j int) bool { return tenants[i] < tenants[j] })

	sw.e.Uint(uint64(len(tenants)))
	for _, id := range tenants {
		encodeTenant(sw, id, s.tenants[id])
	}
	encodeLedger(sw, s.ledger)

	// The trailers: what the ledger hashed to when this was written, then the checksum of
	// everything since the header, hash included.
	hash := s.ledger.Hash()
	sw.e.B = append(sw.e.B, hash[:]...)
	sw.flush()
	if sw.err != nil {
		return fmt.Errorf("engine: writing snapshot: %w", sw.err)
	}
	var tr [4]byte
	binary.LittleEndian.PutUint32(tr[:], sw.crc)
	if _, err := w.Write(tr[:]); err != nil {
		return fmt.Errorf("engine: writing snapshot: %w", err)
	}
	return nil
}

// RestoreState reads a snapshot back and reports the journal sequence it was taken at.
func RestoreState(r io.Reader) (*State, uint64, error) {
	return restoreState(r, false)
}

// RestoreStateKeysOnly restores a snapshot the way RestoreState does, with one difference: the
// idempotency window's records come back without their stored events. A record's key hash and
// request hash are enough to arbitrate a replay (the events a replay hit would return are the
// original occurrence's, and whoever already projected that occurrence at its own seq treats
// the replay's re-offered copy as a no-op), so a reader whose only use for the window is
// arbitration, never serving the stored events back to a caller, does not have to hold roughly
// a gigabyte of event bytes it will never read. See docs/DECISIONS.md, "The projector keeps the
// window's keys, not its bytes." The one caller today is store.Projector.
func RestoreStateKeysOnly(r io.Reader) (*State, uint64, error) {
	return restoreState(r, true)
}

func restoreState(r io.Reader, keysOnly bool) (*State, uint64, error) {
	hdr := make([]byte, snapshotHeaderLen)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, 0, fmt.Errorf("engine: snapshot is too short to have a header")
	}
	if string(hdr[:len(snapshotMagic)]) != snapshotMagic {
		return nil, 0, fmt.Errorf("engine: not a snapshot")
	}
	version := hdr[len(snapshotMagic)]
	if version < minSnapshotVersion || version > snapshotVersion {
		return nil, 0, fmt.Errorf("engine: snapshot version %d, this build speaks %d to %d",
			version, minSnapshotVersion, snapshotVersion)
	}

	// A snapshot from another behaviour version is restored, not refused, and the asymmetry with
	// the journal is the point. State is a position: it is whatever the ledger and the books held
	// at one sequence, and carrying it forward onto a new build is exactly the supported upgrade,
	// the one that makes the snapshot the version boundary. A command log is a set of questions,
	// and only the engine that answered them can answer them the same way, which is why Replay
	// refuses. Refusing here as well would leave no way to deploy a behaviour change at all.
	//
	// SnapshotBehaviourVersion is how a deploy check or a standby reads this without restoring.

	if version >= 13 {
		return restoreStreamed(r, version, keysOnly)
	}
	return restoreBuffered(r, version, keysOnly)
}

// restoreStreamed reads the version 13 container: decode through a bounded window with the
// checksum accumulated on the way, then verify both trailers. Damaged bytes usually surface as
// a decode error before the checksum can say so; either way the restore refuses.
func restoreStreamed(r io.Reader, version byte, keysOnly bool) (*State, uint64, error) {
	d := wire.NewStreamDecoder(r)
	d.BeginCRC(crcTable)
	s, seq, stated := decodeSnapshotBody(d, version, keysOnly)
	if d.Err != nil {
		return nil, 0, fmt.Errorf("engine: decoding snapshot: %w", d.Err)
	}
	got := d.EndCRC()
	tr := d.Raw(4)
	if d.Err != nil {
		return nil, 0, fmt.Errorf("engine: snapshot is too short to hold its own trailer")
	}
	if err := d.Done(); err != nil {
		return nil, 0, fmt.Errorf("engine: decoding snapshot: %w", err)
	}
	if got != binary.LittleEndian.Uint32(tr) {
		return nil, 0, fmt.Errorf("engine: snapshot failed its checksum, the bytes are damaged")
	}
	return verifyRestoredHash(s, seq, stated)
}

// restoreBuffered reads the version 9 to 12 container, where the checksum leads the body and so
// has to see the whole body before decoding starts. Every snapshot written since version 13
// takes the streamed path instead; this one remains for the files deployed cells still hold.
func restoreBuffered(r io.Reader, version byte, keysOnly bool) (*State, uint64, error) {
	var sum [snapshotOldChecksumLen]byte
	if _, err := io.ReadFull(r, sum[:]); err != nil {
		return nil, 0, fmt.Errorf("engine: snapshot is too short to have a header")
	}
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, 0, fmt.Errorf("engine: reading snapshot: %w", err)
	}
	if len(body) < sha256.Size {
		return nil, 0, fmt.Errorf("engine: snapshot is too short to hold its own trailer")
	}
	if crc32.Checksum(body, crcTable) != binary.LittleEndian.Uint32(sum[:]) {
		return nil, 0, fmt.Errorf("engine: snapshot failed its checksum, the bytes are damaged")
	}

	d := &wire.Decoder{B: body}
	s, seq, stated := decodeSnapshotBody(d, version, keysOnly)
	if err := d.Done(); err != nil {
		return nil, 0, fmt.Errorf("engine: decoding snapshot: %w", err)
	}
	return verifyRestoredHash(s, seq, stated)
}

// decodeSnapshotBody reads what both containers share: the sequence, the tenants, the ledger,
// and the ledger hash trailer. The caller owns whatever frames it.
func decodeSnapshotBody(d *wire.Decoder, version byte, keysOnly bool) (*State, uint64, []byte) {
	seq := d.Uint()
	s := NewState()
	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		id, ts := decodeTenant(d, version, keysOnly)
		s.tenants[id] = ts
	}
	decodeLedger(d, s.ledger)
	stated := d.Raw(sha256.Size)
	return s, seq, stated
}

// verifyRestoredHash is the codec check: the bytes were intact, so if the state they decode to
// hashes differently, the fault is in this package rather than on the disk: something was
// written one way and read back another. Saying so here is much better than discovering it
// later as money that does not add up.
func verifyRestoredHash(s *State, seq uint64, stated []byte) (*State, uint64, error) {
	if got := s.ledger.Hash(); string(got[:]) != string(stated) {
		return nil, 0, fmt.Errorf(
			"engine: snapshot decoded to a ledger hashing %x, but it was written at %x: "+
				"the bytes are intact, so this is a codec fault", got, stated)
	}
	return s, seq, nil
}

// SnapshotBehaviourVersion reports which build's behaviour produced a snapshot, reading only the
// header. It is what the deploy procedure checks before starting a new binary on an existing data
// volume, and what a standby checks before it promotes: both need the answer without paying for a
// restore, and both need it even when the answer is "a version this build does not have".
func SnapshotBehaviourVersion(r io.Reader) (uint32, error) {
	header := make([]byte, snapshotHeaderLen)
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, fmt.Errorf("engine: snapshot is too short to have a header: %w", err)
	}
	if string(header[:len(snapshotMagic)]) != snapshotMagic {
		return 0, fmt.Errorf("engine: not a snapshot")
	}
	if v := header[len(snapshotMagic)]; v < minSnapshotVersion || v > snapshotVersion {
		return 0, fmt.Errorf("engine: snapshot version %d, this build speaks %d to %d",
			v, minSnapshotVersion, snapshotVersion)
	}
	return binary.LittleEndian.Uint32(header[len(snapshotMagic)+1:]), nil
}

func encodeTenant(sw *snapshotWriter, id TenantID, ts *tenantState) {
	e := &sw.e
	e.Str(string(id))
	e.Uint(ts.seq)

	// The admission caps in force. Written because they are engine state: they were set by a
	// command with a position in the log, and a cell restored from this snapshot has to refuse
	// exactly what the cell it replaced would have refused.
	//
	// The open order count is deliberately NOT written. It is derived from the books below, and a
	// derived number stored twice is a number that can disagree with itself.
	e.Int(int64(ts.limits.MaxMarkets))
	e.Int(int64(ts.limits.MaxAccounts))
	e.Int(int64(ts.limits.MaxOpenOrders))
	e.Int(int64(ts.limits.MaxOpenOrdersPerMarket))

	accounts := make([]AccountID, 0, len(ts.accounts))
	for a := range ts.accounts {
		accounts = append(accounts, a)
	}
	sort.Slice(accounts, func(i, j int) bool { return accounts[i] < accounts[j] })
	e.Uint(uint64(len(accounts)))
	for _, a := range accounts {
		acct := ts.accounts[a]
		e.Str(string(acct.ID))
		e.Str(acct.Reference)
		e.Int(acct.CreatedAt)
		sw.spill()
	}

	// Orders come before markets, because rebuilding a market's book means looking its resting
	// orders up by id.
	orders := make([]OrderID, 0, len(ts.orders))
	for o := range ts.orders {
		orders = append(orders, o)
	}
	sort.Slice(orders, func(i, j int) bool { return orders[i] < orders[j] })
	e.Uint(uint64(len(orders)))
	for _, id := range orders {
		encodeOrder(e, ts.orders[id])
		sw.spill()
	}

	// The eviction queue, in its own order rather than sorted: the order is the state. Sorting it
	// would restore a cell that evicts different orders than the one it replaced, which is exactly
	// the kind of difference the state hash is there to catch.
	// Only the live part: everything before retiredHead has already been evicted, and the slack
	// is an allocation detail rather than state. Writing it would put a private optimisation into
	// the state hash.
	e.Uint(uint64(len(ts.retired) - ts.retiredHead))
	for _, id := range ts.retired[ts.retiredHead:] {
		e.Str(string(id))
		sw.spill()
	}

	markets := make([]MarketID, 0, len(ts.markets))
	for m := range ts.markets {
		markets = append(markets, m)
	}
	sort.Slice(markets, func(i, j int) bool { return markets[i] < markets[j] })
	e.Uint(uint64(len(markets)))
	for _, id := range markets {
		encodeMarket(sw, ts.markets[id])
	}

	// API keys, revoked ones included: a revoked key holds its id forever. Appended after the
	// markets because fields are appended, never reordered.
	keys := make([]KeyID, 0, len(ts.keys))
	for k := range ts.keys {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	e.Uint(uint64(len(keys)))
	for _, id := range keys {
		k := ts.keys[id]
		e.Str(string(id))
		e.Str(string(k.Hash[:]))
		e.Uint(uint64(k.Role))
		e.Bool(k.Live)
		e.Bool(k.Revoked)
		sw.spill()
	}

	// Idempotency records, appended after the keys because fields are appended, never reordered.
	// In RECORDING order, not sorted: the queue is state (expiry drains from its front), and it
	// is deterministic, being journal order. The events inside each record use the event codec,
	// which is why that codec exists (see eventcodec.go). This is the section that is most of a
	// busy cell's state, which makes its spill the one that matters most.
	e.Uint(uint64(len(ts.idemQueue)))
	for _, entry := range ts.idemQueue {
		rec := ts.idem[entry.key]
		// Version 14 writes the key's hash, which is all the engine keeps: the plaintext key
		// never enters state. A version 13 snapshot carries the plaintext and the restore
		// hashes it on the way in, so an old volume still opens.
		e.Str(string(entry.key[:]))
		e.Str(string(rec.RequestHash[:]))
		// The record already holds its events in this exact encoding, so the bytes go out
		// as they are: count, then (version 15) whether they are still held, then the
		// encoded events back to back, byte for byte what the per-event loop used to write.
		// A cold record writes its count and no bytes, so a restore knows it once answered
		// with events and that they are the projection's to serve now.
		e.Uint(uint64(rec.NumEvents))
		stored := rec.NumEvents > 0 && !ts.cold(rec)
		e.Bool(stored)
		if stored {
			e.B = append(e.B, ts.span(rec)...)
		}
		e.Int(rec.At)
		sw.spill()
	}

	// Currencies, appended after the idempotency records because fields are appended, never
	// reordered. Codes sorted, like every map that reaches a persistent format.
	codes := make([]CurrencyCode, 0, len(ts.currencies))
	for c := range ts.currencies {
		codes = append(codes, c)
	}
	sort.Slice(codes, func(i, j int) bool { return codes[i] < codes[j] })
	e.Uint(uint64(len(codes)))
	for _, code := range codes {
		c := ts.currencies[code]
		e.Str(string(c.Code))
		e.Uint(uint64(c.Scale))
		e.Str(c.Name)
		e.Int(c.CreatedAt)
		sw.spill()
	}

	// Webhooks, appended after the currencies (version 12). Ids sorted.
	whs := make([]WebhookID, 0, len(ts.webhooks))
	for id := range ts.webhooks {
		whs = append(whs, id)
	}
	sort.Slice(whs, func(i, j int) bool { return whs[i] < whs[j] })
	e.Uint(uint64(len(whs)))
	for _, id := range whs {
		w := ts.webhooks[id]
		e.Str(string(w.ID))
		e.Str(w.URL)
		e.Uint(uint64(len(w.Events)))
		for _, evName := range w.Events {
			e.Str(evName)
		}
		e.Str(w.Description)
		e.Int(w.CreatedAt)
		sw.spill()
	}
}

func decodeTenant(d *wire.Decoder, version byte, keysOnly bool) (TenantID, *tenantState) {
	id := TenantID(d.Str())
	ts := &tenantState{
		accounts:         make(map[AccountID]Account),
		byReference:      make(map[string]AccountID),
		byClientOrder:    make(map[clientOrderKey]OrderID),
		webhooks:         make(map[WebhookID]Webhook),
		keys:             make(map[KeyID]APIKey),
		currencies:       make(map[CurrencyCode]Currency),
		markets:          make(map[MarketID]*Market),
		bySymbol:         make(map[string]MarketID),
		orders:           make(map[OrderID]*Order),
		idem:             make(map[idemKeyHash]idemRecord),
		idemSpansDropped: keysOnly,
		seq:              d.Uint(),
	}
	ts.limits = Limits{
		MaxMarkets:             int(d.Int()),
		MaxAccounts:            int(d.Int()),
		MaxOpenOrders:          int(d.Int()),
		MaxOpenOrdersPerMarket: int(d.Int()),
	}

	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		a := Account{}
		a.ID = AccountID(d.Str())
		a.Reference = d.Str()
		a.CreatedAt = d.Int()
		ts.accounts[a.ID] = a
		ts.byReference[a.Reference] = a.ID
	}
	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		o := decodeOrder(d, version)
		ts.orders[o.ID] = o
		if o.ClientOrderID != "" {
			ts.byClientOrder[clientOrderKey{o.Account, o.ClientOrderID}] = o.ID
		}
	}
	if n := d.Count(); n > 0 && d.Err == nil {
		ts.retired = make([]OrderID, 0, wire.PreallocClamp(n))
		for ; n > 0 && d.Err == nil; n-- {
			ts.retired = append(ts.retired, OrderID(d.Str()))
		}
	}
	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		m := decodeMarket(d, ts.orders, version)
		ts.markets[m.ID] = m
		ts.bySymbol[m.Symbol] = m.ID
	}
	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		kid := KeyID(d.Str())
		k := APIKey{}
		h := d.Str()
		if d.Err == nil && len(h) != len(k.Hash) {
			d.Err = fmt.Errorf("engine: snapshot key %s carries a %d byte hash, want %d",
				kid, len(h), len(k.Hash))
			return id, ts
		}
		copy(k.Hash[:], h)
		k.Role = KeyRole(d.Byte())
		k.Live = d.Bool()
		k.Revoked = d.Bool()
		ts.keys[kid] = k
	}
	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		// Version 14 stores the key hashed; up to 13 it was the plaintext key, which hashes
		// to the same thing the live engine would have stored.
		var key idemKeyHash
		raw := d.Str()
		if version >= 14 {
			if d.Err == nil && len(raw) != len(key) {
				d.Err = fmt.Errorf("engine: snapshot idempotency key is %d bytes, want %d",
					len(raw), len(key))
				return id, ts
			}
			copy(key[:], raw)
		} else {
			key = hashIdemKey(raw)
		}
		rec := idemRecord{}
		h := d.Str()
		if d.Err == nil && len(h) != len(rec.RequestHash) {
			d.Err = fmt.Errorf("engine: snapshot idempotency record %x carries a %d byte hash, want %d",
				key, len(h), len(rec.RequestHash))
			return id, ts
		}
		copy(rec.RequestHash[:], h)
		var span []byte
		evs := d.Count()
		rec.NumEvents = uint32(evs)
		// Up to version 14 a record with events always carried them; version 15 says whether
		// it still does, and a cold record carries its count and nothing else.
		stored := evs > 0
		if version >= 15 {
			stored = d.Bool()
		}
		if stored && d.Err == nil {
			// Decode each event for validation, but keep the raw span only when this restore
			// is going to hold it: keysOnly wants the record's key and RequestHash for
			// arbitration and nothing else, so the span is captured and validated (the wire
			// cursor has to move past it either way) and then dropped instead of stowed in the
			// arena, which is the whole point, since stowing it is what retains the bytes.
			d.BeginCapture()
			for ; evs > 0 && d.Err == nil; evs-- {
				decodeEvent(d)
			}
			span = d.EndCapture()
		}
		rec.At = d.Int()
		if d.Err != nil {
			return id, ts
		}
		if !keysOnly {
			if stored {
				rec.Chunk, rec.Off, rec.Len = ts.stow(span)
			} else if rec.NumEvents == 0 {
				// A record whose command produced nothing names the open chunk, as the
				// live path does (see idemArena.stow): it may be the hot head, and the
				// chunk it names is what the sweep will not drop past.
				rec.Chunk, rec.Off, rec.Len = ts.stow(nil)
			}
		}
		ts.idem[key] = rec
		ts.idemQueue = append(ts.idemQueue, idemEntry{key: key, at: rec.At})
	}
	// The hot head is the first record that came back with bytes; everything before it is
	// cold, which is exactly what the writer said by writing no bytes for it. Records that
	// produced no events sit wherever they sit: the next sweep places the head by time, and
	// nothing the snapshot writes depends on the index itself.
	ts.idemHot = len(ts.idemQueue)
	for i, entry := range ts.idemQueue {
		if ts.idem[entry.key].Len > 0 {
			ts.idemHot = i
			break
		}
	}
	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		c := Currency{}
		c.Code = CurrencyCode(d.Str())
		c.Scale = d.Byte()
		c.Name = d.Str()
		c.CreatedAt = d.Int()
		ts.currencies[c.Code] = c
	}
	if version >= 12 {
		for n := d.Count(); n > 0 && d.Err == nil; n-- {
			w := Webhook{}
			w.ID = WebhookID(d.Str())
			w.URL = d.Str()
			if evs := d.Count(); evs > 0 && d.Err == nil {
				w.Events = make([]string, 0, wire.PreallocClamp(evs))
				for ; evs > 0 && d.Err == nil; evs-- {
					w.Events = append(w.Events, d.Str())
				}
			}
			w.Description = d.Str()
			w.CreatedAt = d.Int()
			ts.webhooks[w.ID] = w
		}
	}
	ts.recountOpenOrders()
	return id, ts
}

func encodeOrder(e *wire.Encoder, o *Order) {
	e.Str(string(o.ID))
	e.Str(string(o.Account))
	e.Str(string(o.Market))
	e.Str(o.ClientOrderID)
	e.Uint(uint64(o.Side))
	e.Uint(uint64(o.Type))
	e.Int(int64(o.Price))
	e.Int(int64(o.Qty))
	e.Uint(uint64(o.TIF))
	e.Uint(uint64(o.STP))
	e.Int(o.CreatedAt)
	e.Int(int64(o.Filled))
	e.Int(int64(o.Cancelled))
	e.Uint(uint64(o.Status))
	e.Int(int64(o.HeldCash))
	e.Int(int64(o.HeldPosition))
	e.Int(int64(o.ShortQty))
	e.Int(int64(o.FeesPaid))
	e.Int(int64(o.NotionalFilled))
	e.Int(o.ExpiresAt)
}

func decodeOrder(d *wire.Decoder, version byte) *Order {
	o := &Order{}
	o.ID = OrderID(d.Str())
	o.Account = AccountID(d.Str())
	o.Market = MarketID(d.Str())
	o.ClientOrderID = d.Str()
	o.Side = Side(d.Byte())
	o.Type = OrderType(d.Byte())
	o.Price = Price(d.Int())
	o.Qty = Qty(d.Int())
	o.TIF = TimeInForce(d.Byte())
	o.STP = SelfTradePrevention(d.Byte())
	o.CreatedAt = d.Int()
	o.Filled = Qty(d.Int())
	o.Cancelled = Qty(d.Int())
	o.Status = OrderStatus(d.Byte())
	o.HeldCash = Amount(d.Int())
	o.HeldPosition = Amount(d.Int())
	o.ShortQty = Qty(d.Int())
	o.FeesPaid = Amount(d.Int())
	o.NotionalFilled = Amount(d.Int())
	if version >= 10 {
		o.ExpiresAt = d.Int()
	}
	return o
}

func encodeMarket(sw *snapshotWriter, m *Market) {
	e := &sw.e
	e.Str(string(m.ID))
	e.Str(m.Symbol)
	e.Uint(uint64(m.Kind))
	e.Uint(uint64(m.Status))
	e.Str(string(m.SettlementCurrency))
	e.Str(string(m.BaseCurrency))
	e.Int(int64(m.TickSize))
	e.Int(int64(m.LotSize))
	e.Uint(uint64(m.QtyScale))
	e.Int(int64(m.MinPrice))
	e.Int(int64(m.MaxPrice))
	e.Int(int64(m.MakerFeeBps))
	e.Int(int64(m.TakerFeeBps))
	e.Int(m.ClosesAt)
	e.Int(m.CreatedAt)
	e.Str(m.HaltReason)
	e.Uint(m.seq)
	e.Uint(m.trades)
	e.Int(int64(m.feesCollected))

	encodeAmountMap(sw, m.shortObligation)
	encodeAmountMap(sw, m.netCash)

	// The book is stored as the ids of its resting orders, in book order: best price first, and
	// oldest first inside a price. Adding them back in that same order rebuilds the same book,
	// including the time priority, without a second copy of every order.
	resting := m.book.Orders()
	e.Uint(uint64(len(resting)))
	for _, o := range resting {
		e.Str(string(o.ID))
		sw.spill()
	}

	// Version 11: the mark and the basis, appended because fields are appended, never
	// reordered.
	e.Int(int64(m.lastTrade))
	encodeAmountMap(sw, m.basis)
}

func decodeMarket(d *wire.Decoder, orders map[OrderID]*Order, version byte) *Market {
	m := &Market{book: NewBook(), basis: make(map[AccountID]Amount)}
	m.ID = MarketID(d.Str())
	m.Symbol = d.Str()
	m.Kind = MarketKind(d.Byte())
	m.Status = MarketStatus(d.Byte())
	m.SettlementCurrency = CurrencyCode(d.Str())
	m.BaseCurrency = CurrencyCode(d.Str())
	m.TickSize = Price(d.Int())
	m.LotSize = Qty(d.Int())
	m.QtyScale = d.Byte()
	m.MinPrice = Price(d.Int())
	m.MaxPrice = Price(d.Int())
	m.MakerFeeBps = int32(d.Int())
	m.TakerFeeBps = int32(d.Int())
	m.ClosesAt = d.Int()
	m.CreatedAt = d.Int()
	m.HaltReason = d.Str()
	m.seq = d.Uint()
	m.trades = d.Uint()
	m.feesCollected = Amount(d.Int())

	m.shortObligation = decodeQtyMap(d)
	m.netCash = decodeAmountMap(d)

	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		id := OrderID(d.Str())
		o, ok := orders[id]
		if !ok {
			d.Err = fmt.Errorf("engine: snapshot has order %s on a book but not in the tenant", id)
			return m
		}
		m.book.Add(o)
	}
	// The book is now exactly as it was, and nothing about rebuilding it is news to anybody.
	m.book.resetDirty()
	if version >= 11 {
		m.lastTrade = Price(d.Int())
		m.basis = decodeAmountMap(d)
	}
	return m
}

// encodeAmountMap writes an account keyed map with its keys sorted. Both maps this serves,
// short obligations and net cash, are per account inside one market.
func encodeAmountMap[V ~int64](sw *snapshotWriter, m map[AccountID]V) {
	keys := make([]AccountID, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	sw.e.Uint(uint64(len(keys)))
	for _, k := range keys {
		sw.e.Str(string(k))
		sw.e.Int(int64(m[k]))
		sw.spill()
	}
}

func decodeAmountMap(d *wire.Decoder) map[AccountID]Amount {
	n := d.Count()
	m := make(map[AccountID]Amount, wire.PreallocClamp(n))
	for ; n > 0 && d.Err == nil; n-- {
		k := AccountID(d.Str())
		m[k] = Amount(d.Int())
	}
	return m
}

func decodeQtyMap(d *wire.Decoder) map[AccountID]Qty {
	n := d.Count()
	m := make(map[AccountID]Qty, wire.PreallocClamp(n))
	for ; n > 0 && d.Err == nil; n-- {
		k := AccountID(d.Str())
		m[k] = Qty(d.Int())
	}
	return m
}

func encodeLedger(sw *snapshotWriter, l *Ledger) {
	keys := l.Keys() // already in a stable order, which is the point
	sw.e.Uint(uint64(len(keys)))
	for _, k := range keys {
		b := l.balances[k]
		sw.e.Str(string(k.Tenant))
		sw.e.Str(string(k.Account))
		sw.e.Uint(uint64(k.Asset.Kind))
		sw.e.Str(string(k.Asset.Currency))
		sw.e.Str(string(k.Asset.Market))
		sw.e.Int(int64(b.Total))
		sw.e.Int(int64(b.Held))
		sw.spill()
	}
}

func decodeLedger(d *wire.Decoder, l *Ledger) {
	for n := d.Count(); n > 0 && d.Err == nil; n-- {
		k := BalanceKey{}
		k.Tenant = TenantID(d.Str())
		k.Account = AccountID(d.Str())
		k.Asset.Kind = AssetKind(d.Byte())
		k.Asset.Currency = CurrencyCode(d.Str())
		k.Asset.Market = MarketID(d.Str())
		b := Balance{Total: Amount(d.Int()), Held: Amount(d.Int())}
		// A zero balance is never stored, so meeting one means the snapshot was written by
		// something that does not share our idea of canonical state.
		if b.IsZero() {
			d.Err = fmt.Errorf("engine: snapshot holds an empty balance for %s", k.Account)
			return
		}
		l.balances[k] = b
	}
}
