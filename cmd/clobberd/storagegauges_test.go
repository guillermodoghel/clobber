package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal/ship"
)

// render scrapes a metrics registry into the map a test can assert on: family name to value,
// for the single-sample families these gauges publish. A family that published no sample is
// absent from the map, which is the distinction most of these assertions are about.
func render(t *testing.T, m *gateway.Metrics) map[string]float64 {
	t.Helper()
	var buf strings.Builder
	m.Render(&buf)
	out := map[string]float64{}
	for _, line := range strings.Split(buf.String(), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, " ")
		if !ok || strings.Contains(name, "{") {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			continue
		}
		out[name] = v
	}
	return out
}

func writeFile(t *testing.T, dir, rel string, size int, age time.Duration) {
	t.Helper()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func TestStorageGaugesPublishEachKind(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "00000000000000000001.jrnl", 100, 2*time.Hour)
	writeFile(t, dir, "00000000000000000500.jrnl", 200, time.Minute)
	writeFile(t, dir, "snapshots/00000000000000000400.snap", 4000, 10*time.Minute)
	writeFile(t, dir, "sealed-bv2/00000000000000000001.jrnl", 50, 100*time.Hour)

	m := &gateway.Metrics{}
	registerStorageGauges(m, dir)
	got := render(t, m)

	for name, want := range map[string]float64{
		"clobber_journal_segments_files": 2,
		"clobber_journal_segments_bytes": 300,
		"clobber_local_snapshots_files":  1,
		"clobber_local_snapshots_bytes":  4000,
		"clobber_sealed_segments_files":  1,
		"clobber_sealed_segments_bytes":  50,
		"clobber_data_dir_files":         4,
		"clobber_data_dir_bytes":         4350,
		"clobber_stray_temp_files":       0,
		"clobber_stray_temp_bytes":       0,
	} {
		if v, ok := got[name]; !ok {
			t.Errorf("%s was not published", name)
		} else if v != want {
			t.Errorf("%s = %v, want %v", name, v, want)
		}
	}

	// Ages come out as seconds since the file was written, oldest and newest kept apart. The
	// pair is the point: one segment two hours old and one a minute old is a healthy cell,
	// and two segments both two hours old is a cell that has stopped writing.
	if age := got["clobber_journal_segments_oldest_age_seconds"]; age < 3000 {
		t.Errorf("oldest segment age %v, want about two hours", age)
	}
	if age := got["clobber_journal_segments_newest_age_seconds"]; age > 600 {
		t.Errorf("newest segment age %v, want about a minute", age)
	}
	if age := got["clobber_sealed_segments_oldest_age_seconds"]; age < 300000 {
		t.Errorf("sealed history age %v, want about a hundred hours", age)
	}
	if got["clobber_disk_total_bytes"] <= 0 || got["clobber_disk_free_bytes"] <= 0 {
		t.Error("the volume's size and free space were not published")
	}
}

// A kind with no files has counts and bytes, which are true readings, and no age, which would
// not be. Publishing zero here would draw a brand new snapshot on the dashboard at the exact
// moment the cell has none.
func TestStorageGaugesPublishNoAgeForAnEmptyKind(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "00000000000000000001.jrnl", 10, time.Minute)

	m := &gateway.Metrics{}
	registerStorageGauges(m, dir)
	got := render(t, m)

	if v, ok := got["clobber_local_snapshots_files"]; !ok || v != 0 {
		t.Errorf("an empty kind should publish a count of zero, got %v (present %v)", v, ok)
	}
	for _, name := range []string{
		"clobber_local_snapshots_oldest_age_seconds",
		"clobber_local_snapshots_newest_age_seconds",
		"clobber_stray_temp_oldest_age_seconds",
	} {
		if v, ok := got[name]; ok {
			t.Errorf("%s published %v for a kind with no files", name, v)
		}
	}
}

// A directory that cannot be surveyed publishes nothing at all. A scrape that cannot see the
// disk must not report an empty one, which is the reading an alert would page on.
func TestStorageGaugesPublishNothingWhenTheDirectoryIsGone(t *testing.T) {
	m := &gateway.Metrics{}
	registerStorageGauges(m, filepath.Join(t.TempDir(), "not-here"))
	got := render(t, m)

	for name := range got {
		if strings.HasPrefix(name, "clobber_journal_segments") ||
			strings.HasPrefix(name, "clobber_data_dir") ||
			strings.HasPrefix(name, "clobber_disk_") {
			t.Errorf("%s was published for a directory that does not exist", name)
		}
	}
}

// The survey is shared: fifteen families on one scrape must not mean fifteen walks.
func TestStorageGaugesWalkOncePerScrape(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "00000000000000000001.jrnl", 10, time.Minute)

	m := &gateway.Metrics{}
	registerStorageGauges(m, dir)
	first := render(t, m)

	// A file appearing inside the cache window is deliberately not visible yet: that is the
	// trade the cache makes, and it is bounded by surveyTTL.
	writeFile(t, dir, "00000000000000000900.jrnl", 10, time.Second)
	second := render(t, m)
	if second["clobber_journal_segments_files"] != first["clobber_journal_segments_files"] {
		t.Errorf("the survey was not shared across a scrape: %v then %v",
			first["clobber_journal_segments_files"], second["clobber_journal_segments_files"])
	}
}

