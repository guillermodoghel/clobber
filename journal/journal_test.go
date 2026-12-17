package journal

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

func status(s engine.MarketStatus) *engine.MarketStatus { return &s }
func i64(v int64) *int64                                { return &v }
func i32(v int32) *int32                                { return &v }

// Every command kind has to survive a round trip exactly. A field that is written but not read
// back, or read in the wrong order, corrupts a replay silently, which is the worst failure this
// system has.
func TestCodecRoundTripsEveryCommand(t *testing.T) {
	bodies := []engine.CommandBody{
		engine.CreateMarket{
			Market: "mkt_1", Symbol: "WILL-IT-RAIN-BA", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
			MakerFeeBps: -5, TakerFeeBps: 20, ClosesAt: 1754006400,
			Metadata: map[string]string{"z": "last", "a": "first", "m": "middle"},
		},
		engine.CreateMarket{
			Market: "mkt_pair", Symbol: "BTC-USDC", MarketKd: engine.MarketKindPair,
			Status: engine.MarketStatusDraft, SettlementCurrency: "USDC", BaseCurrency: "BTC",
			TickSize: 1, LotSize: 1, MinPrice: 1, MaxPrice: 100000000,
		},
		engine.UpdateMarket{
			Market: "mkt_1", Status: status(engine.MarketStatusHalted),
			ClosesAt: i64(99), MakerFeeBps: i32(-1), TakerFeeBps: i32(30),
			Metadata: map[string]string{"k": "v"}, HaltReason: "circuit breaker",
		},
		// Every pointer nil: the shape that says "change only the status".
		engine.UpdateMarket{Market: "mkt_1", Status: status(engine.MarketStatusOpen)},
		// And every pointer nil including the status: a metadata only update.
		engine.UpdateMarket{Market: "mkt_1"},
		engine.CreateAccount{Account: "acc_1", Reference: "user_alice"},
		engine.Credit{Account: "acc_1", Currency: "USDC", Amount: 100000, Reason: "top up"},
		engine.Credit{Account: "acc_1", Currency: "USDC", Amount: -250},
		engine.PlaceOrder{
			Order: "ord_1", Account: "acc_1", Market: "mkt_1", Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, Price: 61, Qty: 250, TIF: engine.TIFGTC,
			STP: engine.STPDecrement, ClientOrderID: "alice-bid-0001",
			ExpiresAt: 1754006400, MaxSlippageBps: 50, PostOnly: true, ReduceOnly: true,
		},
		engine.PlaceOrder{
			Order: "ord_2", Account: "acc_1", Market: "mkt_1", Side: engine.SideSell,
			OrderTp: engine.OrderTypeMarket, Qty: 10, TIF: engine.TIFIOC,
		},
		engine.CancelOrder{Order: "ord_1", Account: "acc_1"},
		engine.CancelAll{Account: "acc_1", Market: "mkt_1"},
		engine.CancelAll{Account: "acc_1"},
		engine.ResolveMarket{
			Market: "mkt_1", Outcome: engine.Outcome{Kind: engine.OutcomeScalar, Value: 2500},
			CancelResting: true, EvidenceURL: "https://example.test/proof",
		},
		engine.ResolveMarket{Market: "mkt_1", Outcome: engine.Outcome{Kind: engine.OutcomeVoid}},
		engine.Tick{},
		engine.SetLimits{Limits: engine.LimitsBasic},
		engine.SetLimits{Limits: engine.Limits{}},
		engine.CreateAPIKey{
			Key: "key_1", Hash: [32]byte{0: 0xab, 15: 0x01, 31: 0xff},
			Role: engine.KeyRoleAdmin, Live: true,
		},
		engine.CreateAPIKey{Key: "key_2", Role: engine.KeyRoleReadOnly},
		engine.RevokeAPIKey{Key: "key_1"},
		engine.ConfigureCurrency{Code: "USDC", Scale: 2, Name: "USD Coin"},
		engine.ConfigureCurrency{Code: "GEMS", Scale: 0},
	}

	for _, body := range bodies {
		// Twice per body: once bare, once with the format 3 idempotency header, because the
		// header fields ride every kind and both shapes live in real logs.
		bare := engine.Command{
			Seq: 42, Tenant: "env_sandbox", IssuedAt: 1754006400123456789,
			ID: "req_7f3c1a90", Body: body,
		}
		idem := bare
		idem.IdemKey = "7f3c1a90-4e2b-4c11-9a7d-1f2e3d4c5b6a"
		idem.RequestHash = [32]byte{0: 0x01, 15: 0xcd, 31: 0xef}
		for _, cmd := range []engine.Command{bare, idem} {
			encoded, err := EncodeCommand(nil, cmd)
			if err != nil {
				t.Fatalf("encode %T: %v", body, err)
			}
			got, err := DecodeCommand(encoded)
			if err != nil {
				t.Fatalf("decode %T: %v", body, err)
			}
			if !reflect.DeepEqual(got, cmd) {
				t.Errorf("%T did not survive the round trip:\n got %#v\nwant %#v", body, got, cmd)
			}
		}
	}
}

