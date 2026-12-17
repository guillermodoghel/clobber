package routing

import (
	"crypto/ed25519"
	"fmt"
)

// Signed is a Table's canonical bytes plus the control plane's signature over them. This is what
// the control plane publishes and what a router holds: Bytes decodes with Decode (or, once
// Verify has checked the signature, is already trusted), Signature is checked with Verify.
type Signed struct {
	Bytes     []byte
	Signature []byte
}

// Sign encodes t canonically and signs the result with priv. The control plane is the only
// holder of priv; every router holds only the matching public key.
func Sign(priv ed25519.PrivateKey, t Table) (Signed, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return Signed{}, fmt.Errorf("routing: sign: private key is %d bytes, want %d", len(priv), ed25519.PrivateKeySize)
	}
	b, err := Encode(t)
	if err != nil {
		return Signed{}, err
	}
	return Signed{
		Bytes:     b,
		Signature: ed25519.Sign(priv, b),
	}, nil
}

// Verify checks s.Signature against s.Bytes with pub and, only if it holds, decodes and returns
// the Table. A tampered byte anywhere in s.Bytes, or a signature produced by a different key,
// fails verification. Verify does not check staleness; call IsStale against the router's held
// Table first (or after, before acting on the result).
func Verify(pub ed25519.PublicKey, s Signed) (Table, error) {
	if len(pub) != ed25519.PublicKeySize {
		return Table{}, fmt.Errorf("routing: verify: public key is %d bytes, want %d", len(pub), ed25519.PublicKeySize)
	}
	if !ed25519.Verify(pub, s.Bytes, s.Signature) {
		return Table{}, fmt.Errorf("routing: verify: signature does not match")
	}
	return Decode(s.Bytes)
}
