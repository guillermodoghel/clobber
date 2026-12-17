package controlplane

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// --- a real cell, wired the way clobberd wires one, for the happy path test the card asks for
// ("a real-cell test is the point of this card, a fake is not enough for the merge/hash steps").

// realMigrationCell wraps a real gateway.Cell behind a public listener and an admin listener,
// both httptest servers, so migrate.go's HTTP calls exercise the actual admin surface
// (gateway/admin.go) rather than a stand-in.
type realMigrationCell struct {
	cell     *gateway.Gateway
	pubURL   string
	adminURL string
}

func newRealMigrationCell(t *testing.T) *realMigrationCell {
	t.Helper()
	cell, err := gateway.Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	pub := gateway.NewServer(cell)
	gateway.RegisterV1(pub, cell)
	pubSrv := httptest.NewServer(pub)
	t.Cleanup(pubSrv.Close)

	admin, err := gateway.NewAdminServer(cell, "op-token", gateway.NewHealth(cell).Handler())
	if err != nil {
		t.Fatalf("new admin server: %v", err)
	}
	adminSrv := httptest.NewServer(admin)
	t.Cleanup(adminSrv.Close)

	return &realMigrationCell{cell: cell, pubURL: pubSrv.URL, adminURL: adminSrv.URL}
}

// httpJSON sends one request the way the quickstart's curls do, against a real httptest URL
// (unlike gateway's own call() helper, which drives an http.Handler in-process): this test
// exercises the network round trip migrate.go's HTTP calls actually make.
func httpJSON(t *testing.T, method, url, bearer, account, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if account != "" {
		req.Header.Set("Clobber-Account", account)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	return resp.StatusCode, respBody
}

// TestMigrationHappyPathAgainstTwoRealCells drives the whole nine-step choreography against two
// real gateway.Cells, reusing the setup gateway/migration_admin_test.go's
// TestTenantMigrationOverTheAdminSurface uses: a source with a tenant that has life in it (an
// open market, a funded account, a resting order) and a target already serving somebody else.
// Asserts the hashes equalled, the tenant is gone from the source and trading on the target with
// the same key, both table versions published in order, and the halt duration got recorded.
func TestMigrationHappyPathAgainstTwoRealCells(t *testing.T) {
	source := newRealMigrationCell(t)
	key, err := source.cell.Bootstrap(engine.TenantID("t_mover"))
	if err != nil {
		t.Fatalf("bootstrap t_mover: %v", err)
	}
	if _, err := source.cell.Submit(context.Background(), engine.Command{
		Tenant: "t_mover",
		Body:   engine.ConfigureCurrency{Code: "USDC", Scale: 2},
	}); err != nil {
		t.Fatalf("configure USDC: %v", err)
	}
	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/markets", key, "", `{
		"symbol": "MOVING-MKT", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC"
	}`); code != http.StatusCreated {
		t.Fatalf("market: %d %s", code, body)
	}
	_, acctBody := httpJSON(t, "POST", source.pubURL+"/v1/accounts", key, "", `{ "reference": "mover" }`)
	var acct struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(acctBody, &acct); err != nil {
		t.Fatalf("decoding account: %v", err)
	}
	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/accounts/"+acct.ID+"/credits", key, "",
		`{ "currency": "USDC", "amount": "500.00" }`); code != http.StatusCreated {
		t.Fatalf("credit: %d %s", code, body)
	}
	if code, body := httpJSON(t, "POST", source.pubURL+"/v1/orders", key, acct.ID, `{
		"market": "MOVING-MKT", "side": "buy", "type": "limit", "price": "0.40", "qty": "10"
	}`); code != http.StatusCreated {
		t.Fatalf("resting order: %d %s", code, body)
	}

	target := newRealMigrationCell(t)
	if _, err := target.cell.CreateTenant(context.Background(), "t_resident"); err != nil {
		t.Fatalf("resident: %v", err)
	}

	tokens := map[string]string{"SRC_TOKEN": "op-token", "TGT_TOKEN": "op-token"}
	mem := NewMemStore()
	ctx := context.Background()
	if err := mem.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell-src", Region: "us-east-1", Kind: routing.CellShared, APIURL: source.pubURL, RouterURL: source.pubURL, FeedURL: source.pubURL},
		AdminURL:      source.adminURL,
		AdminTokenRef: "SRC_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell source: %v", err)
	}
	if err := mem.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell-tgt", Region: "us-east-1", Kind: routing.CellShared, APIURL: target.pubURL, RouterURL: target.pubURL, FeedURL: target.pubURL},
		AdminURL:      target.adminURL,
		AdminTokenRef: "TGT_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell target: %v", err)
	}
	if err := mem.PutTenant(ctx, Tenant{ID: "t_mover", Cell: "cell-src", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	priv := testSigningKey(t)
	srv, err := NewServer(mem, "dash-token", "router-token", priv, withResolveToken(stubResolveToken(tokens)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	w := doJSON(t, srv, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_mover", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" {
		t.Fatalf("migration state: got %q, want succeeded (detail: %s, steps: %+v)", dto.State, dto.Detail, dto.Steps)
	}
	wantSteps := []string{"halt", "quiesce", "snapshot", "merge", "hash", "flip", "resume", "webhooks", "evict", "done"}
	if len(dto.Steps) != len(wantSteps) {
		t.Fatalf("steps: got %d, want %d: %+v", len(dto.Steps), len(wantSteps), dto.Steps)
	}
	for i, want := range wantSteps {
		if dto.Steps[i].Step != want {
			t.Fatalf("step %d: got %q, want %q", i, dto.Steps[i].Step, want)
		}
		if !dto.Steps[i].OK {
			t.Fatalf("step %q did not succeed: %s", want, dto.Steps[i].Detail)
		}
	}
	if dto.HaltDurationMS <= 0 {
		t.Fatalf("halt_duration_ms: got %d, want > 0", dto.HaltDurationMS)
	}
	t.Logf("happy path halt duration: %dms", dto.HaltDurationMS)

	// The routing table: exactly three versions (the announce before the halt, the flip, and the
	// settle after the target resumed, CLO-71), the tenant now pinned to the target, and nobody
	// left mid-migration.
	signed, ok, err := mem.Current(ctx)
	if err != nil || !ok {
		t.Fatalf("Current: ok=%v err=%v", ok, err)
	}
	table, err := routing.Decode(signed.Bytes)
	if err != nil {
		t.Fatalf("decoding table: %v", err)
	}
	if table.Version != 3 {
		t.Fatalf("routing table version: got %d, want 3 (announce, flip, settle)", table.Version)
	}
	if table.Tenants["t_mover"] != "cell-tgt" {
		t.Fatalf("tenant cell in table: got %q, want cell-tgt", table.Tenants["t_mover"])
	}
	if len(table.Migrating) != 0 {
		t.Fatalf("table.Migrating: got %v, want empty", table.Migrating)
	}

	// The old key stops authenticating on the source: the tenant is gone.
	if code, _ := httpJSON(t, "GET", source.pubURL+"/v1/markets/MOVING-MKT/book", key, "", ""); code != http.StatusUnauthorized {
		t.Fatalf("the evicted tenant's key still authenticates on the source: %d", code)
	}

	// The same key trades on the target, and the moved book is there.
	code, body := httpJSON(t, "GET", target.pubURL+"/v1/markets/MOVING-MKT/book", key, "", "")
	var book struct {
		Bids [][]string `json:"bids"`
	}
	if err := json.Unmarshal(body, &book); err != nil {
		t.Fatalf("decoding book: %v", err)
	}
	if code != http.StatusOK || len(book.Bids) != 1 || book.Bids[0][0] != "0.40" {
		t.Fatalf("the moved book on the target: %d %s", code, body)
	}
}

// --- a bare-bones stand-in for the admin surface's seven migration verbs, for the tests below
// that exercise the state machine's own logic (hash-verify abort, quiesce timeout, window
// scheduling) rather than the wire protocol the happy path test already covers against real
// cells.

type fakeMigrationCell struct {
	srv   *httptest.Server
	token string
	hash  string

	mu         sync.Mutex
	queued     int
	lagSeconds *float64
	// lagSeq is what the fake reports as projection_lag_seq; nil means unreported, the shape
	// of a cell without a projection or an older build.
	lagSeq         *uint64
	haltCalls      int
	resumedMarkets [][]string
	evicted        []string
	// The webhook handover step (CLO-38): the cells this fake was asked to hand its queue to,
	// how many rows it says changed hands, and whether it serves the route at all (a cell on a
	// build older than the step answers 404, which the migration treats as a note, not a fault).
	handedOverTo    []string
	handedOver      int64
	noHandoverRoute bool
	// build is what this cell answers on /healthz, which is where a migration reads whether it
	// is a deploy or a rebalance. The zero value means an unstamped cell, exactly like a binary
	// nobody passed the ldflags to.
	build cellBuild

	// The streaming tests' knobs. snapshotSize, when set, makes /snapshot stream that many
	// generated bytes instead of the short fixed body, declaring the length unless
	// snapshotUndeclared; snapshotOver stretches the body over that long, in flushed pieces, so
	// a test can see which timeout governs the move. Merge-side, what this cell saw of the body:
	// how many bytes, the request's Content-Length (-1 for chunked), and the largest HeapAlloc
	// sampled while the body was still arriving, which a control plane that buffered the
	// snapshot could not keep small.
	snapshotSize        int64
	snapshotUndeclared  bool
	snapshotOver        time.Duration
	mergedBytes         int64
	mergedContentLength int64
	mergedPeakHeap      uint64

	// onHalt and onResume run inside the halt and resume verbs, after the control plane's
	// publish that precedes each: a test reads the table as a router would at that instant.
	onHalt   func()
	onResume func()
}

// patternReader yields n bytes of a running pattern without ever holding them: the source's
// snapshot body for the streaming tests, so 300 MB in flight is 300 MB nowhere.
type patternReader struct{ n, off int64 }

func (p *patternReader) Read(b []byte) (int, error) {
	if p.off >= p.n {
		return 0, io.EOF
	}
	if int64(len(b)) > p.n-p.off {
		b = b[:p.n-p.off]
	}
	for i := range b {
		b[i] = byte(p.off + int64(i))
	}
	p.off += int64(len(b))
	return len(b), nil
}

// drainCounting reads body to EOF into one reused buffer, counting the bytes and sampling the
// process heap along the way. The peak is read while the body is still arriving on purpose: a
// snapshot the control plane held in memory is live exactly then, and gone by the time a test
// could measure after the fact.
func drainCounting(body io.Reader) (n int64, peakHeap uint64) {
	buf := make([]byte, 64<<10)
	sample := func() {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > peakHeap {
			peakHeap = ms.HeapAlloc
		}
	}
	var sinceSample int64
	for {
		k, err := body.Read(buf)
		n += int64(k)
		sinceSample += int64(k)
		if sinceSample >= 32<<20 {
			sample()
			sinceSample = 0
		}
		if err != nil {
			break
		}
	}
	sample()
	return n, peakHeap
}

// streamSnapshot writes the generated body, in one go or stretched over fc.snapshotOver in
// flushed pieces.
func (fc *fakeMigrationCell) streamSnapshot(w http.ResponseWriter) {
	src := &patternReader{n: fc.snapshotSize}
	if fc.snapshotOver <= 0 {
		io.Copy(w, src)
		return
	}
	const pieces = 8
	buf := make([]byte, (fc.snapshotSize+pieces-1)/pieces)
	for {
		k, err := src.Read(buf)
		if k > 0 {
			w.Write(buf[:k])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(fc.snapshotOver / pieces)
		}
		if err != nil {
			return
		}
	}
}

// setBuild stamps what this fake cell claims to be running.
func (fc *fakeMigrationCell) setBuild(b cellBuild) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.build = b
}

func newFakeMigrationCell(token, hash string, queued int, lagSeconds *float64) *fakeMigrationCell {
	fc := &fakeMigrationCell{token: token, hash: hash, queued: queued, lagSeconds: lagSeconds}
	fc.srv = httptest.NewServer(http.HandlerFunc(fc.handle))
	return fc
}

func (fc *fakeMigrationCell) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fc.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/halt"):
		fc.mu.Lock()
		fc.haltCalls++
		hook := fc.onHalt
		fc.mu.Unlock()
		if hook != nil {
			hook()
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"halted": []string{"FAKE-MKT"}})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
		var body struct {
			Markets []string `json:"markets"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		fc.mu.Lock()
		fc.resumedMarkets = append(fc.resumedMarkets, body.Markets)
		hook := fc.onResume
		fc.mu.Unlock()
		if hook != nil {
			hook()
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"resumed": body.Markets})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/healthz"):
		fc.mu.Lock()
		b := fc.build
		fc.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"status": "ok", "build": b})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/quiesce"):
		fc.mu.Lock()
		q, lag, lagSeq := fc.queued, fc.lagSeconds, fc.lagSeq
		fc.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"queued": q, "applied_seq": 0, "projection_lag_seq": lagSeq, "projection_lag_seconds": lag,
		})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/snapshot"):
		w.Header().Set("Clobber-Tenant-Hash", fc.hash)
		if fc.snapshotSize > 0 {
			w.Header().Set("Content-Type", "application/octet-stream")
			if !fc.snapshotUndeclared {
				w.Header().Set("Content-Length", strconv.FormatInt(fc.snapshotSize, 10))
			}
			w.WriteHeader(http.StatusOK)
			fc.streamSnapshot(w)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("fake-snapshot-bytes"))
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/merge"):
		n, peak := drainCounting(r.Body)
		fc.mu.Lock()
		fc.mergedBytes, fc.mergedContentLength, fc.mergedPeakHeap = n, r.ContentLength, peak
		fc.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"tenant": "x", "hash": fc.hash})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/webhooks/handover"):
		var body struct {
			ToCell string `json:"to_cell"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		fc.mu.Lock()
		fc.handedOverTo = append(fc.handedOverTo, body.ToCell)
		n, served := fc.handedOver, !fc.noHandoverRoute
		fc.mu.Unlock()
		if !served {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "not_found"}})
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"handed_over": n})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/hash"):
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"tenant": "x", "hash": fc.hash})
	case r.Method == http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/admin/v1/tenants/")
		if r.URL.Query().Get("confirm") != id {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fc.mu.Lock()
		fc.evicted = append(fc.evicted, id)
		fc.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"tenant": id, "evicted": true})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// migrationFixture wires a Server against a MemStore with two fakeMigrationCells already
// registered, plumbing for the tests below.
type migrationFixture struct {
	s      *Server
	m      *MemStore
	source *fakeMigrationCell
	target *fakeMigrationCell
}

func newMigrationFixture(t *testing.T, sourceHash, targetHash string, sourceQueued int, sourceLag *float64, opts ...ServerOption) *migrationFixture {
	t.Helper()
	m := NewMemStore()
	source := newFakeMigrationCell("tok-src", sourceHash, sourceQueued, sourceLag)
	t.Cleanup(source.srv.Close)
	target := newFakeMigrationCell("tok-tgt", targetHash, 0, nil)
	t.Cleanup(target.srv.Close)

	tokens := map[string]string{"SRC_TOKEN": "tok-src", "TGT_TOKEN": "tok-tgt"}
	ctx := context.Background()
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell-src", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      source.srv.URL,
		AdminTokenRef: "SRC_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell source: %v", err)
	}
	if err := m.PutCell(ctx, CellRecord{
		Cell:          routing.Cell{ID: "cell-tgt", Region: "us-east-1", Kind: routing.CellShared},
		AdminURL:      target.srv.URL,
		AdminTokenRef: "TGT_TOKEN",
	}); err != nil {
		t.Fatalf("PutCell target: %v", err)
	}
	if err := m.PutTenant(ctx, Tenant{ID: "t_env", Cell: "cell-src", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1"}); err != nil {
		t.Fatalf("PutTenant: %v", err)
	}

	opts = append([]ServerOption{withResolveToken(stubResolveToken(tokens))}, opts...)
	s, err := NewServer(m, "dash-token", "router-token", testSigningKey(t), opts...)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return &migrationFixture{s: s, m: m, source: source, target: target}
}

// TestMigrationHashMismatchAborts injects a mismatch by giving the two fake cells different
// hashes: the merge step "lands" (the fake target answers 200), the hash step catches the
// mismatch, the target is evicted and the source is resumed, and the row is failed at "hash".
func TestMigrationHashMismatchAborts(t *testing.T) {
	f := newMigrationFixture(t, "hash-aaa", "hash-bbb", 0, nil)

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "failed" {
		t.Fatalf("state: got %q, want failed", dto.State)
	}
	var hashStep *migrationStepDTO
	for i := range dto.Steps {
		if dto.Steps[i].Step == "hash" {
			hashStep = &dto.Steps[i]
		}
	}
	if hashStep == nil || hashStep.OK {
		t.Fatalf("hash step: got %+v, want a failed hash step", hashStep)
	}
	if !strings.Contains(hashStep.Detail, "mismatch") {
		t.Fatalf("hash step detail: got %q, want it to mention the mismatch", hashStep.Detail)
	}
	// A step past "hash" (flip, resume, evict, done) must never appear: the run stops there.
	for _, st := range dto.Steps {
		if st.Step == "flip" || st.Step == "resume" || st.Step == "done" {
			t.Fatalf("step %q ran after a hash mismatch, it should not have", st.Step)
		}
	}

	f.target.mu.Lock()
	evicted := append([]string{}, f.target.evicted...)
	f.target.mu.Unlock()
	if len(evicted) != 1 || evicted[0] != "t_env" {
		t.Fatalf("target evicted: got %v, want [t_env]", evicted)
	}
	f.source.mu.Lock()
	resumed := append([][]string{}, f.source.resumedMarkets...)
	f.source.mu.Unlock()
	if len(resumed) != 1 {
		t.Fatalf("source resumed calls: got %d, want 1 (never left halted on both cells)", len(resumed))
	}

	// Never left halted on both cells: still on the source in the store, source resumed.
	tenant, err := f.s.findTenant(context.Background(), "t_env")
	if err != nil {
		t.Fatalf("findTenant: %v", err)
	}
	if tenant.Cell != "cell-src" {
		t.Fatalf("tenant cell: got %q, want cell-src (a failed migration never moves the pin)", tenant.Cell)
	}
}

// TestMigrationQuiesceTimeoutAborts keeps the source's quiesce queue permanently non-zero, so
// the poll never satisfies the SLO and the step times out at the (shrunk, for the test)
// migrationQuiesceCap; the run must abort there, resuming the source, without ever touching the
// target.
func TestMigrationQuiesceTimeoutAborts(t *testing.T) {
	f := newMigrationFixture(t, "hash-aaa", "hash-aaa", 5, nil,
		withMigrationTiming(150*time.Millisecond, 20*time.Millisecond))

	start := time.Now()
	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	elapsed := time.Since(start)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	if elapsed > 5*time.Second {
		t.Fatalf("quiesce timeout took %s, the shrunk cap should have kept this well under a second", elapsed)
	}

	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "failed" {
		t.Fatalf("state: got %q, want failed", dto.State)
	}
	if !strings.HasPrefix(dto.Detail, "quiesce:") {
		t.Fatalf("detail: got %q, want it to name the quiesce step", dto.Detail)
	}
	for _, st := range dto.Steps {
		if st.Step != "halt" && st.Step != "quiesce" {
			t.Fatalf("step %q ran after a quiesce timeout, it should not have", st.Step)
		}
	}

	f.source.mu.Lock()
	resumed := len(f.source.resumedMarkets)
	f.source.mu.Unlock()
	if resumed != 1 {
		t.Fatalf("source resumed calls: got %d, want 1", resumed)
	}
	f.target.mu.Lock()
	haltedOnTarget := f.target.haltCalls
	f.target.mu.Unlock()
	if haltedOnTarget != 0 {
		t.Fatalf("target halt calls: got %d, want 0 (the target is never touched before the merge)", haltedOnTarget)
	}
}

// TestMigrationQuiesceIsSequenceBasedOnAnIdleCell: a source whose projection reports lag_seq 0 is
// caught up whatever its lag in seconds says. The seconds are now minus the last projected
// command's IssuedAt, so an idle cell (or a tenant whose halt journals nothing) reports minutes
// with nothing behind; the third real round trip (2026-09-02) aborted on exactly that.
func TestMigrationQuiesceIsSequenceBasedOnAnIdleCell(t *testing.T) {
	idleFor := 190.0
	f := newMigrationFixture(t, "hash-aaa", "hash-aaa", 0, &idleFor,
		withMigrationTiming(150*time.Millisecond, 20*time.Millisecond))
	zero := uint64(0)
	f.source.mu.Lock()
	f.source.lagSeq = &zero
	f.source.mu.Unlock()

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" {
		t.Fatalf("state: got %q (%s), want succeeded: an idle but caught up source must quiesce", dto.State, dto.Detail)
	}
	// And a source that is genuinely behind by sequence does not, however fresh its seconds.
	fresh := 0.1
	g := newMigrationFixture(t, "hash-bbb", "hash-bbb", 0, &fresh,
		withMigrationTiming(150*time.Millisecond, 20*time.Millisecond))
	behind := uint64(7)
	g.source.mu.Lock()
	g.source.lagSeq = &behind
	g.source.mu.Unlock()
	w = doJSON(t, g.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "failed" || !strings.HasPrefix(dto.Detail, "quiesce:") || !strings.Contains(dto.Detail, "projection_lag_seq=7") {
		t.Fatalf("a source behind by sequence: state %q, detail %q; want a quiesce timeout naming lag_seq 7", dto.State, dto.Detail)
	}
}

// TestMigrationWindowSchedulingWithFakeClock posts a "when: window" migration against a tenant
// with a maintenance_window that has not opened yet: the row stays "scheduled" through a pass of
// the loop outside the window, and runs to completion on the pass once the fake clock enters it.
func TestMigrationWindowSchedulingWithFakeClock(t *testing.T) {
	var now time.Time
	clock := func() time.Time { return now }

	f := newMigrationFixture(t, "hash-same", "hash-same", 0, nil, withMigrationClock(clock))
	if err := f.m.PutTenant(context.Background(), Tenant{
		ID: "t_env", Cell: "cell-src", Kind: TenantSandbox, Tier: TierShared, Region: "us-east-1",
		MaintenanceWindow: "03:00-04:00",
	}); err != nil {
		t.Fatalf("PutTenant with window: %v", err)
	}

	now = time.Date(2026, 8, 28, 2, 0, 0, 0, time.UTC) // outside the window

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "window",
	})
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST migrations: got %d, want 202: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "scheduled" {
		t.Fatalf("state: got %q, want scheduled", dto.State)
	}

	f.s.RunScheduledMigrationsOnce(context.Background())
	mig, err := f.m.Migration(context.Background(), dto.ID)
	if err != nil {
		t.Fatalf("Migration: %v", err)
	}
	if mig.State != "scheduled" {
		t.Fatalf("state after a pass outside the window: got %q, want scheduled", mig.State)
	}

	now = time.Date(2026, 8, 28, 3, 30, 0, 0, time.UTC) // inside the window
	f.s.RunScheduledMigrationsOnce(context.Background())
	mig, err = f.m.Migration(context.Background(), dto.ID)
	if err != nil {
		t.Fatalf("Migration: %v", err)
	}
	if mig.State != "succeeded" {
		t.Fatalf("state after a pass inside the window: got %q, want succeeded (detail: %s)", mig.State, mig.Detail)
	}
}

// --- the state move is a stream (the 242 MB tenant, docs/deploying.md 2026-09-01) ---

// mergedWhat reads what the fake target saw of the merge body.
func (fc *fakeMigrationCell) mergedWhat() (bytes, contentLength int64, peakHeap uint64) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.mergedBytes, fc.mergedContentLength, fc.mergedPeakHeap
}

// stepLine finds the log line for one step of the one migration the captured log holds.
func stepLine(t *testing.T, lines []map[string]any, step string) map[string]any {
	t.Helper()
	for _, m := range lines {
		if m["name"] == step {
			return m
		}
	}
	t.Fatalf("no log line for step %q", step)
	return nil
}

// TestMigrationStreamsTheSnapshotWithoutHoldingIt moves a 300 MB snapshot from a source that
// generates it on the fly to a target that counts and discards it, and asserts two things the
// first real run did not have: the merge step reports every byte, and the control plane's heap
// never grew by anything like the body. The old path (io.ReadAll on the source, bytes.NewReader
// into the target) held the whole snapshot, twice at its peak; here the peak is sampled by the
// target while the body is still arriving, which is exactly when a buffered copy would be live.
func TestMigrationStreamsTheSnapshotWithoutHoldingIt(t *testing.T) {
	const size = 300 << 20
	logs := withCapturedLog(t)
	f := newMigrationFixture(t, "hash-same", "hash-same", 0, nil, withMigrationAnnounceGrace(0))
	f.source.snapshotSize = size

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" {
		t.Fatalf("state: got %q, want succeeded (detail: %s)", dto.State, dto.Detail)
	}
	for _, st := range dto.Steps {
		if (st.Step == "snapshot" || st.Step == "merge") && !st.OK {
			t.Fatalf("step %s failed: %s", st.Step, st.Detail)
		}
	}

	// The whole body reached the target, with the source's declared length on the request.
	got, contentLength, peak := f.target.mergedWhat()
	if got != size {
		t.Fatalf("the target received %d bytes, want %d", got, size)
	}
	if contentLength != size {
		t.Fatalf("the merge request declared Content-Length %d, want %d (the source's, relayed)", contentLength, size)
	}

	// The merge step still says how big the move was, counted on the way through.
	lines := logs.lines(t)
	if b, _ := stepLine(t, lines, "merge")["bytes"].(float64); int64(b) != size {
		t.Fatalf("merge line bytes = %v, want %d", stepLine(t, lines, "merge")["bytes"], size)
	}
	if cl, _ := stepLine(t, lines, "snapshot")["content_length"].(float64); int64(cl) != size {
		t.Fatalf("snapshot line content_length = %v, want %d", stepLine(t, lines, "snapshot")["content_length"], size)
	}

	// The heap: the peak while the body was in flight, and everything allocated over the whole
	// move, both a fraction of the body. 64 MB is the bar; a buffered copy of this body is
	// 300 MB by itself.
	const bar = 64 << 20
	if peak > before.HeapAlloc+bar {
		t.Fatalf("heap in flight peaked at %d MB over the baseline of %d MB, want under %d MB: the snapshot was held, not streamed",
			(peak-before.HeapAlloc)>>20, before.HeapAlloc>>20, bar>>20)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > bar {
		t.Fatalf("the move allocated %d MB in total, want under %d MB for a %d MB body", grew>>20, bar>>20, size>>20)
	}
	t.Logf("streamed %d MB: heap peak %d MB over baseline, %d MB allocated in total",
		size>>20, (peak-before.HeapAlloc)>>20, (after.TotalAlloc-before.TotalAlloc)>>20)
}

// TestMigrationStreamsAnUndeclaredSnapshotChunked covers the source that does not say how long
// the body is: the merge goes chunked (the target sees no Content-Length) and still carries
// every byte.
func TestMigrationStreamsAnUndeclaredSnapshotChunked(t *testing.T) {
	const size = 8 << 20
	f := newMigrationFixture(t, "hash-same", "hash-same", 0, nil, withMigrationAnnounceGrace(0))
	f.source.snapshotSize = size
	f.source.snapshotUndeclared = true

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" {
		t.Fatalf("state: got %q, want succeeded (detail: %s)", dto.State, dto.Detail)
	}
	got, contentLength, _ := f.target.mergedWhat()
	if got != size {
		t.Fatalf("the target received %d bytes, want %d", got, size)
	}
	if contentLength != -1 {
		t.Fatalf("the merge request declared Content-Length %d, want none (chunked) when the source declared none", contentLength)
	}
}

// TestMigrationStateMoveOutlivesTheAdminCallTimeout pins the first wall the 242 MB tenant hit:
// the snapshot and merge were bounded by adminCallTimeout, written for create and evict. With
// the admin client shrunk to a timeout the short verbs still clear easily, a snapshot that takes
// three times that to arrive must still go through, because the state move is bounded by
// stateMoveTimeout and nothing else.
func TestMigrationStateMoveOutlivesTheAdminCallTimeout(t *testing.T) {
	saved := adminHTTPClient
	adminHTTPClient = &http.Client{Timeout: 200 * time.Millisecond}
	t.Cleanup(func() { adminHTTPClient = saved })

	f := newMigrationFixture(t, "hash-same", "hash-same", 0, nil, withMigrationAnnounceGrace(0))
	f.source.snapshotSize = 1 << 20
	f.source.snapshotOver = 600 * time.Millisecond

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" {
		t.Fatalf("state: got %q, want succeeded: a slow state move must not be cut by adminCallTimeout (detail: %s)", dto.State, dto.Detail)
	}
	if got, _, _ := f.target.mergedWhat(); got != 1<<20 {
		t.Fatalf("the target received %d bytes, want %d", got, 1<<20)
	}
	if stateMoveHTTPClient.Timeout != 0 {
		t.Fatalf("stateMoveHTTPClient.Timeout = %s, want none: the context deadline is the bound", stateMoveHTTPClient.Timeout)
	}
}

// TestMigrationSnapshotWithoutHashHeaderAborts: the snapshot step is "200 with the hash header",
// not "200"; a source that answers without the header fails the step and the tenant is resumed
// on the source, with nothing sent to the target.
func TestMigrationSnapshotWithoutHashHeaderAborts(t *testing.T) {
	f := newMigrationFixture(t, "", "hash-tgt", 0, nil, withMigrationAnnounceGrace(0))

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "failed" || !strings.HasPrefix(dto.Detail, "snapshot:") || !strings.Contains(dto.Detail, snapshotHashHeader) {
		t.Fatalf("state %q detail %q, want failed at snapshot naming the missing %s header", dto.State, dto.Detail, snapshotHashHeader)
	}
	if got, _, _ := f.target.mergedWhat(); got != 0 {
		t.Fatalf("the target received %d bytes, want none after a failed snapshot", got)
	}
	f.source.mu.Lock()
	resumed := len(f.source.resumedMarkets)
	f.source.mu.Unlock()
	if resumed != 1 {
		t.Fatalf("source resumed calls: got %d, want 1", resumed)
	}
}

// --- the routers' hold bound travels with the move (hold_deadline_ms) ---

// TestMigrationHoldDeadlineIsValidatedAndPublished: hold_deadline_ms is bounded at the door,
// stored on the row, and rides the tenant's Migrating entry from the announce through the drain
// publish, which is where a router reads its bound from. The entries are read at the two
// moments a cell is called with a publish just landed: the halt (after the announce) and the
// target's resume (after the flip). A request that leaves it out publishes nothing, so the
// router's default applies.
func TestMigrationHoldDeadlineIsValidatedAndPublished(t *testing.T) {
	ctx := context.Background()
	f := newMigrationFixture(t, "hash-same", "hash-same", 0, nil, withMigrationAnnounceGrace(0))

	for _, bad := range []int{-1, maxHoldDeadlineMS + 1} {
		w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
			Env: "t_env", TargetCell: "cell-tgt", When: "now", HoldDeadlineMs: bad,
		})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("hold_deadline_ms=%d: got %d, want 400: %s", bad, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"hold_deadline_ms"`) {
			t.Fatalf("hold_deadline_ms=%d: the error does not name the param: %s", bad, w.Body.String())
		}
	}
	if migs, err := f.m.Migrations(ctx, ""); err != nil || len(migs) != 0 {
		t.Fatalf("a refused request created a migration row: %v %v", migs, err)
	}

	// What the table says about the tenant, captured on each cell call that follows a publish.
	var mu sync.Mutex
	var seen []routing.Migration
	record := func() {
		signed, ok, err := f.m.Current(ctx)
		if err != nil || !ok {
			return
		}
		table, err := routing.Decode(signed.Bytes)
		if err != nil {
			return
		}
		mu.Lock()
		seen = append(seen, table.Migrating["t_env"])
		mu.Unlock()
	}
	for _, c := range []*fakeMigrationCell{f.source, f.target} {
		c.mu.Lock()
		c.onHalt, c.onResume = record, record
		c.mu.Unlock()
	}

	w := doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-tgt", When: "now", HoldDeadlineMs: 2000,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if dto.State != "succeeded" || dto.HoldDeadlineMS != 2000 {
		t.Fatalf("state %q hold_deadline_ms %d, want succeeded with 2000 (detail: %s)", dto.State, dto.HoldDeadlineMS, dto.Detail)
	}
	if stored, err := f.m.Migration(ctx, dto.ID); err != nil || stored.HoldDeadlineMS != 2000 {
		t.Fatalf("stored row: hold %d err %v, want 2000", stored.HoldDeadlineMS, err)
	}

	mu.Lock()
	got := append([]routing.Migration{}, seen...)
	seen = seen[:0]
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("captured %d table entries, want 2 (at the halt and at the target's resume): %+v", len(got), got)
	}
	if got[0].From != "cell-src" || got[0].To != "" || got[0].HoldDeadlineMs != 2000 {
		t.Fatalf("the announce: %+v, want From cell-src, no target, hold 2000", got[0])
	}
	if got[1].From != "cell-src" || got[1].To != "cell-tgt" || got[1].HoldDeadlineMs != 2000 {
		t.Fatalf("the drain publish: %+v, want From cell-src, To cell-tgt, hold 2000 carried over", got[1])
	}

	// Back the other way with no bound asked for: the entries carry none.
	w = doJSON(t, f.s, http.MethodPost, "/cp/v1/migrations", postMigrationRequest{
		Env: "t_env", TargetCell: "cell-src", When: "now",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("POST migrations back: got %d, want 201: %s", w.Code, w.Body.String())
	}
	var back migrationDTO
	if err := json.Unmarshal(w.Body.Bytes(), &back); err != nil {
		t.Fatalf("decoding migration: %v", err)
	}
	if back.State != "succeeded" || back.HoldDeadlineMS != 0 {
		t.Fatalf("state %q hold_deadline_ms %d, want succeeded with no bound (detail: %s)", back.State, back.HoldDeadlineMS, back.Detail)
	}
	// halt_duration_ms is not asserted present: it is omitted when the fake cells answer
	// within the same millisecond, which they sometimes do.
	if strings.Contains(w.Body.String(), `"hold_deadline_ms"`) {
		t.Fatalf("a migration without a bound must not report one: %s", w.Body.String())
	}
	mu.Lock()
	got = append([]routing.Migration{}, seen...)
	mu.Unlock()
	if len(got) != 2 || got[0].HoldDeadlineMs != 0 || got[1].HoldDeadlineMs != 0 {
		t.Fatalf("entries without a bound: %+v, want two with hold 0", got)
	}
}
