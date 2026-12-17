package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/clobberhq/clobber/controlplane/routing"
)

func stubResolveToken(tokens map[string]string) func(string) (string, error) {
	return func(ref string) (string, error) {
		if v, ok := tokens[ref]; ok {
			return v, nil
		}
		return "", fmt.Errorf("no stub token for ref %q", ref)
	}
}

func newTestScraper(t *testing.T, store Store, tokens map[string]string) *Scraper {
	t.Helper()
	return NewScraper(store, stubResolveToken(tokens))
}

func TestScrapeOnceWithCapacity(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret0" {
			t.Errorf("scraper did not resolve the admin token: got %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"capacity": map[string]any{
				"ingress_queue_depth_total": 3,
				"fsync_batch_saturation":    0.42,
				"memory_headroom_bytes":     1073741824,
				"p99_ack_ms_quiet":          1.5,
				"journal_seq":               1000,
				"shipped_seq":               999,
			},
		})
	}))
	defer srv.Close()

	m := NewMemStore()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      srv.URL,
		AdminTokenRef: "CELL0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	sc := newTestScraper(t, m, map[string]string{"CELL0_TOKEN": "secret0"})
	sc.ScrapeOnce(ctx)

	result, ok := sc.Latest("cell0")
	if !ok {
		t.Fatalf("Latest: no result for cell0")
	}
	if !result.Reachable {
		t.Fatalf("result.Reachable = false, want true: %+v", result)
	}
	if result.Capacity == nil {
		t.Fatalf("result.Capacity is nil, want the parsed object")
	}
	if result.Capacity.JournalSeq != 1000 || result.Capacity.ShippedSeq != 999 {
		t.Fatalf("result.Capacity: %+v", result.Capacity)
	}
	if result.Capacity.IngressQueueDepthTotal != 3 {
		t.Fatalf("result.Capacity.IngressQueueDepthTotal: got %d, want 3", result.Capacity.IngressQueueDepthTotal)
	}

	rows, err := m.CellMinutes(ctx, "cell0")
	if err != nil || len(rows) != 1 {
		t.Fatalf("CellMinutes: err=%v rows=%+v", err, rows)
	}
	if !rows[0].Reachable || rows[0].Capacity == nil {
		t.Fatalf("cell_minutes row: %+v", rows[0])
	}
}

func TestScrapeOnceWithoutCapacity(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	}))
	defer srv.Close()

	m := NewMemStore()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      srv.URL,
		AdminTokenRef: "CELL0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	sc := newTestScraper(t, m, map[string]string{"CELL0_TOKEN": "secret0"})
	sc.ScrapeOnce(ctx)

	result, ok := sc.Latest("cell0")
	if !ok {
		t.Fatalf("Latest: no result for cell0")
	}
	if !result.Reachable {
		t.Fatalf("result.Reachable = false, want true (a cell without W5-A4's capacity object is still reachable): %+v", result)
	}
	if result.Capacity != nil {
		t.Fatalf("result.Capacity: got %+v, want nil (cell has no capacity object yet)", result.Capacity)
	}

	rows, err := m.CellMinutes(ctx, "cell0")
	if err != nil || len(rows) != 1 || !rows[0].Reachable || rows[0].Capacity != nil {
		t.Fatalf("cell_minutes row: err=%v %+v", err, rows)
	}
}

func TestScrapeOnce500IsUnreachable(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("boom"))
	}))
	defer srv.Close()

	m := NewMemStore()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      srv.URL,
		AdminTokenRef: "CELL0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	sc := newTestScraper(t, m, map[string]string{"CELL0_TOKEN": "secret0"})
	sc.ScrapeOnce(ctx)

	result, ok := sc.Latest("cell0")
	if !ok {
		t.Fatalf("Latest: no result for cell0")
	}
	if result.Reachable {
		t.Fatalf("result.Reachable = true, want false for a 500: %+v", result)
	}
	if result.LastError == "" {
		t.Fatalf("result.LastError is empty, want the status code recorded")
	}
	if result.Capacity != nil {
		t.Fatalf("result.Capacity: got %+v, want nil on a 500", result.Capacity)
	}
}

func TestScrapeOnceUnreachableCell(t *testing.T) {
	ctx := context.Background()

	// A server that is closed before the scrape: the dial itself fails, distinct from the 500
	// case above (the cell never answers at all).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close()

	m := NewMemStore()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      deadURL,
		AdminTokenRef: "CELL0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	sc := newTestScraper(t, m, map[string]string{"CELL0_TOKEN": "secret0"})
	sc.ScrapeOnce(ctx)

	result, ok := sc.Latest("cell0")
	if !ok {
		t.Fatalf("Latest: no result for cell0")
	}
	if result.Reachable {
		t.Fatalf("result.Reachable = true, want false for an unreachable cell: %+v", result)
	}
	if result.LastError == "" {
		t.Fatalf("result.LastError is empty, want the dial error recorded")
	}
}

func TestScrapeOnceUnresolvableTokenIsUnreachable(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("scraper called the cell despite an unresolvable admin token")
	}))
	defer srv.Close()

	m := NewMemStore()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      srv.URL,
		AdminTokenRef: "CELL0_TOKEN_NOT_SET",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	sc := newTestScraper(t, m, map[string]string{}) // no stub for CELL0_TOKEN_NOT_SET
	sc.ScrapeOnce(ctx)

	result, ok := sc.Latest("cell0")
	if !ok {
		t.Fatalf("Latest: no result for cell0")
	}
	if result.Reachable {
		t.Fatalf("result.Reachable = true, want false when the admin token cannot be resolved")
	}
}

func TestScrapeOnceWritesOneCellMinuteRowPerMinute(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	}))
	defer srv.Close()

	m := NewMemStore()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell0", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      srv.URL,
		AdminTokenRef: "CELL0_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell: %v", err)
	}

	sc := newTestScraper(t, m, map[string]string{"CELL0_TOKEN": "secret0"})
	// Three scrapes in the same wall-clock minute must produce exactly one cell_minutes row.
	sc.ScrapeOnce(ctx)
	sc.ScrapeOnce(ctx)
	sc.ScrapeOnce(ctx)

	rows, err := m.CellMinutes(ctx, "cell0")
	if err != nil {
		t.Fatalf("CellMinutes: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("CellMinutes after 3 scrapes in one minute: got %d rows, want 1", len(rows))
	}
}

func TestResolveAdminTokenEnvVar(t *testing.T) {
	t.Setenv("CLOBBER_TEST_ADMIN_TOKEN_W6B2", "the-token")
	got, err := ResolveAdminToken("CLOBBER_TEST_ADMIN_TOKEN_W6B2")
	if err != nil || got != "the-token" {
		t.Fatalf("ResolveAdminToken: err=%v got=%q", err, got)
	}
}

func TestResolveAdminTokenMissingEnvVar(t *testing.T) {
	if _, err := ResolveAdminToken("CLOBBER_TEST_ADMIN_TOKEN_DOES_NOT_EXIST_W6B2"); err == nil {
		t.Fatalf("ResolveAdminToken of an unset env var: want error, got nil")
	}
}
