package client

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/clobberhq/clobber/solada/attest"
)

// Escrow is the chain-agnostic interface soladad's executor v2 drives, mirrored
// from the P2 package solada/escrow (build spec P2). That package is not present
// in this worktree, so the interface is restated here and this client is
// asserted against it. When P2 lands, the orchestrator reconciles the two: the
// method set (Fund, Payout, IsRedeemed, Balance) is the contract.
//
//   - Fund adds lovelace to the escrow (genesis creates it and mints the state
//     token; later calls top it up).
//   - Payout submits a cell-signed attestation; the on-chain validator releases
//     the attested amount to the attested recipient, at most once per swap id.
//   - IsRedeemed reports whether a swap id has already been paid, read from the
//     escrow's on-chain redeemed set.
//   - Balance reports the lovelace the escrow currently holds.
type Escrow interface {
	Fund(ctx context.Context, amountMinor int64) (txID string, err error)
	Payout(ctx context.Context, signed attest.Signed) (txID string, err error)
	IsRedeemed(ctx context.Context, swapID string) (bool, error)
	Balance(ctx context.Context) (int64, error)
}

var (
	// ErrWrongChain is returned by Payout for an attestation whose chain is not
	// Cardano: relaying it would only be rejected on chain, so fail fast.
	ErrWrongChain = errors.New("escrowclient: attestation is not for Cardano")
	// ErrInvalidAmount is returned for a non positive fund amount.
	ErrInvalidAmount = errors.New("escrowclient: amount must be positive")
	// ErrConfig is returned when the client is missing configuration a call
	// needs (for example a mint script for the genesis fund).
	ErrConfig = errors.New("escrowclient: incomplete configuration")
)

// Config configures a Client. The escrow instance (its script address, the
// applied validator CBOR, the state token identity and the cell key in the
// datum) comes from `aiken build` plus a one-time address derivation, done out
// of band and supplied here.
type Config struct {
	// Network is the Cardano network; only "preprod" and "preview" are allowed
	// (this is the testnet reference build, never mainnet).
	Network string

	// ScriptAddress is the escrow validator's bech32 address (addr_test...).
	ScriptAddress string
	// SpendScriptCBOR is the applied escrow spend validator, hex-encoded.
	SpendScriptCBOR string
	// StatePolicyID is the escrow state (thread) token policy id, hex.
	StatePolicyID string
	// StateNameHex is the escrow state token asset name, hex.
	StateNameHex string
	// CellVKHex is the cell ed25519 verification key stored in the escrow
	// datum, hex (32 bytes). Used to build the initial datum on a genesis fund.
	CellVKHex string

	// MintScriptCBOR is the applied one-shot state-token minting policy, hex.
	// Only a genesis fund needs it.
	MintScriptCBOR string
	// GenesisTxHash and GenesisIndex identify the output the genesis mint must
	// consume to fire the one-shot policy exactly once.
	GenesisTxHash string
	GenesisIndex  int

	// Operator wallet: pays fees and signs. Exactly one of these is required.
	// It never moves escrow funds on its own; the attestation signature does.
	OperatorKeyFile      string
	OperatorMnemonicFile string

	// Blockfrost read side.
	BlockfrostKey string
	BlockfrostURL string
	HTTP          *http.Client

	// Sidecar.
	NodeBin        string
	SidecarScript  string
	SidecarTimeout time.Duration

	// runner is the test seam; nil means spawn the Node sidecar.
	runner sidecarRunner
}

// DefaultSidecarTimeout bounds one sidecar invocation.
const DefaultSidecarTimeout = 90 * time.Second

// Client implements Escrow against a Cardano preprod escrow, driving a Node
// sidecar (lucid) for writes and Blockfrost for reads. It mirrors the shape of
// solada/cardanosign's Executor.
type Client struct {
	cfg Config
	bf  *Blockfrost
	run sidecarRunner
}

var _ Escrow = (*Client)(nil)

