package gateway

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// The golden vector is produced by the REAL attest package (solada/attest), the canonical Go
// reference, over a fixed key and a fixed attestation. The gateway reproduces the pinned format
// rather than importing that separate module (see attestation.go); this test is the oracle that
// keeps the two byte-identical. A drift in either the encoding or the domain constant breaks it,
// which is exactly what the spec asks a reproducing implementation to guarantee.
const (
	goldenSeedHex    = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	goldenRecipHex   = "abababababababababababababababababababababababababababababababab"
	goldenMessageHex = "011e0b1c09d14943c6a164ace974c3c0a4ecb6b6a40822a79e6807fb51aff178c1000973616e64626f782d310007534f4c2d414441000e737761705f746573745f30303031010020abababababababababababababababababababababababababababababababab0003534f4c0000000059682f000000000000001092000000006553f100000000006553ff10"
	goldenPubKeyHex  = "79b5562e8fe654f94078b112e8a98ba7901f853ae695bed7e0e3910bad049664"
	goldenSigHex     = "7c282a7072be4bb415cc01288b072deff6da0543ec69c5d7cb839f517e5acdbf599b578acd88c7f3f687bd54efbb5b326da30d2a3d84b739f66938628e163209"
	goldenDomainHex  = "1e0b1c09d14943c6a164ace974c3c0a4ecb6b6a40822a79e6807fb51aff178c1"
)

func goldenAttestation(t *testing.T) attestation {
	t.Helper()
	recip, err := hex.DecodeString(goldenRecipHex)
	if err != nil {
		t.Fatalf("recipient hex: %v", err)
	}
	return attestation{
		CellID:      "sandbox-1",
		Market:      "SOL-ADA",
		SwapID:      "swap_test_0001",
		Chain:       attestChainSolana,
		Recipient:   recip,
		Currency:    "SOL",
		AmountMinor: 1500000000,
		SettleSeq:   4242,
		IssuedAt:    1700000000,
		Expiry:      1700003600,
	}
}

// TestAttestationGoldenVector proves the gateway's encoding and signing reproduce the canonical
// attest package byte for byte: same message bytes, same signature, same domain, same derived
// public key.
func TestAttestationGoldenVector(t *testing.T) {
	if got := hex.EncodeToString(attestDomain[:]); got != goldenDomainHex {
		t.Fatalf("domain drift: got %s, canonical %s", got, goldenDomainHex)
	}

	msg, err := encodeAttestation(goldenAttestation(t))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if got := hex.EncodeToString(msg); got != goldenMessageHex {
		t.Fatalf("message drift from canonical attest.Encode:\n got %s\nwant %s", got, goldenMessageHex)
	}

	seed, _ := hex.DecodeString(goldenSeedHex)
	priv := ed25519.NewKeyFromSeed(seed)
	if got := hex.EncodeToString(ed25519.Sign(priv, msg)); got != goldenSigHex {
		t.Fatalf("signature drift:\n got %s\nwant %s", got, goldenSigHex)
	}
	if got := hex.EncodeToString(priv.Public().(ed25519.PublicKey)); got != goldenPubKeyHex {
		t.Fatalf("pubkey drift: got %s, want %s", got, goldenPubKeyHex)
	}
}

// stubHistory is a minimal History for the signer tests: only OrderFills carries behaviour, and it
// records that it was called so a test can prove the confirmation reads the projection and nothing
// else. Every other method returns the zero value.
type stubHistory struct {
	fills     []HistFill
	err       error
	callCount int
	lastOrder engine.OrderID
}

func (s *stubHistory) OrderFills(_ context.Context, _ engine.TenantID, order engine.OrderID) ([]HistFill, error) {
	s.callCount++
	s.lastOrder = order
	return s.fills, s.err
}

