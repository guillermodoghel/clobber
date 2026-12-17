// Package client is the Go binding of the Solada v2 Solana escrow program for
// devnet. It builds and signs the initialize, fund and payout transactions with
// gagliardetto/solana-go (the same library the solada corridor uses) and
// implements the chain-agnostic Escrow interface that soladad drives.
//
// The security of a payout does NOT rest on this client or on the key it signs
// transactions with. The escrow program releases funds only against a valid
// attestation signed by the cell key it was initialized with; this client can
// only relay such an attestation, never forge one. The operator key here pays
// fees and submits, nothing more.
//
// The payout path is a two-instruction transaction: an Ed25519 native-program
// verify instruction (which checks the cell signature) followed by the escrow's
// payout instruction (which binds that verification to the cell key and the
// reconstructed message). This client composes both. The signed bytes are
// exactly attest.Encode; see onchain/solana-escrow/README.md for why the
// transaction carries two instructions.
package client

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/clobberhq/clobber/solada/attest"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

const (
	// DefaultRPCURL is the public Solana devnet JSON-RPC endpoint.
	DefaultRPCURL = "https://api.devnet.solana.com"
	// DefaultHTTPTimeout bounds a single JSON-RPC call.
	DefaultHTTPTimeout = 30 * time.Second
)

// finality is the commitment every read uses, matching the rest of the corridor.
const finality = rpc.CommitmentFinalized

// Escrow is the chain-agnostic settlement interface pinned by P2
// (solada/escrow). This client is the Solana binding of it, and its method set
// matches solada/escrow.Escrow exactly (Fund, Payout(attestation), IsRedeemed,
// Balance), so soladad can drive the real client through that seam. Amounts are
// int64 the way the P2 interface pins them: a lamport count is always
// non-negative and fits int64 comfortably (max supply is well under MaxInt64),
// so int64 carries every real balance while matching the shared interface.
type Escrow interface {
	// Fund moves lamports into the escrow vault. The sweeper calls it. A
	// non-positive amount is refused.
	Fund(ctx context.Context, amountLamports int64) (txID string, err error)
	// Payout relays a cell-signed attestation to the escrow, which verifies it
	// on chain and, if valid and unredeemed, pays the recipient.
	Payout(ctx context.Context, signed attest.Signed) (txID string, err error)
	// IsRedeemed reports whether the swap id has already been paid on chain.
	IsRedeemed(ctx context.Context, swapID string) (bool, error)
	// Balance returns the vault balance in lamports.
	Balance(ctx context.Context) (lamports int64, err error)
}

var _ Escrow = (*Client)(nil)

// ErrBadAmount is returned for a non-positive Fund amount: lamports must be a
// positive value to move into the vault.
var ErrBadAmount = errors.New("solana escrow client: amount must be a positive lamport value")

// Config configures a Client.
type Config struct {
	// RPCURL is the JSON-RPC endpoint. Empty means DefaultRPCURL (devnet).
	RPCURL string
	// HTTPTimeout bounds one RPC call. Zero means DefaultHTTPTimeout.
	HTTPTimeout time.Duration
	// ProgramID is the deployed escrow program.
	ProgramID solanago.PublicKey
	// Authority identifies the escrow PDA (the admin that initialized it). Zero
	// means Payer's public key.
	Authority solanago.PublicKey
	// Payer signs and pays for the transactions this client submits. It is not
	// the trust anchor: only the cell key the escrow holds authorizes a payout.
	Payer solanago.PrivateKey
	// SkipPreflight disables the node's preflight simulation on broadcast.
	SkipPreflight bool
}

// Client submits escrow transactions and reads escrow state.
type Client struct {
	cli       *rpc.Client
	programID solanago.PublicKey
	authority solanago.PublicKey
	payer     solanago.PrivateKey
	payerPub  solanago.PublicKey

	escrow     solanago.PublicKey
	escrowBump uint8
	vault      solanago.PublicKey
	vaultBump  uint8

	opts rpc.TransactionOpts
}

// NewClient validates the config and precomputes the escrow and vault PDAs.
func NewClient(cfg Config) (*Client, error) {
	if cfg.ProgramID.IsZero() {
		return nil, errors.New("solana escrow client: ProgramID must be set")
	}
	if len(cfg.Payer) != 64 {
		return nil, fmt.Errorf("solana escrow client: Payer must be a 64-byte key, got %d", len(cfg.Payer))
	}
	if err := cfg.Payer.Validate(); err != nil {
		return nil, fmt.Errorf("solana escrow client: invalid Payer: %w", err)
	}
	authority := cfg.Authority
	if authority.IsZero() {
		authority = cfg.Payer.PublicKey()
	}

	escrow, escrowBump, err := deriveEscrow(cfg.ProgramID, authority)
	if err != nil {
		return nil, fmt.Errorf("solana escrow client: derive escrow PDA: %w", err)
	}
	vault, vaultBump, err := deriveVault(cfg.ProgramID, escrow)
	if err != nil {
		return nil, fmt.Errorf("solana escrow client: derive vault PDA: %w", err)
	}

	url := cfg.RPCURL
	if url == "" {
		url = DefaultRPCURL
	}
	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = DefaultHTTPTimeout
	}

	return &Client{
		cli:        rpc.NewWithTimeout(url, timeout),
		programID:  cfg.ProgramID,
		authority:  authority,
		payer:      cfg.Payer,
		payerPub:   cfg.Payer.PublicKey(),
		escrow:     escrow,
		escrowBump: escrowBump,
		vault:      vault,
		vaultBump:  vaultBump,
		opts: rpc.TransactionOpts{
			SkipPreflight:       cfg.SkipPreflight,
			PreflightCommitment: finality,
		},
	}, nil
}

