package solana

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
)

// fakeRPC is a JSON-RPC server standing in for a Solana node: handlers return
// recorded JSON per method and every call is recorded for assertions. No test
// in this package touches the network.
type fakeRPC struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	handlers map[string]rpcHandler
	calls    []rpcCall
}

// rpcHandler answers one method. Returning a non-nil rpcError makes the server
// answer with a JSON-RPC error instead of a result.
type rpcHandler func(params []json.RawMessage) (result string, err *rpcError)

type rpcCall struct {
	Method string
	Params []json.RawMessage
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func newFakeRPC(t *testing.T) *fakeRPC {
	t.Helper()
	f := &fakeRPC{t: t, handlers: map[string]rpcHandler{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRPC) URL() string { return f.srv.URL }

// handle registers (or replaces) the handler for method.
func (f *fakeRPC) handle(method string, h rpcHandler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = h
}

// result registers a handler that always answers with the same raw JSON.
func (f *fakeRPC) result(method, raw string) {
	f.handle(method, func([]json.RawMessage) (string, *rpcError) { return raw, nil })
}

// calledWith returns every recorded call to method, oldest first.
func (f *fakeRPC) calledWith(method string) []rpcCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []rpcCall
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeRPC) countOf(method string) int { return len(f.calledWith(method)) }

func (f *fakeRPC) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.calls = append(f.calls, rpcCall{Method: req.Method, Params: req.Params})
	h, ok := f.handlers[req.Method]
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if !ok {
		f.t.Errorf("fake rpc: unexpected method %q", req.Method)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method %s not registered"}}`, req.Method)
		return
	}
	res, rerr := h(req.Params)
	if rerr != nil {
		enc, _ := json.Marshal(rerr)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"error":%s}`, enc)
		return
	}
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, res)
}

// param unmarshals the i-th param of a recorded call into v.
func (c rpcCall) param(t *testing.T, i int, v any) {
	t.Helper()
	if i >= len(c.Params) {
		t.Fatalf("call %s: no param %d in %v", c.Method, i, c.Params)
	}
	if err := json.Unmarshal(c.Params[i], v); err != nil {
		t.Fatalf("call %s: param %d: %v", c.Method, i, err)
	}
}

// testPubkey builds a deterministic pubkey for fixtures.
func testPubkey(seed byte) solanago.PublicKey {
	var b [32]byte
	for i := range b {
		b[i] = seed + byte(i)
	}
	return solanago.PublicKeyFromBytes(b[:])
}

// testSig builds a deterministic signature for fixtures.
func testSig(seed byte) solanago.Signature {
	var s solanago.Signature
	for i := range s {
		s[i] = seed + byte(i)
	}
	return s
}

// testHash builds a deterministic blockhash for fixtures.
func testHash(seed byte) solanago.Hash {
	return solanago.Hash(testPubkey(seed))
}