func (s *stubHistory) Trades(context.Context, engine.TenantID, engine.MarketID, uint64, int) ([]HistTrade, error) {
	return nil, nil
}
func (s *stubHistory) Fills(context.Context, engine.TenantID, FillsQuery) ([]HistFill, error) {
	return nil, nil
}
func (s *stubHistory) Order(context.Context, engine.TenantID, engine.OrderID) (HistOrder, bool, error) {
	return HistOrder{}, false, nil
}
func (s *stubHistory) MarketStats(context.Context, engine.TenantID, engine.MarketID, int64) (MarketStats, error) {
	return MarketStats{}, nil
}
func (s *stubHistory) Orders(context.Context, engine.TenantID, OrdersQuery) ([]HistOrder, error) {
	return nil, nil
}
func (s *stubHistory) Ledger(context.Context, engine.TenantID, LedgerQuery) ([]HistLedgerEntry, error) {
	return nil, nil
}
func (s *stubHistory) Candles(context.Context, engine.TenantID, engine.MarketID, int64, int64, int64) ([]HistCandle, error) {
	return nil, nil
}
func (s *stubHistory) WebhookDeliveries(context.Context, engine.TenantID, WebhookDeliveriesQuery) ([]HistWebhookDelivery, error) {
	return nil, nil
}
func (s *stubHistory) WebhookDelivery(context.Context, engine.TenantID, engine.WebhookID, string) (HistWebhookDelivery, bool, error) {
	return HistWebhookDelivery{}, false, nil
}
func (s *stubHistory) RetryWebhookDelivery(context.Context, engine.TenantID, engine.WebhookID, string, int64) (WebhookRetry, error) {
	return WebhookRetry{}, nil
}
func (s *stubHistory) WebhookEndpoints(context.Context, engine.TenantID) ([]WebhookEndpointState, error) {
	return nil, nil
}
func (s *stubHistory) ResumeWebhookEndpoint(context.Context, engine.TenantID, engine.WebhookID, int64) (WebhookEndpointState, error) {
	return WebhookEndpointState{}, nil
}

// attestFixture is a cell behind a real admin listener with the attestation signer mounted, plus
// the stub projection it confirms fills against.
type attestFixture struct {
	cell    *Gateway
	admin   *httptest.Server
	token   string
	signer  *AttestSigner
	history *stubHistory
}

func newAttestFixture(t *testing.T, hist *stubHistory, withSigner bool) *attestFixture {
	t.Helper()
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	health := NewHealth(cell)
	token := "op_" + NewKeyString(false)

	var opts []AdminOption
	var signer *AttestSigner
	if withSigner {
		seed, _ := hex.DecodeString(goldenSeedHex)
		// A nil *stubHistory must reach the signer as a genuinely nil History interface, not a
		// typed nil, so the "no projection" case exercises the real production path (main.go
		// passes a nil interface when no projection is configured).
		var h History
		if hist != nil {
			h = hist
		}
		signer, err = NewAttestSigner("sandbox-1", seed, h)
		if err != nil {
			t.Fatalf("new signer: %v", err)
		}
		opts = append(opts, WithAttestation(signer))
	}
	a, err := NewAdminServer(cell, token, health.Handler(), opts...)
	if err != nil {
		t.Fatalf("new admin server: %v", err)
	}
	f := &attestFixture{
		cell:    cell,
		admin:   httptest.NewServer(a),
		token:   token,
		signer:  signer,
		history: hist,
	}
	t.Cleanup(f.admin.Close)
	return f
}

// a confirmable fill: order ord_1 executed at settle_seq 4242 in SOL-ADA for account acct_1.
func confirmableFill() *stubHistory {
	return &stubHistory{fills: []HistFill{
		{Seq: 4200, Market: "SOL-ADA", Account: "acct_1", Order: "ord_1", Qty: 10},
		{Seq: 4242, Market: "SOL-ADA", Account: "acct_1", Order: "ord_1", Qty: 5},
	}}
}

const attestBody = `{
  "tenant": "solada-prod",
  "market": "SOL-ADA",
  "order": "ord_1",
  "account": "acct_1",
  "swap_id": "swap_0001",
  "chain": "solana",
  "recipient": "` + goldenRecipHex + `",
  "currency": "SOL",
  "amount_minor": 1500000000,
  "settle_seq": 4242,
  "ttl_seconds": 3600
}`

