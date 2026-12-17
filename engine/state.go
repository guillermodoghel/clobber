package engine

import (
	"crypto/sha256"
	stderrors "errors"
	"fmt"
	"sort"

	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/wire"
)

// ErrIdemReplay is returned by Apply, together with the STORED events, when a command repeats an
// idempotency key whose request hash matches the recorded one. It is deliberately a plain sentinel
// rather than an errors.Error: a replay is not an error to the caller and never reaches the wire,
// it is a branch the gateway takes to serialise the stored events as the original response. The
// catalog stays exactly the contract's; this never joins it.
var ErrIdemReplay = stderrors.New("engine: idempotent replay, the returned events are the stored ones")

// ErrIdemReplayCold is ErrIdemReplay for a record whose events the engine no longer holds: the
// key and its request hash still arbitrate (this IS the same request, and it already happened),
// but the response left the engine when the record passed the hot window (idemHotNanos) and
// lives in the projection now. The gateway answers a cold replay from there. Like ErrIdemReplay
// it never reaches the wire and never joins the catalog.
var ErrIdemReplayCold = stderrors.New("engine: idempotent replay, the stored events are past the hot window")

// State is everything the engine knows. One State per cell, owned by one goroutine, mutated only
// by Apply.
//
// Two rules hold for every handler, present and future:
//
//   - Validate completely before mutating anything. A command either happens or it does not;
//     there is no half applied command, because the journal has no way to express one.
//   - Never reach outside the tenant. Every lookup starts from the tenant, so an id from another
//     tenant simply does not resolve.
//
// Every declared command is implemented: accounts, credits, currencies, markets, orders with
// the full modifier set, cancel and cancel_all, resolve/settle/void, Tick driven expiries,
// SetLimits and API keys.
type State struct {
	ledger  *Ledger
	tenants map[TenantID]*tenantState
}

// tenantState is one environment: its accounts, markets, orders and event sequence.
type tenantState struct {
	accounts map[AccountID]Account
	// markets and bySymbol hold this environment's books. The symbol index exists because the
	// contract lets a caller name a market either way.
	markets  map[MarketID]*Market
	bySymbol map[string]MarketID
	// orders holds the tenant's live orders plus a bounded window of finished ones, so a lookup
	// by id still answers for anything recent. See retire.
	orders map[OrderID]*Order
	// retired is the finished orders in the order they finished, oldest first. It is the eviction
	// queue: when it grows past maxRetiredOrders the oldest are dropped from orders entirely.
	//
	// It is ordinary engine state, saved in snapshots and rebuilt by replay, which is what makes
	// eviction deterministic. Evicting on a timer or under memory pressure would make two replays
	// of the same log produce different states, which is the one thing this engine cannot do.
	retired []OrderID
	// retiredHead is how much of retired has already been evicted. Eviction advances this index
	// instead of reslicing, and the prefix is compacted away in batches. The first version copied
	// the whole remaining window on every eviction to avoid pinning the evicted ids, which is
	// correct about memory and O(window) per command: in steady state every fill and every cancel
	// copied ten thousand string headers. Clearing the slot as it is passed keeps the ids
	// collectable without the copy. See docs/DECISIONS.md.
	retiredHead int
	// byReference enforces the contract's promise that an account reference is unique per
	// environment, and is what makes lookup by the customer's own user id possible.
	byReference map[string]AccountID
	// byClientOrder resolves the caller's own order identifier, per account, and enforces the
	// contract's "unique per account" within the window the engine retains: an id frees up when
	// its order is evicted, which is also the moment lookup stops answering for it. Derived
	// state: rebuilt from orders at restore, never snapshotted.
	byClientOrder map[clientOrderKey]OrderID
	// keys are this tenant's API keys, revoked ones included: a revoked key keeps its slot so
	// the id can never be reused. See docs/DECISIONS.md, M1 slice 1: keys are engine state so
	// that replay, snapshots and migration carry credentials for free.
	keys map[KeyID]APIKey
	// webhooks are this tenant's delivery registrations. Engine state for the same reason keys
	// are: replay, snapshots and migration carry them for free. See webhooks.go.
	webhooks map[WebhookID]Webhook
	// currencies are this tenant's configured currencies. Engine state because scale drives
	// every decimal conversion at the edge; no defaults, no delete. See currency.go.
	currencies map[CurrencyCode]Currency
	// idem is the tenant's idempotency records: key hash to the request hash it arrived with and
	// where in the arena the events the command produced live. It is ordinary tenant state,
	// snapshotted and rebuilt by replay, which is what makes the contract's replay window
	// survive a restart, a standby takeover and a migration for free. Only successful commands
	// record.
	//
	// Both the key and the value are pointer free, on purpose, and idemChunks below is why that
	// is worth a hash and an arena: see the note on idemChunkBytes.
	idem map[idemKeyHash]idemRecord
	// idemQueue is the same records in recording order, the structure expiry drains from.
	// Recording order is journal order, which is what makes the sweep deterministic; the
	// snapshot persists this order for the same reason (an order rebuilt by sorting could
	// disagree with the live one when IssuedAt arrives out of order, and then a restored
	// standby would evict a different set than its primary). One entry per map record, always:
	// a key never re-records (a reuse either replays or answers 409), so the two never drift.
	idemQueue []idemEntry
	// idemHot is the index into idemQueue of the oldest record whose events the arena still
	// holds. Everything before it is cold: key and request hash kept for arbitration, bytes
	// gone (see idemHotNanos). Cooling runs on command time like expiry, so the cold prefix is
	// a pure function of the log; a restore derives the index from which records the snapshot
	// carried bytes for, and the two agree because the snapshot writes exactly that.
	idemHot int
	// arena is where the records' encoded events live (idemArena): a record names its chunk
	// by an index that is never reused, so dropping dead chunks off the front never rewrites
	// a record. Derived state, like byClientOrder: the snapshot writes each record's events
	// inline, in queue order, and a restore packs them into fresh chunks. Two states holding
	// the same records can therefore differ in their chunk layout, and both write the same
	// snapshot, which is the equality that counts. Nothing outside the arena's own methods
	// touches its bytes, which is what lets its backing change (CLO-68, CLO-69).
	arena idemArena
	// idemSpansDropped is true for a state restored keys-only (RestoreStateKeysOnly): every
	// record is present with its real RequestHash, so arbitration answers exactly as a full
	// restore would, but the arena that would hold the recorded events was never populated.
	// span and events answer nil rather than decode or panic against it. See docs/DECISIONS.md,
	// "The projector keeps the window's keys, not its bytes."
	idemSpansDropped bool
	// seq numbers events that belong to no market. Market scoped events use the market's own
	// sequence; see the note in event.go.
	seq uint64

	// limits are this tenant's admission caps. See limits.go.
	limits Limits
	// openOrders is how many orders are resting across every market of this tenant, kept
	// incrementally because the order path reads it on every placement. Summing the books instead
	// would be proportional to the number of markets, on the hot path, to answer a question that
	// changes by one.
	//
	// A counter maintained by hand is a counter that can drift, and drift here would either refuse
	// a tenant that is inside its cap or let one past it. checkOrderCounts recomputes it from the
	// books after every command in debug builds, which is where the property, differential and
	// soak suites run.
	openOrders int
}

