package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/errors"
)

// idemCrossHash is the request hash busyState records under key idem-cross, shared with the
// idempotency tests that replay against the fixture.
var idemCrossHash = sha256.Sum256([]byte("POST /orders idem-cross"))

// busyState builds a state with everything a snapshot has to carry: two markets, funded accounts,
// resting orders at several prices, partial fills, open positions with escrow behind them, a
// short obligation, and idempotency records (one carrying an OrderAccepted plus Fill events, one
// a plain BalanceChanged).
func busyState(t *testing.T) *State {
	t.Helper()
	s := tradingState(t, quickstartMarket(-5, 20))

	other := quickstartMarket()
	other.Market, other.Symbol = "mkt_other", "OTHER-MARKET"
	mustApply(t, s, cmd(tenant, "req_m2", 6, other))
	carol := AccountID("acc_carol")
	mustApply(t, s, cmd(tenant, "req_c", 7, CreateAccount{Account: carol, Reference: "carol"}))
	mustApply(t, s, idemCmd("req_cc", 8, "idem-credit", sha256.Sum256([]byte("POST /credits carol")),
		Credit{Account: carol, Currency: usdc, Amount: 100000}))

	// A trade that mints contracts and fills escrow. The crossing buy carries an idempotency
	// key, so its record holds an OrderAccepted and a Fill: the event shapes the snapshot codec
	// must carry.
	mustApply(t, s, cmd(tenant, "req_1", 10, place(PlaceOrder{
		Order: "o1", Account: bob, Side: SideSell, Price: 40, Qty: 100,
	})))
	mustApply(t, s, idemCmd("req_2", 11, "idem-cross", idemCrossHash, place(PlaceOrder{
		Order: "o2", Account: alice, Side: SideBuy, Price: 40, Qty: 100,
	})))
	// Resting orders at three prices on both sides, one of them partly filled.
	for i, p := range []Price{30, 31, 32} {
		mustApply(t, s, cmd(tenant, CommandID("req_bid"), int64(20+i), place(PlaceOrder{
			Order: OrderID("bid" + string(rune('a'+i))), Account: carol,
			Side: SideBuy, Price: p, Qty: 50,
		})))
	}
	mustApply(t, s, cmd(tenant, "req_ask", 30, place(PlaceOrder{
		Order: "ask_partial", Account: alice, Side: SideSell, Price: 32, Qty: 80,
	})))
	// A covered sell, which leaves a position hold behind.
	mustApply(t, s, cmd(tenant, "req_cov", 31, place(PlaceOrder{
		Order: "covered", Account: alice, Side: SideSell, Price: 90, Qty: 20,
	})))
	// A resting order in the second market, so the snapshot has to keep the two apart.
	mustApply(t, s, cmd(tenant, "req_other", 32, PlaceOrder{
		Order: "other_bid", Account: carol, Market: "mkt_other", Side: SideBuy,
		OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 55, Qty: 10,
	}))
	// And a second tenant, because a snapshot that mixes tenants would be catastrophic.
	other2 := TenantID("env_other")
	mustApply(t, s, cmd(other2, "req_a", 40, CreateAccount{Account: alice, Reference: "alice"}))
	mustApply(t, s, cmd(other2, "req_b", 41, Credit{Account: alice, Currency: usdc, Amount: 5000}))
	// API keys in both shapes, live and revoked: a revoked key holds its id and has to survive
	// a restore doing exactly that.
	mustApply(t, s, cmd(tenant, "req_k1", 50, CreateAPIKey{
		Key: "key_admin", Hash: sha256.Sum256([]byte("s1")), Role: KeyRoleAdmin, Live: true,
	}))
	mustApply(t, s, cmd(tenant, "req_k2", 51, CreateAPIKey{
		Key: "key_old", Hash: sha256.Sum256([]byte("s2")), Role: KeyRoleTrading,
	}))
	mustApply(t, s, cmd(tenant, "req_k3", 52, RevokeAPIKey{Key: "key_old"}))
	return s
}

func snapshotBytes(t *testing.T, s *State, seq uint64) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := s.Snapshot(&buf, seq); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return buf.Bytes()
}

