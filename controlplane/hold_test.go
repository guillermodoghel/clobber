package controlplane

// CLO-144: the cell-wide hold. POST /cp/v1/cells/{id}/hold parks every tenant of a cell at
// the routers in one publish, DELETE releases exactly those in one more, the migration
// scheduler's tick releases a hold nobody released, and both routes are dashboard-only. These
// drive the two routes over the real chi surface against a MemStore with two cells and three
// tenants, and read the table back the way a router would.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
)

// holdClock is a clock the tests move by hand, the one the server's expiry reads.
type holdClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *holdClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *holdClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type holdFixture struct {
	s     *Server
	m     *MemStore
	clock *holdClock
}

// newHoldFixture is two cells and three tenants, env_1 and env_2 on cell-a and env_3 on
// cell-b, with the tenants published into the table (version 1).
func newHoldFixture(t *testing.T) *holdFixture {
	t.Helper()
	ctx := context.Background()
	m := NewMemStore()
	clock := &holdClock{now: time.Date(2026, 9, 4, 2, 0, 0, 0, time.UTC)}
	s, err := NewServer(m, "dash-token", "router-token", testSigningKey(t), withMigrationClock(clock.Now))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	for _, c := range []routing.CellID{"cell-a", "cell-b"} {
		if err := m.PutCell(ctx, CellRecord{Cell: routing.Cell{ID: c, Region: "us-east-1", Kind: routing.CellShared}}); err != nil {
			t.Fatalf("PutCell %s: %v", c, err)
		}
	}
	for tenant, cell := range map[engine.TenantID]routing.CellID{"env_1": "cell-a", "env_2": "cell-a", "env_3": "cell-b"} {
		if err := m.PutTenant(ctx, Tenant{ID: tenant, Cell: cell, Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
			t.Fatalf("PutTenant %s: %v", tenant, err)
		}
	}
	if _, err := s.publishTenants(ctx); err != nil {
		t.Fatalf("publishTenants: %v", err)
	}
	return &holdFixture{s: s, m: m, clock: clock}
}

// call drives one of the two routes through the server's own mux and decodes the answer.
func (f *holdFixture) call(t *testing.T, method, path, body, token string) (int, holdDTO, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	var dto holdDTO
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
			t.Fatalf("decoding %s %s: %v: %s", method, path, err, w.Body.Bytes())
		}
	}
	return w.Code, dto, w.Body.Bytes()
}

func (f *holdFixture) table(t *testing.T) routing.Table {
	t.Helper()
	tbl, err := f.s.currentTable(context.Background())
	if err != nil {
		t.Fatalf("current table: %v", err)
	}
	return tbl
}

