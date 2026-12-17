//! Canonical Solada v2 attestation encoding and the Ed25519 native-program
//! instruction layout, in pure Rust with no dependencies.
//!
//! This crate is the single place the Solana escrow computes the bytes the cell
//! signs. It reproduces `attest.Encode` from `solada/attest/attest.go` field for
//! field: the same order, the same widths, the same 2-byte big-endian length
//! prefixes. The wire format is pinned in docs/solada-v2-build-spec.md and is
//! the cross-language contract; nobody edits it here without going back there.
//!
//! It also parses the data of the Solana Ed25519 native program's verify
//! instruction. Solana has no cheap syscall to verify an arbitrary ed25519
//! signature inside a program, so the standard pattern is: the transaction
//! carries an Ed25519 program instruction (the native program checks the
//! signature as part of transaction processing), and the escrow's payout
//! instruction reads that sibling instruction back via instruction introspection
//! and binds it to the escrow's cell key and its own reconstructed message. The
//! signed bytes never change: they are exactly `encode_message` below.

/// Only format version, matching attest.Version.
pub const VERSION: u8 = 1;

/// Solana wire tag for the chain field, matching attest.ChainSolana.
pub const CHAIN_SOLANA: u8 = 1;

/// Domain separator: SHA-256("solada-attestation-v1"), the constant mixed into
/// every message so a Solada signature can never be replayed as another
/// protocol's message. It is hardcoded (not hashed on chain) to keep the
/// encoder dependency-free and to remove any doubt about which bytes are signed;
/// `domain_matches_hash_of_label` in the Go reference and the frozen vectors are
/// the cross-check that it is the SHA-256 of the label.
pub const DOMAIN: [u8; 32] = [
    0x1e, 0x0b, 0x1c, 0x09, 0xd1, 0x49, 0x43, 0xc6, 0xa1, 0x64, 0xac, 0xe9, 0x74, 0xc3, 0xc0, 0xa4,
    0xec, 0xb6, 0xb6, 0xa4, 0x08, 0x22, 0xa7, 0x9e, 0x68, 0x07, 0xfb, 0x51, 0xaf, 0xf1, 0x78, 0xc1,
];

/// The fields the cell signs. Widths and order are the wire format. This mirrors
/// attest.Attestation minus the two constants (version, domain) the encoder
/// supplies itself. recipient is the chain-native address bytes: on Solana that
/// is the 32-byte account public key.
pub struct AttestationFields<'a> {
    pub cell_id: &'a str,
    pub market: &'a str,
    pub swap_id: &'a str,
    pub chain: u8,
    pub recipient: &'a [u8],
    pub currency: &'a str,
    pub amount_minor: u64,
    pub settle_seq: u64,
    pub issued_at: i64,
    pub expiry: i64,
}

/// A variable field longer than a 2-byte length prefix can hold. attest.Encode
/// returns the same error rather than silently truncating.
#[derive(Debug, PartialEq, Eq)]
pub struct FieldTooLong {
    pub field: &'static str,
    pub len: usize,
}

const MAX_VAR: usize = 0xFFFF;

/// Reconstructs the canonical message bytes that get signed. Byte-for-byte
/// identical to attest.Encode: version, domain, then each field in order, a
/// var string / var bytes being a 2-byte big-endian length followed by the
/// bytes, a u64/i64 being 8 big-endian bytes.
pub fn encode_message(f: &AttestationFields) -> Result<Vec<u8>, FieldTooLong> {
    for (name, b) in [
        ("cell_id", f.cell_id.as_bytes()),
        ("market", f.market.as_bytes()),
        ("swap_id", f.swap_id.as_bytes()),
        ("recipient", f.recipient),
        ("currency", f.currency.as_bytes()),
    ] {
        if b.len() > MAX_VAR {
            return Err(FieldTooLong {
                field: name,
                len: b.len(),
            });
        }
    }

    let mut buf = Vec::with_capacity(128 + f.recipient.len());
    buf.push(VERSION);
    buf.extend_from_slice(&DOMAIN);
    put_var(&mut buf, f.cell_id.as_bytes());
    put_var(&mut buf, f.market.as_bytes());
    put_var(&mut buf, f.swap_id.as_bytes());
    buf.push(f.chain);
    put_var(&mut buf, f.recipient);
    put_var(&mut buf, f.currency.as_bytes());
    buf.extend_from_slice(&f.amount_minor.to_be_bytes());
    buf.extend_from_slice(&f.settle_seq.to_be_bytes());
    // attest.Encode writes issued_at/expiry as uint64(i64) big-endian; the bit
    // pattern of a two's-complement i64 in big-endian is exactly i64::to_be_bytes.
    buf.extend_from_slice(&f.issued_at.to_be_bytes());
    buf.extend_from_slice(&f.expiry.to_be_bytes());
    Ok(buf)
}

