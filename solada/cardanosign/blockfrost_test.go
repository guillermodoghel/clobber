package cardanosign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeBlockfrost is an httptest stand in for the three endpoints this package
// uses. No test in this package touches the network or needs a real project
// key: everything runs against this.
type fakeBlockfrost struct {
	mu sync.Mutex

	// txs maps a transaction hash to the block height it landed in.
	txs map[string]int64
	// balances maps an address to its lovelace, for AddressLovelace.
	balances map[string]int64
	// tipHeight is the height of /blocks/latest.
	tipHeight int64
	// metadata is the label stream, oldest first, as Blockfrost stores it.
	metadata map[string][]MetadataEntry
	// status overrides the answer for a path prefix, for error paths.
	status map[string]int

	// counters, so tests can assert what was and was not asked.
	txCalls       int
	tipCalls      int
	metadataCalls int
	metadataPages []int

	server    *httptest.Server
	projectID string
}

func newFakeBlockfrost(t *testing.T) *fakeBlockfrost {
	t.Helper()
	f := &fakeBlockfrost{
		txs:       map[string]int64{},
		balances:  map[string]int64{},
		metadata:  map[string][]MetadataEntry{},
		status:    map[string]int{},
		tipHeight: 1000,
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeBlockfrost) client(projectID string) *Blockfrost {
	f.projectID = projectID
	return &Blockfrost{BaseURL: f.server.URL, ProjectID: projectID}
}

// addPayment records a transaction as both on chain and stamped with a
// withdrawal id under a label, which is what a real payout looks like.
func (f *fakeBlockfrost) addPayment(label, withdrawalID, txHash string, height int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.txs[txHash] = height
	body, _ := json.Marshal(metadataPayload{Version: 1, WID: withdrawalID})
	f.metadata[label] = append(f.metadata[label], MetadataEntry{TxHash: txHash, JSON: body})
}

// addRawMetadata appends an entry whose body is not our shape, to prove the
// search skips foreign traffic under the label instead of choking on it.
func (f *fakeBlockfrost) addRawMetadata(label, txHash, rawJSON string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metadata[label] = append(f.metadata[label], MetadataEntry{TxHash: txHash, JSON: json.RawMessage(rawJSON)})
}

func (f *fakeBlockfrost) counts() (tx, tip, metadata int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.txCalls, f.tipCalls, f.metadataCalls
}

func (f *fakeBlockfrost) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.projectID != "" && r.Header.Get("project_id") != f.projectID {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `{"status_code":403,"error":"Forbidden","message":"Invalid project token"}`)
		return
	}
	for prefix, code := range f.status {
		if strings.HasPrefix(r.URL.Path, prefix) {
			w.WriteHeader(code)
			fmt.Fprintf(w, `{"status_code":%d,"error":"Forced","message":"forced by test"}`, code)
			return
		}
	}

	switch {
	case r.URL.Path == "/blocks/latest":
		f.tipCalls++
		writeJSON(w, Block{Hash: "tip", Height: f.tipHeight, Slot: f.tipHeight * 20})

	case strings.HasPrefix(r.URL.Path, "/addresses/"):
		addr := strings.TrimPrefix(r.URL.Path, "/addresses/")
		lovelace, ok := f.balances[addr]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status_code":404,"error":"Not Found","message":"The requested component has not been found."}`)
			return
		}
		writeJSON(w, map[string]any{
			"address": addr,
			"amount":  []map[string]string{{"unit": "lovelace", "quantity": strconv.FormatInt(lovelace, 10)}},
		})

	case strings.HasPrefix(r.URL.Path, "/txs/"):
		f.txCalls++
		hash := strings.TrimPrefix(r.URL.Path, "/txs/")
		height, ok := f.txs[hash]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status_code":404,"error":"Not Found","message":"The requested component has not been found."}`)
			return
		}
		writeJSON(w, Tx{Hash: hash, Block: "b" + hash, BlockHeight: height, BlockTime: 1700000000})

	case strings.HasPrefix(r.URL.Path, "/metadata/txs/labels/"):
		f.metadataCalls++
		label := strings.TrimPrefix(r.URL.Path, "/metadata/txs/labels/")
		entries, ok := f.metadata[label]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status_code":404,"error":"Not Found","message":"The requested component has not been found."}`)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		f.metadataPages = append(f.metadataPages, page)
		count, _ := strconv.Atoi(r.URL.Query().Get("count"))
		if count < 1 {
			count = 100
		}
		ordered := entries
		if r.URL.Query().Get("order") == "desc" {
			ordered = make([]MetadataEntry, len(entries))
			for i, e := range entries {
				ordered[len(entries)-1-i] = e
			}
		}
		start := (page - 1) * count
		if start > len(ordered) {
			start = len(ordered)
		}
		end := start + count
		if end > len(ordered) {
			end = len(ordered)
		}
		writeJSON(w, ordered[start:end])

	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"status_code":404,"error":"Not Found","message":"unknown path"}`)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestBlockfrostTx(t *testing.T) {
	f := newFakeBlockfrost(t)
	f.addPayment(DefaultMetadataLabel, "wd-1", "aa11", 990)
	bf := f.client("preprodKEY")
	ctx := context.Background()

	tx, err := bf.Tx(ctx, "aa11")
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if tx.BlockHeight != 990 {
		t.Errorf("block height = %d, want 990", tx.BlockHeight)
	}

	if _, err := bf.Tx(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Tx(missing) error = %v, want ErrNotFound", err)
	}
	if _, err := bf.Tx(ctx, ""); err == nil {
		t.Error("Tx with an empty hash should fail")
	}
}

func TestBlockfrostLatestBlock(t *testing.T) {
	f := newFakeBlockfrost(t)
	f.tipHeight = 4242
	blk, err := f.client("k").LatestBlock(context.Background())
	if err != nil {
		t.Fatalf("LatestBlock: %v", err)
	}
	if blk.Height != 4242 {
		t.Errorf("height = %d, want 4242", blk.Height)
	}
}

func TestBlockfrostMetadataByLabel(t *testing.T) {
	f := newFakeBlockfrost(t)
	for i := 0; i < 5; i++ {
		f.addPayment(DefaultMetadataLabel, fmt.Sprintf("wd-%d", i), fmt.Sprintf("tx%d", i), 900+int64(i))
	}
	bf := f.client("k")
	ctx := context.Background()

	// Newest first, which is what the recovery search asks for.
	entries, err := bf.MetadataByLabel(ctx, DefaultMetadataLabel, 1, 2, "desc")
	if err != nil {
		t.Fatalf("MetadataByLabel: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(entries))
	}
	if entries[0].TxHash != "tx4" {
		t.Errorf("first entry = %s, want tx4", entries[0].TxHash)
	}

	// A label nothing has ever used is a 404 and means "no transactions".
	entries, err = bf.MetadataByLabel(ctx, "999999", 1, 100, "desc")
	if err != nil {
		t.Errorf("MetadataByLabel on an unused label: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("got %d entries for an unused label, want 0", len(entries))
	}
}

func TestBlockfrostErrorClassification(t *testing.T) {
	f := newFakeBlockfrost(t)
	bf := f.client("k")
	ctx := context.Background()

	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusPaymentRequired, ErrRateLimited},
		{http.StatusTeapot, ErrRateLimited},
		{http.StatusNotFound, ErrNotFound},
	} {
		f.mu.Lock()
		f.status = map[string]int{"/blocks/latest": tc.status}
		f.mu.Unlock()
		_, err := bf.LatestBlock(ctx)
		if !errors.Is(err, tc.want) {
			t.Errorf("status %d unwrapped to %v, want %v", tc.status, err, tc.want)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != tc.status {
			t.Errorf("status %d did not surface as an APIError: %v", tc.status, err)
		}
	}

	f.mu.Lock()
	f.status = map[string]int{"/blocks/latest": http.StatusInternalServerError}
	f.mu.Unlock()
	_, err := bf.LatestBlock(ctx)
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrRateLimited) {
		t.Errorf("a 500 should be a plain error, got %v", err)
	}
}

func TestBlockfrostRejectsAWrongProjectKey(t *testing.T) {
	f := newFakeBlockfrost(t)
	bf := f.client("theRightKey")
	bf.ProjectID = "theWrongKey"
	if _, err := bf.LatestBlock(context.Background()); err == nil {
		t.Error("a wrong project key should fail")
	}
}