// The one map in the format is written sorted, so the same command always encodes to the same
// bytes. Without that, two engines fed the same log would journal different bytes and the
// determinism story would be a claim rather than a fact.
func TestEncodingIsByteIdentical(t *testing.T) {
	cmd := engine.Command{
		Seq: 1, Tenant: "env", ID: "req", Body: engine.CreateMarket{
			Market: "mkt_1", Symbol: "ABC", MarketKd: engine.MarketKindBinary,
			SettlementCurrency: "USDC", TickSize: 1, LotSize: 1, MaxPrice: 100,
			Metadata: map[string]string{
				"a": "1", "b": "2", "c": "3", "d": "4", "e": "5",
				"f": "6", "g": "7", "h": "8", "i": "9", "j": "10",
			},
		},
	}
	first, err := EncodeCommand(nil, cmd)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	for i := 0; i < 50; i++ {
		again, err := EncodeCommand(nil, cmd)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if string(again) != string(first) {
			t.Fatalf("run %d encoded differently: map iteration is leaking into the format", i)
		}
	}
}

func TestDecodeRefusesAnUnknownKind(t *testing.T) {
	cmd := engine.Command{Seq: 1, Tenant: "env", ID: "req", Body: engine.Tick{}}
	encoded, err := EncodeCommand(nil, cmd)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	// The kind is the last header field, one byte for anything under 128.
	encoded[len(encoded)-1] = 99
	if _, err := DecodeCommand(encoded); err == nil {
		t.Error("an unknown command kind decoded without complaint")
	}
}

func credit(account engine.AccountID, amount engine.Amount) engine.Command {
	return engine.Command{
		Tenant: "env_sandbox", ID: "req", IssuedAt: 1,
		Body: engine.Credit{Account: account, Currency: "USDC", Amount: amount},
	}
}