// TestAttestationSignsConfirmableFill: the endpoint signs a confirmable fill, the signature
// verifies against the returned public key and the returned message, and issued_at comes from the
// gateway clock with expiry derived from the ttl.
func TestAttestationSignsConfirmableFill(t *testing.T) {
	f := newAttestFixture(t, confirmableFill(), true)
	fixedNow := time.Unix(1700000000, 0)
	f.signer.now = func() time.Time { return fixedNow }

	status, _, body := httpDo(t, http.MethodPost, f.admin.URL+"/admin/v1/attestations", f.token, attestBody)
	if status != http.StatusOK {
		t.Fatalf("status %d, body %s", status, body)
	}
	var got signedWire
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v (body %s)", err, body)
	}

	// The signature verifies over the returned message under the returned public key: this is the
	// Go mirror of attest.Verify and of what the escrow does on chain.
	pub, err := hex.DecodeString(got.PubKey)
	if err != nil {
		t.Fatalf("pubkey hex: %v", err)
	}
	msg, err := hex.DecodeString(got.Message)
	if err != nil {
		t.Fatalf("message hex: %v", err)
	}
	sig, err := hex.DecodeString(got.Signature)
	if err != nil {
		t.Fatalf("sig hex: %v", err)
	}
	if !ed25519.Verify(pub, msg, sig) {
		t.Fatal("signature does not verify against the returned pubkey and message")
	}
	// A flipped bit must not verify.
	bad := append([]byte(nil), sig...)
	bad[0] ^= 0x01
	if ed25519.Verify(pub, msg, bad) {
		t.Fatal("a flipped signature verified")
	}

	// The message corresponds to the returned fields: reconstruct the attestation and re-encode.
	recip, _ := hex.DecodeString(got.Attestation.Recipient)
	rebuilt, err := encodeAttestation(attestation{
		CellID:      got.Attestation.CellID,
		Market:      got.Attestation.Market,
		SwapID:      got.Attestation.SwapID,
		Chain:       attestChain(got.Attestation.Chain),
		Recipient:   recip,
		Currency:    got.Attestation.Currency,
		AmountMinor: got.Attestation.AmountMinor,
		SettleSeq:   got.Attestation.SettleSeq,
		IssuedAt:    got.Attestation.IssuedAt,
		Expiry:      got.Attestation.Expiry,
	})
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if hex.EncodeToString(rebuilt) != got.Message {
		t.Fatal("returned message does not match the returned attestation fields")
	}

	// The signed fields are what was asked, cell_id and issued_at are the cell's.
	if got.Attestation.CellID != "sandbox-1" {
		t.Errorf("cell_id = %q", got.Attestation.CellID)
	}
	if got.Attestation.IssuedAt != fixedNow.Unix() {
		t.Errorf("issued_at = %d, want %d", got.Attestation.IssuedAt, fixedNow.Unix())
	}
	if got.Attestation.Expiry != fixedNow.Unix()+3600 {
		t.Errorf("expiry = %d, want %d", got.Attestation.Expiry, fixedNow.Unix()+3600)
	}
	if got.Attestation.SettleSeq != 4242 || got.Attestation.AmountMinor != 1500000000 {
		t.Errorf("settle_seq/amount = %d/%d", got.Attestation.SettleSeq, got.Attestation.AmountMinor)
	}
	if got.PubKey != goldenPubKeyHex {
		t.Errorf("pubkey = %s", got.PubKey)
	}

	// The confirmation read the projection, and the endpoint touched no engine state: nothing was
	// journaled, so the applied sequence is still zero. This is off the ack path by construction.
	if f.history.callCount != 1 || f.history.lastOrder != "ord_1" {
		t.Errorf("OrderFills calls = %d for order %q", f.history.callCount, f.history.lastOrder)
	}
	if applied, _ := f.cell.Applied(); applied != 0 {
		t.Errorf("the engine advanced to %d; the signer must submit no command", applied)
	}
}

// TestAttestationTakesSeqAndMarketFromTheFill: with settle_seq omitted, the cell signs for the
// order's execution and takes the settle seq and the market id FROM the fill, not from the caller,
// which is what lets soladad request an attestation knowing only the order and account.
func TestAttestationTakesSeqAndMarketFromTheFill(t *testing.T) {
	hist := &stubHistory{fills: []HistFill{
		{Seq: 4200, Market: "mkt_9aZ", Account: "acct_1", Order: "ord_1", Qty: 10},
		{Seq: 4242, Market: "mkt_9aZ", Account: "acct_1", Order: "ord_1", Qty: 5},
	}}
	f := newAttestFixture(t, hist, true)
	// A body with no settle_seq and a market the caller does not actually know (a symbol), which
	// the cell must ignore in favour of the fill's own market id.
	body := `{"tenant":"tenant_1","market":"SOL-ADA","order":"ord_1","account":"acct_1","swap_id":"swap_x","chain":"solana","recipient":"abababababababababababababababababababababababababababababababab","currency":"SOL","amount_minor":1000,"ttl_seconds":3600}`
	status, _, respBody := httpDo(t, http.MethodPost, f.admin.URL+"/admin/v1/attestations", f.token, body)
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200, body %s", status, respBody)
	}
	var got signedWire
	if err := json.Unmarshal([]byte(respBody), &got); err != nil {
		t.Fatalf("unmarshal: %v (body %s)", err, respBody)
	}
	if got.Attestation.SettleSeq != 4242 {
		t.Errorf("settle_seq = %d, want the latest fill 4242", got.Attestation.SettleSeq)
	}
	if got.Attestation.Market != "mkt_9aZ" {
		t.Errorf("market = %q, want the fill's market id mkt_9aZ", got.Attestation.Market)
	}
}

