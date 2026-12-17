package engine

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"testing"
)

// Fuzzing the snapshot reader.
//
// A snapshot is the other thing this system reads from disk without having written it in this
// process: a restarting cell loads one, a standby loads one, a migrated tenant arrives as one. All
// three are exactly the moments where a panic is most expensive, because the cell is already down
// or halfway between two machines.
//
// The properties: never panic on arbitrary bytes, and whatever does restore has to be stable.
// Snapshotting a restored state and restoring that again must give the same thing, because that
// round trip is what a tenant migration verifies before it flips routing. If it is not stable, the
// verification is checking the wrong thing.

func FuzzRestoreState(f *testing.F) {
	// Seeds: an empty state, and a busy one with two markets, resting orders, open positions and
	// a second tenant.
	var empty bytes.Buffer
	if err := NewState().Snapshot(&empty, 0); err != nil {
		f.Fatalf("snapshot: %v", err)
	}
	f.Add(snapshotBody(empty.Bytes()))

	var busy bytes.Buffer
	if err := busyStateForFuzz().Snapshot(&busy, 4242); err != nil {
		f.Fatalf("snapshot: %v", err)
	}
	raw := snapshotBody(busy.Bytes())
	f.Add(raw)
	// Shapes a corrupt body actually takes: cut short, and empty.
	f.Add(raw[:len(raw)/2])
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		// The fuzzer mutates the body and this puts a correct envelope around it. Without that
		// every mutation would die on the checksum and the decoder, which is the thing worth
		// fuzzing, would never be reached. Adding integrity to a format must not quietly disarm
		// the test that protects it.
		state, seq, err := RestoreState(bytes.NewReader(wrapSnapshotBody(data)))
		if err != nil {
			return // refusing a corrupt snapshot is correct
		}

		// It restored, so it has to be a state we can work with: snapshot it again and the two
		// must agree, byte for byte.
		var again bytes.Buffer
		if err := state.Snapshot(&again, seq); err != nil {
			t.Fatalf("a restored state cannot be snapshotted: %v", err)
		}
		second, seq2, err := RestoreState(bytes.NewReader(again.Bytes()))
		if err != nil {
			t.Fatalf("our own snapshot does not restore: %v", err)
		}
		if seq2 != seq {
			t.Fatalf("sequence changed on the round trip: %d became %d", seq, seq2)
		}
		var third bytes.Buffer
		if err := second.Snapshot(&third, seq2); err != nil {
			t.Fatalf("snapshot failed on the second pass: %v", err)
		}
		if !bytes.Equal(again.Bytes(), third.Bytes()) {
			t.Fatal("snapshotting is not stable: the same state produced different bytes")
		}
		// And the ledger it restored has to hash the same, which is what a migration compares.
		if state.Ledger().Hash() != second.Ledger().Hash() {
			t.Fatal("the ledger hash changed across a snapshot round trip")
		}
	})
}

// wrapSnapshotBody puts a valid header and checksum around arbitrary bytes, so a fuzzed body
// reaches the decoder instead of being turned away at the door.
func wrapSnapshotBody(body []byte) []byte {
	out := make([]byte, 0, len(body)+snapshotHeaderLen)
	out = append(out, snapshotMagic...)
	out = append(out, snapshotVersion)
	out = binary.LittleEndian.AppendUint32(out, BehaviourVersion)
	out = binary.LittleEndian.AppendUint32(out, crc32.Checksum(body, crcTable))
	return append(out, body...)
}

// snapshotBody strips the envelope off a real snapshot, which is what the seeds are made of.
func snapshotBody(raw []byte) []byte {
	if len(raw) < snapshotHeaderLen {
		return nil
	}
	return raw[snapshotHeaderLen:]
}

// busyStateForFuzz is the seed state: enough moving parts that the encoder has something to say
// about every field it knows.
func busyStateForFuzz() *State {
	s := NewState()
	at := int64(0)
	apply := func(body CommandBody) {
		at++
		_, _ = s.Apply(Command{Tenant: tenant, ID: CommandID("req"), IssuedAt: at, Body: body})
	}

	apply(CreateMarket{
		Market: market, Symbol: "WILL-IT-RAIN-BA", MarketKd: MarketKindBinary,
		Status: MarketStatusOpen, SettlementCurrency: usdc,
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
		MakerFeeBps: -5, TakerFeeBps: 20,
		Metadata: map[string]string{"desc": "fuzz seed"},
	})
	for _, a := range []AccountID{alice, bob} {
		apply(CreateAccount{Account: a, Reference: string(a)})
		apply(Credit{Account: a, Currency: usdc, Amount: 100000})
	}
	// A trade that mints contracts, and orders left resting on both sides.
	apply(PlaceOrder{
		Order: "o1", Account: bob, Market: market, Side: SideSell,
		OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 40, Qty: 100,
	})
	apply(PlaceOrder{
		Order: "o2", Account: alice, Market: market, Side: SideBuy,
		OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 40, Qty: 100,
	})
	for i, p := range []Price{30, 31, 32} {
		apply(PlaceOrder{
			Order: OrderID("rest" + string(rune('a'+i))), Account: bob, Market: market,
			Side: SideBuy, OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: p, Qty: 50,
		})
	}
	apply(PlaceOrder{
		Order: "covered", Account: alice, Market: market, Side: SideSell,
		OrderTp: OrderTypeLimit, TIF: TIFGTC, Price: 90, Qty: 20,
	})
	// A second tenant, so a snapshot that mixed them up would show here.
	other := TenantID("env_other")
	at++
	_, _ = s.Apply(Command{Tenant: other, ID: "req", IssuedAt: at,
		Body: CreateAccount{Account: alice, Reference: "alice"}})
	at++
	_, _ = s.Apply(Command{Tenant: other, ID: "req", IssuedAt: at,
		Body: Credit{Account: alice, Currency: usdc, Amount: 5000}})
	return s
}