// New builds a Client.
func New(cfg Config) (*Client, error) {
	switch cfg.Network {
	case "preprod", "preview":
	case "":
		return nil, fmt.Errorf("%w: network is required", ErrConfig)
	default:
		return nil, fmt.Errorf("%w: network %q is not a testnet this client will use", ErrConfig, cfg.Network)
	}
	if cfg.ScriptAddress == "" {
		return nil, fmt.Errorf("%w: script address is required", ErrConfig)
	}
	if cfg.StatePolicyID == "" || cfg.StateNameHex == "" {
		return nil, fmt.Errorf("%w: state token policy and name are required", ErrConfig)
	}
	if cfg.runner == nil {
		if cfg.SidecarScript == "" {
			return nil, fmt.Errorf("%w: sidecar script path is required", ErrConfig)
		}
		if (cfg.OperatorKeyFile == "") == (cfg.OperatorMnemonicFile == "") {
			return nil, fmt.Errorf("%w: exactly one of OperatorKeyFile and OperatorMnemonicFile is required", ErrConfig)
		}
	}
	// The read side needs a Blockfrost base URL. When the caller supplies only
	// the project id, imply the URL from the network, the way the sidecar's
	// input.js NETWORKS map does, so a payout-only client wired from just a
	// network and a key still has a working read side.
	if cfg.BlockfrostURL == "" {
		switch cfg.Network {
		case "preprod":
			cfg.BlockfrostURL = "https://cardano-preprod.blockfrost.io/api/v0"
		case "preview":
			cfg.BlockfrostURL = "https://cardano-preview.blockfrost.io/api/v0"
		}
	}
	bf := &Blockfrost{
		BaseURL:   cfg.BlockfrostURL,
		ProjectID: cfg.BlockfrostKey,
		HTTP:      cfg.HTTP,
	}
	if cfg.SidecarTimeout <= 0 {
		cfg.SidecarTimeout = DefaultSidecarTimeout
	}
	if cfg.NodeBin == "" {
		cfg.NodeBin = "node"
	}
	runner := cfg.runner
	if runner == nil {
		script, err := filepath.Abs(cfg.SidecarScript)
		if err != nil {
			return nil, fmt.Errorf("escrowclient: sidecar script path: %w", err)
		}
		if _, err := os.Stat(script); err != nil {
			return nil, fmt.Errorf("escrowclient: sidecar script: %w", err)
		}
		runner = &execRunner{bin: cfg.NodeBin, script: script, timeout: cfg.SidecarTimeout}
	}
	return &Client{cfg: cfg, bf: bf, run: runner}, nil
}

// assetID is the Blockfrost asset identifier: policy id hex concatenated with
// asset name hex.
func (c *Client) assetID() string {
	return c.cfg.StatePolicyID + c.cfg.StateNameHex
}

func (c *Client) baseRequest(op string) sidecarRequest {
	return sidecarRequest{
		Op:                   op,
		Network:              c.cfg.Network,
		BlockfrostKey:        c.cfg.BlockfrostKey,
		BlockfrostURL:        c.cfg.BlockfrostURL,
		OperatorKeyFile:      c.cfg.OperatorKeyFile,
		OperatorMnemonicFile: c.cfg.OperatorMnemonicFile,
		ScriptAddress:        c.cfg.ScriptAddress,
		SpendScriptCbor:      c.cfg.SpendScriptCBOR,
		StatePolicy:          c.cfg.StatePolicyID,
		StateNameHex:         c.cfg.StateNameHex,
		CellVKHex:            c.cfg.CellVKHex,
	}
}

// escrowUTxO returns the single escrow UTxO (the one carrying the state token),
// or nil if the escrow has not been created yet.
func (c *Client) escrowUTxO(ctx context.Context) (*UTxO, error) {
	utxos, err := c.bf.AssetUTxOs(ctx, c.cfg.ScriptAddress, c.assetID())
	if err != nil {
		return nil, err
	}
	if len(utxos) == 0 {
		return nil, nil
	}
	if len(utxos) > 1 {
		// The state token has supply one, so this should be impossible; if it
		// happens the single-escrow invariant is broken and reads are unsafe.
		return nil, fmt.Errorf("escrowclient: %d UTxOs carry the state token, expected one", len(utxos))
	}
	return &utxos[0], nil
}

// Fund adds amountMinor lovelace to the escrow. If the escrow does not exist
// yet, it is a genesis fund: the sidecar mints the state token and creates the
// escrow UTxO with the initial datum. Otherwise it tops up the existing escrow.
func (c *Client) Fund(ctx context.Context, amountMinor int64) (string, error) {
	if amountMinor <= 0 {
		return "", ErrInvalidAmount
	}
	existing, err := c.escrowUTxO(ctx)
	if err != nil {
		return "", err
	}
	req := c.baseRequest("fund")
	req.AmountLovelace = amountMinor
	req.Genesis = existing == nil
	if req.Genesis {
		if c.cfg.MintScriptCBOR == "" || c.cfg.GenesisTxHash == "" || c.cfg.CellVKHex == "" {
			return "", fmt.Errorf("%w: a genesis fund needs the mint script, a genesis output ref and the cell key", ErrConfig)
		}
		req.MintScriptCbor = c.cfg.MintScriptCBOR
		req.GenesisTxHash = c.cfg.GenesisTxHash
		req.GenesisIndex = c.cfg.GenesisIndex
	}
	resp, err := c.run.run(ctx, req)
	if err != nil {
		return "", err
	}
	return resp.TxID, nil
}

