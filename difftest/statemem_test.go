package difftest

// The projector's cost is a second engine.State in the process. This measures it, because the
// sandbox cell is a t4g.micro with 1 GiB and "about 25 MB per 100K resting orders" was a claim,
// not a reading. Guarded by an env var: it is a measurement, not an assertion, and its numbers
// go to docs/measurements/, not to CI pass/fail.
//
//	CLOBBER_MEASURE=1 go test -run TestMeasureSecondStateMemory ./difftest/ -v

import (
	"fmt"
	"os"
	"runtime"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

func TestMeasureSecondStateMemory(t *testing.T) {
	if os.Getenv("CLOBBER_MEASURE") == "" {
		t.Skip("set CLOBBER_MEASURE=1 to run the measurement")
	}
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}

	before := heap()
	st := engine.NewState()
	if _, err := st.Apply(engine.Command{Tenant: propTenant, IssuedAt: 1, Body: engine.ConfigureCurrency{Code: propCurrency, Scale: 2}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Apply(engine.Command{Tenant: propTenant, IssuedAt: 1, Body: engine.SetLimits{Limits: engine.Limits{
		MaxMarkets: 10, MaxAccounts: 10, MaxOpenOrders: 200_000, MaxOpenOrdersPerMarket: 50_000,
	}}}); err != nil {
		t.Fatal(err)
	}
	// Four markets, because the default per-market open-order limit is 25K and raising limits
	// is not what is being measured; a busy cell's resting orders spread over markets anyway.
	markets := []engine.MarketID{"mkt_mem_0", "mkt_mem_1", "mkt_mem_2", "mkt_mem_3"}
	for i, id := range markets {
		if _, err := st.Apply(engine.Command{Tenant: propTenant, IssuedAt: 1, Body: engine.CreateMarket{
			Market: id, Symbol: fmt.Sprintf("MEM-MARKET-%d", i), MarketKd: engine.MarketKindBinary,
			Status: engine.MarketStatusOpen, SettlementCurrency: propCurrency,
			TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: propContractValue,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range propAccounts {
		st.Apply(engine.Command{Tenant: propTenant, IssuedAt: 1, Body: engine.CreateAccount{Account: a, Reference: string(a)}})
		st.Apply(engine.Command{Tenant: propTenant, IssuedAt: 1, Body: engine.Credit{Account: a, Currency: propCurrency, Amount: 1 << 50}})
	}

	// 100K resting orders: non-crossing bids spread over the price grid, FIFO queues deep.
	const resting = 100_000
	for i := 0; i < resting; i++ {
		_, err := st.Apply(engine.Command{
			Tenant: propTenant, IssuedAt: int64(i + 2),
			Body: engine.PlaceOrder{
				Order:   engine.OrderID(fmt.Sprintf("ord_mem_%d", i)),
				Account: propAccounts[i%len(propAccounts)], Market: markets[i%len(markets)],
				Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit,
				Price: engine.Price(1 + i%40), Qty: 1, TIF: engine.TIFGTC,
			},
		})
		if err != nil {
			t.Fatalf("order %d: %v", i, err)
		}
	}

	after := heap()
	t.Logf("engine.State with %d resting orders: %.1f MiB (%.0f bytes/order)",
		resting, float64(after-before)/(1<<20), float64(after-before)/resting)
	runtime.KeepAlive(st)
}