// clientOrderKey scopes a client_order_id to its account, the way the contract defines
// uniqueness.
type clientOrderKey struct {
	account AccountID
	cid     string
}

// idemRecord is what one idempotency key pins: the fingerprint of the request it arrived on, and
// the events that request produced. The gateway rebuilds the byte-identical response from the
// events; the engine never holds gateway-shaped bytes. At is the IssuedAt of the recording
// command: time the engine was given, never time it read, and what expiry measures against.
//
// Every field is a value: the record holds no pointer, and neither does the map key, which is
// what keeps the whole window off the garbage collector's mark path. See idemChunkBytes.
type idemRecord struct {
	RequestHash [32]byte
	// Chunk, Off and Len locate the record's events in the tenant's arena, in the event wire
	// encoding, back to back, with NumEvents saying how many. Holding the decoded structs
	// instead is what OOMed the sandbox on 2026-08-17: a day of bot orders at the 24 hour
	// window kept every event's object graph (strings, interfaces, one allocation per field
	// that has one) live for gigabytes, where the same events encoded are a flat span a
	// fraction of the size. Decoding happens only on the rare replay hit.
	Chunk     uint32
	Off       uint32
	Len       uint32
	NumEvents uint32
	At        int64
}

// idemChunkBytes is the arena's chunk size. The window's records are appended into chunks and
// the chunks are dropped whole off the front as the sweep passes them, which is what makes the
// window cost the garbage collector almost nothing.
//
// The cost it used to have is the reason this exists. A record per pointer is a record the
// collector has to find and grey on every mark: the sandbox at the contract's 24 hour window
// held 1.2 million of them (795 MB of encoded events, 2.3 GB resident once the map's string
// keys and the per record slice headers were counted), and marking that object graph pinned
// both cores of the cell for hours at a time on 2026-08-28 while the engine itself was idle,
// answering fourteen commands a second. The window was not leaking: expiry worked and the
// state was in steady state. It was simply four million tiny objects, and mark cost is paid
// per object, not per byte.
//
// A pointer free map (hashed key, arena coordinates for a value) and a few hundred chunk
// slices take that mark cost to nothing at all: the collector skips a span with no pointers in
// it. One megabyte is large enough that a day of records is a few hundred chunks and small
// enough that a chunk's unused tail (a record that does not fit starts the next one) is noise
// against a record of a few hundred bytes.
const idemChunkBytes = 1 << 20

// idemArena is the window's byte store: chunks of encoded events, appended at the back, dropped
// whole off the front as the sweep passes them. It holds coordinates and bytes and nothing else;
// what a record means, when it expires and whether a keys-only state has bytes at all are
// tenantState's questions. That split is the seam: the heap backing below is the only one today,
// and a mapped file (CLO-69) would replace these methods without touching a record, the sweep or
// the snapshot, because none of them reaches past this type.
//
// Not one pointer lives in a chunk, and the chunk slices are a few hundred at most, which is the
// property that took the window off the collector's mark path (see idemChunkBytes) and the one
// a file backing keeps for free.
type idemArena struct {
	// chunks are the live chunks, oldest first; base is the absolute index of chunks[0].
	chunks [][]byte
	base   uint32
	// chunkBytes overrides idemChunkBytes. Zero means the default; tests shrink it to prove
	// that the layout never reaches the snapshot.
	chunkBytes int
}

// stow copies a span into the arena and returns where it landed. A span that does not fit in
// the open chunk's tail starts a new chunk, and a span larger than a whole chunk gets a chunk
// of its own, so a record's bytes are always contiguous and a read never stitches.
func (a *idemArena) stow(enc []byte) (chunk, off, length uint32) {
	if len(enc) == 0 {
		// Nothing to store. The record still names the open chunk, never read but read by
		// the sweep: it is what says "do not drop past me" for a record that stores no
		// bytes, and it keeps that question O(1) instead of a walk down the queue.
		return a.base + uint32(max(len(a.chunks)-1, 0)), 0, 0
	}
	last := len(a.chunks) - 1
	if last < 0 || len(a.chunks[last])+len(enc) > cap(a.chunks[last]) {
		size := a.chunkBytes
		if size <= 0 {
			size = idemChunkBytes
		}
		if len(enc) > size {
			size = len(enc)
		}
		a.chunks = append(a.chunks, make([]byte, 0, size))
		last = len(a.chunks) - 1
	}
	off = uint32(len(a.chunks[last]))
	a.chunks[last] = append(a.chunks[last], enc...)
	return a.base + uint32(last), off, uint32(len(enc))
}