// The core promise: a snapshot restores to the same state, byte for byte, and the restored state
// snapshots back to the same bytes.
func TestSnapshotRoundTrip(t *testing.T) {
	s := busyState(t)
	original := snapshotBytes(t, s, 4242)

	restored, seq, err := RestoreState(bytes.NewReader(original))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if seq != 4242 {
		t.Errorf("restored at seq %d, want 4242", seq)
	}
	if got, want := restored.Ledger().Hash(), s.Ledger().Hash(); got != want {
		t.Errorf("ledger hash after restore = %x, want %x", got, want)
	}
	if again := snapshotBytes(t, restored, 4242); !bytes.Equal(again, original) {
		t.Errorf("a restored state snapshots to different bytes (%d vs %d)", len(again), len(original))
	}
	if err := CheckInvariants(restored.Ledger(), restored); err != nil {
		t.Errorf("restored state breaks its invariants: %v", err)
	}
}

// The book has to come back in exactly the same shape, price order and time priority included: a
// restored cell that filled orders in a different order would not be the same cell.
func TestSnapshotRebuildsTheBookInOrder(t *testing.T) {
	s := busyState(t)
	restored, _, err := RestoreState(bytes.NewReader(snapshotBytes(t, s, 1)))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}

	for _, id := range []MarketID{market, "mkt_other"} {
		before, _ := s.Market(tenant, id)
		after, _ := restored.Market(tenant, id)

		beforeOrders, afterOrders := before.Book().Orders(), after.Book().Orders()
		if len(beforeOrders) != len(afterOrders) {
			t.Fatalf("%s: book has %d orders after restore, want %d",
				id, len(afterOrders), len(beforeOrders))
		}
		for i := range beforeOrders {
			if beforeOrders[i].ID != afterOrders[i].ID {
				t.Fatalf("%s: book position %d is %s after restore, want %s",
					id, i, afterOrders[i].ID, beforeOrders[i].ID)
			}
		}
		beforeBids, beforeAsks := before.Book().Depth(0)
		afterBids, afterAsks := after.Book().Depth(0)
		for i := range beforeBids {
			if beforeBids[i] != afterBids[i] {
				t.Errorf("%s: bid level %d = %+v, want %+v", id, i, afterBids[i], beforeBids[i])
			}
		}
		for i := range beforeAsks {
			if beforeAsks[i] != afterAsks[i] {
				t.Errorf("%s: ask level %d = %+v, want %+v", id, i, afterAsks[i], beforeAsks[i])
			}
		}
		if before.Seq() != after.Seq() {
			t.Errorf("%s: seq = %d after restore, want %d", id, after.Seq(), before.Seq())
		}
	}
}

// A restored cell has to keep going the same way the original would have. This is the property
// that makes a standby a replay rather than a reconciliation.
func TestRestoredStateBehavesIdentically(t *testing.T) {
	original := busyState(t)
	restored, _, err := RestoreState(bytes.NewReader(snapshotBytes(t, original, 1)))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}

	// The same commands, applied to both, in the same order.
	more := []Command{
		cmd(tenant, "req_x1", 100, place(PlaceOrder{
			Order: "x1", Account: bob, Side: SideSell, Price: 32, Qty: 60,
		})),
		cmd(tenant, "req_x2", 101, CancelOrder{Order: "bida", Account: "acc_carol"}),
		cmd(tenant, "req_x3", 102, place(PlaceOrder{
			Order: "x3", Account: bob, Side: SideBuy, Price: 90, Qty: 20,
		})),
		cmd(tenant, "req_x4", 103, resolve(OutcomeYes, 0)),
	}
	for _, c := range more {
		wantEvents, wantErr := original.Apply(c)
		gotEvents, gotErr := restored.Apply(c)

		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("%s: original err %v, restored err %v", c.Kind(), wantErr, gotErr)
		}
		if len(wantEvents) != len(gotEvents) {
			t.Fatalf("%s: %d events after restore, want %d", c.Kind(), len(gotEvents), len(wantEvents))
		}
		for i := range wantEvents {
			if wantEvents[i].Seq != gotEvents[i].Seq || wantEvents[i].Kind() != gotEvents[i].Kind() {
				t.Fatalf("%s: event %d = %v seq %d, want %v seq %d", c.Kind(), i,
					gotEvents[i].Kind(), gotEvents[i].Seq, wantEvents[i].Kind(), wantEvents[i].Seq)
			}
		}
	}
	if got, want := restored.Ledger().Hash(), original.Ledger().Hash(); got != want {
		t.Errorf("the two diverged: hash %x, want %x", got, want)
	}
}

