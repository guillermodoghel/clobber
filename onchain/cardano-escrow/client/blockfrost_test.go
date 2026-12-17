package client

import (
	"context"
	"encoding/hex"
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

// fakeBlockfrost is an httptest stand in for the two endpoints this client
// reads. No test touches the network or needs a real project key.
type fakeBlockfrost struct {
	mu sync.Mutex

	// utxos returned for /addresses/{addr}/utxos/{asset}.
	utxos []UTxO
	// assetNotFound makes the asset-utxo endpoint answer 404 (address unseen).
	assetNotFound bool
	// datums returned for /scripts/datum/{hash}.
	datums map[string]PlutusDatum
	// status overrides the answer for a path prefix, for error paths.
	status map[string]int

	assetCalls int
	datumCalls int

	server    *httptest.Server
	projectID string
}

func newFakeBlockfrost(t *testing.T) *fakeBlockfrost {
	t.Helper()
	f := &fakeBlockfrost{
		datums: map[string]PlutusDatum{},
		status: map[string]int{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

// constructorDatum builds an EscrowDatum in the detailed JSON schema:
// constructor 0 with fields [cell_vk bytes, redeemed list of swap-id bytes].
func constructorDatum(cellVKHex string, swapIDs []string) PlutusDatum {
	list := make([]PlutusDatum, 0, len(swapIDs))
	for _, id := range swapIDs {
		list = append(list, PlutusDatum{Bytes: hex.EncodeToString([]byte(id))})
	}
	zero := 0
	return PlutusDatum{
		Constructor: &zero,
		Fields: []PlutusDatum{
			{Bytes: cellVKHex},
			{List: list},
		},
	}
}

// setEscrow wires a single escrow UTxO with the given lovelace and redeemed set.
func (f *fakeBlockfrost) setEscrow(lovelace int64, dataHash string, cellVKHex string, swapIDs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.utxos = []UTxO{
		{
			TxHash:      "escrowtx",
			OutputIndex: 0,
			Amount: []Amount{
				{Unit: "lovelace", Quantity: strconv.FormatInt(lovelace, 10)},
			},
			DataHash: dataHash,
		},
	}
	f.datums[dataHash] = constructorDatum(cellVKHex, swapIDs)
}

func (f *fakeBlockfrost) counts() (asset, datum int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.assetCalls, f.datumCalls
}

func (f *fakeBlockfrost) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.projectID != "" && r.Header.Get("project_id") != f.projectID {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"status_code":403,"error":"Forbidden","message":"Invalid project token"}`)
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
	case strings.Contains(r.URL.Path, "/utxos/"):
		f.assetCalls++
		if f.assetNotFound {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status_code":404,"error":"Not Found","message":"not found"}`)
			return
		}
		writeJSON(w, f.utxos)

	case strings.HasPrefix(r.URL.Path, "/scripts/datum/"):
		f.datumCalls++
		hash := strings.TrimPrefix(r.URL.Path, "/scripts/datum/")
		d, ok := f.datums[hash]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"status_code":404,"error":"Not Found","message":"not found"}`)
			return
		}
		writeJSON(w, struct {
			JSONValue PlutusDatum `json:"json_value"`
		}{JSONValue: d})

	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"status_code":404,"error":"Not Found","message":"no route for %s"}`, r.URL.Path)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeBlockfrost) blockfrost() *Blockfrost {
	return &Blockfrost{BaseURL: f.server.URL, ProjectID: f.projectID}
}

// ## Direct Blockfrost tests

func TestBlockfrostAssetUTxOsEmptyOn404(t *testing.T) {
	f := newFakeBlockfrost(t)
	f.assetNotFound = true
	got, err := f.blockfrost().AssetUTxOs(context.Background(), "addr_test1escrow", "aa"+"bb")
	if err != nil {
		t.Fatalf("AssetUTxOs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("want no utxos, got %d", len(got))
	}
}

func TestBlockfrostDatumRoundTrip(t *testing.T) {
	f := newFakeBlockfrost(t)
	f.setEscrow(5_000_000, "deadbeef", "79b5", []string{"swap-0001", "swap-0002"})
	d, err := f.blockfrost().Datum(context.Background(), "deadbeef")
	if err != nil {
		t.Fatalf("Datum: %v", err)
	}
	got, err := parseRedeemed(d)
	if err != nil {
		t.Fatalf("parseRedeemed: %v", err)
	}
	want := []string{"swap-0001", "swap-0002"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("redeemed = %v, want %v", got, want)
	}
}

func TestBlockfrostRateLimitedUnwrap(t *testing.T) {
	f := newFakeBlockfrost(t)
	f.status["/scripts/datum/"] = http.StatusTooManyRequests
	_, err := f.blockfrost().Datum(context.Background(), "abc")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("want ErrRateLimited, got %v", err)
	}
}
