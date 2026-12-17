package cardanosign

import (
	"fmt"
	"strings"
)

// This file classifies a Cardano address by the payment credential in its
// header byte, and refuses the addresses the corridor must never pay.
//
// Why it exists: a payout to an address whose PAYMENT credential is a script
// can be permanently locked. A script can require a datum, a redeemer, or a
// signature the payout transaction does not carry, and the corridor has no way
// to know what a given script wants. Exchanges refuse withdrawals to script
// addresses for exactly this reason, and so does the corridor.
//
// The shape of a Shelley address (CIP-19) is one header byte followed by the
// credential bytes. The header packs two nibbles:
//
//	bits 7..4  address type
//	bits 3..0  network id (0 testnet, 1 mainnet)
//
// The address types, and whether each carries a KEY payment credential (safe)
// or a SCRIPT payment credential (refused):
//
//	type  0  base       payment key,    stake key      payment = key
//	type  1  base       payment script, stake key      payment = script
//	type  2  base       payment key,    stake script   payment = key
//	type  3  base       payment script, stake script   payment = script
//	type  4  pointer    payment key,    pointer        payment = key
//	type  5  pointer    payment script, pointer        payment = script
//	type  6  enterprise payment key                    payment = key
//	type  7  enterprise payment script                 payment = script
//	type  8  byron      (legacy bootstrap)             refused, base58 not bech32
//	type 14  reward     stake key                      no payment part, refused
//	type 15  reward     stake script                   no payment part, refused
//
// Across types 0..7 the low bit of the address type tells the whole story: an
// odd type has a script payment credential, an even type has a key payment
// credential. Everything else (byron, reward, undefined types, anything that
// does not decode) is refused conservatively: the corridor pays only addresses
// it can prove are safe.

// PaymentCredential is the kind of credential that locks the payment part of an
// address, the thing that has to authorize spending funds paid there.
type PaymentCredential int

const (
	// PaymentCredentialUnknown is an address this package will not classify: a
	// byron/legacy address, a reward (stake) address that has no payment part,
	// an undefined header type, or anything that does not decode as bech32.
	PaymentCredentialUnknown PaymentCredential = iota
	// PaymentCredentialKey is a key hash payment credential: a signature spends
	// it. Safe to pay.
	PaymentCredentialKey
	// PaymentCredentialScript is a script payment credential: a script governs
	// spending, and the corridor cannot know what that script requires. Refused.
	PaymentCredentialScript
)

// String renders the credential kind for logs and errors.
func (p PaymentCredential) String() string {
	switch p {
	case PaymentCredentialKey:
		return "key"
	case PaymentCredentialScript:
		return "script"
	default:
		return "unknown"
	}
}

// addressError is a payout-address rejection that also names the API error code
// the gateway should surface. The orchestrator refuses a bad address at swap
// creation by reading Code() off the error, so it can produce a precise refusal
// without importing this package.
type addressError struct {
	code string
	msg  string
}

func (e *addressError) Error() string { return e.msg }

// Code is the machine-readable API error code the gateway raises for this
// rejection.
func (e *addressError) Code() string { return e.code }

// ErrScriptAddress is returned for an address whose PAYMENT credential is a
// script. A payout there can be permanently locked, so the corridor refuses it.
// It carries the API error code the creation path surfaces.
var ErrScriptAddress error = &addressError{
	code: "script_address",
	msg:  "this Cardano address is a script address; payouts to script addresses are refused because funds can be permanently locked",
}

// minPaymentAddressLen is one header byte plus a 28 byte payment credential.
// Every payment-bearing Shelley address is at least this long; a shorter
// payload is malformed and refused.
const minPaymentAddressLen = 1 + keyHashSize

// ClassifyPaymentCredential decodes a bech32 Cardano address and reports what
// kind of credential locks its payment part, by reading the address header
// byte. It returns PaymentCredentialUnknown with an error for byron/legacy
// addresses, reward addresses (which have no payment part), undefined header
// types, and anything that does not decode.
func ClassifyPaymentCredential(addr string) (PaymentCredential, error) {
	_, raw, err := bech32Decode(strings.TrimSpace(addr))
	if err != nil {
		return PaymentCredentialUnknown, fmt.Errorf("cardanosign: address %q: %w", addr, err)
	}
	if len(raw) < 1 {
		return PaymentCredentialUnknown, fmt.Errorf("cardanosign: address %q: empty payload", addr)
	}
	header := raw[0]
	addrType := header >> 4
	netID := header & 0x0f
	if netID > 1 {
		return PaymentCredentialUnknown, fmt.Errorf("cardanosign: address %q: unknown network id %d", addr, netID)
	}
	switch addrType {
	case 0, 1, 2, 3, 4, 5, 6, 7:
		// The payment addresses. The low bit of the type is the payment
		// credential: odd is a script, even is a key.
		if len(raw) < minPaymentAddressLen {
			return PaymentCredentialUnknown, fmt.Errorf("cardanosign: address %q: %d bytes, too short for a payment address", addr, len(raw))
		}
		if addrType&1 == 1 {
			return PaymentCredentialScript, nil
		}
		return PaymentCredentialKey, nil
	case 8:
		return PaymentCredentialUnknown, fmt.Errorf("cardanosign: address %q is a byron/legacy address, refused", addr)
	case 14, 15:
		return PaymentCredentialUnknown, fmt.Errorf("cardanosign: address %q is a reward (stake) address, which has no payment credential", addr)
	default:
		return PaymentCredentialUnknown, fmt.Errorf("cardanosign: address %q has unknown header type %d", addr, addrType)
	}
}

// EnsurePayable returns nil only for an address the corridor can safely pay: a
// well-formed Shelley address whose payment credential is a key. It returns
// ErrScriptAddress for a script payment credential, and a decode or classify
// error for anything else, so the caller refuses conservatively.
func EnsurePayable(addr string) error {
	kind, err := ClassifyPaymentCredential(addr)
	if err != nil {
		return err
	}
	if kind != PaymentCredentialKey {
		return ErrScriptAddress
	}
	return nil
}