// EscrowAddress is the escrow state PDA.
func (c *Client) EscrowAddress() solanago.PublicKey { return c.escrow }

// VaultAddress is the vault PDA that holds the escrowed lamports.
func (c *Client) VaultAddress() solanago.PublicKey { return c.vault }

// RedeemedAddress is the anti-replay PDA for swapID.
func (c *Client) RedeemedAddress(swapID string) solanago.PublicKey {
	pda, _, _ := deriveRedeemed(c.programID, c.escrow, swapID)
	return pda
}

// Initialize creates the escrow state PDA, pinning it to cellPubkey and to this
// client's authority (which must equal Payer's public key, since the authority
// signs). chainTag must be attest.ChainSolana (1). Initialize is a setup helper
// beyond the Escrow interface.
func (c *Client) Initialize(ctx context.Context, cellPubkey [32]byte, chainTag uint8) (string, error) {
	if !c.authority.Equals(c.payerPub) {
		return "", fmt.Errorf("solana escrow client: Initialize needs the authority to sign, but Authority %s is not Payer %s", c.authority, c.payerPub)
	}
	data := anchorDiscriminator("initialize")
	data = append(data, cellPubkey[:]...)
	data = append(data, chainTag)

	ix := solanago.NewInstruction(c.programID, solanago.AccountMetaSlice{
		solanago.NewAccountMeta(c.escrow, true, false),
		solanago.NewAccountMeta(c.vault, false, false),
		solanago.NewAccountMeta(c.payerPub, true, true),
		solanago.NewAccountMeta(solanago.SystemProgramID, false, false),
	}, data)

	return c.submit(ctx, []solanago.Instruction{ix})
}

// Fund moves amountLamports from the payer into the vault. The amount is int64
// to match the shared escrow interface; a non-positive value is refused, and a
// positive one is encoded as the u64 the program's fund instruction expects.
func (c *Client) Fund(ctx context.Context, amountLamports int64) (string, error) {
	if amountLamports <= 0 {
		return "", ErrBadAmount
	}
	data := anchorDiscriminator("fund")
	data = binary.LittleEndian.AppendUint64(data, uint64(amountLamports))

	ix := solanago.NewInstruction(c.programID, solanago.AccountMetaSlice{
		solanago.NewAccountMeta(c.escrow, false, false),
		solanago.NewAccountMeta(c.vault, true, false),
		solanago.NewAccountMeta(c.payerPub, true, true),
		solanago.NewAccountMeta(solanago.SystemProgramID, false, false),
	}, data)

	return c.submit(ctx, []solanago.Instruction{ix})
}

// Payout relays a signed attestation to the escrow. It composes the Ed25519
// verify instruction and the payout instruction into one transaction.
func (c *Client) Payout(ctx context.Context, signed attest.Signed) (string, error) {
	a := signed.Attestation
	if a.Chain != attest.ChainSolana {
		return "", fmt.Errorf("solana escrow client: attestation chain is %d, want %d", a.Chain, attest.ChainSolana)
	}
	if len(a.Recipient) != 32 {
		return "", fmt.Errorf("solana escrow client: recipient must be a 32-byte pubkey, got %d bytes", len(a.Recipient))
	}
	if len(signed.PubKey) != 32 {
		return "", fmt.Errorf("solana escrow client: public key must be 32 bytes, got %d", len(signed.PubKey))
	}
	if len(signed.Sig) != 64 {
		return "", fmt.Errorf("solana escrow client: signature must be 64 bytes, got %d", len(signed.Sig))
	}
	message, err := attest.Encode(a)
	if err != nil {
		return "", fmt.Errorf("solana escrow client: encode attestation: %w", err)
	}
	recipient := solanago.PublicKeyFromBytes(a.Recipient)
	redeemed, _, err := deriveRedeemed(c.programID, c.escrow, a.SwapID)
	if err != nil {
		return "", fmt.Errorf("solana escrow client: derive redeemed PDA: %w", err)
	}

	edIx := newEd25519Instruction(signed.PubKey, signed.Sig, message)

	var payoutData []byte
	payoutData = append(payoutData, anchorDiscriminator("payout")...)
	payoutData = appendPayoutArgs(payoutData, a)
	payoutData = append(payoutData, signed.Sig...) // [u8; 64] fixed array, no prefix

	payoutIx := solanago.NewInstruction(c.programID, solanago.AccountMetaSlice{
		solanago.NewAccountMeta(c.escrow, false, false),
		solanago.NewAccountMeta(c.vault, true, false),
		solanago.NewAccountMeta(recipient, true, false),
		solanago.NewAccountMeta(redeemed, true, false),
		solanago.NewAccountMeta(c.payerPub, true, true),
		solanago.NewAccountMeta(solanago.SysVarInstructionsPubkey, false, false),
		solanago.NewAccountMeta(solanago.SystemProgramID, false, false),
	}, payoutData)

	return c.submit(ctx, []solanago.Instruction{edIx, payoutIx})
}