fn put_var(buf: &mut Vec<u8>, b: &[u8]) {
    buf.extend_from_slice(&(b.len() as u16).to_be_bytes());
    buf.extend_from_slice(b);
}

// ---------------------------------------------------------------------------
// Ed25519 native program instruction layout.
//
// The instruction data the Ed25519 program expects, for a single self-contained
// signature (every *_instruction_index is 0xFFFF, meaning "this instruction", so
// pubkey, signature and message all live in this instruction's own data):
//
//   [0]      num_signatures: u8            (1)
//   [1]      padding: u8                   (0)
//   [2..16]  Ed25519SignatureOffsets, all u16 LITTLE-endian:
//              signature_offset
//              signature_instruction_index      (0xFFFF)
//              public_key_offset
//              public_key_instruction_index     (0xFFFF)
//              message_data_offset
//              message_data_size
//              message_instruction_index        (0xFFFF)
//   then the referenced regions, at the offsets named above:
//     public_key (32 bytes), signature (64 bytes), message (message_data_size).
//
// This matches solana_sdk::ed25519_instruction::new_ed25519_instruction and
// web3.js Ed25519Program.createInstructionWithPublicKey. The escrow parses it,
// enforces the self-contained single-signature shape (so a crafted instruction
// cannot point the "message" at some other instruction's bytes), and extracts
// the three fields to bind against.
// ---------------------------------------------------------------------------

/// Base58 of the Ed25519 native program id, `Ed25519SigVerify111111111111111111111111111`.
pub const ED25519_PROGRAM_ID_STR: &str = "Ed25519SigVerify111111111111111111111111111";

const OFFSETS_START: usize = 2;
const SIGNATURE_OFFSETS_SERIALIZED_SIZE: usize = 14;
const U16_MAX: u16 = 0xFFFF;
const PUBKEY_LEN: usize = 32;
const SIG_LEN: usize = 64;

/// What the Ed25519 program verified: extracted straight out of its instruction
/// data. Because the native program already checked signature over message under
/// public_key, a caller that finds these fields matching its own expectations
/// has a verified signature without a syscall of its own.
#[derive(Debug)]
pub struct Ed25519Verify<'a> {
    pub public_key: [u8; 32],
    pub signature: [u8; 64],
    pub message: &'a [u8],
}

#[derive(Debug, PartialEq, Eq)]
pub enum Ed25519ParseError {
    TooShort,
    NotSingleSignature,
    NotSelfContained,
    OutOfBounds,
}

fn read_u16_le(data: &[u8], at: usize) -> Option<u16> {
    let end = at.checked_add(2)?;
    if end > data.len() {
        return None;
    }
    Some(u16::from_le_bytes([data[at], data[at + 1]]))
}

/// Parses the Ed25519 program instruction data for exactly one self-contained
/// signature and returns the verified public key, signature and message.
pub fn parse_ed25519_verify(data: &[u8]) -> Result<Ed25519Verify<'_>, Ed25519ParseError> {
    if data.len() < OFFSETS_START + SIGNATURE_OFFSETS_SERIALIZED_SIZE {
        return Err(Ed25519ParseError::TooShort);
    }
    let num_signatures = data[0];
    if num_signatures != 1 {
        return Err(Ed25519ParseError::NotSingleSignature);
    }

    let sig_offset = read_u16_le(data, OFFSETS_START).ok_or(Ed25519ParseError::TooShort)?;
    let sig_ix_index = read_u16_le(data, OFFSETS_START + 2).ok_or(Ed25519ParseError::TooShort)?;
    let pk_offset = read_u16_le(data, OFFSETS_START + 4).ok_or(Ed25519ParseError::TooShort)?;
    let pk_ix_index = read_u16_le(data, OFFSETS_START + 6).ok_or(Ed25519ParseError::TooShort)?;
    let msg_offset = read_u16_le(data, OFFSETS_START + 8).ok_or(Ed25519ParseError::TooShort)?;
    let msg_size = read_u16_le(data, OFFSETS_START + 10).ok_or(Ed25519ParseError::TooShort)?;
    let msg_ix_index = read_u16_le(data, OFFSETS_START + 12).ok_or(Ed25519ParseError::TooShort)?;

    // Every reference must be into this same instruction. Reject anything that
    // points the signature, key or message at a different instruction's data.
    if sig_ix_index != U16_MAX || pk_ix_index != U16_MAX || msg_ix_index != U16_MAX {
        return Err(Ed25519ParseError::NotSelfContained);
    }

    let pk_start = pk_offset as usize;
    let pk_end = pk_start
        .checked_add(PUBKEY_LEN)
        .ok_or(Ed25519ParseError::OutOfBounds)?;
    let sig_start = sig_offset as usize;
    let sig_end = sig_start
        .checked_add(SIG_LEN)
        .ok_or(Ed25519ParseError::OutOfBounds)?;
    let msg_start = msg_offset as usize;
    let msg_end = msg_start
        .checked_add(msg_size as usize)
        .ok_or(Ed25519ParseError::OutOfBounds)?;
    if pk_end > data.len() || sig_end > data.len() || msg_end > data.len() {
        return Err(Ed25519ParseError::OutOfBounds);
    }

    let mut public_key = [0u8; 32];
    public_key.copy_from_slice(&data[pk_start..pk_end]);
    let mut signature = [0u8; 64];
    signature.copy_from_slice(&data[sig_start..sig_end]);
    Ok(Ed25519Verify {
        public_key,
        signature,
        message: &data[msg_start..msg_end],
    })
}

