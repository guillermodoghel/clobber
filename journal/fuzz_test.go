package journal

import (
	"reflect"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

// Fuzzing the journal's decoder.
//
// This is the one place in the system that parses bytes nobody wrote on purpose. After a crash the
// tail of a segment is whatever the kernel managed to flush, and a disk that is going bad hands
// back plausible looking garbage. A panic here is a cell that will not start, which is the worst
// failure mode this system has: the data is intact and the process refuses to come back.
//
// Two properties, and the second one is the interesting one:
//
//   - Decoding arbitrary bytes never panics. It either returns a command or an error.
//   - Whatever does decode survives a round trip. Encoding it again and decoding that has to give
//     back exactly the same command. That catches a field written and never read, or read in the
//     wrong order, which is the bug that corrupts a replay silently and shows up months later as a
//     balance nobody can explain.
//
// The round trip is stated as decode, encode, decode rather than comparing against the original
// bytes, because a varint has non minimal encodings that are legal to read and that we would never
// write. Those are not bugs, and asserting on raw bytes would drown the real signal in them.

func fuzzSeeds(f *testing.F) {
	bodies := []engine.CommandBody{
		engine.CreateMarket{
			Market: "mkt_1", Symbol: "WILL-IT-RAIN-BA", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
			TickSize: 1, LotSize: 1, MinPrice: 0, MaxPrice: 100, TakerFeeBps: 20,
			Metadata: map[string]string{"a": "1", "b": "2"},
		},
		engine.UpdateMarket{Market: "mkt_1", HaltReason: "circuit breaker"},
		engine.CreateAccount{Account: "acc_1", Reference: "user_alice"},
		engine.Credit{Account: "acc_1", Currency: "USDC", Amount: -250, Reason: "withdrawal"},
		engine.PlaceOrder{
			Order: "ord_1", Account: "acc_1", Market: "mkt_1", Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, Price: 61, Qty: 250, TIF: engine.TIFGTC,
			STP: engine.STPDecrement, ClientOrderID: "alice-bid-0001",
		},
		engine.CancelOrder{Order: "ord_1", Account: "acc_1"},
		engine.CancelAll{Account: "acc_1", Market: "mkt_1"},
		engine.ResolveMarket{
			Market: "mkt_1", Outcome: engine.Outcome{Kind: engine.OutcomeScalar, Value: 2500},
			CancelResting: true, EvidenceURL: "https://example.test/proof",
		},
		engine.Tick{},
		engine.SetLimits{Limits: engine.LimitsBasic},
		engine.SetLimits{Limits: engine.Limits{}},
		engine.CreateAPIKey{
			Key: "key_1", Hash: [32]byte{0: 0xab, 31: 0xff},
			Role: engine.KeyRoleTrading, Live: true,
		},
		engine.RevokeAPIKey{Key: "key_1"},
	}
	for i, body := range bodies {
		encoded, err := EncodeCommand(nil, engine.Command{
			Seq: uint64(i + 1), Tenant: "env_sandbox", IssuedAt: 1754006400123456789,
			ID: "req_7f3c1a90", Body: body,
		})
		if err != nil {
			f.Fatalf("seeding with %T: %v", body, err)
		}
		f.Add(encoded)
	}
	// And one with the format 3 idempotency header populated, so the fuzzer starts from that
	// shape too.
	idem, err := EncodeCommand(nil, engine.Command{
		Seq: 99, Tenant: "env_sandbox", IssuedAt: 1754006400123456789, ID: "req_7f3c1a90",
		IdemKey:     "7f3c1a90-4e2b-4c11-9a7d-1f2e3d4c5b6a",
		RequestHash: [32]byte{0: 0x01, 31: 0xfe},
		Body:        engine.CancelOrder{Order: "ord_1", Account: "acc_1"},
	})
	if err != nil {
		f.Fatalf("seeding the idempotent shape: %v", err)
	}
	f.Add(idem)
	// A few shapes that are not commands at all, so the fuzzer starts with the failure paths too.
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
}

func FuzzDecodeCommand(f *testing.F) {
	fuzzSeeds(f)

	f.Fuzz(func(t *testing.T, data []byte) {
		cmd, err := DecodeCommand(data)
		if err != nil {
			return // refusing malformed input is the whole point
		}

		// It decoded, so it has to survive being written back out and read again.
		reencoded, err := EncodeCommand(nil, cmd)
		if err != nil {
			t.Fatalf("decoded a command that cannot be encoded again: %#v: %v", cmd, err)
		}
		again, err := DecodeCommand(reencoded)
		if err != nil {
			t.Fatalf("our own encoding does not decode: %#v: %v", cmd, err)
		}
		if !reflect.DeepEqual(cmd, again) {
			t.Fatalf("a command changed on the round trip:\n first %#v\nsecond %#v", cmd, again)
		}

		// And the second encoding has to be identical to the first: our output is canonical, so
		// encoding the same value twice can never differ.
		stable, err := EncodeCommand(nil, again)
		if err != nil {
			t.Fatalf("encoding failed on the second pass: %v", err)
		}
		if string(stable) != string(reencoded) {
			t.Fatalf("encoding is not canonical for %#v", cmd)
		}
	})
}

// FuzzScanSegment drives the whole file path rather than one record: a header, some records, and
// whatever the fuzzer decides to put after them. Recovery has to end up somewhere sensible however
// mangled the input is, and never panic on the way.
func FuzzScanSegment(f *testing.F) {
	f.Add([]byte(magic + "\x01"))
	f.Add([]byte("not a journal at all"))
	f.Add([]byte{})

	dir := f.TempDir()
	j, err := Open(dir)
	if err != nil {
		f.Fatalf("open: %v", err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := j.Append(credit("acc_1", engine.Amount(i))); err != nil {
			f.Fatalf("append: %v", err)
		}
	}
	if err := j.Close(); err != nil {
		f.Fatalf("close: %v", err)
	}
	segments, err := j.segments()
	if err != nil {
		f.Fatalf("segments: %v", err)
	}
	raw, err := readFile(segments[0])
	if err != nil {
		f.Fatalf("read: %v", err)
	}
	f.Add(raw)
	f.Add(raw[:len(raw)-3]) // a torn tail

	f.Fuzz(func(t *testing.T, data []byte) {
		path := writeTemp(t, data)
		// The contract of scanSegment: it either reports how far the good data goes, or an error.
		// Never a panic, and never an offset past the end of what it was given.
		_, end, err := scanSegment(path, func(engine.Command) error { return nil })
		if err != nil {
			return
		}
		if end > int64(len(data)) {
			t.Fatalf("scan says the good data ends at %d but the file is %d bytes", end, len(data))
		}
	})
}