// span returns the bytes at a record's coordinates. A chunk the sweep has already dropped is
// corrupt state rather than a miss: the sweep drops a chunk only once every record in it has
// been evicted, and an evicted record is gone from the map, so no live record can name one.
func (a *idemArena) span(chunk, off, length uint32) []byte {
	i := int(chunk - a.base)
	if i < 0 || i >= len(a.chunks) {
		panic(fmt.Sprintf("engine: idempotency record names chunk %d, the arena holds %d to %d",
			chunk, a.base, a.base+uint32(len(a.chunks))))
	}
	return a.chunks[i][off : off+length]
}

// dropBefore releases every chunk older than chunk, whole, without a copy and without touching
// a record: the caller names the chunk of the oldest surviving record, and everything before it
// is dead.
func (a *idemArena) dropBefore(chunk uint32) {
	for a.base < chunk && len(a.chunks) > 0 {
		a.chunks[0] = nil
		a.chunks = a.chunks[1:]
		a.base++
	}
}

// dropAll releases the arena outright, keeping the index sequence: the next chunk stowed gets
// the index after the last one that ever existed, so no coordinate is ever reused.
func (a *idemArena) dropAll() {
	a.base += uint32(len(a.chunks))
	a.chunks = nil
}

// liveBytes is how many bytes the live chunks hold, what clobber_idem_bytes reports.
func (a *idemArena) liveBytes() int {
	n := 0
	for _, c := range a.chunks {
		n += len(c)
	}
	return n
}

// liveChunks is how many chunks are live; firstChunk is the index of the oldest. Both are for
// tests and stats, never for a record.
func (a *idemArena) liveChunks() int    { return len(a.chunks) }
func (a *idemArena) firstChunk() uint32 { return a.base }

// appendIdem encodes the events a successful command produced into the arena and returns the
// record that answers its retries. The engine just emitted these events, so the codec cannot
// refuse them; if it ever does, state is broken in a way replay would reproduce, and stopping
// is honest.
func (ts *tenantState) appendIdem(hash [32]byte, events []Event, at int64) idemRecord {
	var enc []byte
	var err error
	for _, ev := range events {
		if enc, err = EncodeEvent(enc, ev); err != nil {
			panic(fmt.Sprintf("engine: idempotency record cannot encode an event the engine emitted: %v", err))
		}
	}
	rec := idemRecord{RequestHash: hash, NumEvents: uint32(len(events)), At: at}
	rec.Chunk, rec.Off, rec.Len = ts.stow(enc)
	return rec
}

// stow puts a span in the arena and returns where it landed; see idemArena.stow.
func (ts *tenantState) stow(enc []byte) (chunk, off, length uint32) {
	return ts.arena.stow(enc)
}

// span returns a record's encoded events out of the arena, or nil for a keys-only state, which
// never populated one.
func (ts *tenantState) span(rec idemRecord) []byte {
	if ts.idemSpansDropped || rec.Len == 0 {
		return nil
	}
	return ts.arena.span(rec.Chunk, rec.Off, rec.Len)
}

// cold reports whether a record that once stored events no longer holds them: it passed the
// hot window, or it was restored keys-only. A cold record still arbitrates; it just cannot
// answer, and Apply says so with ErrIdemReplayCold.
func (ts *tenantState) cold(rec idemRecord) bool {
	return rec.NumEvents > 0 && (rec.Len == 0 || ts.idemSpansDropped)
}

// events decodes the record back for a replay hit. The bytes are the engine's own encoding, so
// a decode failure is the same impossibility as an encode failure above. A cold record (see
// cold) answers nil instead: it has already proven the key by RequestHash, and the events live
// in the projection, which is where the gateway reads them for a cold replay and where the
// projector, the one keys-only reader, already has them under the original seq.
func (ts *tenantState) events(rec idemRecord) []Event {
	if rec.NumEvents == 0 || ts.cold(rec) {
		return nil
	}
	out := make([]Event, 0, rec.NumEvents)
	d := wire.Decoder{B: ts.span(rec)}
	for i := uint32(0); i < rec.NumEvents; i++ {
		out = append(out, decodeEvent(&d))
	}
	if err := d.Done(); err != nil {
		panic(fmt.Sprintf("engine: idempotency record cannot decode its own events: %v", err))
	}
	return out
}

// idemKeyHash is how the window names a key. The plaintext key is never held: a map keyed by
// string is a map the collector walks, one pointer and one allocation per live record, and the
// window's whole point is that there are a great many of them. Hashing costs a couple of
// hundred nanoseconds on a path that already hashes the request body, and the engine has no
// use for the plaintext, which lives on the command for as long as the answer needs it.
//
// Two different keys hashing the same would replay one caller's answer at another. With
// SHA-256 and a window that has held a million and a quarter records, that is not a risk being
// accepted, it is arithmetic: the odds are somewhere around one in 10^65.
type idemKeyHash = [32]byte

// hashIdemKey names a key the way the window stores it.
func hashIdemKey(key string) idemKeyHash { return sha256.Sum256([]byte(key)) }

// idemEntry is one queue position: the key hash and when it recorded. Pointer free, like the
// map it mirrors.
type idemEntry struct {
	key idemKeyHash
	at  int64
}

// idemWindowNanos is the contract's replay window. Records strictly older than this, relative
// to the IssuedAt of the command being applied, are dropped; until a command arrives nothing
// expires, so the published "at least 24 hours" holds exactly.
//
// Expiry exists because the window without it is unbounded state: the sandbox bots sending an
// Idempotency-Key on every POST, exactly as the docs tell clients to, grew the engine past the
// box's memory in fifteen hours (2026-08-11, the cell's first real outage). Time still never
// enters the engine except on a command: the sweep is a pure function of the log, so replay
// and a standby evict the identical set at the identical points.
const idemWindowNanos = int64(24 * 60 * 60 * 1_000_000_000)