func TestAppendAndReplay(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := j.LastSeq(); got != 0 {
		t.Errorf("a fresh journal reports seq %d, want 0", got)
	}

	for i := 1; i <= 100; i++ {
		seq, err := j.Append(credit("acc_1", engine.Amount(i)))
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if seq != uint64(i) {
			t.Fatalf("append %d got seq %d", i, seq)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopened, the log knows where it was and reads back in order.
	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer j2.Close()
	if got := j2.LastSeq(); got != 100 {
		t.Fatalf("reopened at seq %d, want 100", got)
	}

	var seen []uint64
	if err := j2.Replay(0, func(c engine.Command) error {
		seen = append(seen, c.Seq)
		if got := c.Body.(engine.Credit).Amount; got != engine.Amount(c.Seq) {
			t.Errorf("command %d carries amount %d", c.Seq, got)
		}
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(seen) != 100 {
		t.Fatalf("replayed %d commands, want 100", len(seen))
	}
	for i, seq := range seen {
		if seq != uint64(i+1) {
			t.Fatalf("replay is out of order at %d: %v", i, seen[:i+1])
		}
	}

	// Appending after a reopen continues the sequence rather than restarting it.
	seq, err := j2.Append(credit("acc_2", 1))
	if err != nil {
		t.Fatalf("append after reopen: %v", err)
	}
	if seq != 101 {
		t.Errorf("append after reopen got seq %d, want 101", seq)
	}
}

func TestReplayFromASequence(t *testing.T) {
	dir := t.TempDir()
	j, _ := Open(dir)
	defer j.Close()
	for i := 1; i <= 10; i++ {
		if _, err := j.Append(credit("acc_1", engine.Amount(i))); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	var seen []uint64
	if err := j.Replay(7, func(c engine.Command) error {
		seen = append(seen, c.Seq)
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	want := []uint64{8, 9, 10}
	if !reflect.DeepEqual(seen, want) {
		t.Errorf("replayed %v, want %v: replay starts after the sequence it is given", seen, want)
	}
}

// A process killed mid write leaves a half record. Reopening has to drop it, keep everything that
// survived its checksum, and be able to append again on top.
func TestTornTailIsTruncated(t *testing.T) {
	dir := t.TempDir()
	j, _ := Open(dir)
	for i := 1; i <= 20; i++ {
		if _, err := j.Append(credit("acc_1", engine.Amount(i))); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	j.Close()

	segments, _ := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	if len(segments) != 1 {
		t.Fatalf("segments = %d, want 1", len(segments))
	}
	full, err := os.ReadFile(segments[0])
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	for _, cut := range []int{1, 3, 7, 12} {
		t.Run("cut "+string(rune('a'+cut)), func(t *testing.T) {
			// Put back a copy that ends mid record.
			if err := os.WriteFile(segments[0], full[:len(full)-cut], 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}

			j2, err := Open(dir)
			if err != nil {
				t.Fatalf("open after a torn write: %v", err)
			}
			defer j2.Close()

			var seen int
			if err := j2.Replay(0, func(engine.Command) error {
				seen++
				return nil
			}); err != nil {
				t.Fatalf("replay: %v", err)
			}
			// The torn record is gone, everything before it is intact, and the log reports
			// the last command that really made it.
			if seen != 19 {
				t.Errorf("replayed %d commands, want 19: the torn one must be dropped", seen)
			}
			if got := j2.LastSeq(); got != 19 {
				t.Errorf("last seq = %d, want 19", got)
			}

			// And the log is writable again, continuing from where it really is.
			seq, err := j2.Append(credit("acc_2", 1))
			if err != nil {
				t.Fatalf("append after recovery: %v", err)
			}
			if seq != 20 {
				t.Errorf("append after recovery got seq %d, want 20", seq)
			}
		})
	}
}

// Bytes that survive as a plausible length but fail their checksum are treated the same way: the
// good data ends there. This is the shape of a partially flushed page.
func TestChecksumFailureStopsTheScan(t *testing.T) {
	dir := t.TempDir()
	j, _ := Open(dir)
	for i := 1; i <= 5; i++ {
		if _, err := j.Append(credit("acc_1", engine.Amount(i))); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	j.Close()
	// A clean close leaves a position hint, and an open that believes it reads only the
	// bytes at its offset (position.go): the page that gets damaged after a clean close is
	// the engine's replay to find, not the writer's open. The scan is what is under test
	// here, so the hint goes, which is the shape a crash leaves.
	os.Remove(filepath.Join(dir, positionFile))

	segments, _ := filepath.Glob(filepath.Join(dir, "*"+segmentExt))
	raw, _ := os.ReadFile(segments[0])
	// Flip a bit inside the last record's payload.
	raw[len(raw)-1] ^= 0xff
	os.WriteFile(segments[0], raw, 0o644)

	j2, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer j2.Close()
	if got := j2.LastSeq(); got != 4 {
		t.Errorf("last seq = %d, want 4: the damaged record must not count", got)
	}
}

func TestOpenRefusesAForeignFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "00000000000000000001"+segmentExt),
		[]byte("this is not a journal segment at all"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Open(dir); err == nil {
		t.Error("a file that is not a segment opened without complaint")
	}
}

// Concurrent appends are the normal case once a gateway exists: many requests in flight, one log.
// Every command has to land exactly once, with a sequence of its own.
func TestConcurrentAppendsAreOrderedAndUnique(t *testing.T) {
	dir := t.TempDir()
	j, _ := Open(dir)
	defer j.Close()

	const writers, each = 8, 50
	seqs := make(chan uint64, writers*each)
	done := make(chan error, writers)
	for w := 0; w < writers; w++ {
		go func() {
			for i := 0; i < each; i++ {
				seq, err := j.Append(credit("acc_1", 1))
				if err != nil {
					done <- err
					return
				}
				seqs <- seq
			}
			done <- nil
		}()
	}
	for w := 0; w < writers; w++ {
		if err := <-done; err != nil {
			t.Fatalf("concurrent append: %v", err)
		}
	}
	close(seqs)

	seen := make(map[uint64]bool, writers*each)
	for seq := range seqs {
		if seen[seq] {
			t.Fatalf("sequence %d was handed out twice", seq)
		}
		seen[seq] = true
	}
	if len(seen) != writers*each {
		t.Fatalf("got %d sequences, want %d", len(seen), writers*each)
	}
	for i := uint64(1); i <= writers*each; i++ {
		if !seen[i] {
			t.Fatalf("sequence %d is missing: the log has a hole", i)
		}
	}

	var replayed int
	if err := j.Replay(0, func(engine.Command) error {
		replayed++
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replayed != writers*each {
		t.Errorf("replayed %d commands, want %d", replayed, writers*each)
	}
}

// readFile and writeTemp are small helpers the fuzz targets use to move segment bytes around.
func readFile(path string) ([]byte, error) { return os.ReadFile(path) }

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "00000000000000000001"+segmentExt)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}
