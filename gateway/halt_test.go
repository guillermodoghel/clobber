package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The sticky invariant halt (T20, KNOWN-ISSUES 4): a HALTED marker written next to the journal the
// moment this process's own ledger proof fails, checked once by NewCell at startup, so that a
// process brought back by systemd's Restart=always refuses trading instead of replaying into the
// same broken state and flapping.

// TestStickyInvariantHaltSurvivesRestart is the card's done criterion: inject an invariant
// failure, restart the cell in-process, and assert the second start refuses orders while admin
// commands and healthz keep working.
func TestStickyInvariantHaltSurvivesRestart(t *testing.T) {
	// The default handler calls os.Exit(70); stub it out so the test process survives, exactly
	// the seam TestLogAndHaltReportsTheFieldsThenStops already relies on.
	oldExit := invariantExit
	invariantExit = func() {}
	defer func() { invariantExit = oldExit }()

	c, tenant, market := invariantCell(t)
	dir := c.dir

	if halted, _, _ := c.Halted(); halted {
		t.Fatalf("a fresh cell reported halted before anything went wrong")
	}

	corruptEscrow(t, c, tenant, market, 7)

	if _, err := c.LocalCell().Snapshot(); err == nil {
		t.Fatalf("snapshot succeeded over a ledger short 7 in escrow")
	}

	halted, seq, reason := c.Halted()
	if !halted {
		t.Fatalf("the cell did not record its own invariant violation as a halt")
	}
	if seq == 0 {
		t.Errorf("the halt did not record the failing journal sequence")
	}
	if reason == "" {
		t.Errorf("the halt did not record a reason")
	}
	markerPath := filepath.Join(dir, haltMarkerName)
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("HALTED marker not written at %s: %v", markerPath, err)
	}

	// Trading is refused on the very cell that just halted, before any restart.
	_, err := c.Submit(context.Background(), engine.Command{
		Tenant: tenant,
		Body: engine.PlaceOrder{
			Order: "ord_before_restart", Account: "acc_a", Market: market,
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, Price: 40, Qty: 1,
			TIF: engine.TIFGTC,
		},
	})
	if errors.CodeOf(err) != errors.CodeCellHalted {
		t.Fatalf("order on the halted cell: code=%q err=%v, want %q", errors.CodeOf(err), err, errors.CodeCellHalted)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Restart in-process: a fresh NewCell over the same directory, standing in for the process
	// systemd's Restart=always brings back.
	c2, err := Open(dir)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	defer c2.Close()

	if halted2, seq2, _ := c2.Halted(); !halted2 {
		t.Fatalf("the restarted cell did not pick up the HALTED marker")
	} else if seq2 != seq {
		t.Errorf("restarted halt sequence: got %d, want %d", seq2, seq)
	}

	// The second start refuses orders: the card's done criterion.
	_, err = c2.Submit(context.Background(), engine.Command{
		Tenant: tenant,
		Body: engine.PlaceOrder{
			Order: "ord_after_restart", Account: "acc_a", Market: market,
			Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, Price: 40, Qty: 1,
			TIF: engine.TIFGTC,
		},
	})
	if errors.CodeOf(err) != errors.CodeCellHalted {
		t.Fatalf("order after restart: code=%q err=%v, want %q", errors.CodeOf(err), err, errors.CodeCellHalted)
	}
	// Cancels are trading commands too.
	_, err = c2.Submit(context.Background(), engine.Command{
		Tenant: tenant,
		Body:   engine.CancelOrder{Order: "ord_rest", Account: "acc_a"},
	})
	if errors.CodeOf(err) != errors.CodeCellHalted {
		t.Fatalf("cancel after restart: code=%q err=%v, want %q", errors.CodeOf(err), err, errors.CodeCellHalted)
	}

	// Admin commands still work on a halted cell.
	if _, err := c2.CreateTenant(context.Background(), "t_other_after_halt"); err != nil {
		t.Errorf("an admin command was refused on a halted cell: %v", err)
	}

	// healthz reports the halt, distinct from the plain unavailable case.
	h := NewHealth(c2)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	h.Handler()(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("healthz status on a halted cell: got %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if !strings.Contains(rec.Body.String(), `"halted":true`) {
		t.Errorf("healthz body does not report the halt: %s", rec.Body.String())
	}

	// Simulating the operator's fix: delete the marker, restart again, trading resumes.
	if err := c2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := os.Remove(markerPath); err != nil {
		t.Fatalf("removing the marker: %v", err)
	}
	c3, err := Open(dir)
	if err != nil {
		t.Fatalf("second restart: %v", err)
	}
	defer c3.Close()
	if halted3, _, _ := c3.Halted(); halted3 {
		t.Fatalf("the cell is still halted after the marker was removed")
	}
}

// TestReadHaltMarkerMissingIsNotHalted covers the ordinary case: no marker, no halt, so a fresh
// cell in a fresh directory never refuses anything on account of a file that was never written.
func TestReadHaltMarkerMissingIsNotHalted(t *testing.T) {
	present, m := readHaltMarker(t.TempDir())
	if present {
		t.Errorf("an empty directory was read as holding a halt marker: %+v", m)
	}
}