// Keys are credentials: a restored cell that forgot them, or resurrected a revoked one, would be
// a security incident rather than a bug. The round trip above proves the bytes; this proves the
// restored state acts on them.
func TestSnapshotCarriesAPIKeys(t *testing.T) {
	s := busyState(t)
	restored, _, err := RestoreState(bytes.NewReader(snapshotBytes(t, s, 1)))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}

	// The revoked key is still holding its id.
	if _, err := restored.Apply(cmd(tenant, "req_x", 60, CreateAPIKey{
		Key: "key_old", Hash: sha256.Sum256([]byte("s3")), Role: KeyRoleReadOnly,
	})); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Errorf("re-minting a revoked id after restore gave %v, want already_exists", err)
	}
	// The live key is still revocable, and does it at the same sequence the original would.
	want := mustApply(t, s, cmd(tenant, "req_y", 61, RevokeAPIKey{Key: "key_admin"}))
	got := mustApply(t, restored, cmd(tenant, "req_y", 61, RevokeAPIKey{Key: "key_admin"}))
	if want[0].Seq != got[0].Seq || want[0].Kind() != got[0].Kind() {
		t.Errorf("revoke after restore = %v seq %d, want %v seq %d",
			got[0].Kind(), got[0].Seq, want[0].Kind(), want[0].Seq)
	}
}

func TestSnapshotOfAnEmptyState(t *testing.T) {
	s := NewState()
	restored, seq, err := RestoreState(bytes.NewReader(snapshotBytes(t, s, 0)))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if seq != 0 || restored.Ledger().Len() != 0 {
		t.Errorf("seq %d, %d balances, want 0 and 0", seq, restored.Ledger().Len())
	}
}

func TestRestoreRejectsRubbish(t *testing.T) {
	cases := map[string][]byte{
		"empty":         {},
		"short":         []byte("CLBR"),
		"wrong magic":   append([]byte("NOTASNAP"), 1, 0, 0),
		"wrong version": append(append([]byte(snapshotMagic), 99), 0, 0),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := RestoreState(bytes.NewReader(raw)); err == nil {
				t.Error("restored without complaint")
			}
		})
	}

	// A snapshot truncated mid stream must fail rather than restore half a cell.
	full := snapshotBytes(t, busyState(t), 1)
	if _, _, err := RestoreState(bytes.NewReader(full[:len(full)/2])); err == nil {
		t.Error("a truncated snapshot restored without complaint")
	}
}

