package swap

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/clobberhq/clobber/solada/attest"
)

// HTTPAttestationClient is the thin real AttestationClient: it asks clobberd's
// admin attestation endpoint (P5) for a cell-signed attestation over an
// AttestationRequest and returns the attest.Signed it gets back. It holds no
// signing key, which is the whole point of v2: the cell signs gateway-side and
// soladad only relays.
//
// The endpoint is admin-key only and off the ack path, so it lives on clobberd's
// admin listener, addressed by BaseURL (which is NOT the public gateway URL the
// rest of soladad talks to). The request and response JSON below match what
// gateway/attestation.go decodes and returns: the simplified P5 endpoint that
// RESOLVES the fill from the order, so the client sends the order, the account
// and the swap id (to confirm the fill) plus the payout facts (chain, recipient,
// currency, amount, ttl), and the cell derives the market and the settle seq
// from the fill it finds. Recipient bytes travel as hex (the house encoding);
// the chain travels by its spelling ("solana"/"cardano"). This is the one file
// reconciliation touches.
type HTTPAttestationClient struct {
	// BaseURL is clobberd's admin listener, e.g. http://127.0.0.1:8090. The
	// attestation endpoint is BaseURL + Path.
	BaseURL string
	// AdminKey authenticates to the admin endpoint, the operator token soladad
	// already carries, sent as a Bearer token like the rest of the Clobber API.
	AdminKey string
	// Path is the admin endpoint, "/admin/v1/attestations" by default.
	Path string
	// HTTP is the transport; nil uses a client with a short timeout.
	HTTP *http.Client
}

// NewHTTPAttestationClient builds a client against an admin listener base URL and
// an admin key. The default endpoint is POST /admin/v1/attestations.
func NewHTTPAttestationClient(baseURL, adminKey string) *HTTPAttestationClient {
	return &HTTPAttestationClient{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		AdminKey: adminKey,
		Path:     "/admin/v1/attestations",
		HTTP:     &http.Client{Timeout: 15 * time.Second},
	}
}

// attestRequestBody is the JSON soladad sends, matching gateway/attestation.go's
// attestRequest. The fields split in two: the ones that confirm the fill against
// the cell's own record (tenant, order, account), never signed, and the ones
// that become the signed attestation (swap_id, chain, recipient, currency,
// amount_minor, and the ttl the cell turns into issued_at and expiry). Recipient
// is hex with recipient_encoding "hex". market and settle_seq are deliberately
// NOT sent: the simplified cell derives both from the fill it resolves off the
// order.
type attestRequestBody struct {
	Tenant            string `json:"tenant"`
	Order             string `json:"order"`
	Account           string `json:"account,omitempty"`
	SwapID            string `json:"swap_id"`
	Chain             string `json:"chain"`
	Recipient         string `json:"recipient"`
	RecipientEncoding string `json:"recipient_encoding"`
	Currency          string `json:"currency"`
	AmountMinor       uint64 `json:"amount_minor"`
	TTLSeconds        int64  `json:"ttl_seconds"`
}

// attestResponseBody is the JSON the signer returns, matching
// gateway/attestation.go's signedWire: the full attestation it signed (with the
// market and settle_seq the cell derived), plus the public key and signature,
// each as hex. message is the canonical signed bytes in hex, redundant with the
// fields and only cross-checked against them.
type attestResponseBody struct {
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

// attestChainName maps the attestation's one-byte wire chain onto the spelling
// the admin endpoint expects ("solana"/"cardano"). The cell binds the chain byte
// into the signature; the wire carries the name and the cell resolves it back.
func attestChainName(c attest.Chain) (string, error) {
	switch c {
	case attest.ChainSolana:
		return "solana", nil
	case attest.ChainCardano:
		return "cardano", nil
	default:
		return "", fmt.Errorf("attest: no chain name for wire value %d", c)
	}
}

// Attest posts the request to the admin endpoint and rebuilds the attest.Signed
// from the response. It does not re-sign or verify (Verify is the escrow's job
// at submit); it only decodes what the cell produced.
func (c *HTTPAttestationClient) Attest(ctx context.Context, req AttestationRequest) (attest.Signed, error) {
	chainName, err := attestChainName(req.Chain)
	if err != nil {
		return attest.Signed{}, err
	}
	body, err := json.Marshal(attestRequestBody{
		Tenant:            req.Tenant,
		Order:             req.Order,
		Account:           req.Account,
		SwapID:            req.SwapID,
		Chain:             chainName,
		Recipient:         hex.EncodeToString(req.Recipient),
		RecipientEncoding: "hex",
		Currency:          req.Currency,
		AmountMinor:       req.AmountMinor,
		TTLSeconds:        int64(req.TTL / time.Second),
	})
	if err != nil {
		return attest.Signed{}, fmt.Errorf("attest: encoding request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+c.Path, bytes.NewReader(body))
	if err != nil {
		return attest.Signed{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.AdminKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return attest.Signed{}, fmt.Errorf("attest: requesting attestation: %w", err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return attest.Signed{}, fmt.Errorf("attest: reading response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return attest.Signed{}, fmt.Errorf("attest: signer returned %d: %s", resp.StatusCode, strings.TrimSpace(string(payload)))
	}

	var out attestResponseBody
	if err := json.Unmarshal(payload, &out); err != nil {
		return attest.Signed{}, fmt.Errorf("attest: decoding response: %w", err)
	}
	recipient, err := hex.DecodeString(out.Attestation.Recipient)
	if err != nil {
		return attest.Signed{}, fmt.Errorf("attest: decoding recipient: %w", err)
	}
	pub, err := hex.DecodeString(out.PubKey)
	if err != nil {
		return attest.Signed{}, fmt.Errorf("attest: decoding pubkey: %w", err)
	}
	sig, err := hex.DecodeString(out.Signature)
	if err != nil {
		return attest.Signed{}, fmt.Errorf("attest: decoding signature: %w", err)
	}
	return attest.Signed{
		Attestation: attest.Attestation{
			CellID:      out.Attestation.CellID,
			Market:      out.Attestation.Market,
			SwapID:      out.Attestation.SwapID,
			Chain:       attest.Chain(out.Attestation.Chain),
			Recipient:   recipient,
			Currency:    out.Attestation.Currency,
			AmountMinor: out.Attestation.AmountMinor,
			SettleSeq:   out.Attestation.SettleSeq,
			IssuedAt:    out.Attestation.IssuedAt,
			Expiry:      out.Attestation.Expiry,
		},
		PubKey: pub,
		Sig:    sig,
	}, nil
}

// Compile time proof the HTTP client is the interface soladad wires.
var _ AttestationClient = (*HTTPAttestationClient)(nil)
