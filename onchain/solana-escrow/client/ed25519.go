package client

import (
	"crypto/sha256"
	"encoding/binary"

	solanago "github.com/gagliardetto/solana-go"
)

// Ed25519ProgramID is the Solana Ed25519 native signature-verification program.
// The payout transaction carries one of its instructions; the escrow program
// reads it back through instruction introspection and binds it to the cell key
// and the reconstructed message. See onchain/solana-escrow/README.md.
var Ed25519ProgramID = solanago.MustPublicKeyFromBase58("Ed25519SigVerify111111111111111111111111111")

// anchorDiscriminator is Anchor's 8-byte instruction tag: the first 8 bytes of
// sha256("global:<name>"). It prefixes the Borsh-encoded arguments.
func anchorDiscriminator(name string) []byte {
	sum := sha256.Sum256([]byte("global:" + name))
	out := make([]byte, 8)
	copy(out, sum[:8])
	return out
}

// The Ed25519 program instruction layout for one self-contained signature,
// matching solada_message_codec::build_ed25519_instruction_data and
// solana_sdk::ed25519_instruction::new_ed25519_instruction: a 2-byte header, a
// 14-byte offsets block (all u16 LITTLE-endian), then pubkey, signature and
// message. Every *_instruction_index is 0xFFFF, meaning the data lives in this
// same instruction, which is what the escrow's parser requires.
const (
	ed25519OffsetsStart      = 2
	ed25519OffsetsSize       = 14
	ed25519HeaderLen         = ed25519OffsetsStart + ed25519OffsetsSize // 16
	ed25519PubkeyLen         = 32
	ed25519SignatureLen      = 64
	ed25519InstructionIdxAll = uint16(0xFFFF)
)

// buildEd25519InstructionData serializes the Ed25519 program instruction data.
func buildEd25519InstructionData(pubkey, signature, message []byte) []byte {
	pkOffset := uint16(ed25519HeaderLen)
	sigOffset := uint16(ed25519HeaderLen + ed25519PubkeyLen)
	msgOffset := uint16(ed25519HeaderLen + ed25519PubkeyLen + ed25519SignatureLen)

	data := make([]byte, 0, int(msgOffset)+len(message))
	data = append(data, 1) // num_signatures
	data = append(data, 0) // padding
	data = binary.LittleEndian.AppendUint16(data, sigOffset)
	data = binary.LittleEndian.AppendUint16(data, ed25519InstructionIdxAll) // signature_instruction_index
	data = binary.LittleEndian.AppendUint16(data, pkOffset)
	data = binary.LittleEndian.AppendUint16(data, ed25519InstructionIdxAll) // public_key_instruction_index
	data = binary.LittleEndian.AppendUint16(data, msgOffset)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(message)))
	data = binary.LittleEndian.AppendUint16(data, ed25519InstructionIdxAll) // message_instruction_index
	data = append(data, pubkey...)
	data = append(data, signature...)
	data = append(data, message...)
	return data
}

// newEd25519Instruction builds the native Ed25519 verify instruction. It takes
// no accounts; its data carries the pubkey, signature and message.
func newEd25519Instruction(pubkey, signature, message []byte) solanago.Instruction {
	return solanago.NewInstruction(
		Ed25519ProgramID,
		nil,
		buildEd25519InstructionData(pubkey, signature, message),
	)
}

// appendBorshString appends a Borsh string: a 4-byte little-endian length
// prefix followed by the UTF-8 bytes. Anchor serializes instruction arguments
// with Borsh, which is distinct from the attestation wire format (2-byte
// big-endian prefixes); the two never mix.
func appendBorshString(b []byte, s string) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}
