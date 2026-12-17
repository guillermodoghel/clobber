package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal"
)

// meterDir builds a directory with a market, two funded accounts and n crossed orders, and
// reports the month the trades landed in.
func meterDir(t *testing.T, n int) (string, string) {
	t.Helper()
	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	submit := func(body engine.CommandBody) {
		t.Helper()
		if _, err := cell.Submit(context.Background(), engine.Command{Tenant: "t_bill", Body: body}); err != nil {
			t.Fatalf("submit %T: %v", body, err)
		}
	}
	submit(engine.CreateMarket{
		Market: "mkt_b", Symbol: "BILL", MarketKd: engine.MarketKindBinary,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC",
		TickSize: 1, LotSize: 1, QtyScale: 0, MinPrice: 0, MaxPrice: 100,
	})
	for _, acc := range []engine.AccountID{"acc_m", "acc_t"} {
		submit(engine.CreateAccount{Account: acc, Reference: string(acc)})
		submit(engine.Credit{Account: acc, Currency: "USDC", Amount: 10_000_000})
	}
	for i := 0; i < n; i++ {
		price := int64(50 + i%10)
		submit(engine.PlaceOrder{
			Order: engine.OrderID(fmt.Sprintf("ord_m%d", i)), Account: "acc_m", Market: "mkt_b",
			Side: engine.SideSell, OrderTp: engine.OrderTypeLimit,
			Price: engine.Price(price), Qty: 1, TIF: engine.TIFGTC,
		})
		submit(engine.PlaceOrder{
			Order: engine.OrderID(fmt.Sprintf("ord_t%d", i)), Account: "acc_t", Market: "mkt_b",
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit,
			Price: engine.Price(price), Qty: 1, TIF: engine.TIFGTC,
		})
	}
	if err := cell.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, time.Now().UTC().Format("2006-01")
}

// The face of an invoice: what was counted, over what window, and the digest the customer runs
// their own copy against.
func TestMeterPrintsTheMonthsCount(t *testing.T) {
	dir, month := meterDir(t, 7)

	var out, errOut bytes.Buffer
	err := run(config{journalDir: dir, meter: true, meterMonth: month, cellID: "c",
		stdout: &out, stderr: &errOut})
	if err != nil {
		t.Fatalf("meter: %v (%s)", err, errOut.String())
	}
	body := out.String()
	if !strings.Contains(body, "t_bill") {
		t.Fatalf("the tenant is missing from the report:\n%s", body)
	}
	if !strings.Contains(body, "total") || !strings.Contains(body, "7") {
		t.Fatalf("the total of seven matches is not in the report:\n%s", body)
	}
	if !strings.Contains(body, "covered     yes") {
		t.Fatalf("a whole log reported itself uncovered:\n%s", body)
	}
	if !strings.Contains(body, "digest  sha256:") {
		t.Fatalf("the report carries no digest, which is the only thing the customer compares:\n%s", body)
	}
}

// The JSON shape is what M7's billing job and the control plane would read, so it carries the
// same numbers plus the digest as a field.
func TestMeterJSONCarriesTheCountAndTheDigest(t *testing.T) {
	dir, month := meterDir(t, 4)

	var out, errOut bytes.Buffer
	if err := run(config{journalDir: dir, meter: true, meterMonth: month, meterFormat: "json",
		cellID: "c", stdout: &out, stderr: &errOut}); err != nil {
		t.Fatalf("meter: %v (%s)", err, errOut.String())
	}
	var got struct {
		Total   int64  `json:"Total"`
		Covered bool   `json:"Covered"`
		Digest  string `json:"digest"`
		Tenants []struct {
			Tenant string `json:"Tenant"`
			Trades int64  `json:"Trades"`
		} `json:"Tenants"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("the JSON does not parse: %v\n%s", err, out.String())
	}
	if got.Total != 4 || !got.Covered {
		t.Fatalf("total=%d covered=%v, want 4 and true", got.Total, got.Covered)
	}
	if len(got.Tenants) != 1 || got.Tenants[0].Tenant != "t_bill" || got.Tenants[0].Trades != 4 {
		t.Fatalf("per tenant: %+v", got.Tenants)
	}
	if !strings.HasPrefix(got.Digest, "sha256:") {
		t.Fatalf("digest = %q", got.Digest)
	}
}

// A month with no trading is a real answer and prints as zero. The failure this rules out is a
// meter that treats "nothing to count" as an error and makes an operator wonder.
func TestMeterCountsAMonthWithNoTrades(t *testing.T) {
	dir, _ := meterDir(t, 3)

	var out, errOut bytes.Buffer
	if err := run(config{journalDir: dir, meter: true, meterMonth: "2019-01", cellID: "c",
		stdout: &out, stderr: &errOut}); err != nil {
		t.Fatalf("meter: %v (%s)", err, errOut.String())
	}
	if !strings.Contains(out.String(), "total") {
		t.Fatalf("an empty month printed no total:\n%s", out.String())
	}
	if strings.Contains(out.String(), "t_bill") {
		t.Fatalf("a month with no trades listed a tenant anyway:\n%s", out.String())
	}
}

// The flags say the same thing two ways, and the refusal is immediate rather than a silent
// preference for one of them.
func TestMeterRefusesTwoWaysOfSayingTheWindow(t *testing.T) {
	dir, month := meterDir(t, 1)
	var out, errOut bytes.Buffer
	err := run(config{journalDir: dir, meter: true, meterMonth: month,
		meterFrom: "2026-09-01T00:00:00Z", cellID: "c", stdout: &out, stderr: &errOut})
	if err == nil {
		t.Fatal("-meter-month together with -meter-from was accepted")
	}

	out.Reset()
	errOut.Reset()
	if err := run(config{journalDir: dir, meter: true, cellID: "c",
		stdout: &out, stderr: &errOut}); err == nil {
		t.Fatal("-meter with no window at all was accepted")
	}
}

// A directory that cannot cover the window exits non-zero and says why. Printing a smaller number
// with a confident face is the one failure an invoice cannot absorb, so the exit status carries
// the coverage and a script can act on it.
func TestMeterExitsNonZeroOnAnUncoveredWindow(t *testing.T) {
	defer journal.SetMaxSegmentForTests(8 << 10)()
	dir, month := meterDir(t, 200)

	// Local retention took the oldest segment and the snapshots went with it, which is the
	// ordinary state of a box that has been up a while.
	trimmed := t.TempDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			t.Fatal(rerr)
		}
		if werr := os.WriteFile(filepath.Join(trimmed, e.Name()), data, 0o644); werr != nil {
			t.Fatal(werr)
		}
	}
	segs, err := filepath.Glob(filepath.Join(trimmed, "*.jrnl"))
	if err != nil || len(segs) < 2 {
		t.Fatalf("the log did not rotate: %d segments (%v)", len(segs), err)
	}
	if err := os.Remove(segs[0]); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	err = run(config{journalDir: trimmed, meter: true, meterMonth: month, cellID: "c",
		stdout: &out, stderr: &errOut})
	if err == nil {
		t.Fatalf("a directory missing the window's start counted it anyway:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "covered     NO") {
		t.Fatalf("the report does not say it is uncovered:\n%s", out.String())
	}
}