/// Builds the Ed25519 program instruction data for one self-contained signature.
/// The escrow does not call this (the client does), but it lives here so the
/// layout has one authority and the parser has something to round-trip against
/// in tests. Mirrors solana_sdk::ed25519_instruction::new_ed25519_instruction.
pub fn build_ed25519_instruction_data(
    public_key: &[u8; 32],
    signature: &[u8; 64],
    message: &[u8],
) -> Vec<u8> {
    let header_len = OFFSETS_START + SIGNATURE_OFFSETS_SERIALIZED_SIZE;
    let pk_offset = header_len as u16;
    let sig_offset = (header_len + PUBKEY_LEN) as u16;
    let msg_offset = (header_len + PUBKEY_LEN + SIG_LEN) as u16;

    let mut data = Vec::with_capacity(msg_offset as usize + message.len());
    data.push(1); // num_signatures
    data.push(0); // padding
    data.extend_from_slice(&sig_offset.to_le_bytes());
    data.extend_from_slice(&U16_MAX.to_le_bytes()); // signature_instruction_index
    data.extend_from_slice(&pk_offset.to_le_bytes());
    data.extend_from_slice(&U16_MAX.to_le_bytes()); // public_key_instruction_index
    data.extend_from_slice(&msg_offset.to_le_bytes());
    data.extend_from_slice(&(message.len() as u16).to_le_bytes());
    data.extend_from_slice(&U16_MAX.to_le_bytes()); // message_instruction_index
    data.extend_from_slice(public_key);
    data.extend_from_slice(signature);
    data.extend_from_slice(message);
    data
}

#[cfg(test)]
mod tests {
    use super::*;

    // The frozen Go vector, produced by solada/attest.Encode + ed25519.Sign and
    // read straight out of the cross-language oracle at
    // solada/attest/testdata/vectors.json (the same file
    // solada/attest/vectors_test.go generates and checks). This is the single
    // source; no copy is embedded here.
    //
    // domain_hex is fixed and cross-checked against the DOMAIN constant above by
    // domain_constant_matches_vector, independent of which case is loaded.
    const DOMAIN_HEX: &str = "1e0b1c09d14943c6a164ace974c3c0a4ecb6b6a40822a79e6807fb51aff178c1";

    // A tiny recursive-descent JSON reader, just enough to pull string fields out
    // of solada/attest/testdata/vectors.json. This crate is dependency-free on
    // purpose (see the crate doc comment), so this stays hand-rolled rather than
    // pulling in serde_json for a test-only load.
    enum Json {
        Object(Vec<(String, Json)>),
        Array(Vec<Json>),
        String(String),
        Other,
    }