// IsRedeemed reports whether swapID's redeemed PDA exists on chain.
func (c *Client) IsRedeemed(ctx context.Context, swapID string) (bool, error) {
	pda, _, err := deriveRedeemed(c.programID, c.escrow, swapID)
	if err != nil {
		return false, fmt.Errorf("solana escrow client: derive redeemed PDA: %w", err)
	}
	_, err = c.cli.GetAccountInfo(ctx, pda)
	if err != nil {
		if errors.Is(err, rpc.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("solana escrow client: getAccountInfo %s: %w", pda, err)
	}
	return true, nil
}

// Balance returns the vault's lamport balance at finalized commitment. The RPC
// reports it as a u64; it is returned as the int64 the shared escrow interface
// uses, which holds every reachable lamport balance.
func (c *Client) Balance(ctx context.Context) (int64, error) {
	res, err := c.cli.GetBalance(ctx, c.vault, finality)
	if err != nil {
		return 0, fmt.Errorf("solana escrow client: getBalance %s: %w", c.vault, err)
	}
	if res == nil {
		return 0, fmt.Errorf("solana escrow client: getBalance %s returned no value", c.vault)
	}
	if res.Value > math.MaxInt64 {
		return 0, fmt.Errorf("solana escrow client: vault balance %d lamports overflows int64", res.Value)
	}
	return int64(res.Value), nil
}

// submit builds, signs and sends a transaction carrying ixs, paid for and
// signed by the payer. It returns the transaction signature.
func (c *Client) submit(ctx context.Context, ixs []solanago.Instruction) (string, error) {
	bh, err := c.cli.GetLatestBlockhash(ctx, finality)
	if err != nil {
		return "", fmt.Errorf("solana escrow client: getLatestBlockhash: %w", err)
	}
	if bh == nil || bh.Value == nil {
		return "", errors.New("solana escrow client: getLatestBlockhash returned no value")
	}
	tx, err := solanago.NewTransaction(ixs, bh.Value.Blockhash, solanago.TransactionPayer(c.payerPub))
	if err != nil {
		return "", fmt.Errorf("solana escrow client: build transaction: %w", err)
	}
	if _, err := tx.Sign(func(k solanago.PublicKey) *solanago.PrivateKey {
		if k.Equals(c.payerPub) {
			return &c.payer
		}
		return nil
	}); err != nil {
		return "", fmt.Errorf("solana escrow client: sign transaction: %w", err)
	}
	sig, err := c.cli.SendTransactionWithOpts(ctx, tx, c.opts)
	if err != nil {
		return "", fmt.Errorf("solana escrow client: sendTransaction: %w", err)
	}
	return sig.String(), nil
}

// appendPayoutArgs Borsh-encodes the PayoutArgs the program expects: the
// attestation fields minus version, domain (constants the program supplies) and
// recipient (taken from the recipient account). Borsh strings are 4-byte
// little-endian length prefixed; integers are little-endian.
func appendPayoutArgs(b []byte, a attest.Attestation) []byte {
	b = appendBorshString(b, a.CellID)
	b = appendBorshString(b, a.Market)
	b = appendBorshString(b, a.SwapID)
	b = append(b, byte(a.Chain))
	b = appendBorshString(b, a.Currency)
	b = binary.LittleEndian.AppendUint64(b, a.AmountMinor)
	b = binary.LittleEndian.AppendUint64(b, a.SettleSeq)
	b = binary.LittleEndian.AppendUint64(b, uint64(a.IssuedAt))
	b = binary.LittleEndian.AppendUint64(b, uint64(a.Expiry))
	return b
}

func deriveEscrow(programID, authority solanago.PublicKey) (solanago.PublicKey, uint8, error) {
	return solanago.FindProgramAddress([][]byte{[]byte("escrow"), authority[:]}, programID)
}

func deriveVault(programID, escrow solanago.PublicKey) (solanago.PublicKey, uint8, error) {
	return solanago.FindProgramAddress([][]byte{[]byte("vault"), escrow[:]}, programID)
}

func deriveRedeemed(programID, escrow solanago.PublicKey, swapID string) (solanago.PublicKey, uint8, error) {
	h := sha256.Sum256([]byte(swapID))
	return solanago.FindProgramAddress([][]byte{[]byte("redeemed"), escrow[:], h[:]}, programID)
}