// TestAttestationRefusesUnconfirmableFill: no fill at a pinned settle_seq, no fills at all, and a
// fill under another account are each refused, and no signature comes back.
func TestAttestationRefusesUnconfirmableFill(t *testing.T) {
	cases := []struct {
		name  string
		hist  *stubHistory
		body  string
		param string
	}{
		{
			name: "no fill at seq",
			hist: &stubHistory{fills: []HistFill{{Seq: 4200, Market: "SOL-ADA", Account: "acct_1"}}},
			body: attestBody,
		},
		{
			name: "no fills at all",
			hist: &stubHistory{fills: nil},
			body: attestBody,
		},
		{
			name: "fill under another account",
			hist: &stubHistory{fills: []HistFill{{Seq: 4242, Market: "SOL-ADA", Account: "acct_2"}}},
			body: attestBody,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAttestFixture(t, c.hist, true)
			status, _, body := httpDo(t, http.MethodPost, f.admin.URL+"/admin/v1/attestations", f.token, c.body)
			if status != http.StatusNotFound {
				t.Fatalf("status %d, want 404, body %s", status, body)
			}
			if codeOfBody(t, body) != "not_found" {
				t.Fatalf("code = %s, body %s", codeOfBody(t, body), body)
			}
		})
	}
}

// TestAttestationRefusesWithoutProjection: a cell with the key set but no projection configured
// cannot confirm any fill, so it signs nothing.
func TestAttestationRefusesWithoutProjection(t *testing.T) {
	f := newAttestFixture(t, nil, true) // withSigner true, but history nil
	status, _, body := httpDo(t, http.MethodPost, f.admin.URL+"/admin/v1/attestations", f.token, attestBody)
	if status != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500, body %s", status, body)
	}
}

// TestAttestationRefusesNonAdminKey: the attestation route is operator-only, so a trading-shaped
// API key, or any token that is not the operator token, is refused before anything is signed.
func TestAttestationRefusesNonAdminKey(t *testing.T) {
	f := newAttestFixture(t, confirmableFill(), true)
	for _, bearer := range []string{"", "ck_test_" + NewKeyString(false)[8:], "op_wrongtoken"} {
		status, _, body := httpDo(t, http.MethodPost, f.admin.URL+"/admin/v1/attestations", bearer, attestBody)
		if status != http.StatusUnauthorized {
			t.Fatalf("bearer %q: status %d, want 401, body %s", bearer, status, body)
		}
		if codeOfBody(t, body) != "invalid_api_key" {
			t.Fatalf("bearer %q: code %s", bearer, codeOfBody(t, body))
		}
	}
	// A refused request never reached the projection.
	if f.history.callCount != 0 {
		t.Errorf("the projection was read %d times for refused requests", f.history.callCount)
	}
}

// TestAttestationRouteAbsentWithoutKey: with no cell key configured the routes are not served, so
// even a valid operator token gets the admin surface's not_found.
func TestAttestationRouteAbsentWithoutKey(t *testing.T) {
	f := newAttestFixture(t, confirmableFill(), false) // no signer
	status, _, body := httpDo(t, http.MethodPost, f.admin.URL+"/admin/v1/attestations", f.token, attestBody)
	if status != http.StatusNotFound {
		t.Fatalf("status %d, want 404, body %s", status, body)
	}
	if codeOfBody(t, body) != "not_found" {
		t.Fatalf("code = %s", codeOfBody(t, body))
	}
	sc, _, _ := httpDo(t, http.MethodGet, f.admin.URL+"/admin/v1/attestation_key", f.token, "")
	if sc != http.StatusNotFound {
		t.Fatalf("attestation_key status %d, want 404", sc)
	}
	// The signer never even confirmed a fill: the whole feature is off.
	if f.history.callCount != 0 {
		t.Errorf("projection read %d times with the feature off", f.history.callCount)
	}
}