func errorCodeOf(t *testing.T, body []byte) (string, string) {
	t.Helper()
	var e struct {
		Error struct {
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("decoding error body %s: %v", body, err)
	}
	return e.Error.Code, e.Error.Param
}

func TestCellHoldParksEveryTenantOfTheCellInOnePublish(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	before := f.table(t).Version

	// env_2 is mid-migration off cell-a: its entry is the migration's own, and the hold
	// leaves it alone, bound included.
	if err := f.s.announceMigration(ctx, "env_2", "cell-a", 5000); err != nil {
		t.Fatalf("announceMigration: %v", err)
	}

	code, dto, body := f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", `{"hold_deadline_ms": 4000}`, "dash-token")
	if code != http.StatusOK {
		t.Fatalf("POST hold: %d %s", code, body)
	}
	if dto.Version != before+2 {
		t.Fatalf("version answered: got %d, want %d (the announce and the hold, one publish each)", dto.Version, before+2)
	}
	if len(dto.Tenants) != 1 || dto.Tenants[0] != "env_1" {
		t.Fatalf("tenants held: got %v, want [env_1] (env_2 is migrating, env_3 is on cell-b)", dto.Tenants)
	}
	if dto.HoldDeadlineMs != 4000 || dto.Cell != "cell-a" {
		t.Fatalf("answer: %+v", dto)
	}
	if want := f.clock.Now().Add(8 * time.Second).Format(time.RFC3339); dto.ExpiresAt != want {
		t.Fatalf("expires_at: got %s, want %s (twice the deadline)", dto.ExpiresAt, want)
	}

	tbl := f.table(t)
	if tbl.Version != before+2 {
		t.Fatalf("table version: got %d, want %d", tbl.Version, before+2)
	}
	held, ok := tbl.Migrating["env_1"]
	if !ok || held.From != "cell-a" || held.To != "" || held.HoldDeadlineMs != 4000 || held.StartedAt == "" {
		t.Fatalf("env_1's entry: %+v (present %v), want {From: cell-a, To: \"\", HoldDeadlineMs: 4000, StartedAt set}", held, ok)
	}
	if got := tbl.Migrating["env_2"]; got.HoldDeadlineMs != 5000 || got.From != "cell-a" {
		t.Fatalf("env_2's migration entry was touched: %+v", got)
	}
	if _, has := tbl.Migrating["env_3"]; has {
		t.Fatalf("env_3 lives on cell-b and got held: %+v", tbl.Migrating["env_3"])
	}
	if len(tbl.Tenants) != 3 || tbl.Tenants["env_1"] != "cell-a" || tbl.Tenants["env_3"] != "cell-b" {
		t.Fatalf("Tenants changed under the hold: %v", tbl.Tenants)
	}

	// A second POST is harmless: nothing to add, no publish, and the expiry moves with it
	// (here to the default deadline, doubled).
	f.clock.Advance(time.Second)
	code, dto, body = f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", `{}`, "dash-token")
	if code != http.StatusOK {
		t.Fatalf("second POST hold: %d %s", code, body)
	}
	if dto.Version != before+2 || len(dto.Tenants) != 0 {
		t.Fatalf("second POST: version %d tenants %v, want %d and none", dto.Version, dto.Tenants, before+2)
	}
	if dto.HoldDeadlineMs != defaultHoldDeadlineMS {
		t.Fatalf("second POST without a deadline: got %d, want the default %d", dto.HoldDeadlineMs, defaultHoldDeadlineMS)
	}
	if want := f.clock.Now().Add(30 * time.Second).Format(time.RFC3339); dto.ExpiresAt != want {
		t.Fatalf("second POST expires_at: got %s, want %s", dto.ExpiresAt, want)
	}
	if got := f.table(t).Version; got != before+2 {
		t.Fatalf("a second POST published a table: version %d", got)
	}
}

func TestCellHoldReleaseRemovesOnlyWhatTheHoldAdded(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	if err := f.s.announceMigration(ctx, "env_2", "cell-a", 5000); err != nil {
		t.Fatalf("announceMigration: %v", err)
	}
	code, held, body := f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", "", "dash-token")
	if code != http.StatusOK {
		t.Fatalf("POST hold: %d %s", code, body)
	}

	code, dto, body := f.call(t, http.MethodDelete, "/cp/v1/cells/cell-a/hold", "", "dash-token")
	if code != http.StatusOK {
		t.Fatalf("DELETE hold: %d %s", code, body)
	}
	if dto.Version != held.Version+1 {
		t.Fatalf("release version: got %d, want %d", dto.Version, held.Version+1)
	}
	if len(dto.Tenants) != 1 || dto.Tenants[0] != "env_1" {
		t.Fatalf("tenants released: got %v, want [env_1]", dto.Tenants)
	}
	tbl := f.table(t)
	if _, still := tbl.Migrating["env_1"]; still {
		t.Fatalf("env_1 is still held after the release: %+v", tbl.Migrating)
	}
	if got, ok := tbl.Migrating["env_2"]; !ok || got.To != "" || got.From != "cell-a" {
		t.Fatalf("the migration's own announce did not survive the release: %+v (present %v)", got, ok)
	}
	if len(tbl.Tenants) != 3 {
		t.Fatalf("Tenants changed under the release: %v", tbl.Tenants)
	}

	// Idempotent: a second DELETE removes nothing and publishes nothing.
	code, dto, body = f.call(t, http.MethodDelete, "/cp/v1/cells/cell-a/hold", "", "dash-token")
	if code != http.StatusOK || dto.Version != held.Version+1 || len(dto.Tenants) != 0 {
		t.Fatalf("second DELETE: %d %+v %s", code, dto, body)
	}
	if got := f.table(t).Version; got != held.Version+1 {
		t.Fatalf("a second DELETE published a table: version %d", got)
	}

	// And the record is gone with it: the next hold parks env_1 again.
	code, dto, body = f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", "", "dash-token")
	if code != http.StatusOK || len(dto.Tenants) != 1 || dto.Tenants[0] != "env_1" {
		t.Fatalf("hold after a release: %d %+v %s", code, dto, body)
	}
}

func TestCellHoldReleaseWithoutARecordClearsByShape(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	if err := f.s.announceMigration(ctx, "env_2", "cell-a", 5000); err != nil {
		t.Fatalf("announceMigration: %v", err)
	}
	if code, _, body := f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", "", "dash-token"); code != http.StatusOK {
		t.Fatalf("POST hold: %d %s", code, body)
	}

	// The control plane restarted between the two calls: no record of which entries the
	// hold added, so the release is every {From: cell-a, To: ""} entry, the migration's
	// announce included. Documented in hold.go; this is the fallback, not the rule.
	f.s.holdMu.Lock()
	delete(f.s.holds, "cell-a")
	f.s.holdMu.Unlock()

	code, dto, body := f.call(t, http.MethodDelete, "/cp/v1/cells/cell-a/hold", "", "dash-token")
	if code != http.StatusOK {
		t.Fatalf("DELETE hold: %d %s", code, body)
	}
	if len(dto.Tenants) != 2 || dto.Tenants[0] != "env_1" || dto.Tenants[1] != "env_2" {
		t.Fatalf("released by shape: got %v, want [env_1 env_2]", dto.Tenants)
	}
	if got := f.table(t).Migrating; len(got) != 0 {
		t.Fatalf("Migrating after the release by shape: %v", got)
	}
}

