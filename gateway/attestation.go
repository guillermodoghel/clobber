package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// The cell attestation signer: the trust anchor of Solada v2 non-custodial settlement. v2 turns a
// tenant's custodial vault into an on-chain escrow that releases a payout only when shown an
// attestation signed by THIS cell's key, naming (market, swap id, recipient, amount, seq). The
// signing key lives here, in the cell (clobberd/gateway), separate from soladad, which is the
// operator: if soladad held the key it could forge a payout, and v2 would buy nothing. So the cell
// signs, and it refuses to sign for a payout it cannot justify against its OWN record of the fill.
//
// This is off the ack path: it is an operator-only admin endpoint that reads the query projection
// and signs. It submits no command, touches no engine state, and cannot change the deterministic
// state machine. The engine stays byte-identical; this is a gateway-edge capability.
//
// The signed bytes are the canonical attestation format pinned in docs/solada-v2-build-spec.md and
// in solada/attest/attest.go (the Go reference). This file REPRODUCES that format rather than
// importing solada/attest: solada is a separate Go module whose dependency closure (solana-go)
// drags the core binary's own dependencies forward (it forces golang.org/x/sys up two years of
// releases via MVS), which is exactly the hot-path bloat the build contract forbids. The format is
// tiny and pinned, so the cell is simply another conforming implementation of it, the same way the
// Rust and Plutus verifiers are. attestation_test.go freezes a golden vector produced by the REAL
// attest package: any drift from the canonical bytes breaks the test. Nobody edits the wire format
// here without coming back to the spec.

// attestVersion is the only attestation format version. Mirrors attest.Version.
const attestVersion uint8 = 1

// attestChain is the settlement chain byte inside an attestation. Mirrors attest.Chain: the escrow
// compares a single byte, so these are fixed wire values, not the string names used elsewhere.
type attestChain uint8

const (
	attestChainSolana  attestChain = 1
	attestChainCardano attestChain = 2
)

// attestChainOf maps the wire spelling to the chain byte. The escrow refuses an attestation for
// another chain, so the caller names the chain and the cell binds it into the signature.
func attestChainOf(s string) (attestChain, bool) {
	switch s {
	case "solana":
		return attestChainSolana, true
	case "cardano":
		return attestChainCardano, true
	}
	return 0, false
}

// attestDomain is SHA-256("solada-attestation-v1"), a constant mixed into every message so a Solada
// attestation signature can never be replayed as some other protocol's message. Mirrors
// attest.Domain, computed the same way.
var attestDomain = sha256.Sum256([]byte("solada-attestation-v1"))

// attestMaxVar bounds every variable-length field: a 2-byte length prefix cannot describe more.
// Mirrors attest.maxVar.
const attestMaxVar = 0xFFFF

// attestation is the cell's statement that a swap owes a specific payout on a specific chain. Field
// order and widths ARE the wire format; see docs/solada-v2-build-spec.md. Mirrors
// attest.Attestation.
type attestation struct {
	CellID      string
	Market      string
	SwapID      string
	Chain       attestChain
	Recipient   []byte
	Currency    string
	AmountMinor uint64
	SettleSeq   uint64
	IssuedAt    int64
	Expiry      int64
}

// encodeAttestation returns the canonical message bytes that get signed. Deterministic: the same
// attestation always produces the same bytes, here and in every verifier. This is a byte-for-byte
// reproduction of attest.Encode; the fields are concatenated in order, fixed-width integers as
// big-endian bytes, variable fields as a 2-byte big-endian length prefix followed by the bytes.
func encodeAttestation(a attestation) ([]byte, error) {
	for _, f := range []struct {
		name string
		b    []byte
	}{
		{"cell_id", []byte(a.CellID)},
		{"market", []byte(a.Market)},
		{"swap_id", []byte(a.SwapID)},
		{"recipient", a.Recipient},
		{"currency", []byte(a.Currency)},
	} {
		if len(f.b) > attestMaxVar {
			return nil, fmt.Errorf("attestation: %s is %d bytes, over the %d cap", f.name, len(f.b), attestMaxVar)
		}
	}

	var buf []byte
	buf = append(buf, attestVersion)
	buf = append(buf, attestDomain[:]...)
	putVar := func(b []byte) {
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(len(b)))
		buf = append(buf, l[:]...)
		buf = append(buf, b...)
	}
	putU64 := func(v uint64) {
		var x [8]byte
		binary.BigEndian.PutUint64(x[:], v)
		buf = append(buf, x[:]...)
	}
	putVar([]byte(a.CellID))
	putVar([]byte(a.Market))
	putVar([]byte(a.SwapID))
	buf = append(buf, byte(a.Chain))
	putVar(a.Recipient)
	putVar([]byte(a.Currency))
	putU64(a.AmountMinor)
	putU64(a.SettleSeq)
	putU64(uint64(a.IssuedAt))
	putU64(uint64(a.Expiry))
	return buf, nil
}