// idemHotNanos is how long the engine keeps a record's stored EVENTS, as opposed to the record
// itself. The record (key hash, request hash, time) arbitrates for the whole 24 hour window
// and costs 72 bytes; the events are what the replay answers with and cost a few hundred,
// and they are the whole weight of a busy tenant: on sandbox-1 (2026-09-01) 85 percent of a
// 243 MB tenant snapshot was stored events, 14 percent their keys, 1 percent the book. Past
// this window the events leave the engine and are served from the projection, which holds
// every event under its seq anyway (docs/DECISIONS.md, "La ventana guarda sus claves en el
// engine y sus respuestas en la proyeccion"). Five minutes covers the retry that matters, the
// one seconds after a timeout, from the engine alone, and leaves the projector's ordinary lag
// out of the picture. Command time, never a clock read: the cold prefix is a pure function of
// the log, so a replay and a standby cool the identical records at the identical points.
const idemHotNanos = int64(5 * 60 * 1_000_000_000)

// expireIdem runs the window's two sweeps as of now (a command's IssuedAt): records older than
// the window are dropped outright, and records older than the hot window let go of their
// events. Both amortized O(1): each record is appended once, cooled at most once and evicted
// at most once. Each scan stops at the first young entry; an out-of-order older entry behind
// it survives longer, which errs on the side the contract's "at least" allows.
func (ts *tenantState) expireIdem(now int64) {
	cutoff := now - idemWindowNanos
	swept := false
	for len(ts.idemQueue) > 0 && ts.idemQueue[0].at < cutoff {
		delete(ts.idem, ts.idemQueue[0].key)
		ts.idemQueue = ts.idemQueue[1:]
		if ts.idemHot > 0 {
			ts.idemHot--
		}
		swept = true
	}
	hotCutoff := now - idemHotNanos
	for ts.idemHot < len(ts.idemQueue) && ts.idemQueue[ts.idemHot].at < hotCutoff {
		e := ts.idemQueue[ts.idemHot]
		rec := ts.idem[e.key]
		// Len zero is what marks a record cold (see cold); NumEvents stays, so a cold record
		// that once answered with events is told apart from one whose command produced none.
		rec.Len = 0
		ts.idem[e.key] = rec
		ts.idemHot++
		swept = true
	}
	if swept {
		ts.dropDeadChunks()
	}
}

// dropDeadChunks releases the arena chunks the sweeps have just passed. Records are appended
// in queue order, so the chunk of the oldest HOT record is the oldest chunk still holding
// anything a record can read: everything before it belongs to cold or evicted records and
// goes back to the allocator whole, without a copy and without touching a single record. No
// hot record at all frees the arena outright. A cold record keeps naming its old chunk, and
// that name is never dereferenced: span guards on Len.
func (ts *tenantState) dropDeadChunks() {
	if ts.idemHot >= len(ts.idemQueue) {
		ts.arena.dropAll()
		return
	}
	// Every hot record names a chunk, a zero length one included, so the oldest one answers
	// this in one lookup however long the queue is.
	ts.arena.dropBefore(ts.idem[ts.idemQueue[ts.idemHot].key].Chunk)
}

// APIKey is one credential of the tenant. The gateway authenticates against a read view fed by
// key events; the engine holds the authoritative record, hash included.
type APIKey struct {
	Hash    [32]byte
	Role    KeyRole
	Live    bool
	Revoked bool
}

// Account is an end user of the tenant.
type Account struct {
	ID        AccountID
	Reference string
	// CreatedAt is the IssuedAt of the command that created it. The engine stores time it was
	// given, and never time it read.
	CreatedAt int64
}

// NewState returns an empty engine state.
func NewState() *State {
	s := &State{
		ledger:  NewLedger(),
		tenants: make(map[TenantID]*tenantState),
	}
	// The ledger's error messages speak decimals at each asset's scale; the registry that
	// knows the scales lives here. RestoreState builds on NewState, so a restored state is
	// wired the same way.
	s.ledger.scaleOf = s.assetScale
	return s
}

// assetScale is the display scale of a balance in this asset: the currency's configured scale
// for cash, the market's quantity scale for contracts.
func (s *State) assetScale(t TenantID, a Asset) (uint8, bool) {
	if a.IsCurrency() {
		return s.CurrencyScale(t, a.Currency)
	}
	m, ok := s.Market(t, a.Market)
	if !ok {
		return 0, false
	}
	return m.QtyScale, ok
}

// Ledger exposes the ledger for reads: balances, the invariant checker, snapshots. Callers must
// not mutate through it, and nothing outside this package can, since every mutator validates.
func (s *State) Ledger() *Ledger { return s.ledger }

// Account returns an account, if the tenant has one with that id.
func (s *State) Account(t TenantID, id AccountID) (Account, bool) {
	ts, ok := s.tenants[t]
	if !ok {
		return Account{}, false
	}
	a, ok := ts.accounts[id]
	return a, ok
}

