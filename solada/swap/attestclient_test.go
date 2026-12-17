package swap

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada/attest"
	"github.com/clobberhq/clobber/solada/escrow"
)

// gatewayAttestRequest mirrors gateway/attestation.go's attestRequest field for
// field: the test decodes the client's body into THIS shape, so a drift between
// what soladad sends and what the cell decodes fails the test rather than a live
// integration. The simplified endpoint resolves the fill from the order, so it
// takes tenant, order and account plus the payout facts, and never a market or a
// settle_seq (the cell derives both).
type gatewayAttestRequest struct {
	Tenant            string `json:"tenant"`
	Market            string `json:"market"`
	Order             string `json:"order"`
	Account           string `json:"account,omitempty"`
	SwapID            string `json:"swap_id"`
	Chain             string `json:"chain"`
	Recipient         string `json:"recipient"`
	RecipientEncoding string `json:"recipient_encoding,omitempty"`
	Currency          string `json:"currency"`
	AmountMinor       uint64 `json:"amount_minor"`
	SettleSeq         uint64 `json:"settle_seq"`
	TTLSeconds        int64  `json:"ttl_seconds,omitempty"`
	Expiry            int64  `json:"expiry,omitempty"`
}

// gatewaySignedWire mirrors gateway/attestation.go's signedWire: the response
// shape the client must parse. Bytes are hex, the chain is its wire byte.
type gatewaySignedWire struct {
	Attestation struct {
		Version     uint8  `json:"version"`
		CellID      string `json:"cell_id"`
		Market      string `json:"market"`
		SwapID      string `json:"swap_id"`
		Chain       uint8  `json:"chain"`
		Recipient   string `json:"recipient"`
		Currency    string `json:"currency"`
		AmountMinor uint64 `json:"amount_minor"`
		SettleSeq   uint64 `json:"settle_seq"`
		IssuedAt    int64  `json:"issued_at"`
		Expiry      int64  `json:"expiry"`
	} `json:"attestation"`
	PubKey    string `json:"pubkey"`
	Signature string `json:"signature"`
	Message   string `json:"message"`
}