    struct JsonParser<'a> {
        b: &'a [u8],
        i: usize,
    }

    impl<'a> JsonParser<'a> {
        fn new(s: &'a str) -> Self {
            JsonParser { b: s.as_bytes(), i: 0 }
        }

        fn skip_ws(&mut self) {
            while self.i < self.b.len() && self.b[self.i].is_ascii_whitespace() {
                self.i += 1;
            }
        }

        fn parse_value(&mut self) -> Json {
            self.skip_ws();
            match self.b[self.i] {
                b'{' => self.parse_object(),
                b'[' => self.parse_array(),
                b'"' => Json::String(self.parse_string()),
                _ => {
                    // number, bool or null: skip to the next structural byte.
                    while self.i < self.b.len()
                        && !matches!(self.b[self.i], b',' | b'}' | b']')
                        && !self.b[self.i].is_ascii_whitespace()
                    {
                        self.i += 1;
                    }
                    Json::Other
                }
            }
        }

        fn parse_object(&mut self) -> Json {
            let mut entries = Vec::new();
            self.i += 1; // '{'
            self.skip_ws();
            if self.b[self.i] == b'}' {
                self.i += 1;
                return Json::Object(entries);
            }
            loop {
                self.skip_ws();
                let key = self.parse_string();
                self.skip_ws();
                self.i += 1; // ':'
                let val = self.parse_value();
                entries.push((key, val));
                self.skip_ws();
                match self.b[self.i] {
                    b',' => {
                        self.i += 1;
                    }
                    b'}' => {
                        self.i += 1;
                        break;
                    }
                    _ => panic!("bad json object at byte {}", self.i),
                }
            }
            Json::Object(entries)
        }

        fn parse_array(&mut self) -> Json {
            let mut items = Vec::new();
            self.i += 1; // '['
            self.skip_ws();
            if self.b[self.i] == b']' {
                self.i += 1;
                return Json::Array(items);
            }
            loop {
                let val = self.parse_value();
                items.push(val);
                self.skip_ws();
                match self.b[self.i] {
                    b',' => {
                        self.i += 1;
                    }
                    b']' => {
                        self.i += 1;
                        break;
                    }
                    _ => panic!("bad json array at byte {}", self.i),
                }
            }
            Json::Array(items)
        }

        fn parse_string(&mut self) -> String {
            self.skip_ws();
            assert_eq!(self.b[self.i], b'"', "expected string at byte {}", self.i);
            self.i += 1;
            let mut out = String::new();
            loop {
                let c = self.b[self.i];
                if c == b'"' {
                    self.i += 1;
                    break;
                }
                if c == b'\\' {
                    self.i += 1;
                    let esc = self.b[self.i];
                    out.push(match esc {
                        b'n' => '\n',
                        b't' => '\t',
                        b'"' => '"',
                        b'\\' => '\\',
                        b'/' => '/',
                        other => other as char,
                    });
                    self.i += 1;
                } else {
                    out.push(c as char);
                    self.i += 1;
                }
            }
            out
        }
    }

    impl Json {
        fn field(&self, name: &str) -> &Json {
            match self {
                Json::Object(entries) => {
                    &entries
                        .iter()
                        .find(|(k, _)| k == name)
                        .unwrap_or_else(|| panic!("missing field {}", name))
                        .1
                }
                _ => panic!("field() on a non-object"),
            }
        }

        fn as_str(&self) -> &str {
            match self {
                Json::String(s) => s,
                _ => panic!("as_str() on a non-string"),
            }
        }

        fn as_array(&self) -> &[Json] {
            match self {
                Json::Array(items) => items,
                _ => panic!("as_array() on a non-array"),
            }
        }
    }

    /// The fields this crate's tests need out of one vectors.json case.
    struct VectorCase {
        cell_id: String,
        market: String,
        swap_id: String,
        recipient_hex: String,
        currency: String,
        amount_minor: u64,
        settle_seq: u64,
        issued_at: i64,
        expiry: i64,
        pubkey_hex: String,
        message_hex: String,
        signature_hex: String,
    }

    /// Loads a named case out of solada/attest/testdata/vectors.json: the
    /// cross-language oracle generated by solada/attest/vectors_test.go.
    fn load_vector_case(name: &str) -> VectorCase {
        let path = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../../solada/attest/testdata/vectors.json"
        );
        let raw = std::fs::read_to_string(path).unwrap_or_else(|e| panic!("read {}: {}", path, e));
        let root = JsonParser::new(&raw).parse_value();
        let case = root
            .field("cases")
            .as_array()
            .iter()
            .find(|c| c.field("name").as_str() == name)
            .unwrap_or_else(|| panic!("no vector case named {}", name));

        VectorCase {
            cell_id: case.field("cell_id").as_str().to_string(),
            market: case.field("market").as_str().to_string(),
            swap_id: case.field("swap_id").as_str().to_string(),
            recipient_hex: case.field("recipient_hex").as_str().to_string(),
            currency: case.field("currency").as_str().to_string(),
            amount_minor: case.field("amount_minor").as_str().parse().expect("amount_minor"),
            settle_seq: case.field("settle_seq").as_str().parse().expect("settle_seq"),
            issued_at: case.field("issued_at").as_str().parse().expect("issued_at"),
            expiry: case.field("expiry").as_str().parse().expect("expiry"),
            pubkey_hex: case.field("pubkey_hex").as_str().to_string(),
            message_hex: case.field("message_hex").as_str().to_string(),
            signature_hex: case.field("signature_hex").as_str().to_string(),
        }
    }

    fn hex_to_vec(s: &str) -> Vec<u8> {
        assert!(s.len() % 2 == 0, "hex must be even length");
        (0..s.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&s[i..i + 2], 16).expect("valid hex"))
            .collect()
    }

    fn hex_to_arr32(s: &str) -> [u8; 32] {
        let v = hex_to_vec(s);
        let mut a = [0u8; 32];
        a.copy_from_slice(&v);
        a
    }

    fn hex_to_arr64(s: &str) -> [u8; 64] {
        let v = hex_to_vec(s);
        let mut a = [0u8; 64];
        a.copy_from_slice(&v);
        a
    }

    #[test]
    fn domain_constant_matches_vector() {
        assert_eq!(DOMAIN.to_vec(), hex_to_vec(DOMAIN_HEX));
    }

    #[test]
    fn encode_matches_go_vector() {
        let v = load_vector_case("sol_payout_normal");
        let recipient = hex_to_vec(&v.recipient_hex);
        let f = AttestationFields {
            cell_id: &v.cell_id,
            market: &v.market,
            swap_id: &v.swap_id,
            chain: CHAIN_SOLANA,
            recipient: &recipient,
            currency: &v.currency,
            amount_minor: v.amount_minor,
            settle_seq: v.settle_seq,
            issued_at: v.issued_at,
            expiry: v.expiry,
        };
        let msg = encode_message(&f).expect("encode");
        assert_eq!(hex::encode_lower(&msg), v.message_hex);
    }

    #[test]
    fn encode_rejects_oversized_field() {
        let big = "x".repeat(0x10000);
        let f = AttestationFields {
            cell_id: &big,
            market: "SOL-ADA",
            swap_id: "swap-1",
            chain: CHAIN_SOLANA,
            recipient: &[0u8; 32],
            currency: "SOL",
            amount_minor: 1,
            settle_seq: 1,
            issued_at: 1,
            expiry: 2,
        };
        assert_eq!(
            encode_message(&f),
            Err(FieldTooLong {
                field: "cell_id",
                len: 0x10000
            })
        );
    }

    #[test]
    fn ed25519_instruction_roundtrips() {
        let v = load_vector_case("sol_payout_normal");
        let pk = hex_to_arr32(&v.pubkey_hex);
        let sig = hex_to_arr64(&v.signature_hex);
        let msg = hex_to_vec(&v.message_hex);
        let data = build_ed25519_instruction_data(&pk, &sig, &msg);
        let parsed = parse_ed25519_verify(&data).expect("parse");
        assert_eq!(parsed.public_key, pk);
        assert_eq!(parsed.signature, sig);
        assert_eq!(parsed.message, msg.as_slice());
    }

    #[test]
    fn ed25519_rejects_cross_instruction_reference() {
        let v = load_vector_case("sol_payout_normal");
        let pk = hex_to_arr32(&v.pubkey_hex);
        let sig = hex_to_arr64(&v.signature_hex);
        let msg = hex_to_vec(&v.message_hex);
        let mut data = build_ed25519_instruction_data(&pk, &sig, &msg);
        // Point the message at another instruction (index 0 instead of 0xFFFF).
        // Bytes [14..16] are message_instruction_index.
        data[OFFSETS_START + 12] = 0x00;
        data[OFFSETS_START + 13] = 0x00;
        assert_eq!(
            parse_ed25519_verify(&data).unwrap_err(),
            Ed25519ParseError::NotSelfContained
        );
    }

    #[test]
    fn ed25519_rejects_multi_signature() {
        let v = load_vector_case("sol_payout_normal");
        let pk = hex_to_arr32(&v.pubkey_hex);
        let sig = hex_to_arr64(&v.signature_hex);
        let msg = hex_to_vec(&v.message_hex);
        let mut data = build_ed25519_instruction_data(&pk, &sig, &msg);
        data[0] = 2;
        assert_eq!(
            parse_ed25519_verify(&data).unwrap_err(),
            Ed25519ParseError::NotSingleSignature
        );
    }

    // tiny local hex encoder so tests stay dependency-free
    mod hex {
        pub fn encode_lower(b: &[u8]) -> String {
            let mut s = String::with_capacity(b.len() * 2);
            for x in b {
                s.push(char::from_digit((x >> 4) as u32, 16).unwrap());
                s.push(char::from_digit((x & 0xf) as u32, 16).unwrap());
            }
            s
        }
    }
}
