package cardano

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The three addresses and five transactions the fixtures in testdata describe.
// addrA and addrB are watched deposit addresses; addrOther is a stranger whose
// outputs must never be credited.
const (
	addrA     = "addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3n0d3vllmyqwsx5wktcd8cc3sq835lu7drv2xwl2wywfgse35a3x"
	addrB     = "addr_test1qq9prvx8ufwutkwxx6dsmn5xylq8k4z3ptl3rlxgnxfxvzk4qjqvjs7g9dcvrz7xkxfrz2yq5r4d9qz0hzq9k7mkxvsqz3d0ex"
	addrOther = "addr_test1vz3pl0eqrn5m8xzk9frq6gzxjw2gqjmrqcm5crgpu2yzz2qh5dt0v"
	addrCold  = "addr_test1vqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"

	// txA1B2 pays addrA once at block 900.
	txA1B2 = "a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4a1b2c3d4"
	// txB2C3 pays addrA twice (outputs 0 and 2, the second carrying a native
	// asset too) and addrB once (output 3), at block 940.
	txB2C3 = "b2c3d4e5b2c3d4e5b2c3d4e5b2c3d4e5b2c3d4e5b2c3d4e5b2c3d4e5b2c3d4e5"
	// txC3D4 pays addrA at block 990, the transaction that only crosses the
	// depth line once the tip advances.
	txC3D4 = "c3d4e5f6c3d4e5f6c3d4e5f6c3d4e5f6c3d4e5f6c3d4e5f6c3d4e5f6c3d4e5f6"
	// txE5F6 is a failed script transaction at block 960: its only output to
	// addrA is a collateral return, not a payment.
	txE5F6 = "e5f60718e5f60718e5f60718e5f60718e5f60718e5f60718e5f60718e5f60718"
	// txF607 pays addrB at block 800 in the older response shape, without
	// output_index fields.
	txF607 = "f6071829f6071829f6071829f6071829f6071829f6071829f6071829f6071829"
)

const testProjectID = "preprodTestProjectKey"

type recordedReq struct {
	Path      string
	Query     url.Values
	ProjectID string
}

// injected is one canned failure served in place of the real answer. A zero
// status is a pass-through, which is how a test aims a failure at the nth
// request of a poll.
type injected struct {
	status     int
	retryAfter string
	body       string
}

func pass() injected { return injected{} }

// fakeBlockfrost serves the recorded fixtures with Blockfrost's pagination and
// range semantics. No test in this package touches the network.
type fakeBlockfrost struct {
	t   *testing.T
	srv *httptest.Server

	// block is the recorded tip fixture; only its height moves between polls.
	block map[string]any

	mu         sync.Mutex
	tip        int64
	history    map[string][]AddressTx
	bodies     map[string]json.RawMessage
	reqs       []recordedReq
	inject     []injected
	honorRange bool
}