// TestHTTPAttestationClientRoundTrip stands a fake signer endpoint up in process
// (no network) that decodes exactly what gateway/attestation.go decodes, signs
// the request it receives with a real key derived the way the cell would, and
// proves the client rebuilds an attest.Signed the escrow accepts. The request
// encoding, the auth header, and the fields the wire must NOT carry are checked
// on the server side.
func TestHTTPAttestationClientRoundTrip(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kp, err := attest.NewKeyPair(priv)
	if err != nil {
		t.Fatal(err)
	}

	var gotAuth, gotPath string
	var rawBody map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &rawBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req gatewayAttestRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// The cell resolves the fill from the order and derives the market and the
		// settle_seq. The test stands in for that derivation with fixed values, the
		// way the real projection would return them.
		recipient, decErr := decodeRecipientHex(req.Recipient, req.RecipientEncoding)
		if decErr != nil {
			http.Error(w, decErr.Error(), http.StatusBadRequest)
			return
		}
		chain, ok := wireChainOf(req.Chain)
		if !ok {
			http.Error(w, "bad chain", http.StatusBadRequest)
			return
		}
		issued := time.Now().Unix()
		signed, err := kp.Sign(attest.Attestation{
			CellID: "sandbox-1", Market: "SOL-ADA", SwapID: req.SwapID,
			Chain: chain, Recipient: recipient, Currency: req.Currency,
			AmountMinor: req.AmountMinor, SettleSeq: 42,
			IssuedAt: issued, Expiry: issued + req.TTLSeconds,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var out gatewaySignedWire
		out.Attestation.Version = attest.Version
		out.Attestation.CellID = signed.Attestation.CellID
		out.Attestation.Market = signed.Attestation.Market
		out.Attestation.SwapID = signed.Attestation.SwapID
		out.Attestation.Chain = uint8(signed.Attestation.Chain)
		out.Attestation.Recipient = hex.EncodeToString(signed.Attestation.Recipient)
		out.Attestation.Currency = signed.Attestation.Currency
		out.Attestation.AmountMinor = signed.Attestation.AmountMinor
		out.Attestation.SettleSeq = signed.Attestation.SettleSeq
		out.Attestation.IssuedAt = signed.Attestation.IssuedAt
		out.Attestation.Expiry = signed.Attestation.Expiry
		out.PubKey = hex.EncodeToString(signed.PubKey)
		out.Signature = hex.EncodeToString(signed.Sig)
		msg, _ := attest.Encode(signed.Attestation)
		out.Message = hex.EncodeToString(msg)
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	client := NewHTTPAttestationClient(srv.URL, "ck_admin_test")
	signed, err := client.Attest(context.Background(), AttestationRequest{
		Tenant: "acme", Order: "ord_7", Account: "acct_1",
		SwapID: "sw_9", Chain: attest.ChainSolana,
		Recipient: []byte("user-wallet"), Currency: "SOL", AmountMinor: 8100,
		Market: "SOL-ADA", SettleSeq: 42, TTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Attest: %v", err)
	}
	if gotAuth != "Bearer ck_admin_test" {
		t.Errorf("auth header %q, want the admin bearer token", gotAuth)
	}
	if gotPath != "/admin/v1/attestations" {
		t.Errorf("path %q, want the admin attestations endpoint", gotPath)
	}
	// The wire carries the confirmation fields and the payout facts.
	if _, ok := rawBody["tenant"]; !ok {
		t.Error("the request must carry tenant so the cell can scope its fill confirmation")
	}
	if _, ok := rawBody["order"]; !ok {
		t.Error("the request must carry order so the cell can resolve the fill")
	}
	if got := jsonString(t, rawBody["chain"]); got != "solana" {
		t.Errorf("chain on the wire is %q, want the spelling the cell decodes", got)
	}
	if got := jsonString(t, rawBody["recipient"]); got != hex.EncodeToString([]byte("user-wallet")) {
		t.Errorf("recipient on the wire is %q, want the hex encoding", got)
	}
	if got := jsonString(t, rawBody["recipient_encoding"]); got != "hex" {
		t.Errorf("recipient_encoding on the wire is %q, want hex", got)
	}
	// The cell derives market and settle_seq, so the client must NOT send them.
	if _, ok := rawBody["market"]; ok {
		t.Error("the client must not send market: the cell derives it from the fill")
	}
	if _, ok := rawBody["settle_seq"]; ok {
		t.Error("the client must not send settle_seq: the cell derives it from the fill")
	}
	// The rebuilt attestation carries what was requested plus the cell-derived
	// market and settle_seq, and verifies against the escrow that trusts the key.
	if signed.Attestation.SwapID != "sw_9" || signed.Attestation.SettleSeq != 42 ||
		signed.Attestation.AmountMinor != 8100 || string(signed.Attestation.Recipient) != "user-wallet" ||
		signed.Attestation.Market != "SOL-ADA" {
		t.Errorf("rebuilt attestation %+v does not match the request", signed.Attestation)
	}
	cfg := escrow.Config{Chain: attest.ChainSolana, CellPub: pub}
	if err := escrow.Verify(cfg, signed, time.Now()); err != nil {
		t.Fatalf("the rebuilt attestation does not pass the escrow's off-chain verify: %v", err)
	}
}

func TestHTTPAttestationClientSurfacesASignerRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no fill for that order", http.StatusUnprocessableEntity)
	}))
	defer srv.Close()

	client := NewHTTPAttestationClient(srv.URL, "ck_admin_test")
	_, err := client.Attest(context.Background(), AttestationRequest{
		Tenant: "acme", Order: "ord_x", SwapID: "sw_x", Chain: attest.ChainSolana, TTL: time.Minute,
	})
	if err == nil {
		t.Fatal("a signer refusal must surface as an error, not an empty attestation")
	}
}

func TestHTTPAttestationClientRejectsAnUnknownChain(t *testing.T) {
	client := NewHTTPAttestationClient("http://127.0.0.1:0", "ck_admin_test")
	if _, err := client.Attest(context.Background(), AttestationRequest{
		Order: "ord_1", SwapID: "sw_1", Chain: attest.Chain(9), TTL: time.Minute,
	}); err == nil {
		t.Fatal("an unknown chain has no wire name and must be refused before any request")
	}
}

// decodeRecipientHex mirrors the gateway's decodeRecipient for the encodings the
// client uses, so the test decodes the recipient exactly as the cell would.
func decodeRecipientHex(s, encoding string) ([]byte, error) {
	switch encoding {
	case "", "hex":
		return hex.DecodeString(s)
	default:
		return nil, errUnknownEncoding
	}
}

var errUnknownEncoding = errorString("recipient_encoding must be hex")

type errorString string

func (e errorString) Error() string { return string(e) }

func wireChainOf(s string) (attest.Chain, bool) {
	switch s {
	case "solana":
		return attest.ChainSolana, true
	case "cardano":
		return attest.ChainCardano, true
	}
	return 0, false
}

func jsonString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("field is not a JSON string: %v", err)
	}
	return s
}
