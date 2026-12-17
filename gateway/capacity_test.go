package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHealthzCapacity covers W5-A4: /healthz gains a "capacity" object, the corrected M5.5
// trigger's own inputs (ROADMAP Phase 4 "Correct the M5.5 trigger before building it"). The
// object must be present with the right shape on a fresh idle cell, and every reading that has
// no shipper or no /proc wired must come back null, never a fabricated zero.
func TestHealthzCapacity(t *testing.T) {
	f := newAdminFixture(t)

	status, _, raw := httpDo(t, "GET", f.public.URL+"/healthz", "", "")
	if status != http.StatusOK {
		t.Fatalf("healthz: %d %s", status, raw)
	}

	var body struct {
		Capacity struct {
			IngressQueueDepthTotal int     `json:"ingress_queue_depth_total"`
			FsyncBatchSaturation   float64 `json:"fsync_batch_saturation"`
			MemoryHeadroomBytes    *uint64 `json:"memory_headroom_bytes"`
			P99AckMs               float64 `json:"p99_ack_ms"`
			JournalSeq             uint64  `json:"journal_seq"`
			ShippedSeq             *uint64 `json:"shipped_seq"`
		} `json:"capacity"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decoding healthz body %q: %v", raw, err)
	}
	cap := body.Capacity

	if cap.IngressQueueDepthTotal != 0 {
		t.Fatalf("ingress_queue_depth_total = %d, want 0 on an idle cell", cap.IngressQueueDepthTotal)
	}
	if cap.FsyncBatchSaturation != 0 {
		t.Fatalf("fsync_batch_saturation = %g, want 0 with no fsyncs yet", cap.FsyncBatchSaturation)
	}
	if cap.P99AckMs != 0 {
		t.Fatalf("p99_ack_ms = %g, want 0 with no acks yet", cap.P99AckMs)
	}
	wantApplied, err := f.cell.Applied()
	if err != nil {
		t.Fatalf("applied: %v", err)
	}
	if cap.JournalSeq != wantApplied {
		t.Fatalf("journal_seq = %d, want %d (Cell.Applied)", cap.JournalSeq, wantApplied)
	}
	// No shipper was ever wired on this fixture (SetShippedSeq never called): null, not zero.
	if cap.ShippedSeq != nil {
		t.Fatalf("shipped_seq = %v, want null with no shipper wired", *cap.ShippedSeq)
	}
	// memory_headroom_bytes is platform dependent (procstats reads /proc, Linux only), so this
	// test cannot assert a value either way; it only has to be a well-formed *uint64, which
	// json.Unmarshal into the typed field above already proved by not erroring. A non-nil
	// reading must be plausible (not absurdly huge, i.e. it decoded as a number, not a string).
	if cap.MemoryHeadroomBytes != nil && *cap.MemoryHeadroomBytes == 0 {
		t.Fatalf("memory_headroom_bytes = 0, want either null or a real reading, never a fabricated zero")
	}
}

// TestHealthzCapacityShippedSeqWiring proves SetShippedSeq flips shipped_seq from null to the
// wired value: the seam cmd/clobberd's shipping branch uses, exercised here without a real S3
// shipper.
func TestHealthzCapacityShippedSeqWiring(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	cell.SetShippedSeq(func() (uint64, bool) { return 42, true })

	health := NewHealth(cell)
	w := httptest.NewRecorder()
	health.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))

	var body struct {
		Capacity struct {
			ShippedSeq *uint64 `json:"shipped_seq"`
		} `json:"capacity"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding healthz body %q: %v", w.Body.String(), err)
	}
	if body.Capacity.ShippedSeq == nil || *body.Capacity.ShippedSeq != 42 {
		t.Fatalf("shipped_seq = %v, want 42", body.Capacity.ShippedSeq)
	}
}

// TestCapacityMetricsFamiliesNoLabels covers the /metrics half of the card: the four
// clobber_capacity_* series scrape as gauges with no tenant or market label, the cardinality
// rule the rest of this file's gauges already keep (DECISIONS, "dimensions do not cross").
func TestCapacityMetricsFamiliesNoLabels(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	w := httptest.NewRecorder()
	cell.MetricsHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body := w.Body.String()

	for _, name := range []string{
		"clobber_capacity_ingress_queue_depth_total",
		"clobber_capacity_fsync_batch_saturation",
		"clobber_capacity_p99_ack_ms",
	} {
		if !strings.Contains(body, "# TYPE "+name+" gauge") {
			t.Fatalf("%s: family missing, got:\n%s", name, body)
		}
		found := false
		for _, line := range strings.Split(body, "\n") {
			if !strings.HasPrefix(line, name+" ") {
				continue
			}
			found = true
			if strings.Contains(line, "{") {
				t.Fatalf("%s: expected no labels, got: %s", name, line)
			}
		}
		if !found {
			t.Fatalf("%s: no unlabeled sample line, got:\n%s", name, body)
		}
	}
	// memory_headroom_bytes is allowed to be absent (non-Linux); if present it must still carry
	// no label.
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "clobber_capacity_memory_headroom_bytes ") && strings.Contains(line, "{") {
			t.Fatalf("clobber_capacity_memory_headroom_bytes: expected no labels, got: %s", line)
		}
	}
}

// TestAdminQuiesceReadsProjectionLagWhenWired proves the WithProjectionHealth seam itself: with
// no Postgres in this test binary, cmd/clobberd's real store.Projector cannot be exercised here,
// but the admin route it feeds can be, with a fake ProjectionLag func standing in for
// proj.Health(). This is what cmd/clobberd's one wiring line plugs into.
func TestAdminQuiesceReadsProjectionLagWhenWired(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	health := NewHealth(cell)
	token := "op_" + NewKeyString(false)
	a, err := NewAdminServer(cell, token, health.Handler(),
		WithProjectionHealth(func() ProjectionLag { return ProjectionLag{Seq: 7, Seconds: 1.5} }))
	if err != nil {
		t.Fatalf("new admin server: %v", err)
	}
	s := httptest.NewServer(a)
	t.Cleanup(s.Close)

	// quiesceTenant needs no tenant to already exist: it reads the scheduler's queue depth and
	// Cell.Applied, neither of which requires a CreateTenant first.
	status, _, raw := httpDo(t, "GET", s.URL+"/admin/v1/tenants/ten_w/quiesce", token, "")
	if status != http.StatusOK {
		t.Fatalf("quiesce: status %d: %s", status, raw)
	}
	var resp struct {
		ProjectionLagSeq     *uint64  `json:"projection_lag_seq"`
		ProjectionLagSeconds *float64 `json:"projection_lag_seconds"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decoding quiesce response %q: %v", raw, err)
	}
	if resp.ProjectionLagSeq == nil || *resp.ProjectionLagSeq != 7 {
		t.Fatalf("projection_lag_seq = %v, want 7", resp.ProjectionLagSeq)
	}
	if resp.ProjectionLagSeconds == nil || *resp.ProjectionLagSeconds != 1.5 {
		t.Fatalf("projection_lag_seconds = %v, want 1.5", resp.ProjectionLagSeconds)
	}
}