// The shipping gauges publish the accounting, and publish no age before the first success.
func TestShippingGaugesPublishTheAccounting(t *testing.T) {
	dir := t.TempDir()
	shipper, err := ship.New(context.Background(), blob.NewMem(), "cells/gauges", dir, "test")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}

	m := &gateway.Metrics{}
	registerShippingGauges(m, func() *ship.Shipper { return shipper })
	got := render(t, m)

	for _, name := range []string{
		"clobber_ship_epoch",
		"clobber_ship_snapshots_total",
		"clobber_ship_segments_total",
		"clobber_ship_chunks_total",
		"clobber_ship_bytes_total",
		"clobber_ship_seconds_total",
		"clobber_ship_failures_total",
		"clobber_ship_consecutive_failures",
		"clobber_ship_pruned_files_total",
		"clobber_ship_pruned_bytes_total",
	} {
		if _, ok := got[name]; !ok {
			t.Errorf("%s was not published", name)
		}
	}
	if got["clobber_ship_epoch"] == 0 {
		t.Error("a shipper that claimed an epoch publishes epoch zero")
	}
	// Before the first upload there is no age to publish, and a zero would read as "shipped
	// just now" on the one gauge an operator would page on.
	for _, name := range []string{
		"clobber_ship_last_upload_age_seconds",
		"clobber_ship_last_clean_pass_age_seconds",
		"clobber_ship_lag_commands",
	} {
		if v, ok := got[name]; ok {
			t.Errorf("%s published %v before anything shipped", name, v)
		}
	}

	// One pass over an empty directory is clean: nothing to upload is not a failure, so the
	// clean pass age appears and the upload age still does not, and neither does the lag: a
	// shipper that has never uploaded has no cut to have recorded a peak at.
	shipper.Tick(context.Background())
	after := render(t, m)
	if _, ok := after["clobber_ship_last_clean_pass_age_seconds"]; !ok {
		t.Error("a clean pass published no age")
	}
	if _, ok := after["clobber_ship_last_upload_age_seconds"]; ok {
		t.Error("an upload age appeared without an upload")
	}
	if _, ok := after["clobber_ship_lag_commands"]; ok {
		t.Error("a lag sample appeared without an upload")
	}
	if after["clobber_ship_failures_total"] != 0 {
		t.Errorf("a clean pass counted %v failures", after["clobber_ship_failures_total"])
	}
}

// A real upload publishes the lag as its peak since the last scrape, and reading it resets it
// so the next scrape, with nothing new to ship, sees no further peak.
func TestShippingGaugesPublishLagAfterAnUpload(t *testing.T) {
	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatalf("cell: %v", err)
	}
	defer cell.Close()
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if _, err := cell.Submit(ctx, engine.Command{
			Tenant: "t_gauge", ID: engine.CommandID("cmd_" + strconv.Itoa(i)),
			Body: engine.CreateAccount{Account: engine.AccountID("acc_" + strconv.Itoa(i)), Reference: "r" + strconv.Itoa(i)},
		}); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
	}

	shipper, err := ship.New(ctx, blob.NewMem(), "cells/gauges-lag", dir, "test")
	if err != nil {
		t.Fatalf("shipper: %v", err)
	}
	m := &gateway.Metrics{}
	registerShippingGauges(m, func() *ship.Shipper { return shipper })

	// First pass of a fresh epoch: the sample appears (there was an upload) and reads zero.
	// That cut closed the epoch's catch-up, not a cadence's worth of writes, and publishing it
	// as a recovery point is exactly the spike this gauge exists to remove.
	shipper.Tick(ctx)
	first := render(t, m)
	if v, ok := first["clobber_ship_lag_commands"]; !ok || v != 0 {
		t.Fatalf("first pass lag = (%v, %v), want (0, true): the epoch's first cut is a baseline", v, ok)
	}

	// More traffic, then the next cadence cut: now the gap is real and the gauge reports it.
	for i := 5; i < 12; i++ {
		if _, err := cell.Submit(ctx, engine.Command{
			Tenant: "t_gauge", ID: engine.CommandID("cmd_" + strconv.Itoa(i)),
			Body: engine.CreateAccount{Account: engine.AccountID("acc_" + strconv.Itoa(i)), Reference: "r" + strconv.Itoa(i)},
		}); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
	}
	shipper.Tick(ctx)
	got := render(t, m)
	lag, ok := got["clobber_ship_lag_commands"]
	if !ok {
		t.Fatal("no lag sample was published after a real upload")
	}
	if lag <= 0 {
		t.Errorf("lag = %v, want > 0 after shipping fresh traffic", lag)
	}

	// The gauge reset on that read: a second scrape with no new traffic sees no further peak.
	again := render(t, m)
	if v, ok := again["clobber_ship_lag_commands"]; !ok || v != 0 {
		t.Errorf("second scrape lag = (%v, %v), want (0, true): the gauge must reset between scrapes", v, ok)
	}
}