func newFakeBlockfrost(t *testing.T) *fakeBlockfrost {
	t.Helper()
	f := &fakeBlockfrost{
		t:          t,
		tip:        1000,
		history:    map[string][]AddressTx{},
		bodies:     map[string]json.RawMessage{},
		honorRange: true,
	}
	f.history[addrA] = loadAddressTxs(t, "address_txs_a.json")
	f.history[addrB] = loadAddressTxs(t, "address_txs_b.json")
	if err := json.Unmarshal(loadFixture(t, "blocks_latest.json"), &f.block); err != nil {
		t.Fatalf("decode blocks_latest.json: %v", err)
	}
	for _, name := range []string{
		"tx_utxos_a1b2.json",
		"tx_utxos_b2c3.json",
		"tx_utxos_c3d4.json",
		"tx_utxos_e5f6.json",
		"tx_utxos_f607.json",
	} {
		raw := loadFixture(t, name)
		var probe struct {
			Hash string `json:"hash"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil || probe.Hash == "" {
			t.Fatalf("fixture %s has no hash: %v", name, err)
		}
		f.bodies[probe.Hash] = raw
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// client builds a Client pointed at the fake, with retries that cost no real
// time and a recorded backoff schedule.
func (f *fakeBlockfrost) client(t *testing.T, opts ...ClientOption) (*Client, *[]time.Duration) {
	t.Helper()
	var sleeps []time.Duration
	base := []ClientOption{
		WithBaseURL(f.srv.URL),
		WithRetryPolicy(DefaultMaxRetries, 100*time.Millisecond, 5*time.Second),
		withSleep(func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}),
	}
	c, err := NewClient(testProjectID, append(base, opts...)...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c, &sleeps
}

func (f *fakeBlockfrost) setTip(h int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tip = h
}

// setHonorRange decides whether the fake respects the from and to parameters.
// Switching it off models a server that returns more than it was asked for.
func (f *fakeBlockfrost) setHonorRange(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.honorRange = v
}

func (f *fakeBlockfrost) injectFailures(in ...injected) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inject = append(f.inject, in...)
}

func (f *fakeBlockfrost) requests() []recordedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedReq, len(f.reqs))
	copy(out, f.reqs)
	return out
}

func (f *fakeBlockfrost) countPath(path string) int {
	n := 0
	for _, r := range f.requests() {
		if r.Path == path {
			n++
		}
	}
	return n
}

func (f *fakeBlockfrost) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, recordedReq{
		Path:      r.URL.Path,
		Query:     r.URL.Query(),
		ProjectID: r.Header.Get("project_id"),
	})
	var next *injected
	if len(f.inject) > 0 {
		next = &f.inject[0]
		f.inject = f.inject[1:]
	}
	tip := f.tip
	honorRange := f.honorRange
	f.mu.Unlock()

	if r.Header.Get("project_id") != testProjectID {
		writeAPIError(w, http.StatusForbidden, "Forbidden", "Invalid project token.")
		return
	}
	if next != nil && next.status != 0 {
		if next.retryAfter != "" {
			w.Header().Set("Retry-After", next.retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(next.status)
		body := next.body
		if body == "" {
			body = `{"status_code":` + strconv.Itoa(next.status) + `,"error":"Too Many Requests","message":"Usage is over limit."}`
		}
		_, _ = w.Write([]byte(body))
		return
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case len(parts) == 2 && parts[0] == "blocks" && parts[1] == "latest":
		f.serveTip(w, tip)
	case len(parts) == 3 && parts[0] == "addresses" && parts[2] == "transactions":
		f.serveAddressTxs(w, r, parts[1], honorRange)
	case len(parts) == 3 && parts[0] == "txs" && parts[2] == "utxos":
		f.serveUTxOs(w, parts[1])
	default:
		writeAPIError(w, http.StatusNotFound, "Not Found", "The requested component has not been found.")
	}
}

// serveTip returns the recorded block fixture with the current tip height
// substituted, so a test can move the chain forward without a new fixture.
func (f *fakeBlockfrost) serveTip(w http.ResponseWriter, tip int64) {
	block := make(map[string]any, len(f.block))
	for k, v := range f.block {
		block[k] = v
	}
	block["height"] = tip
	writeJSON(w, block)
}

func (f *fakeBlockfrost) serveAddressTxs(w http.ResponseWriter, r *http.Request, addr string, honorRange bool) {
	hist, ok := f.history[addr]
	if !ok {
		// Blockfrost's answer for an address the indexer has never seen.
		writeAPIError(w, http.StatusNotFound, "Not Found", "The requested component has not been found.")
		return
	}
	q := r.URL.Query()
	count := queryInt(q.Get("count"), 100)
	page := queryInt(q.Get("page"), 1)
	from, hasFrom := parseFixturePos(q.Get("from"), 0)
	to, hasTo := parseFixturePos(q.Get("to"), math.MaxInt)

	items := make([]AddressTx, 0, len(hist))
	for _, tx := range hist {
		if honorRange && hasFrom && !from.atLeast(tx) {
			continue
		}
		if honorRange && hasTo && greaterThan(tx, to) {
			continue
		}
		items = append(items, tx)
	}
	start := (page - 1) * count
	if start > len(items) {
		start = len(items)
	}
	end := start + count
	if end > len(items) {
		end = len(items)
	}
	writeJSON(w, items[start:end])
}

func (f *fakeBlockfrost) serveUTxOs(w http.ResponseWriter, hash string) {
	raw, ok := f.bodies[hash]
	if !ok {
		writeAPIError(w, http.StatusNotFound, "Not Found", "The requested component has not been found.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func greaterThan(tx AddressTx, p position) bool {
	if tx.BlockHeight != p.Height {
		return tx.BlockHeight > p.Height
	}
	return tx.TxIndex > p.TxIndex
}

// parseFixturePos reads Blockfrost's "height" or "height:txindex" position.
func parseFixturePos(s string, defIndex int) (position, bool) {
	if s == "" {
		return position{}, false
	}
	h, idx, found := strings.Cut(s, ":")
	height, err := strconv.ParseInt(h, 10, 64)
	if err != nil {
		return position{}, false
	}
	p := position{Height: height, TxIndex: defIndex}
	if found {
		n, err := strconv.Atoi(idx)
		if err != nil {
			return position{}, false
		}
		p.TxIndex = n
	}
	return p, true
}

func queryInt(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(APIError{Status: status, Kind: kind, Message: msg})
}

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func loadAddressTxs(t *testing.T, name string) []AddressTx {
	t.Helper()
	var out []AddressTx
	if err := json.Unmarshal(loadFixture(t, name), &out); err != nil {
		t.Fatalf("decode fixture %s: %v", name, err)
	}
	return out
}