// Regression, found by fuzzing: a snapshot whose length prefix says "a billion entries" used to
// make the decoder preallocate a map that size and hang, instead of failing.
//
// It matters more than an ordinary parse bug because of when a snapshot is read: a cell coming back
// from a crash, a standby taking over, a tenant landing on a new machine. A hang there means the
// data is intact and the process still will not start, which is worse than an error.
func TestSnapshotRefusesAbsurdCounts(t *testing.T) {
	header := append([]byte(snapshotMagic), snapshotVersion)

	cases := map[string][]byte{
		// A huge tenant count with nothing behind it.
		"tenants": {0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
		// A plausible header and then a huge count of ledger balances.
		"balances": {0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
	}
	for name, tail := range cases {
		t.Run(name, func(t *testing.T) {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if _, _, err := RestoreState(bytes.NewReader(append(header, tail...))); err == nil {
					t.Error("an absurd count restored without complaint")
				}
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("restoring hung on an absurd count instead of failing")
			}
		})
	}
}

// A snapshot carries two independent checks and they catch different things. These are the tests
// that say so, because a checksum nobody verifies is decoration.
func TestSnapshotIntegrity(t *testing.T) {
	original := snapshotBytes(t, busyState(t), 99)

	t.Run("a damaged byte fails the checksum", func(t *testing.T) {
		// Anywhere in the body, including the middle of a balance, which is the case that
		// matters: a bit flip in an amount would otherwise restore silently with the wrong money.
		for _, at := range []int{20, len(original) / 2, len(original) - 40} {
			damaged := append([]byte{}, original...)
			damaged[at] ^= 0x01
			if _, _, err := RestoreState(bytes.NewReader(damaged)); err == nil {
				t.Errorf("a flipped bit at offset %d restored without complaint", at)
			}
		}
	})

	t.Run("a state that decodes to the wrong ledger is refused", func(t *testing.T) {
		// Rewrite the hash trailer to one that is not the ledger's, then repair the checksum so
		// the bytes look perfect. This is the shape of a codec bug: an intact file that decodes
		// into different money, which no checksum can ever catch. Version 13 layout: the hash is
		// the last 32 bytes before the closing 4 byte checksum, which covers body plus hash.
		forged := append([]byte{}, original...)
		body := forged[snapshotHeaderLen : len(forged)-4]
		for i := len(body) - sha256.Size; i < len(body); i++ {
			body[i] = 0xab
		}
		binary.LittleEndian.PutUint32(forged[len(forged)-4:], crc32.Checksum(body, crcTable))

		_, _, err := RestoreState(bytes.NewReader(forged))
		if err == nil {
			t.Fatal("a snapshot whose ledger hash does not match its contents restored happily")
		}
		if !strings.Contains(err.Error(), "codec fault") {
			t.Errorf("the error should name this as a codec fault, not a disk problem: %v", err)
		}
	})

	t.Run("a good snapshot still restores", func(t *testing.T) {
		if _, _, err := RestoreState(bytes.NewReader(original)); err != nil {
			t.Fatalf("an untouched snapshot failed to restore: %v", err)
		}
	})
}

// A recording writer: what sizes did Snapshot hand the io.Writer, and how many times.
type chunkRecorder struct {
	bytes.Buffer
	writes   int
	maxWrite int
}

func (c *chunkRecorder) Write(p []byte) (int, error) {
	c.writes++
	if len(p) > c.maxWrite {
		c.maxWrite = len(p)
	}
	return c.Buffer.Write(p)
}

// A reader that hands out at most a few KB per call, the way a real file or socket might.
type stingyReader struct {
	data []byte
	off  int
}

func (r *stingyReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := 4096
	if n > len(p) {
		n = len(p)
	}
	if n > len(r.data)-r.off {
		n = len(r.data) - r.off
	}
	copy(p, r.data[r.off:r.off+n])
	r.off += n
	return n, nil
}

// KNOWN-ISSUES 15: the writer used to serialise the whole state into one buffer, and the reader
// used to io.ReadAll the whole file, which is what OOMed a 1 GiB cell whose state had grown to
// hundreds of MB. The fence: a state bigger than the flush threshold reaches the io.Writer as
// several bounded chunks, never as one buffer, and restores through partial reads to the same
// ledger hash and the same bytes.
func TestSnapshotStreamsInBoundedChunks(t *testing.T) {
	s := busyState(t)
	for i := 0; i < 60_000; i++ {
		mustApply(t, s, cmd(tenant, CommandID(fmt.Sprintf("req_s%d", i)), int64(1000+i),
			CreateAccount{Account: AccountID(fmt.Sprintf("acc_stream%05d", i)),
				Reference: fmt.Sprintf("stream%05d", i)}))
	}

	rec := &chunkRecorder{}
	if err := s.Snapshot(rec, 7); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if rec.Len() <= snapshotFlushSize {
		t.Fatalf("the fixture state encodes to %d bytes, too small to prove streaming", rec.Len())
	}
	// Header, two or more body chunks, trailer: streaming means several writes, each bounded by
	// the threshold plus one record.
	if rec.writes < 4 {
		t.Errorf("a %d byte snapshot arrived in %d writes, expected streamed chunks", rec.Len(), rec.writes)
	}
	if rec.maxWrite > 2*snapshotFlushSize {
		t.Errorf("a single write carried %d bytes, the flush bound is not holding", rec.maxWrite)
	}

	restored, seq, err := RestoreState(&stingyReader{data: rec.Bytes()})
	if err != nil {
		t.Fatalf("restore through partial reads: %v", err)
	}
	if seq != 7 {
		t.Errorf("restored at seq %d, want 7", seq)
	}
	if got, want := restored.Ledger().Hash(), s.Ledger().Hash(); got != want {
		t.Errorf("ledger hash after streamed restore = %x, want %x", got, want)
	}
	if again := snapshotBytes(t, restored, 7); !bytes.Equal(again, rec.Bytes()) {
		t.Errorf("a streamed restore snapshots to different bytes (%d vs %d)", len(again), rec.Len())
	}
}
