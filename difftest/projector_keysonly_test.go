package difftest

// CLO-15: the projector's own copy of engine state used to hold the idempotency window's stored
// event bytes for the life of the process, on top of the primary's copy, because a full
// engine.RestoreState kept everything a snapshot carries. The projector never reads those bytes:
// a replay hit's row upserts land at the original occurrence's own seq (already durably
// projected, since a duplicate can only be journaled after the original was acked) and become
// no-ops, so arbitration only ever needs a record's key hash and RequestHash. See
// engine.RestoreStateKeysOnly and docs/DECISIONS.md, "The projector keeps the window's keys, not
// its bytes."
//
// This test exercises exactly the path that change touches: a snapshot carries an idempotency
// record, a fresh projector restores keys-only from it (dropping the record's events), and the
// journal's tail then hands it a genuine duplicate of that very key. Arbitration must still
// answer from the record, and the projection must still reconcile to one trade, not a panic and
// not two.

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	stderrors "errors"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

// tradeCountOf reads the projected trade count straight off the query side: the reconciliation
// this test cares about is between the engine's one fill and the database's row count, not
// anything the HTTP surface would filter or shape.
func tradeCountOf(t *testing.T, ctx context.Context, dsn string, tenant engine.TenantID) int {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM trades WHERE tenant_id = $1`, tenant).
		Scan(&n); err != nil {
		t.Fatalf("counting trades: %v", err)
	}
	return n
}

func TestProjectorReconcilesAReplayAfterARestoreDroppedTheSpans(t *testing.T) {
	const tenant = engine.TenantID("ten_replay_keys")
	dsn := storetest.ScratchDB(t)
	st, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	defer cell.Close()

	ctx := context.Background()
	submit := func(id string, body engine.CommandBody) {
		t.Helper()
		if _, err := cell.Submit(ctx, engine.Command{
			Tenant: tenant, ID: engine.CommandID(id), Body: body,
		}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	submit("req_market", engine.CreateMarket{
		Market: "mkt_1", Symbol: "WILL-IT-RAIN-BA", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
	})
	submit("req_alice", engine.CreateAccount{Account: "acc_alice", Reference: "alice"})
	submit("req_bob", engine.CreateAccount{Account: "acc_bob", Reference: "bob"})
	submit("req_credit_alice", engine.Credit{Account: "acc_alice", Currency: "USDC", Amount: 100000})
	submit("req_credit_bob", engine.Credit{Account: "acc_bob", Currency: "USDC", Amount: 100000})
	submit("req_sell", engine.PlaceOrder{
		Order: "ord_sell", Account: "acc_bob", Market: "mkt_1", Side: engine.SideSell,
		OrderTp: engine.OrderTypeLimit, Price: 61, Qty: 250, TIF: engine.TIFGTC,
	})

	hash := sha256.Sum256([]byte("POST /orders the buy"))
	buyCmd := engine.Command{
		Tenant: tenant, ID: "req_buy", IdemKey: "replay-key", RequestHash: hash,
		Body: engine.PlaceOrder{
			Order: "ord_buy", Account: "acc_alice", Market: "mkt_1", Side: engine.SideBuy,
			OrderTp: engine.OrderTypeLimit, Price: 61, Qty: 250, TIF: engine.TIFGTC,
		},
	}
	if events, err := cell.Submit(ctx, buyCmd); err != nil || len(events) == 0 {
		t.Fatalf("buy: events=%d err=%v, want a successful fill", len(events), err)
	}

	proj := store.NewProjector(st, dir, "cell_replay_keys")
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := proj.CatchUp(cctx); err != nil {
		t.Fatalf("first catch up: %v", err)
	}

	// A snapshot now, at the watermark: the record the buy left in the idempotency window
	// rides in it, events included. A fresh projector's restore stands on this snapshot, and
	// per CLO-15 stands on it keys-only, so its own copy never holds those events.
	if _, err := cell.LocalCell().Snapshot(); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	// The journaled duplicate: same key, same hash, arrives after the snapshot. The live
	// engine (which never dropped anything) answers it with ErrIdemReplay, exactly as it
	// would for any retried request.
	dupCmd := buyCmd
	dupCmd.ID = "req_buy_dup"
	if _, err := cell.Submit(ctx, dupCmd); !stderrors.Is(err, engine.ErrIdemReplay) {
		t.Fatalf("duplicate: err=%v, want ErrIdemReplay", err)
	}

	// A fresh projector must restore from the snapshot above (keys-only, per CLO-15) and then
	// walk the tail into the duplicate without panicking: arbitration on the restored record
	// still answers RequestHash equal, ErrIdemReplay, with no stored events to hand back, and
	// the projector already knows that is fine because the row upserts they would have driven
	// already happened under the original's own seq.
	proj2 := store.NewProjector(st, dir, "cell_replay_keys")
	if err := proj2.CatchUp(cctx); err != nil {
		t.Fatalf("catch up after the keys-only restore: %v", err)
	}

	trades := tradeCountOf(t, ctx, dsn, tenant)
	if trades != 1 {
		t.Fatalf("trades after the duplicate = %d, want exactly 1 (the duplicate must reconcile "+
			"to a no-op, not a second trade)", trades)
	}
}
