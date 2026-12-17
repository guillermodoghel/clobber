// Package attest is the keystone of Solada v2 non-custodial settlement: the
// attestation the cell signs and the escrow contracts verify. Its canonical
// byte encoding is the cross-language contract, reproduced identically in Go
// here, in the Solana program (Rust), and in the Cardano validator (Plutus).
// The format is pinned in docs/solada-v2-build-spec.md; this file is its Go
// reference. Implementations reproduce it; nobody edits the wire format
// without coming back to the spec.
//
// The message a cell signs is Encode(a); the signature is ed25519 over those
// bytes. An escrow recomputes Encode from the fields it is shown, verifies the
// signature against the cell public key it was initialized with, checks the
// swap id has not been redeemed and the attestation has not expired, and only
// then releases funds. soladad never holds the cell signing key: it relays
// attestations, it cannot forge them.
package attest

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// Version is the only format version.
const Version uint8 = 1

// Chain identifies the settlement chain inside an attestation. It is a fixed
// wire value, not the string names used elsewhere, because the escrow compares
// a single byte.
type Chain uint8

const (
	ChainSolana  Chain = 1
	ChainCardano Chain = 2
)

// Domain is a constant mixed into every message so a Solada attestation
// signature can never be replayed as some other protocol's message. It is
// SHA-256("solada-attestation-v1"), computed once.
var Domain = sha256.Sum256([]byte("solada-attestation-v1"))

// Attestation is the cell's signed statement that a swap owes a specific
// payout on a specific chain. Field order and widths are the wire format; see
// docs/solada-v2-build-spec.md.
type Attestation struct {
	CellID      string // which cell signed
	Market      string // the pair market symbol
	SwapID      string // the swap being paid; the redemption nonce, paid at most once
	Chain       Chain  // the settlement chain; the escrow refuses another
	Recipient   []byte // destination address, as the chain natively encodes it
	Currency    string // Clobber currency paid, for the audit trail
	AmountMinor uint64 // payout in the CHAIN's minor units (lamports, lovelace)
	SettleSeq   uint64 // journal seq of the fill this settles
	IssuedAt    int64  // unix seconds the cell signed
	Expiry      int64  // unix seconds after which the escrow must refuse it
}

// max sizes bound the variable fields so a malformed attestation cannot claim a
// length the 2-byte prefix could not hold, and so encoders in constrained
// on-chain environments can size buffers.
const maxVar = 0xFFFF

// Encode returns the canonical message bytes that get signed. It is
// deterministic: the same Attestation always produces the same bytes, in Go and
// in every verifier. A field longer than a 2-byte length prefix can hold is an
// error rather than a silent truncation.
func Encode(a Attestation) ([]byte, error) {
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
		if len(f.b) > maxVar {
			return nil, fmt.Errorf("attest: %s is %d bytes, over the %d cap", f.name, len(f.b), maxVar)
		}
	}

	var buf []byte
	buf = append(buf, Version)
	buf = append(buf, Domain[:]...)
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

// Signed is an attestation together with its signature and the public key that
// verifies it: the whole object soladad relays to an escrow.
type Signed struct {
	Attestation Attestation
	PubKey      []byte // ed25519 public key, 32 bytes
	Sig         []byte // ed25519 signature, 64 bytes
}

// Signer holds the cell's private key and produces signed attestations. It
// lives in the cell (gateway), never in soladad: that separation is what makes
// v2 non-custodial rather than "trust the operator with a new key".
type Signer interface {
	Sign(a Attestation) (Signed, error)
}

// KeyPair is the reference Signer, an in-process ed25519 key. Production may
// keep the key in an HSM or behind a quorum; the interface does not care.
type KeyPair struct {
	priv ed25519.PrivateKey
}

// NewKeyPair wraps an ed25519 private key (the 64-byte form).
func NewKeyPair(priv ed25519.PrivateKey) (*KeyPair, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("attest: private key is %d bytes, want %d", len(priv), ed25519.PrivateKeySize)
	}
	return &KeyPair{priv: priv}, nil
}

// Sign encodes the attestation and signs it.
func (k *KeyPair) Sign(a Attestation) (Signed, error) {
	msg, err := Encode(a)
	if err != nil {
		return Signed{}, err
	}
	return Signed{
		Attestation: a,
		PubKey:      append([]byte(nil), k.priv.Public().(ed25519.PublicKey)...),
		Sig:         ed25519.Sign(k.priv, msg),
	}, nil
}

// ErrBadSignature is returned by Verify when the signature does not check out
// against the presented public key and fields.
var ErrBadSignature = errors.New("attest: signature does not verify")

// Verify recomputes the message from the signed attestation's fields and checks
// the signature under its public key. It is the Go mirror of what each escrow
// does on chain: the same recomputation, so a Go test and a contract agree bit
// for bit. It checks ONLY the signature and encoding; the redeemed-set, expiry
// and chain-match checks are the escrow's, because those need on-chain state or
// the escrow's own identity.
func Verify(s Signed) error {
	if len(s.PubKey) != ed25519.PublicKeySize || len(s.Sig) != ed25519.SignatureSize {
		return ErrBadSignature
	}
	if s.Attestation.Version() != Version {
		return fmt.Errorf("attest: version %d, want %d", s.Attestation.Version(), Version)
	}
	msg, err := Encode(s.Attestation)
	if err != nil {
		return err
	}
	if !ed25519.Verify(s.PubKey, msg, s.Sig) {
		return ErrBadSignature
	}
	return nil
}

// Version reports the format version an attestation is encoded under. It exists
// so Verify can reject an unknown version before touching the bytes; the field
// is a constant today and this keeps the check honest if that changes.
func (Attestation) Version() uint8 { return Version }