// AttestSigner holds the cell's attestation signing key and the projection it justifies signatures
// against. It is constructed only when a cell key is configured; without one the admin surface
// serves no attestation routes at all (v2 off, zero behaviour change).
//
// The private key never leaves this process and is never journaled: this is a gateway-edge secret,
// like the operator token, not part of the deterministic engine state.
type AttestSigner struct {
	cellID  string
	priv    ed25519.PrivateKey
	pub     ed25519.PublicKey
	history History // the query side; nil means no fill can be confirmed, so nothing is signed
	// now is the gateway clock. The gateway MAY read time (issued_at is stamped here); the engine
	// may not. Injectable so a test can pin issued_at.
	now func() time.Time
}

// NewAttestSigner wraps a cell ed25519 signing key. It accepts either the 32-byte seed or the
// 64-byte private key, the two forms ed25519 keys travel in, and derives the public key once. A
// wrong-length key is a construction error, the backstop that makes a misconfigured cell refuse to
// start rather than serve an unusable signer. history may be nil: the public-key route still works
// (an escrow can be initialised before the projection is wired), but signing refuses until a
// projection is present to confirm fills against.
func NewAttestSigner(cellID string, key []byte, history History) (*AttestSigner, error) {
	var priv ed25519.PrivateKey
	switch len(key) {
	case ed25519.SeedSize:
		priv = ed25519.NewKeyFromSeed(key)
	case ed25519.PrivateKeySize:
		priv = ed25519.PrivateKey(append([]byte(nil), key...))
	default:
		return nil, fmt.Errorf("gateway: attestation key is %d bytes, want a %d-byte seed or %d-byte private key",
			len(key), ed25519.SeedSize, ed25519.PrivateKeySize)
	}
	if cellID == "" {
		return nil, fmt.Errorf("gateway: an attestation signer needs a cell id to name itself in every attestation")
	}
	return &AttestSigner{
		cellID:  cellID,
		priv:    priv,
		pub:     priv.Public().(ed25519.PublicKey),
		history: history,
		now:     time.Now,
	}, nil
}

// attestRequest is the wire body of POST /admin/v1/attestations. The fields split in two: the ones
// that become the signed attestation (market, swap_id, chain, recipient, currency, amount_minor,
// settle_seq, and the expiry), and the ones used ONLY to confirm the fill against the cell's record
// (tenant, order, account), which are never signed.
type attestRequest struct {
	Tenant            string `json:"tenant"`
	Market            string `json:"market"`
	Order             string `json:"order"`
	Account           string `json:"account,omitempty"`
	SwapID            string `json:"swap_id"`
	Chain             string `json:"chain"`
	Recipient         string `json:"recipient"`
	RecipientEncoding string `json:"recipient_encoding,omitempty"` // "hex" (default) or "base64"
	Currency          string `json:"currency"`
	AmountMinor       uint64 `json:"amount_minor"`
	SettleSeq         uint64 `json:"settle_seq"`
	TTLSeconds        int64  `json:"ttl_seconds,omitempty"`
	Expiry            int64  `json:"expiry,omitempty"`
}

// attestationWire renders an attestation for JSON. Bytes travel as hex (the house encoding); the
// chain travels as its wire byte, the value the escrow compares. P6 hex-decodes recipient and
// reconstructs attest.Attestation from these fields.
type attestationWire struct {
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
}

// signedWire is the response: the attestation fields plus the public key and the signature, the
// whole object soladad relays to an escrow. message is the canonical signed bytes in hex, a
// convenience for cross-checking against the on-chain verifier; it is redundant with the fields.
type signedWire struct {
	Attestation attestationWire `json:"attestation"`
	PubKey      string          `json:"pubkey"`
	Signature   string          `json:"signature"`
	Message     string          `json:"message"`
}

