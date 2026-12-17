package difftest

// The M4 gate's reconciliation, pulled forward to gate the projector (plan: piece 3): after a
// large random run, every order the engine still holds matches its projected row field for
// field, the projection's own totals are internally consistent (a trade is exactly two fills),
// and a reprojection from the same journal into a fresh database is byte-identical, which is the
// testing philosophy's "rebuilt from the event stream" made executable.
//
// Size: CLOBBER_RECONCILE_N sets the random commands per tenant (default 10000; the nightly gate
// runs 500000 for the 1M total).

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/store"
	"github.com/clobberhq/clobber/store/storetest"
)

func reconcileN() int {
	if v := os.Getenv("CLOBBER_RECONCILE_N"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 10_000
}

// submitScript drives one tenant's script through the cell: setup and settlement serial, the
// random middle through 32 concurrent submitters so the journal's group commit is exercised and
// the wall clock stays sane. The interleaving scrambles per run, which is the point: the
// reconciliation must hold for whatever order actually hit the journal, not for a golden one.
func submitScript(t *testing.T, cell *gateway.Gateway, tenant engine.TenantID, script []engine.CommandBody) {
	t.Helper()
	submit := func(i int, body engine.CommandBody) {
		_, err := cell.Submit(context.Background(), engine.Command{
			Tenant: tenant,
			ID:     engine.CommandID(fmt.Sprintf("req_%s_%d", tenant, i)),
			Body:   body,
		})
		// Refusals (insufficient balance, halted market, cancel of a filled order) are part
		// of the script's texture, never a test failure.
		_ = err
	}
	const setup = 7 // market + three accounts with credits
	tail := len(script) - 2
	for i := 0; i < setup; i++ {
		submit(i, script[i])
	}
	idx := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < 32; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				submit(i, script[i])
			}
		}()
	}
	for i := setup; i < tail; i++ {
		idx <- i
	}
	close(idx)
	wg.Wait()
	for i := tail; i < len(script); i++ {
		submit(i, script[i])
	}
}

func TestProjectionReconciliation(t *testing.T) {
	if testing.Short() {
		t.Skip("drives tens of thousands of commands; skipped in -short")
	}
	n := reconcileN()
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

	tenants := []engine.TenantID{"ten_rec_a", "ten_rec_b"}
	for i, tenant := range tenants {
		submitScript(t, cell, tenant, commandScript(20260807+int64(i), n))
	}

	proj := store.NewProjector(st, dir, "cell_rec")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := proj.CatchUp(ctx); err != nil {
		t.Fatalf("catch up: %v", err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)

	// 1. Every order the engine holds (resting plus the retained window) matches its projected
	// row field for field. The engine is the authority; the projection must agree exactly.
	type projOrder struct {
		account, cid, side, typ, status, tif string
		price, qty, filled, fees             int64
	}
	for _, tenant := range tenants {
		projected := map[string]projOrder{}
		rows, err := conn.Query(ctx, `SELECT order_id, account_id, client_order_id, side,
			order_type, status, tif, price, qty, filled_qty, fees_paid
			FROM orders WHERE tenant_id = $1`, tenant)
		if err != nil {
			t.Fatalf("reading projected orders: %v", err)
		}
		for rows.Next() {
			var id string
			var po projOrder
			if err := rows.Scan(&id, &po.account, &po.cid, &po.side, &po.typ, &po.status,
				&po.tif, &po.price, &po.qty, &po.filled, &po.fees); err != nil {
				t.Fatalf("scanning projected order: %v", err)
			}
			projected[id] = po
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("reading projected orders: %v", err)
		}

		var engineOrders int
		if err := cell.LocalCell().Read(func(est *engine.State) {
			for _, o := range est.Orders(tenant) {
				engineOrders++
				po, ok := projected[string(o.ID)]
				if !ok {
					t.Errorf("%s: order %s exists in the engine and not in the projection", tenant, o.ID)
					continue
				}
				want := projOrder{
					account: string(o.Account), cid: o.ClientOrderID,
					side: o.Side.String(), typ: o.Type.String(),
					status: o.Status.String(), tif: o.TIF.String(),
					price: int64(o.Price), qty: int64(o.Qty),
					filled: int64(o.Filled), fees: int64(o.FeesPaid),
				}
				if po != want {
					t.Errorf("%s: order %s diverged: engine %+v, projection %+v", tenant, o.ID, want, po)
				}
			}
		}); err != nil {
			t.Fatalf("read: %v", err)
		}
		if engineOrders == 0 {
			t.Fatalf("%s: the engine holds no orders; the run produced nothing to reconcile", tenant)
		}
		if len(projected) < engineOrders {
			t.Errorf("%s: projection has %d orders, engine holds %d", tenant, len(projected), engineOrders)
		}
	}

	// 2. Internal consistency: a trade is exactly two fills, in count and in quantity, per
	// tenant.
	for _, tenant := range tenants {
		var trades, fills, tradeQty, fillQty int64
		if err := conn.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM trades WHERE tenant_id = $1),
			(SELECT count(*) FROM fills WHERE tenant_id = $1),
			(SELECT COALESCE(sum(qty), 0) FROM trades WHERE tenant_id = $1),
			(SELECT COALESCE(sum(qty), 0) FROM fills WHERE tenant_id = $1)`, tenant).
			Scan(&trades, &fills, &tradeQty, &fillQty); err != nil {
			t.Fatalf("totals: %v", err)
		}
		if trades == 0 {
			t.Fatalf("%s: no trades projected; the run produced nothing to reconcile", tenant)
		}
		if fills != 2*trades || fillQty != 2*tradeQty {
			t.Errorf("%s: %d trades (qty %d) vs %d fills (qty %d); a trade is exactly two fills",
				tenant, trades, tradeQty, fills, fillQty)
		}
	}

	// 3. Reprojection from scratch into a fresh database is identical, table by table.
	dsn2 := storetest.ScratchDB(t)
	st2, err := store.Open(context.Background(), dsn2)
	if err != nil {
		t.Fatalf("open second store: %v", err)
	}
	defer st2.Close()
	proj2 := store.NewProjector(st2, dir, "cell_rec")
	if err := proj2.CatchUp(ctx); err != nil {
		t.Fatalf("reprojection catch up: %v", err)
	}
	conn2, err := pgx.Connect(ctx, dsn2)
	if err != nil {
		t.Fatalf("connect second: %v", err)
	}
	defer conn2.Close(ctx)

	digest := func(c *pgx.Conn, table, order string) string {
		var d *string
		if err := c.QueryRow(ctx, fmt.Sprintf(
			`SELECT md5(string_agg(t::text, '|' ORDER BY %s)) FROM %s t`, order, table)).
			Scan(&d); err != nil {
			t.Fatalf("digesting %s: %v", table, err)
		}
		if d == nil {
			return "empty"
		}
		return *d
	}
	for table, order := range map[string]string{
		"markets": "tenant_id, market_id",
		"trades":  "tenant_id, market_id, seq",
		"fills":   "tenant_id, market_id, seq",
		"orders":  "tenant_id, order_id",
	} {
		if a, b := digest(conn, table, order), digest(conn2, table, order); a != b {
			t.Errorf("reprojection diverged on %s: %s vs %s", table, a, b)
		}
	}
}
