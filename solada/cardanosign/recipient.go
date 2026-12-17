package cardanosign

import (
	"fmt"
	"strings"
)

// This file is the Cardano side of the v2 non-custodial escrow seam: turning a
// user's bech32 payout address into the raw recipient bytes the cell attests and
// the escrow validator reconstructs. It decodes only; it never touches the
// network.

// RecipientBytes turns a bech32 Cardano payment address into the raw CIP-19
// enterprise address bytes the v2 escrow attestation carries: a one-byte header
// (type 6 enterprise, the address's own network id) followed by the 28-byte
// payment key hash, with any stake part dropped. This is exactly the shape the
// escrow validator reconstructs and compares against the signed recipient, and
// the shape the payout sidecar requires (a 29-byte address whose header is 0x60
// on testnet); see onchain/cardano-escrow/README.md.
//
// It refuses what the corridor must never pay: a script payment credential
// (funds there can be permanently locked, the same conservative rule
// EnsurePayable applies), and a byron, reward or malformed address. On a base
// address (payment key plus a stake part) it keeps only the payment key hash and
// returns the enterprise form the escrow can match, which the same key controls.
func RecipientBytes(addr string) ([]byte, error) {
	_, raw, err := bech32Decode(strings.TrimSpace(addr))
	if err != nil {
		return nil, fmt.Errorf("cardanosign: recipient address %q: %w", addr, err)
	}
	if len(raw) < minPaymentAddressLen {
		return nil, fmt.Errorf("cardanosign: recipient address %q: %d bytes, too short for a payment address", addr, len(raw))
	}
	header := raw[0]
	addrType := header >> 4
	netID := header & 0x0f
	if netID > 1 {
		return nil, fmt.Errorf("cardanosign: recipient address %q: unknown network id %d", addr, netID)
	}
	if addrType > 7 {
		// byron (8), reward (14, 15) or an undefined type: no key payment part.
		return nil, fmt.Errorf("cardanosign: recipient address %q is not a Shelley payment address", addr)
	}
	if addrType&1 == 1 {
		// Odd payment types (1, 3, 5, 7) carry a script payment credential.
		return nil, ErrScriptAddress
	}
	keyHash := raw[1 : 1+keyHashSize]
	out := make([]byte, 0, 1+keyHashSize)
	out = append(out, 0x60|netID)
	out = append(out, keyHash...)
	return out, nil
}

// RecipientBytes on the executor is the seam solada/swap's escrow payout path
// finds (its recipientEncoder capability), the same one solada/solana exposes.
// Without it the seam falls back to the address's raw UTF-8 bytes, which the
// escrow sidecar rejects as a 118-hex string where it wants the 58 hex of a
// CIP-19 enterprise address.
func (x *Executor) RecipientBytes(addr string) ([]byte, error) {
	return RecipientBytes(addr)
}
