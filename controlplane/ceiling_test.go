package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// The tenant ceiling (CLO-258): what placement does when a shared cell already holds as many
// tenants as its record allows. Self-serve signup is what makes this matter, because the thing
// creating tenants is now a stranger with a GitHub account rather than an operator.

func TestTenantCeilingReadsTheThreeCases(t *testing.T) {
	if limit, unlimited := TenantCeiling(0); unlimited || limit != DefaultMaxTenants {
		t.Fatalf("a row that never said: got (%d, %v), want (%d, false)", limit, unlimited, DefaultMaxTenants)
	}
	if limit, unlimited := TenantCeiling(7); unlimited || limit != 7 {
		t.Fatalf("a row that said 7: got (%d, %v), want (7, false)", limit, unlimited)
	}
	for _, stored := range []int{-1, -100} {
		if _, unlimited := TenantCeiling(stored); !unlimited {
			t.Fatalf("a row that said %d should be uncapped", stored)
		}
	}
}

func TestPlacementRefusesACellAtItsCeiling(t *testing.T) {
	f := newPlacementFixture(t)
	cell := f.addCell(t, "cell0", routing.CellShared, "us-east-1", 900)
	// One tenant allowed, which makes the second request the interesting one.
	if err := f.m.PutCell(context.Background(), CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      cell.srv.URL,
		AdminTokenRef: "cell0_TOKEN",
		MaxTenants:    1,
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	f.scrape()

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID: "env_first", Kind: "sandbox", Region: "us-east-1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("the first environment: got %d, want 201: %s", w.Code, w.Body.String())
	}

	w = doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID: "env_second", Kind: "sandbox", Region: "us-east-1",
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("the second environment: got %d, want 409: %s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the refusal: %v", err)
	}
	if body.Error.Code != "no_capacity" {
		t.Fatalf("code: got %q, want no_capacity", body.Error.Code)
	}
	// The message has to separate a policy from a machine in trouble: an operator reading this
	// raises a number, they do not go looking at a box.
	if want := "tenant ceiling"; !strings.Contains(body.Error.Message, want) {
		t.Fatalf("message %q does not say %q", body.Error.Message, want)
	}
	// And the cell was never asked to create it: the refusal is the control plane's, taken
	// before anything on the box moved.
	if len(cell.created) != 1 {
		t.Fatalf("the cell should hold exactly the first tenant: %+v", cell.created)
	}
}

func TestPlacementAppliesTheDefaultCeilingToACellThatNamesNone(t *testing.T) {
	f := newPlacementFixture(t)
	cell := f.addCell(t, "cell0", routing.CellShared, "us-east-1", 900)
	f.scrape()
	seedTenants(t, f, "cell0", DefaultMaxTenants)

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID: "env_one_too_many", Kind: "sandbox", Region: "us-east-1",
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("past the default ceiling: got %d, want 409: %s", w.Code, w.Body.String())
	}
	if len(cell.created) != 0 {
		t.Fatalf("nothing should have been created on the cell: %+v", cell.created)
	}
}

func TestPlacementHonoursACellDeliberatelyUncapped(t *testing.T) {
	f := newPlacementFixture(t)
	cell := f.addCell(t, "cell0", routing.CellShared, "us-east-1", 900)
	if err := f.m.PutCell(context.Background(), CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      cell.srv.URL,
		AdminTokenRef: "cell0_TOKEN",
		MaxTenants:    -1,
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}
	f.scrape()
	seedTenants(t, f, "cell0", DefaultMaxTenants)

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/environments", createEnvironmentRequest{
		EnvID: "env_past_the_default", Kind: "sandbox", Region: "us-east-1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("an uncapped cell: got %d, want 201: %s", w.Code, w.Body.String())
	}
}

func TestFleetViewCarriesTheResolvedCeiling(t *testing.T) {
	f := newPlacementFixture(t)
	f.addCell(t, "cell0", routing.CellShared, "us-east-1", 900)
	f.scrape()
	seedTenants(t, f, "cell0", 3)

	w := doJSON(t, f.s, http.MethodGet, "/cp/v1/fleet", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET fleet: got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Cells []struct {
			ID            string `json:"id"`
			TenantCount   int    `json:"tenant_count"`
			TenantCeiling int    `json:"tenant_ceiling"`
		} `json:"cells"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the fleet: %v", err)
	}
	if len(body.Cells) != 1 {
		t.Fatalf("cells: %+v", body.Cells)
	}
	// The pair a reader renders as "3 of 100" without knowing what a stored 0 means.
	if body.Cells[0].TenantCount != 3 || body.Cells[0].TenantCeiling != DefaultMaxTenants {
		t.Fatalf("got %d of %d, want 3 of %d", body.Cells[0].TenantCount,
			body.Cells[0].TenantCeiling, DefaultMaxTenants)
	}
}

// seedTenants puts n tenants on cell directly in the store, which is what chooseCell counts.
// Going through placement would be the same count and n calls to a fake cell.
func seedTenants(t *testing.T, f *placementFixture, cell routing.CellID, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("env_seed_%03d", i)
		if err := f.m.PutTenant(context.Background(), Tenant{
			ID: engine.TenantID(id), Cell: cell, Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1",
		}); err != nil {
			t.Fatalf("PutTenant(%s): %v", id, err)
		}
	}
}
