package attest

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// DomainSeed is the preimage hashed into Domain. It is exposed so a reader can
// see, and a verifier in another language can recompute, that
// Domain == SHA-256(DomainSeed) without reaching into this package's internals.
const DomainSeed = "solada-attestation-v1"

// Message is an alias for Encode. Escrow clients read more clearly as
// "the message the cell signed" than as "encode the attestation"; the bytes are
// identical.
func Message(a Attestation) ([]byte, error) { return Encode(a) }

// Decode errors. They are distinct so a caller (and a test) can tell a
// structurally short buffer from a value the format forbids.
var (
	// ErrTruncated means the buffer ended before a field was fully read, or a
	// length prefix claimed more bytes than remain. This is the "length prefix
	// that overruns" case.
	ErrTruncated = errors.New("attest: message truncated")
	// ErrTrailingBytes means the attestation decoded cleanly but bytes remain
	// after it. A canonical message has no slack; Decode is strict about it.
	ErrTrailingBytes = errors.New("attest: trailing bytes after attestation")
	// ErrBadVersion means the leading version byte is not Version.
	ErrBadVersion = errors.New("attest: unsupported version")
	// ErrBadDomain means the 32 domain bytes are not Domain, so this message was
	// not built for this protocol.
	ErrBadDomain = errors.New("attest: domain mismatch")
)

// Decode is the strict inverse of Encode. It reproduces the Attestation from a
// canonical message and rejects anything Encode would never emit: a wrong
// version, a wrong domain, a length prefix that overruns the buffer, or trailing
// bytes past the last field. Encode(Decode(b)) equals b for every b Decode
// accepts. It intentionally does not range-check chain: Encode does not either,
// so the pair stays a true inverse; the escrow enforces its own chain match.
func Decode(msg []byte) (Attestation, error) {
	d := decoder{buf: msg}
	var a Attestation

	ver, err := d.u8()
	if err != nil {
		return Attestation{}, err
	}
	if ver != Version {
		return Attestation{}, fmt.Errorf("%w: %d, want %d", ErrBadVersion, ver, Version)
	}

	dom, err := d.take(len(Domain))
	if err != nil {
		return Attestation{}, err
	}
	if !bytes.Equal(dom, Domain[:]) {
		return Attestation{}, ErrBadDomain
	}

	cellID, err := d.varField()
	if err != nil {
		return Attestation{}, err
	}
	a.CellID = string(cellID)

	market, err := d.varField()
	if err != nil {
		return Attestation{}, err
	}
	a.Market = string(market)

	swapID, err := d.varField()
	if err != nil {
		return Attestation{}, err
	}
	a.SwapID = string(swapID)

	chain, err := d.u8()
	if err != nil {
		return Attestation{}, err
	}
	a.Chain = Chain(chain)

	recipient, err := d.varField()
	if err != nil {
		return Attestation{}, err
	}
	// Copy: the field aliases the input buffer otherwise. append(nil, empty...)
	// yields nil for a zero-length recipient, matching the common nil case.
	a.Recipient = append([]byte(nil), recipient...)

	currency, err := d.varField()
	if err != nil {
		return Attestation{}, err
	}
	a.Currency = string(currency)

	amount, err := d.u64()
	if err != nil {
		return Attestation{}, err
	}
	a.AmountMinor = amount

	seq, err := d.u64()
	if err != nil {
		return Attestation{}, err
	}
	a.SettleSeq = seq

	issued, err := d.u64()
	if err != nil {
		return Attestation{}, err
	}
	a.IssuedAt = int64(issued)

	expiry, err := d.u64()
	if err != nil {
		return Attestation{}, err
	}
	a.Expiry = int64(expiry)

	if d.pos != len(d.buf) {
		return Attestation{}, ErrTrailingBytes
	}
	return a, nil
}

// decoder is a forward-only cursor over the message bytes. Every read is bounds
// checked, so an overrunning length prefix surfaces as ErrTruncated rather than
// a panic.
type decoder struct {
	buf []byte
	pos int
}

func (d *decoder) take(n int) ([]byte, error) {
	if n < 0 || d.pos+n > len(d.buf) {
		return nil, ErrTruncated
	}
	b := d.buf[d.pos : d.pos+n]
	d.pos += n
	return b, nil
}

func (d *decoder) u8() (uint8, error) {
	b, err := d.take(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (d *decoder) u64() (uint64, error) {
	b, err := d.take(8)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b), nil
}

// varField reads a 2-byte big-endian length prefix and then exactly that many
// bytes. A prefix larger than the bytes that remain is ErrTruncated.
func (d *decoder) varField() ([]byte, error) {
	lb, err := d.take(2)
	if err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(lb))
	return d.take(n)
}
