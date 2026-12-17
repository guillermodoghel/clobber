package gateway

import (
	"net/http"
	"testing"
)

// The positions surface, end to end: a long and a short, the entry average, the mark.
func TestPositionsEndpoint(t *testing.T) {
	s, key, acc := bulkFixture(t)

	// acc_a builds a long 15 in two lots: 10 at 0.40, then 5 at 0.46, each pair crossing at
	// the maker's own price. Basis 6.30, avg 0.42, and the mark ends at 0.46.
	pairs := [][2]string{
		{`{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" }`,
			`{ "market": "BULK-MKT", "side": "sell", "type": "limit", "price": "0.40", "qty": "10" }`},
		{`{ "market": "BULK-MKT", "side": "buy", "type": "limit", "price": "0.46", "qty": "5" }`,
			`{ "market": "BULK-MKT", "side": "sell", "type": "limit", "price": "0.46", "qty": "5" }`},
	}
	for _, pr := range pairs {
		if w := call(s, "POST", "/v1/orders", key, acc["acc_a"], pr[0]); w.Code != http.StatusCreated {
			t.Fatalf("bid: %d %s", w.Code, w.Body.String())
		}
		if w := call(s, "POST", "/v1/orders", key, acc["acc_b"], pr[1]); w.Code != http.StatusCreated {
			t.Fatalf("ask: %d %s", w.Code, w.Body.String())
		}
	}

	var resp struct {
		Account   string `json:"account"`
		Positions []struct {
			Market        string `json:"market"`
			Qty           string `json:"qty"`
			AvgPrice      string `json:"avg_price"`
			UnrealizedPnl string `json:"unrealized_pnl"`
			Currency      string `json:"currency"`
		} `json:"positions"`
	}
	w := call(s, "GET", "/v1/accounts/"+acc["acc_a"]+"/positions", key, "", "")
	decodeInto(t, w, &resp)
	if w.Code != http.StatusOK || len(resp.Positions) != 1 {
		t.Fatalf("positions: %d %s", w.Code, w.Body.String())
	}
	p := resp.Positions[0]
	// Basis 6.30 over 15 contracts: avg 0.4200. Mark is the last trade, 0.46: pnl
	// 15 x 0.46 - 6.30 = 0.60.
	if p.Market != "BULK-MKT" || p.Qty != "15" || p.AvgPrice != "0.4200" ||
		p.UnrealizedPnl != "0.60" || p.Currency != "USDC" {
		t.Fatalf("long row: %+v", p)
	}

	// The short side mirrors: avg 0.4200, pnl 6.30 - 6.90 = -0.60.
	w = call(s, "GET", "/v1/accounts/"+acc["acc_b"]+"/positions", key, "", "")
	decodeInto(t, w, &resp)
	if len(resp.Positions) != 1 {
		t.Fatalf("short positions: %s", w.Body.String())
	}
	p = resp.Positions[0]
	if p.Qty != "-15" || p.AvgPrice != "0.4200" || p.UnrealizedPnl != "-0.60" {
		t.Fatalf("short row: %+v", p)
	}

	// A flat account answers an empty array, and a missing one answers not_found.
	if w := call(s, "POST", "/v1/accounts", key, "", `{ "reference": "flat" }`); w.Code != http.StatusCreated {
		t.Fatal("flat account")
	}
	var made struct {
		ID string `json:"id"`
	}
	w2 := call(s, "POST", "/v1/accounts", key, "", `{ "reference": "flat2" }`)
	decodeInto(t, w2, &made)
	w = call(s, "GET", "/v1/accounts/"+made.ID+"/positions", key, "", "")
	decodeInto(t, w, &resp)
	if w.Code != http.StatusOK || len(resp.Positions) != 0 {
		t.Fatalf("flat: %d %s", w.Code, w.Body.String())
	}
	if w := call(s, "GET", "/v1/accounts/acc_nope/positions", key, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("missing account: %d", w.Code)
	}
}

// The account listing: sorted, paginated, and the reference filter resolves the customer's own
// user id to exactly one account.
func TestListAccounts(t *testing.T) {
	s, key, acc := bulkFixture(t)

	var out struct {
		Data []struct {
			ID        string `json:"id"`
			Reference string `json:"reference"`
			CreatedAt string `json:"created_at"`
		} `json:"data"`
		NextCursor string `json:"next_cursor"`
	}
	w := call(s, "GET", "/v1/accounts", key, "", "")
	decodeInto(t, w, &out)
	if w.Code != http.StatusOK || len(out.Data) != 2 {
		t.Fatalf("listing: %d %s", w.Code, w.Body.String())
	}
	for i := 1; i < len(out.Data); i++ {
		if out.Data[i-1].ID >= out.Data[i].ID {
			t.Fatalf("unsorted: %+v", out.Data)
		}
	}

	w = call(s, "GET", "/v1/accounts?reference=acc_b", key, "", "")
	decodeInto(t, w, &out)
	if len(out.Data) != 1 || out.Data[0].ID != acc["acc_b"] || out.Data[0].Reference != "acc_b" {
		t.Fatalf("reference filter: %s", w.Body.String())
	}

	w = call(s, "GET", "/v1/accounts?reference=nobody", key, "", "")
	decodeInto(t, w, &out)
	if w.Code != http.StatusOK || len(out.Data) != 0 {
		t.Fatalf("missing reference should list empty: %d %s", w.Code, w.Body.String())
	}

	// One page of one, then the cursor walks to the next.
	w = call(s, "GET", "/v1/accounts?limit=1", key, "", "")
	decodeInto(t, w, &out)
	if len(out.Data) != 1 || out.NextCursor == "" {
		t.Fatalf("page 1: %s", w.Body.String())
	}
	firstID := out.Data[0].ID
	w = call(s, "GET", "/v1/accounts?limit=1&cursor="+out.NextCursor, key, "", "")
	decodeInto(t, w, &out)
	if len(out.Data) != 1 || out.Data[0].ID == firstID {
		t.Fatalf("page 2: %s", w.Body.String())
	}
}