// signAttestation confirms a fill against the cell's own record and, only then, signs an
// attestation for it. This handler is the whole point of P5: the cell attests only what happened.
//
// What it checks before signing, and where it reads it from:
//
//  1. A projection is configured. The per-execution fill history lives on the query side
//     (the History seam), not in the engine, which keeps only aggregates. No projection, no
//     confirmable fill, so the cell refuses rather than sign something it cannot justify.
//  2. The order actually filled at settle_seq. It reads the order's executions with
//     History.OrderFills (the same read that fills the GET /orders/{id} fills array, tenant-scoped
//     so tenant A can never confirm tenant B's fill) and requires an execution whose market seq
//     equals settle_seq. settle_seq is the deterministic anchor: a fill event's per-market seq,
//     assigned by the engine, byte-identical across a replay.
//  3. That execution is in the market the attestation names, and, when the request pins an
//     account, belongs to it.
//
// What it does NOT independently verify: amount_minor is in the CHAIN's minor units (lamports,
// lovelace), a conversion from the Clobber fill that depends on per-chain scales this edge does not
// hold; that arithmetic is soladad's (solada/swap), and the mainnet audit gate covers its economic
// correctness. The cell binds amount_minor, recipient, chain and expiry into the signed bytes so
// the escrow enforces EXACTLY those values and, by swap_id, pays them at most once; the cell's own
// contribution is proving the fill behind the payout is real. This is the conservative split: the
// operator can no longer fabricate a payout for a fill that never happened, which is the property
// v2 exists to buy. If confirmation is only partial (projection lagging, fill not yet projected),
// the cell refuses; the payout is retried once the projection catches up.
func (as *AttestSigner) signAttestation(w http.ResponseWriter, r *http.Request) {
	var req attestRequest
	if _, ok := decode(w, r, &req); !ok {
		return
	}

	// Field validation: a body the cell cannot turn into a well-formed attestation is a 400.
	for _, f := range []struct {
		name string
		val  string
	}{
		{"tenant", req.Tenant},
		{"order", req.Order},
		{"swap_id", req.SwapID},
		{"currency", req.Currency},
		{"recipient", req.Recipient},
	} {
		if f.val == "" {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"%s is required", f.name).WithParam(f.name))
			return
		}
	}
	chain, ok := attestChainOf(req.Chain)
	if !ok {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"chain must be solana or cardano").WithParam("chain"))
		return
	}
	recipient, err := decodeRecipient(req.Recipient, req.RecipientEncoding)
	if err != nil {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"recipient must be %s bytes: %v", recipientEncodingName(req.RecipientEncoding), err).WithParam("recipient"))
		return
	}
	if len(recipient) == 0 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"recipient decodes to no bytes; the escrow has nobody to pay").WithParam("recipient"))
		return
	}
	if req.AmountMinor == 0 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"amount_minor must be positive").WithParam("amount_minor"))
		return
	}

	// Expiry: exactly one of expiry (absolute) or ttl_seconds (relative). issued_at comes from the
	// gateway clock; the engine never reads time, but this edge may.
	issuedAt := as.now().Unix()
	var expiry int64
	switch {
	case req.Expiry != 0 && req.TTLSeconds != 0:
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"send expiry or ttl_seconds, not both").WithParam("expiry"))
		return
	case req.Expiry != 0:
		expiry = req.Expiry
	case req.TTLSeconds > 0:
		expiry = issuedAt + req.TTLSeconds
	default:
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"send an expiry (unix seconds) or a positive ttl_seconds").WithParam("ttl_seconds"))
		return
	}
	if expiry <= issuedAt {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"expiry is already past; the escrow would refuse it").WithParam("expiry"))
		return
	}

	// The confirmation: the cell attests only a fill it can find in its own record, and takes the
	// settle seq and the market id FROM that fill, so what it signs is what happened, not what the
	// caller claimed. The caller passes the order and account; market and settle_seq are advisory.
	fill, err := as.resolveFill(r.Context(), engine.TenantID(req.Tenant),
		engine.OrderID(req.Order), engine.AccountID(req.Account), req.SettleSeq)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	att := attestation{
		CellID:      as.cellID,
		Market:      string(fill.Market),
		SwapID:      req.SwapID,
		Chain:       chain,
		Recipient:   recipient,
		Currency:    req.Currency,
		AmountMinor: req.AmountMinor,
		SettleSeq:   fill.Seq,
		IssuedAt:    issuedAt,
		Expiry:      expiry,
	}
	msg, err := encodeAttestation(att)
	if err != nil {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest, "%v", err))
		return
	}
	sig := ed25519.Sign(as.priv, msg)

	WriteJSON(w, http.StatusOK, signedWire{
		Attestation: attestationWire{
			Version:     attestVersion,
			CellID:      att.CellID,
			Market:      att.Market,
			SwapID:      att.SwapID,
			Chain:       uint8(att.Chain),
			Recipient:   hex.EncodeToString(att.Recipient),
			Currency:    att.Currency,
			AmountMinor: att.AmountMinor,
			SettleSeq:   att.SettleSeq,
			IssuedAt:    att.IssuedAt,
			Expiry:      att.Expiry,
		},
		PubKey:    hex.EncodeToString(as.pub),
		Signature: hex.EncodeToString(sig),
		Message:   hex.EncodeToString(msg),
	})
}