// Payout relays a cell-signed attestation to the escrow. The signature is
// verified locally first (a fast reject that never leaves the box) and the
// chain is checked; the on-chain validator is the authority that actually
// releases funds and enforces pay-at-most-once.
func (c *Client) Payout(ctx context.Context, s attest.Signed) (string, error) {
	if err := attest.Verify(s); err != nil {
		return "", err
	}
	if s.Attestation.Chain != attest.ChainCardano {
		return "", ErrWrongChain
	}
	att := s.Attestation
	if att.AmountMinor > math.MaxInt64 {
		return "", fmt.Errorf("%w: amount %d lovelace overflows int64", ErrInvalidAmount, att.AmountMinor)
	}
	req := c.baseRequest("payout")
	req.CellID = att.CellID
	req.Market = att.Market
	req.SwapID = att.SwapID
	req.Chain = int(att.Chain)
	req.RecipientHex = hex.EncodeToString(att.Recipient)
	req.Currency = att.Currency
	req.AmountMinor = strconv.FormatUint(att.AmountMinor, 10)
	req.SettleSeq = strconv.FormatUint(att.SettleSeq, 10)
	req.IssuedAt = att.IssuedAt
	req.Expiry = att.Expiry
	req.SignatureHex = hex.EncodeToString(s.Sig)
	req.CellPubKeyHex = hex.EncodeToString(s.PubKey)
	resp, err := c.run.run(ctx, req)
	if err != nil {
		return "", err
	}
	return resp.TxID, nil
}

// IsRedeemed reports whether a swap id is in the escrow's on-chain redeemed set.
// It reads the authoritative datum: the same list the validator checks before
// it pays. A swap id is redeemed once and only once.
func (c *Client) IsRedeemed(ctx context.Context, swapID string) (bool, error) {
	set, err := c.redeemedSet(ctx)
	if err != nil {
		return false, err
	}
	for _, id := range set {
		if id == swapID {
			return true, nil
		}
	}
	return false, nil
}

// redeemedSet reads the escrow datum and returns the swap ids already paid. An
// escrow that does not exist yet has redeemed nothing.
func (c *Client) redeemedSet(ctx context.Context) ([]string, error) {
	utxo, err := c.escrowUTxO(ctx)
	if err != nil {
		return nil, err
	}
	if utxo == nil {
		return nil, nil
	}
	if utxo.DataHash == "" {
		return nil, fmt.Errorf("escrowclient: escrow UTxO %s#%d has no datum", utxo.TxHash, utxo.OutputIndex)
	}
	datum, err := c.bf.Datum(ctx, utxo.DataHash)
	if err != nil {
		return nil, err
	}
	return parseRedeemed(datum)
}

// parseRedeemed pulls the swap ids out of an EscrowDatum in the detailed JSON
// schema: constructor 0 with fields [cell_vk bytes, redeemed list], where each
// redeemed entry is a byte string that is the UTF-8 swap id.
func parseRedeemed(d PlutusDatum) ([]string, error) {
	if d.Constructor == nil || *d.Constructor != 0 {
		return nil, fmt.Errorf("escrowclient: escrow datum is not constructor 0")
	}
	if len(d.Fields) != 2 {
		return nil, fmt.Errorf("escrowclient: escrow datum has %d fields, want 2", len(d.Fields))
	}
	list := d.Fields[1].List
	out := make([]string, 0, len(list))
	for _, entry := range list {
		if entry.Bytes == "" {
			return nil, fmt.Errorf("escrowclient: redeemed entry is not a byte string")
		}
		raw, err := hex.DecodeString(entry.Bytes)
		if err != nil {
			return nil, fmt.Errorf("escrowclient: redeemed entry %q: %w", entry.Bytes, err)
		}
		out = append(out, string(raw))
	}
	return out, nil
}

// Balance reports the lovelace held by the escrow UTxO. An escrow that does not
// exist yet holds nothing.
func (c *Client) Balance(ctx context.Context) (int64, error) {
	utxo, err := c.escrowUTxO(ctx)
	if err != nil {
		return 0, err
	}
	if utxo == nil {
		return 0, nil
	}
	return utxo.Lovelace()
}