// TestAttestationKeyEndpoint: the pubkey endpoint returns the cell's attestation public key, the
// value an escrow is initialised with.
func TestAttestationKeyEndpoint(t *testing.T) {
	f := newAttestFixture(t, confirmableFill(), true)
	status, _, body := httpDo(t, http.MethodGet, f.admin.URL+"/admin/v1/attestation_key", f.token, "")
	if status != http.StatusOK {
		t.Fatalf("status %d, body %s", status, body)
	}
	var got struct {
		CellID    string `json:"cell_id"`
		Algorithm string `json:"algorithm"`
		PubKey    string `json:"pubkey"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.PubKey != goldenPubKeyHex {
		t.Errorf("pubkey = %s, want %s", got.PubKey, goldenPubKeyHex)
	}
	if got.CellID != "sandbox-1" || got.Algorithm != "ed25519" {
		t.Errorf("cell_id/algorithm = %s/%s", got.CellID, got.Algorithm)
	}
	// The pubkey endpoint is a pure read: it does not touch the projection.
	if f.history.callCount != 0 {
		t.Errorf("the pubkey endpoint read the projection %d times", f.history.callCount)
	}
}

// TestAttestationRejectsMalformedBody: the input validation refuses a missing field, an unknown
// chain and bad recipient hex, each with a 400, before any confirmation or signing.
func TestAttestationRejectsMalformedBody(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing swap_id", `{"tenant":"t","market":"SOL-ADA","order":"ord_1","chain":"solana","recipient":"ab","currency":"SOL","amount_minor":1,"settle_seq":1,"ttl_seconds":60}`},
		{"unknown chain", `{"tenant":"t","market":"SOL-ADA","order":"ord_1","swap_id":"s","chain":"dogecoin","recipient":"ab","currency":"SOL","amount_minor":1,"settle_seq":1,"ttl_seconds":60}`},
		{"bad recipient hex", `{"tenant":"t","market":"SOL-ADA","order":"ord_1","swap_id":"s","chain":"solana","recipient":"zz","currency":"SOL","amount_minor":1,"settle_seq":1,"ttl_seconds":60}`},
		{"no expiry or ttl", `{"tenant":"t","market":"SOL-ADA","order":"ord_1","swap_id":"s","chain":"solana","recipient":"ab","currency":"SOL","amount_minor":1,"settle_seq":1}`},
		{"both expiry and ttl", `{"tenant":"t","market":"SOL-ADA","order":"ord_1","swap_id":"s","chain":"solana","recipient":"ab","currency":"SOL","amount_minor":1,"settle_seq":1,"ttl_seconds":60,"expiry":9999999999}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAttestFixture(t, confirmableFill(), true)
			status, _, body := httpDo(t, http.MethodPost, f.admin.URL+"/admin/v1/attestations", f.token, c.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400, body %s", status, body)
			}
			// Malformed input is refused before the projection is consulted.
			if f.history.callCount != 0 {
				t.Errorf("projection read %d times for a malformed body", f.history.callCount)
			}
		})
	}
}

// TestAttestSignerRejectsBadKey: a key that is neither a seed nor a private key is a construction
// error, the backstop that makes a misconfigured cell refuse to start.
func TestAttestSignerRejectsBadKey(t *testing.T) {
	if _, err := NewAttestSigner("sandbox-1", []byte{1, 2, 3}, nil); err == nil {
		t.Fatal("a 3-byte key was accepted")
	}
	if _, err := NewAttestSigner("", make([]byte, ed25519.SeedSize), nil); err == nil {
		t.Fatal("an empty cell id was accepted")
	}
	// Both the seed form and the full private key form are accepted.
	if _, err := NewAttestSigner("c", make([]byte, ed25519.SeedSize), nil); err != nil {
		t.Fatalf("seed form rejected: %v", err)
	}
	if _, err := NewAttestSigner("c", make([]byte, ed25519.PrivateKeySize), nil); err != nil {
		t.Fatalf("private-key form rejected: %v", err)
	}
}

// codeOfBody pulls the error code out of the house error envelope.
func codeOfBody(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("unmarshal error body: %v (%s)", err, body)
	}
	return e.Error.Code
}