// resolveFill confirms the cell has a record of the order's execution and returns the fill the
// attestation settles: its per-market seq and its market id, both taken from the cell's own
// projection so the caller never has to know either. The order is the authority (a fill belongs
// to exactly one order in one market), so a caller passes the order and the account and gets a
// correct attestation back; it need not know the internal market id or the projection's fill seq,
// which are not the order's own seq and are not surfaced on the API. A caller MAY pin a specific
// settle_seq (an older, exact-fill contract); zero means "the order's execution", and with more
// than one fill the most recent is the settle anchor.
func (as *AttestSigner) resolveFill(ctx context.Context, tenant engine.TenantID, order engine.OrderID, account engine.AccountID, settleSeq uint64) (HistFill, error) {
	if as.history == nil {
		// The projection holds the per-execution history; the engine keeps only aggregates. Without
		// it the cell cannot confirm a specific fill, so it signs nothing. This is an operator
		// configuration gap (the cell key is set but no projection is wired), reported as such.
		return HistFill{}, errors.New(errors.CodeInternal,
			"this cell has no query projection configured, so it cannot confirm the fill behind a payout")
	}
	fills, err := as.history.OrderFills(ctx, tenant, order)
	if err != nil {
		// A projection error is not a confirmation. Refuse rather than sign something unverifiable.
		return HistFill{}, errors.New(errors.CodeInternal, "the fill could not be confirmed against the projection")
	}
	var chosen *HistFill
	for i := range fills {
		f := fills[i]
		if account != "" && f.Account != account {
			continue
		}
		if settleSeq != 0 {
			if f.Seq == settleSeq {
				chosen = &fills[i]
				break
			}
			continue
		}
		chosen = &fills[i] // fills are oldest first; keep walking so the last wins
	}
	if chosen == nil {
		if settleSeq != 0 {
			return HistFill{}, errors.New(errors.CodeNotFound,
				"no execution of order %s at settle_seq %d for that account; the cell has no fill to attest",
				order, settleSeq).WithParam("settle_seq")
		}
		return HistFill{}, errors.New(errors.CodeNotFound,
			"no execution of order %s for that account; the cell has no fill to attest", order).WithParam("order")
	}
	return *chosen, nil
}

// attestationKey answers GET /admin/v1/attestation_key: the cell's attestation public key, so an
// escrow can be initialised to verify against it. The public key is not a secret; it rides the
// admin listener behind the operator token only to keep one operator surface, the way /metrics
// does.
func (as *AttestSigner) attestationKey(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, struct {
		CellID    string `json:"cell_id"`
		Algorithm string `json:"algorithm"`
		PubKey    string `json:"pubkey"`
	}{
		CellID:    as.cellID,
		Algorithm: "ed25519",
		PubKey:    hex.EncodeToString(as.pub),
	})
}

// decodeRecipient turns the request's recipient string into the raw address bytes the chain
// encodes natively. hex is the default (the house encoding); base64 is offered because a Cardano
// address or a raw Solana pubkey is sometimes handed around that way.
func decodeRecipient(s, encoding string) ([]byte, error) {
	switch encoding {
	case "", "hex":
		return hex.DecodeString(s)
	case "base64":
		return base64.StdEncoding.DecodeString(s)
	default:
		return nil, fmt.Errorf("recipient_encoding must be hex or base64")
	}
}

func recipientEncodingName(encoding string) string {
	if encoding == "base64" {
		return "base64"
	}
	return "hex"
}