// Accounts lists the tenant's accounts sorted by id, for the listing endpoint. Bounded by the
// tenant's own admission cap, so a full copy per read closure is a bounded cost.
func (s *State) Accounts(t TenantID) []Account {
	ts, ok := s.tenants[t]
	if !ok {
		return nil
	}
	out := make([]Account, 0, len(ts.accounts))
	for _, a := range ts.accounts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// AccountByReference resolves the customer's own user identifier inside one tenant.
func (s *State) AccountByReference(t TenantID, ref string) (Account, bool) {
	ts, ok := s.tenants[t]
	if !ok {
		return Account{}, false
	}
	id, ok := ts.byReference[ref]
	if !ok {
		return Account{}, false
	}
	return ts.accounts[id], true
}

// Apply processes one command and returns the events it produced.
//
// A returned error means the command changed nothing: the caller acks the failure and the journal
// still holds the command, because replay must produce the same rejection. Errors carrying a code
// from the errors package are the caller's fault and are safe to show; anything else is ours,
// with one exception: ErrIdemReplay arrives WITH the stored events and means "this already
// happened, here is what it produced".
func (s *State) Apply(cmd Command) ([]Event, error) {
	if cmd.Tenant == "" {
		return nil, errors.New(errors.CodeInvalidRequest, "command has no tenant")
	}
	if cmd.Body == nil {
		return nil, errors.New(errors.CodeInvalidRequest, "command has no body")
	}

	// Idempotency arbitration, before any handler runs. Both outcomes consume no sequence and
	// mutate nothing, and both are pure functions of state that replay rebuilds, so a standby
	// answers a journaled duplicate exactly as the primary did.
	if cmd.IdemKey != "" {
		if ts, ok := s.tenants[cmd.Tenant]; ok {
			if rec, ok := ts.idem[hashIdemKey(cmd.IdemKey)]; ok {
				if rec.RequestHash == cmd.RequestHash {
					if ts.cold(rec) {
						return nil, ErrIdemReplayCold
					}
					return ts.events(rec), ErrIdemReplay
				}
				return nil, errors.New(errors.CodeIdempotencyKeyReused,
					"idempotency key %q was already used with a different request; "+
						"generate a fresh key per logical request", cmd.IdemKey)
			}
		}
	}

	var (
		events []Event
		err    error
	)
	switch body := cmd.Body.(type) {
	case CreateAccount:
		events, err = s.applyCreateAccount(cmd, body)
	case Credit:
		events, err = s.applyCredit(cmd, body)
	case CreateMarket:
		events, err = s.applyCreateMarket(cmd, body)
	case UpdateMarket:
		events, err = s.applyUpdateMarket(cmd, body)
	case PlaceOrder:
		events, err = s.applyPlaceOrder(cmd, body)
	case CancelOrder:
		events, err = s.applyCancelOrder(cmd, body)
	case ResolveMarket:
		events, err = s.applyResolveMarket(cmd, body)
	case SetLimits:
		events, err = s.applySetLimits(cmd, body)
	case CreateAPIKey:
		events, err = s.applyCreateAPIKey(cmd, body)
	case RevokeAPIKey:
		events, err = s.applyRevokeAPIKey(cmd, body)
	case ConfigureCurrency:
		events, err = s.applyConfigureCurrency(cmd, body)
	case Tick:
		events, err = s.applyTick(cmd, body)
	case CancelAll:
		events, err = s.applyCancelAll(cmd, body)
	case CreateWebhook:
		events, err = s.applyCreateWebhook(cmd, body)
	case DeleteWebhook:
		events, err = s.applyDeleteWebhook(cmd, body)
	case MergeTenant:
		events, err = s.applyMergeTenant(cmd, body)
	case EvictTenant:
		events, err = s.applyEvictTenant(cmd, body)
	default:
		err = errors.New(errors.CodeNotImplemented,
			"command %s is not implemented yet", cmd.Kind())
	}
	if err != nil {
		return nil, err
	}

	// Only successful commands record: a rejection has no side effects to protect, so a retry
	// after one re-executes honestly instead of replaying a stale error at a caller who fixed
	// their balance. The slice header is copied so a later append by anyone cannot reach the
	// record; the events themselves are immutable by convention everywhere.
	//
	// The expiry sweep runs on the same success path, and only there: a rejected command keeps
	// the promise that it changed nothing.
	//
	// EvictTenant is excluded: s.tenant is get-or-create, and calling it after a successful
	// eviction would resurrect an empty tenantState in s.tenants under the very id
	// applyEvictTenant just deleted, undoing the eviction on every call (found by W8-G3's live
	// migration gate: the evicted tenant kept listing on the source's admin surface with an
	// empty, default-limits shell). An evicted tenant has nothing left here to expire idem
	// records for or to remember an idempotency key against.
	if _, evicted := cmd.Body.(EvictTenant); !evicted {
		ts := s.tenant(cmd.Tenant)
		ts.expireIdem(cmd.IssuedAt)
		if cmd.IdemKey != "" {
			key := hashIdemKey(cmd.IdemKey)
			ts.idem[key] = ts.appendIdem(cmd.RequestHash, events, cmd.IssuedAt)
			ts.idemQueue = append(ts.idemQueue, idemEntry{key: key, at: cmd.IssuedAt})
		}
	}

	// In debug builds the ledger proves itself after every command. A violation is not
	// recoverable: value was created or destroyed, so the honest thing is to stop this cell and
	// let a standby replay the journal, which is the whole point of keeping the engine
	// deterministic. Carrying on would write correct looking entries on top of broken ones.
	if InvariantChecksEnabled {
		// s is the CollateralSource: from here the escrow invariant is live, and every command
		// has to prove escrow holds exactly one contract's worth per open contract.
		if verr := CheckInvariants(s.ledger, s); verr != nil {
			panic(verr)
		}
		if verr := s.checkOrderCounts(); verr != nil {
			panic(verr)
		}
	}
	return events, nil
}

func (s *State) applyCreateAccount(cmd Command, body CreateAccount) ([]Event, error) {
	if body.Account == "" {
		return nil, errors.New(errors.CodeInvalidRequest, "account id is required").WithParam("id")
	}
	if body.Account.IsSystem() {
		// System account ids are the engine's own. Letting a customer mint one would let them
		// name the escrow or fee account of their tenant.
		return nil, errors.New(errors.CodeInvalidRequest,
			"account id %q is reserved", body.Account).WithParam("id")
	}
	if body.Reference == "" {
		return nil, errors.New(errors.CodeInvalidRequest,
			"account reference is required").WithParam("reference")
	}

	ts := s.tenant(cmd.Tenant)
	if err := ts.limits.check(len(ts.accounts), ts.limits.MaxAccounts, "accounts", "accounts"); err != nil {
		return nil, err
	}
	if _, exists := ts.accounts[body.Account]; exists {
		return nil, errors.New(errors.CodeAlreadyExists,
			"account %s already exists", body.Account).WithParam("id")
	}
	if _, taken := ts.byReference[body.Reference]; taken {
		return nil, errors.New(errors.CodeAlreadyExists,
			"reference %q is already used by another account", body.Reference).WithParam("reference")
	}

	ts.accounts[body.Account] = Account{
		ID:        body.Account,
		Reference: body.Reference,
		CreatedAt: cmd.IssuedAt,
	}
	ts.byReference[body.Reference] = body.Account

	return []Event{s.event(cmd, ts, AccountCreated{
		Account:   body.Account,
		Reference: body.Reference,
	})}, nil
}

func (s *State) applyCredit(cmd Command, body Credit) ([]Event, error) {
	if body.Currency == "" {
		return nil, errors.New(errors.CodeInvalidRequest, "currency is required").WithParam("currency")
	}
	if body.Amount == 0 {
		return nil, errors.New(errors.CodeInvalidRequest,
			"amount must not be zero").WithParam("amount")
	}

	ts, ok := s.tenants[cmd.Tenant]
	if !ok {
		return nil, errors.New(errors.CodeNotFound, "no such account: %s", body.Account).WithParam("account")
	}
	if _, exists := ts.accounts[body.Account]; !exists {
		// Deliberately the same error whether the account belongs to another tenant or does
		// not exist at all. Distinguishing them would leak the existence of other tenants'
		// objects.
		return nil, errors.New(errors.CodeNotFound, "no such account: %s", body.Account).WithParam("account")
	}

	asset := Cash(body.Currency)
	before := s.ledger.Balance(cmd.Tenant, body.Account, asset)
	if err := s.ledger.Credit(cmd.Tenant, body.Account, body.Currency, body.Amount); err != nil {
		return nil, err
	}
	after := s.ledger.Balance(cmd.Tenant, body.Account, asset)

	return []Event{s.event(cmd, ts, BalanceChanged{
		Account:    body.Account,
		Asset:      asset,
		Reason:     ReasonCredit,
		TotalDelta: after.Total - before.Total,
		HeldDelta:  after.Held - before.Held,
		Total:      after.Total,
		Held:       after.Held,
		Note:       body.Reason,
	})}, nil
}

func (s *State) applyCreateAPIKey(cmd Command, body CreateAPIKey) ([]Event, error) {
	if body.Key == "" {
		return nil, errors.New(errors.CodeInvalidRequest, "key id is required").WithParam("id")
	}
	if body.Role > KeyRoleAdmin {
		return nil, errors.New(errors.CodeInvalidRequest,
			"key role %d is not one of read_only, trading, admin", body.Role).WithParam("role")
	}

	ts := s.tenant(cmd.Tenant)
	if _, exists := ts.keys[body.Key]; exists {
		// Revoked keys keep their slot, so a revoked id is still a duplicate here: an id that
		// came back to life with a different secret would defeat the audit trail.
		return nil, errors.New(errors.CodeAlreadyExists,
			"api key %s already exists", body.Key).WithParam("id")
	}

	ts.keys[body.Key] = APIKey{
		Hash: body.Hash,
		Role: body.Role,
		Live: body.Live,
	}

	return []Event{s.event(cmd, ts, APIKeyCreated{
		Key:  body.Key,
		Role: body.Role,
		Live: body.Live,
	})}, nil
}

func (s *State) applyRevokeAPIKey(cmd Command, body RevokeAPIKey) ([]Event, error) {
	ts, ok := s.tenants[cmd.Tenant]
	if !ok {
		return nil, errors.New(errors.CodeNotFound, "no such api key: %s", body.Key).WithParam("id")
	}
	k, ok := ts.keys[body.Key]
	if !ok {
		// The same error whether the key belongs to another tenant or never existed, for the
		// same reason Credit gives it: telling them apart would leak other tenants' objects.
		return nil, errors.New(errors.CodeNotFound, "no such api key: %s", body.Key).WithParam("id")
	}
	if k.Revoked {
		// The engine has no not-an-error precedent for repeating a terminal action: cancelling
		// a terminal order also errors and lets the gateway decide. So a second revoke is
		// not_found, the state a first revoke left the credential in.
		return nil, errors.New(errors.CodeNotFound, "no such api key: %s", body.Key).WithParam("id")
	}

	k.Revoked = true
	ts.keys[body.Key] = k

	return []Event{s.event(cmd, ts, APIKeyRevoked{Key: body.Key})}, nil
}

// tenant returns the tenant's state, creating it on first use. A tenant exists because a command
// for it was journaled: there is no separate creation step inside the engine, since the control
// plane already decided the tenant exists before routing anything here.
func (s *State) tenant(t TenantID) *tenantState {
	ts, ok := s.tenants[t]
	if !ok {
		ts = &tenantState{
			accounts:      make(map[AccountID]Account),
			byReference:   make(map[string]AccountID),
			byClientOrder: make(map[clientOrderKey]OrderID),
			webhooks:      make(map[WebhookID]Webhook),
			keys:          make(map[KeyID]APIKey),
			currencies:    make(map[CurrencyCode]Currency),
			markets:       make(map[MarketID]*Market),
			bySymbol:      make(map[string]MarketID),
			orders:        make(map[OrderID]*Order),
			idem:          make(map[idemKeyHash]idemRecord),
			limits:        defaultLimits,
		}
		s.tenants[t] = ts
	}
	return ts
}

// maxRetiredOrders is how many finished orders a tenant keeps before the oldest are dropped.
//
// Orders have to survive finishing, because the contract makes cancel idempotent: cancelling an
// order that already filled returns the order rather than an error, so the data has to be there.
// Keeping them forever was measured at 207 bytes per command, permanently, which is a clock on
// every cell and about fifty times the capacity of a shared one.
//
// Ten thousand covers any realistic retry or "what happened to my order" lookup, and costs about
// 2.6 MiB per tenant, which is bounded and small. Past the window the engine answers not_found and
// the gateway falls back to the query side projection, which is where a finished order belongs
// once M1 exists.
const maxRetiredOrders = 10_000

// retiredCompactAt is how many evicted slots accumulate before the queue is compacted. It trades a
// little slack memory (at most this many empty string headers, 64 KiB) for an amortised constant
// cost per eviction instead of a copy of the whole window. It is engine state only in the sense
// that it decides when a copy happens; the retained set and the snapshot bytes are identical for
// any value, so changing it cannot change a replay.
const retiredCompactAt = 4096

// retire moves an order to a terminal state and puts it in the eviction queue.
//
// Every path that finishes an order goes through here rather than calling terminate directly, so
// there is one place that decides what happens to finished orders. An order that was already
// terminal is not enqueued twice.
func (s *State) retire(ts *tenantState, o *Order, status OrderStatus) bool {
	if !o.terminate(status) {
		return false
	}
	ts.retired = append(ts.retired, o.ID)
	s.evictRetired(ts)
	return true
}

// evictRetired drops the oldest finished orders once the window is full. Eviction is driven purely
// by how many orders have finished, so replaying the same log evicts exactly the same ones.
func (s *State) evictRetired(ts *tenantState) {
	excess := len(ts.retired) - ts.retiredHead - maxRetiredOrders
	if excess <= 0 {
		return
	}
	for _, id := range ts.retired[ts.retiredHead : ts.retiredHead+excess] {
		if o, ok := ts.orders[id]; ok && o.ClientOrderID != "" {
			// The id frees up exactly when the order stops being addressable.
			k := clientOrderKey{o.Account, o.ClientOrderID}
			if ts.byClientOrder[k] == id {
				delete(ts.byClientOrder, k)
			}
		}
		delete(ts.orders, id)
		// Clear the slot as it is passed, so the evicted id is not kept alive by the backing
		// array. That is the whole reason the first version copied, and it costs one write
		// rather than a copy of the window.
		ts.retired[ts.retiredHead] = ""
		ts.retiredHead++
	}
	// Compact in batches, so the amortised cost per eviction is a constant rather than the
	// window. The retained set is identical either way, which is what determinism requires.
	if ts.retiredHead >= retiredCompactAt {
		ts.retired = append([]OrderID(nil), ts.retired[ts.retiredHead:]...)
		ts.retiredHead = 0
	}
}

// OrderCount is how many orders a tenant currently holds, live plus retained. Used by tests that
// check the retention window is doing its job.
func (s *State) OrderCount(t TenantID) int {
	if ts, ok := s.tenants[t]; ok {
		return len(ts.orders)
	}
	return 0
}

// KeyCount is how many API keys a tenant holds, revoked ones included: revoked keys keep their
// slot forever, so a nonzero count means the tenant was provisioned at some point. The admin
// surface reads this through a read closure to decide whether a tenant already exists.
func (s *State) KeyCount(t TenantID) int {
	if ts, ok := s.tenants[t]; ok {
		return len(ts.keys)
	}
	return 0
}

// IdemStats reports one tenant's idempotency window occupancy: how many keys it holds, and how
// many bytes their encoded events occupy across the arena's live chunks (dead chunks are
// already gone, dropped whole by dropDeadChunks as the sweep passes them). Both numbers are
// computed by walking state the engine already keeps; nothing here is measured on the command
// path. See DECISIONS.md, "The idempotency window stops costing the collector".
func (s *State) IdemStats(t TenantID) (records int, bytes int) {
	ts, ok := s.tenants[t]
	if !ok {
		return 0, 0
	}
	return len(ts.idem), ts.arena.liveBytes()
}

// RetiredOrders reports how many finished orders a tenant currently retains in the eviction
// window (see maxRetiredOrders): live orders are not counted, and an order past the window is
// already gone from here as well as from Order and OrderByClientID.
func (s *State) RetiredOrders(t TenantID) int {
	if ts, ok := s.tenants[t]; ok {
		return len(ts.retired) - ts.retiredHead
	}
	return 0
}

// EachAPIKey walks every tenant's credentials, revoked ones included, in a stable order. It
// exists for the gateway's authentication read model: that view is fed from commands during
// replay, and when a snapshot skips the replay it has to be rebuilt from the state instead.
func (s *State) EachAPIKey(fn func(t TenantID, id KeyID, k APIKey)) {
	tenants := make([]TenantID, 0, len(s.tenants))
	for t := range s.tenants {
		tenants = append(tenants, t)
	}
	sort.Slice(tenants, func(i, j int) bool { return tenants[i] < tenants[j] })
	for _, t := range tenants {
		ts := s.tenants[t]
		ids := make([]KeyID, 0, len(ts.keys))
		for id := range ts.keys {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			fn(t, id, ts.keys[id])
		}
	}
}

// IdemRecord returns the stored idempotency record for one tenant's key: the events the original
// command produced and the request hash it arrived with. The gateway's pre-check reads this
// through a read closure to answer an obvious retry without a journal write; the engine's own
// arbitration in Apply stays the authority for races. The slice is copied, so the caller may keep
// it past the closure's return.
func (s *State) IdemRecord(t TenantID, key string) ([]Event, [32]byte, bool) {
	l := s.IdemLookup(t, key)
	return l.Events, l.RequestHash, l.Found
}

// IdemLookup is what the gateway's pre-check learns about one key: whether the engine has a
// record for it, the request hash to compare, and either the stored events or the fact that
// they are cold (past idemHotNanos, held by the projection now).
type IdemLookup struct {
	Found       bool
	RequestHash [32]byte
	// Events are the stored events when the engine still holds them; nil for a cold record
	// and for a command that produced none. Cold tells the two apart.
	Events []Event
	Cold   bool
}

// IdemLookup is IdemRecord with the cold case told apart. The slice is copied, so the caller
// may keep it past the closure's return.
func (s *State) IdemLookup(t TenantID, key string) IdemLookup {
	ts, ok := s.tenants[t]
	if !ok {
		return IdemLookup{}
	}
	rec, ok := ts.idem[hashIdemKey(key)]
	if !ok {
		return IdemLookup{}
	}
	return IdemLookup{Found: true, RequestHash: rec.RequestHash, Events: ts.events(rec), Cold: ts.cold(rec)}
}

// IdemKeyHash names a key the way the engine stores it, for the projection that keeps the
// window's responses under the same name.
func IdemKeyHash(key string) [32]byte { return hashIdemKey(key) }

// OrderByClientID resolves the caller's own order identifier inside one account, the cid:
// lookup the contract promises. It answers for exactly the orders the engine retains.
func (s *State) OrderByClientID(t TenantID, account AccountID, cid string) (*Order, bool) {
	ts, ok := s.tenants[t]
	if !ok {
		return nil, false
	}
	id, ok := ts.byClientOrder[clientOrderKey{account, cid}]
	if !ok {
		return nil, false
	}
	o, ok := ts.orders[id]
	return o, ok
}

// Tenants lists every tenant this state holds, sorted. Metrics and operator surfaces walk it;
// nothing on the hot path does.
func (s *State) Tenants() []TenantID {
	out := make([]TenantID, 0, len(s.tenants))
	for t := range s.tenants {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// OpenOrders reports how many orders rest across one tenant's books.
func (s *State) OpenOrders(t TenantID) int {
	if ts, ok := s.tenants[t]; ok {
		return ts.openOrders
	}
	return 0
}

// MarketCount and AccountCount are the other two caps' current readings, beside OpenOrders.
// O(1) on purpose: they are scraped per tenant per minute, and the slice-returning Markets and
// Accounts allocate every market and every account to count them, which at a plan ceiling of
// 8,000 markets and 2,000,000 accounts is a scrape that costs more than the thing it measures.
//
// They exist because two of the three caps an environment is admitted against had no reading at
// all: an operator could see how full the order cap was and had to guess at the other two. That
// gap is what made "would lowering this environment's plan freeze it" unanswerable on
// 2026-09-14, when every environment created before that day was found sitting on Basic.
func (s *State) MarketCount(t TenantID) int {
	if ts, ok := s.tenants[t]; ok {
		return len(ts.markets)
	}
	return 0
}

func (s *State) AccountCount(t TenantID) int {
	if ts, ok := s.tenants[t]; ok {
		return len(ts.accounts)
	}
	return 0
}

// Order returns an order by id, inside one tenant.
func (s *State) Order(t TenantID, id OrderID) (*Order, bool) {
	ts, ok := s.tenants[t]
	if !ok {
		return nil, false
	}
	o, ok := ts.orders[id]
	return o, ok
}

// Orders returns every order the tenant currently holds: resting ones plus the retained window of
// finished ones (see maxRetiredOrders). Sorted by id so the result is deterministic; a listing
// endpoint applies its own presentation order on top. Read-only, same rules as Markets.
func (s *State) Orders(t TenantID) []*Order {
	ts, ok := s.tenants[t]
	if !ok {
		return nil
	}
	out := make([]*Order, 0, len(ts.orders))
	for _, o := range ts.orders {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// marketEvent stamps an event with the next sequence number of one market. Book deltas, trades and
// private events all draw from this one counter, which is what lets a client detect a dropped
// message by arithmetic alone.
func (s *State) marketEvent(cmd Command, m *Market, body EventBody) Event {
	m.seq++
	return Event{
		Seq:    m.seq,
		Tenant: cmd.Tenant,
		Market: m.ID,
		Cause:  cmd.ID,
		At:     cmd.IssuedAt,
		Body:   body,
	}
}

// event stamps an event with the next tenant scoped sequence number. Assigning the sequence here,
// inside the state machine, is what makes it deterministic and therefore replayable: two cells
// fed the same journal emit the same sequence numbers.
func (s *State) event(cmd Command, ts *tenantState, body EventBody) Event {
	ts.seq++
	return Event{
		Seq:    ts.seq,
		Tenant: cmd.Tenant,
		Cause:  cmd.ID,
		At:     cmd.IssuedAt,
		Body:   body,
	}
}

// Keeping the open order count in step with the books.
//
// Every change to a book goes through one of these three, and each one derives the change from the
// book's own count rather than from what the caller believes happened. That matters because the
// interesting cases are the ambiguous ones: Reduce removes the order only when nothing is left,
// and Remove reports whether the order was really resting. A helper that took the caller's word
// for it would be one forgotten branch away from a count that drifts, and a drifting count either
// refuses a tenant inside its cap or lets one past it.
//
// Book.Len is O(1), so before and after costs two integer reads.

// rest puts an order on the book.
func (s *State) rest(ts *tenantState, m *Market, o *Order) {
	before := m.book.Len()
	m.book.Add(o)
	ts.openOrders += m.book.Len() - before
}

// unrest takes an order off the book. It reports whether the order was actually resting.
func (s *State) unrest(ts *tenantState, m *Market, o *Order) bool {
	before := m.book.Len()
	removed := m.book.Remove(o)
	ts.openOrders += m.book.Len() - before
	return removed
}

// reduceRest records a maker trading some quantity, which drops it from the book once nothing is
// left.
func (s *State) reduceRest(ts *tenantState, m *Market, o *Order, qty Qty) {
	before := m.book.Len()
	m.book.Reduce(o, qty)
	ts.openOrders += m.book.Len() - before
}

// recountOpenOrders rebuilds the tenant's open order count from its books. Used after restoring a
// snapshot, where the books are rebuilt order by order and deriving the count is both cheaper than
// storing it and impossible to disagree with.
func (ts *tenantState) recountOpenOrders() {
	ts.openOrders = 0
	for _, m := range ts.markets {
		ts.openOrders += m.book.Len()
	}
}

// checkOrderCounts proves the two cached counts against a full recount: each book's cached size
// against a walk of its levels, and each tenant's total against the sum of its books.
//
// It runs after every command in debug builds, next to the ledger's own invariant. The reasoning is
// the same one that put the ledger check there: a cached number that is only ever compared against
// itself is a number nobody has checked. This engine has already shipped one counter that tracked
// the wrong quantity (short obligations) and it was a test that found it, not a review.
func (s *State) checkOrderCounts() error {
	for id, ts := range s.tenants {
		total := 0
		for _, m := range ts.markets {
			cached, walked := m.book.Len(), m.book.walkLen()
			if cached != walked {
				return errors.New(errors.CodeInvalidRequest,
					"engine: market %s of tenant %s says it holds %d resting orders, walking it finds %d",
					m.ID, id, cached, walked)
			}
			total += cached
		}
		if total != ts.openOrders {
			return errors.New(errors.CodeInvalidRequest,
				"engine: tenant %s says it holds %d open orders, its books hold %d",
				id, ts.openOrders, total)
		}
	}
	return nil
}
