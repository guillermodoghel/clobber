package difftest

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/journal"
)

// Idempotency arbitration is engine state, so it must be a pure function of the log: the racing
// duplicate that got journaled anyway has to produce the same outcome on every replay. This test
// journals the three shapes (first use, duplicate with the same hash, duplicate with a different
// hash), checks the three outcomes live, and then rebuilds from the journal and demands the same
// state hash and the same three outcomes, event stream included.
func TestIdemArbitrationSurvivesReplay(t *testing.T) {
	const tenant = engine.TenantID("ten_idem")
	var (
		hash      = sha256.Sum256([]byte("POST /orders the original body"))
		otherHash = sha256.Sum256([]byte("POST /orders a different body"))
		buy       = engine.PlaceOrder{
			Order: "ord_buy", Account: "acc_alice", Market: "mkt_1", Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, Price: 61, Qty: 250, TIF: engine.TIFGTC,
		}
	)
	script := []engine.Command{
		{Tenant: tenant, ID: "req_1", IssuedAt: 1, Body: engine.CreateMarket{
			Market: "mkt_1", Symbol: "WILL-IT-RAIN-BA", MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
		}},
		{Tenant: tenant, ID: "req_2", IssuedAt: 2, Body: engine.CreateAccount{Account: "acc_alice", Reference: "alice"}},
		{Tenant: tenant, ID: "req_3", IssuedAt: 3, Body: engine.CreateAccount{Account: "acc_bob", Reference: "bob"}},
		{Tenant: tenant, ID: "req_4", IssuedAt: 4, Body: engine.Credit{Account: "acc_alice", Currency: "USDC", Amount: 100000}},
		{Tenant: tenant, ID: "req_5", IssuedAt: 5, Body: engine.Credit{Account: "acc_bob", Currency: "USDC", Amount: 100000}},
		{Tenant: tenant, ID: "req_6", IssuedAt: 6, Body: engine.PlaceOrder{
			Order: "ord_sell", Account: "acc_bob", Market: "mkt_1", Side: engine.SideSell,
			OrderTp: engine.OrderTypeLimit, Price: 61, Qty: 250, TIF: engine.TIFGTC,
		}},
		// The three shapes, all journaled: first use fills against the resting sell, the
		// duplicate replays it, the mismatch is refused.
		{Tenant: tenant, ID: "req_7", IssuedAt: 7, IdemKey: "key-K", RequestHash: hash, Body: buy},
		{Tenant: tenant, ID: "req_8", IssuedAt: 8, IdemKey: "key-K", RequestHash: hash, Body: buy},
		{Tenant: tenant, ID: "req_9", IssuedAt: 9, IdemKey: "key-K", RequestHash: otherHash, Body: buy},
	}

	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer j.Close()

	type outcome struct {
		events int
		err    string
	}
	run := func(apply func(engine.Command) ([]engine.Event, error)) []outcome {
		var out []outcome
		for _, c := range script {
			events, err := apply(c)
			out = append(out, outcome{events: len(events), err: fmt.Sprint(err)})
		}
		return out
	}

	live := engine.NewState()
	liveHash := sha256.New()
	i := 0
	liveOutcomes := run(func(c engine.Command) ([]engine.Event, error) {
		if _, err := j.Append(c); err != nil {
			t.Fatalf("append: %v", err)
		}
		events, err := live.Apply(c)
		hashEvents(liveHash, i, events, err)
		i++
		return events, err
	})

	// The three outcomes, live: a fill-producing execution, a replay of the same events under
	// the sentinel, and the contract's 409 code.
	first, dup, mismatch := liveOutcomes[6], liveOutcomes[7], liveOutcomes[8]
	if first.err != "<nil>" || first.events == 0 {
		t.Fatalf("first use: %+v, want a successful execution with events", first)
	}
	if dup.err != engine.ErrIdemReplay.Error() || dup.events != first.events {
		t.Fatalf("duplicate: %+v, want ErrIdemReplay with the stored %d events", dup, first.events)
	}
	if mismatch.events != 0 || mismatch.err == "<nil>" {
		// The outcome records only the error's text; the documented code is asserted on a fresh
		// apply at the bottom, against both machines.
		t.Fatalf("mismatch: %+v, want a rejection with no events", mismatch)
	}

	// Rebuild from the log: same ledger hash, same event stream, same outcomes.
	replayed := engine.NewState()
	replayHash := sha256.New()
	k := 0
	replayOutcomes := make([]outcome, 0, len(script))
	if err := j.Replay(0, func(c engine.Command) error {
		events, err := replayed.Apply(c)
		hashEvents(replayHash, k, events, err)
		k++
		replayOutcomes = append(replayOutcomes, outcome{events: len(events), err: fmt.Sprint(err)})
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}

	if got, want := replayed.Ledger().Hash(), live.Ledger().Hash(); got != want {
		t.Errorf("replayed ledger hash = %x, want %x", got, want)
	}
	if got, want := fmt.Sprintf("%x", replayHash.Sum(nil)), fmt.Sprintf("%x", liveHash.Sum(nil)); got != want {
		t.Errorf("replay emitted a different event stream: %s vs %s", got, want)
	}
	for idx := range liveOutcomes {
		if replayOutcomes[idx] != liveOutcomes[idx] {
			t.Errorf("command %d: replay outcome %+v, live %+v", idx, replayOutcomes[idx], liveOutcomes[idx])
		}
	}

	// And the mismatch carries the documented code, on both machines.
	retry := engine.Command{Tenant: tenant, ID: "req_10", IssuedAt: 10,
		IdemKey: "key-K", RequestHash: otherHash, Body: buy}
	if _, err := live.Apply(retry); errors.CodeOf(err) != errors.CodeIdempotencyKeyReused {
		t.Errorf("live mismatch code: %v, want idempotency_key_reused", err)
	}
	if _, err := replayed.Apply(retry); errors.CodeOf(err) != errors.CodeIdempotencyKeyReused {
		t.Errorf("replayed mismatch code: %v, want idempotency_key_reused", err)
	}
}
