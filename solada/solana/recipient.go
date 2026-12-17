package solana

import (
	"fmt"
	"strings"

	solanago "github.com/gagliardetto/solana-go"
)

// This file is the Solana side of the v2 non-custodial escrow seam: turning a
// user's payout address into the raw recipient bytes the cell attests and the
// escrow program pays, and loading the escrow payer key. Neither touches the
// network; both are pure edge helpers soladad wires in escrow payout mode.

// RecipientBytes decodes a base58 Solana address into its raw 32-byte ed25519
// public key. That is the recipient form the v2 escrow attestation carries: the
// Solana escrow program is shown these 32 bytes, checks the signed attestation
// names them, and pays that account. A malformed or wrong-length address is a
// refusal, not a truncation, so the cell never attests a payout to nobody.
func RecipientBytes(addr string) ([]byte, error) {
	pub, err := solanago.PublicKeyFromBase58(strings.TrimSpace(addr))
	if err != nil {
		return nil, fmt.Errorf("solana: recipient address %q is not a base58 pubkey: %w", addr, err)
	}
	b := pub.Bytes()
	if len(b) != 32 {
		return nil, fmt.Errorf("solana: recipient %q decoded to %d bytes, want a 32-byte pubkey", addr, len(b))
	}
	return b, nil
}

// LoadPrivateKey loads an ed25519 keypair from a file written by solana-keygen
// (a JSON byte array) or holding a bare base58 string, the two forms an operator
// key travels in. It is the loader the v2 escrow payer reuses: the payer only
// pays fees and submits, it never authorizes a payout (the cell attestation
// does), so it is an ordinary operator key.
func LoadPrivateKey(path string) (solanago.PrivateKey, error) {
	return readKeyFile(path)
}

// RecipientBytes on the Executor exposes the base58 decoding as a method so the
// escrow payout seam in solada/swap finds it on the wired executor (its
// recipientEncoder capability), rather than the free function above. Without it
// the seam falls back to the address's raw UTF-8 bytes, which the on-chain escrow
// rejects as a 44-byte string where it wants a 32-byte pubkey.
func (x *Executor) RecipientBytes(addr string) ([]byte, error) {
	return RecipientBytes(addr)
}