func TestCellHoldExpiresOnTheSchedulerTick(t *testing.T) {
	f := newHoldFixture(t)
	ctx := context.Background()
	code, held, body := f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", `{"hold_deadline_ms": 1000}`, "dash-token")
	if code != http.StatusOK {
		t.Fatalf("POST hold: %d %s", code, body)
	}
	if len(held.Tenants) != 2 {
		t.Fatalf("held: %v, want both of cell-a's tenants", held.Tenants)
	}

	// Inside twice the deadline the tick leaves the hold alone.
	f.clock.Advance(1999 * time.Millisecond)
	f.s.RunScheduledMigrationsOnce(ctx)
	if tbl := f.table(t); tbl.Version != held.Version || len(tbl.Migrating) != 2 {
		t.Fatalf("the tick released early: version %d, migrating %v", tbl.Version, tbl.Migrating)
	}

	// Past it, the tick makes the DELETE's publish.
	f.clock.Advance(2 * time.Millisecond)
	f.s.RunScheduledMigrationsOnce(ctx)
	tbl := f.table(t)
	if tbl.Version != held.Version+1 || len(tbl.Migrating) != 0 {
		t.Fatalf("the tick did not release: version %d, migrating %v", tbl.Version, tbl.Migrating)
	}
	// And only once.
	f.clock.Advance(time.Minute)
	f.s.RunScheduledMigrationsOnce(ctx)
	if got := f.table(t).Version; got != held.Version+1 {
		t.Fatalf("a second tick published again: version %d", got)
	}
}

func TestCellHoldRoutesAreDashboardOnlyAndValidated(t *testing.T) {
	f := newHoldFixture(t)
	for _, token := range []string{"", "router-token", "not-a-token"} {
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			code, _, body := f.call(t, method, "/cp/v1/cells/cell-a/hold", "", token)
			if code != http.StatusUnauthorized {
				t.Fatalf("%s with token %q: %d %s, want 401", method, token, code, body)
			}
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		code, _, body := f.call(t, method, "/cp/v1/cells/cell-zzz/hold", "", "dash-token")
		if c, _ := errorCodeOf(t, body); code != http.StatusNotFound || c != "not_found" {
			t.Fatalf("%s on an unknown cell: %d %s", method, code, body)
		}
	}
	for _, bad := range []string{`{"hold_deadline_ms": -1}`, `{"hold_deadline_ms": 600001}`} {
		code, _, body := f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", bad, "dash-token")
		if c, p := errorCodeOf(t, body); code != http.StatusBadRequest || c != "invalid_request" || p != "hold_deadline_ms" {
			t.Fatalf("POST %s: %d %s", bad, code, body)
		}
	}
	if code, _, body := f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", `{`, "dash-token"); code != http.StatusBadRequest {
		t.Fatalf("POST malformed body: %d %s", code, body)
	}
	if got := f.table(t).Migrating; len(got) != 0 {
		t.Fatalf("a refused request published a hold: %v", got)
	}

	// No body at all is the default deadline.
	code, dto, body := f.call(t, http.MethodPost, "/cp/v1/cells/cell-a/hold", "", "dash-token")
	if code != http.StatusOK || dto.HoldDeadlineMs != defaultHoldDeadlineMS {
		t.Fatalf("POST with no body: %d %+v %s", code, dto, body)
	}
	if got := f.table(t).Migrating["env_1"].HoldDeadlineMs; got != defaultHoldDeadlineMS {
		t.Fatalf("the table's bound: got %d, want %d", got, defaultHoldDeadlineMS)
	}
}
