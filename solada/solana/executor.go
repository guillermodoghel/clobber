package solana

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/clobberhq/clobber/solada"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/rpc"
)

var _ solada.Executor = (*Executor)(nil)

// Executor pays native SOL out of a vault keypair. It implements
// solada.Executor.
//
// The idempotency story, which is the point of this type:
//
//  1. For a WithdrawalID never seen before, Send builds and signs the transfer
//     ONCE and writes the signed bytes, the signature and the blockhash to the
//     state directory BEFORE the first broadcast. A crash anywhere after that
//     write leaves the daemon able to finish the payout; a crash before it
//     leaves nothing signed at all.
//  2. Any later Send for the same WithdrawalID rebroadcasts the SAME bytes.
//     Same bytes means the same signature means the same transaction, and the
//     cluster deduplicates it: broadcasting a hundred times pays once.
//  3. The single exception is a transaction the cluster has never heard of
//     whose blockhash has provably expired (see expired: two signals must
//     agree, so a lagging node cannot talk this executor into a second live
//     transaction). Such a transaction can never land, so re-signing is safe,
//     and it is the only moment re-signing is safe. The abandoned attempt is
//     recorded in the state file before the replacement takes its place, so
//     there is never a second live signed transaction.
type Executor struct {
	cli   *rpc.Client
	dir   string
	vault solanago.PrivateKey
	pub   solanago.PublicKey
	opts  rpc.TransactionOpts

	// keys is the per-swap deposit keystore, set only when this executor is also
	// the deposit sweeper (see sweeper.go). Nil leaves SweepDepositToVault a
	// configuration error rather than a signer with no deposit key to load.
	keys                 *AddressSource
	sweepFeeLamports     uint64
	sweepReserveLamports uint64

	// mu serializes Send, Status and SweepDepositToVault. One daemon, a handful
	// of payouts and sweeps: a single lock is enough and it makes the
	// read-decide-write sequence in each atomic within the process.
	mu sync.Mutex

	now func() time.Time
}

// ExecutorConfig configures an Executor.
type ExecutorConfig struct {
	// RPCURL is the JSON-RPC endpoint. Empty means DefaultRPCURL (devnet).
	RPCURL string
	// HTTPTimeout bounds one RPC call. Zero means DefaultHTTPTimeout.
	HTTPTimeout time.Duration
	// StateDir holds one JSON file per withdrawal id: the signed transaction
	// and where it stands. It must survive restarts.
	StateDir string
	// VaultKeyPath is the file holding the vault keypair, either the
	// solana-keygen JSON byte array or a base58 string.
	VaultKeyPath string
	// SkipPreflight disables the node's preflight simulation on broadcast.
	// Preflight on (the default) surfaces an underfunded vault immediately
	// instead of leaving a transaction that will never land.
	SkipPreflight bool

	// Keys is the per-swap deposit keystore. Set it to make this executor the
	// deposit sweeper too: SweepDepositToVault loads a swap's deposit key from
	// it to drain that address into the vault. Left nil, the executor only pays;
	// it never sweeps.
	Keys *AddressSource
	// SweepFeeLamports is what a sweep transaction leaves behind for its own fee,
	// so the deposit account can pay it and still drain to (near) zero. Zero
	// means DefaultSweepFeeLamports.
	SweepFeeLamports uint64
	// SweepReserveLamports is lamports a sweep leaves in the deposit account on
	// top of the fee. The default is zero: a system account can be drained to
	// nothing, and v1 abandons any sub-fee dust rather than reserve for it.
	SweepReserveLamports uint64
}

// DefaultSweepFeeLamports is the base fee a single-signature transfer pays on
// Solana, which is what a sweep must leave in the deposit account to cover its
// own fee. A sweep carries exactly one signature (the deposit key, which is both
// the source and the fee payer), so one base fee is the whole cost.
const DefaultSweepFeeLamports = 5000

// NewExecutor loads the vault key and opens the state directory.
func NewExecutor(cfg ExecutorConfig) (*Executor, error) {
	if err := ensureDir(cfg.StateDir); err != nil {
		return nil, fmt.Errorf("solana executor state dir: %w", err)
	}
	if cfg.VaultKeyPath == "" {
		return nil, errors.New("solana executor: VaultKeyPath must be configured")
	}
	key, err := readKeyFile(cfg.VaultKeyPath)
	if err != nil {
		return nil, fmt.Errorf("solana executor vault key: %w", err)
	}
	fee := cfg.SweepFeeLamports
	if fee == 0 {
		fee = DefaultSweepFeeLamports
	}
	return &Executor{
		cli:   newRPCClient(cfg.RPCURL, cfg.HTTPTimeout),
		dir:   cfg.StateDir,
		vault: key,
		pub:   key.PublicKey(),
		opts: rpc.TransactionOpts{
			SkipPreflight:       cfg.SkipPreflight,
			PreflightCommitment: finality,
		},
		keys:                 cfg.Keys,
		sweepFeeLamports:     fee,
		sweepReserveLamports: cfg.SweepReserveLamports,
		now:                  time.Now,
	}, nil
}

// VaultAddress is the base58 pubkey payouts are funded from.
func (e *Executor) VaultAddress() string { return e.pub.String() }

const payoutRecordVersion = 1

// payoutRecord is the on-disk state of one withdrawal id. TxBase64 is the
// signed transaction: it is what gets rebroadcast, verbatim, forever.
type payoutRecord struct {
	Version int    `json:"version"`
	Chain   string `json:"chain"`
	// Kind is "payout" (the default when absent, for records written before
	// sweeps existed) or "sweep". Both share this record and the same idempotency
	// machinery; Kind only keeps the two auditable and apart in the state dir.
	Kind                 string             `json:"kind,omitempty"`
	WithdrawalID         string             `json:"withdrawal_id"`
	ToAddress            string             `json:"to_address"`
	AmountMinor          int64              `json:"amount_minor"`
	Lamports             uint64             `json:"lamports"`
	From                 string             `json:"from"`
	Signature            string             `json:"signature"`
	Blockhash            string             `json:"blockhash"`
	LastValidBlockHeight uint64             `json:"last_valid_block_height"`
	TxBase64             string             `json:"tx_base64"`
	Signings             int                `json:"signings"`
	Broadcasts           int                `json:"broadcasts"`
	CreatedAt            string             `json:"created_at"`
	UpdatedAt            string             `json:"updated_at"`
	Abandoned            []abandonedAttempt `json:"abandoned,omitempty"`
}

// abandonedAttempt is a signed transaction that expired without ever reaching
// the cluster. Recording it is what makes the re-sign auditable: at most one
// entry per expiry, and the transaction named here provably cannot land.
type abandonedAttempt struct {
	Signature            string `json:"signature"`
	Blockhash            string `json:"blockhash"`
	LastValidBlockHeight uint64 `json:"last_valid_block_height"`
	AbandonedAt          string `json:"abandoned_at"`
	Reason               string `json:"reason"`
}

// Send pays p, exactly once, per the idempotency story on Executor.
//
// The returned txID is the signature of the transaction that carries the
// payout. When Send returns an error and a non-empty txID, that transaction is
// signed and persisted and may still land: the caller retries Send, which
// rebroadcasts it rather than signing another one. Status is authoritative
// about where the payout actually stands.
func (e *Executor) Send(ctx context.Context, p solada.Payout) (string, error) {
	if p.Chain != "" && p.Chain != solada.ChainSolana {
		return "", fmt.Errorf("solana executor: payout is for chain %q", p.Chain)
	}
	name, err := fileNameFor(p.WithdrawalID)
	if err != nil {
		return "", fmt.Errorf("solana executor: withdrawal id: %w", err)
	}
	to, err := solanago.PublicKeyFromBase58(p.ToAddress)
	if err != nil {
		return "", fmt.Errorf("solana executor: to_address %q: %w", p.ToAddress, err)
	}
	lamports, err := lamportsFromMinor(p.AmountMinor)
	if err != nil {
		return "", fmt.Errorf("solana executor: %w", err)
	}
	path := filepath.Join(e.dir, name)

	e.mu.Lock()
	defer e.mu.Unlock()

	rec, err := e.load(path)
	if err != nil {
		return "", err
	}
	if rec == nil {
		rec, err = e.sign(ctx, path, p, to, lamports, nil)
		if err != nil {
			return "", err
		}
		return rec.Signature, e.broadcast(ctx, path, rec)
	}

	// A record exists. Refuse to touch it unless it is the same payout: the
	// same withdrawal id with different terms is a bug upstream, and paying
	// both readings is exactly the failure this type exists to prevent.
	if rec.ToAddress != p.ToAddress || rec.AmountMinor != p.AmountMinor {
		return "", fmt.Errorf(
			"solana executor: withdrawal %s already signed for %d minor to %s, refusing to re-sign for %d minor to %s",
			p.WithdrawalID, rec.AmountMinor, rec.ToAddress, p.AmountMinor, p.ToAddress)
	}

	known, err := e.signatureStatus(ctx, rec.Signature)
	if err != nil {
		return rec.Signature, err
	}
	if known != nil {
		// The cluster has it. It landed, or it is in flight, or it landed and
		// failed: in every case this signature is the payout and nothing new
		// may be signed.
		return rec.Signature, nil
	}

	dead, err := e.expired(ctx, rec)
	if err != nil {
		return rec.Signature, err
	}
	if !dead {
		// Still landable, or not provably dead: rebroadcast the same bytes.
		return rec.Signature, e.broadcast(ctx, path, rec)
	}

	// Never seen by the cluster and its blockhash is gone: this transaction
	// can never land, so signing a replacement cannot double pay.
	rec, err = e.sign(ctx, path, p, to, lamports, rec)
	if err != nil {
		return "", err
	}
	return rec.Signature, e.broadcast(ctx, path, rec)
}

// Status reports where the payout for withdrawalID stands, from the persisted
// signature plus getSignatureStatuses.
//
// A signature the cluster does not know is reported pending, whether or not
// its blockhash has expired: expiry is recoverable and the next Send does the
// recovering. Only a transaction that landed with an on chain error is
// reported failed.
func (e *Executor) Status(ctx context.Context, withdrawalID string) (solada.PayoutStatus, error) {
	name, err := fileNameFor(withdrawalID)
	if err != nil {
		return solada.PayoutStatus{}, fmt.Errorf("solana executor: withdrawal id: %w", err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	rec, err := e.load(filepath.Join(e.dir, name))
	if err != nil {
		return solada.PayoutStatus{}, err
	}
	if rec == nil {
		return solada.PayoutStatus{State: solada.PayoutUnknown}, nil
	}

	known, err := e.signatureStatus(ctx, rec.Signature)
	if err != nil {
		return solada.PayoutStatus{}, err
	}
	if known == nil {
		return solada.PayoutStatus{State: solada.PayoutPending, TxID: rec.Signature}, nil
	}
	if known.Err != nil {
		return solada.PayoutStatus{State: solada.PayoutFailed, TxID: rec.Signature}, nil
	}
	if known.ConfirmationStatus == rpc.ConfirmationStatusFinalized || known.Confirmations == nil {
		return solada.PayoutStatus{State: solada.PayoutFinal, TxID: rec.Signature}, nil
	}
	return solada.PayoutStatus{State: solada.PayoutPending, TxID: rec.Signature}, nil
}

// sign builds, signs and persists a transfer. prev, when set, is the attempt
// being replaced after its blockhash expired; it is recorded as abandoned in
// the same write. The record hits the disk before any broadcast: that
// ordering is what makes a crash recoverable.
func (e *Executor) sign(
	ctx context.Context,
	path string,
	p solada.Payout,
	to solanago.PublicKey,
	lamports uint64,
	prev *payoutRecord,
) (*payoutRecord, error) {
	bh, err := e.cli.GetLatestBlockhash(ctx, finality)
	if err != nil {
		return nil, fmt.Errorf("solana executor: getLatestBlockhash: %w", err)
	}
	if bh == nil || bh.Value == nil {
		return nil, errors.New("solana executor: getLatestBlockhash returned no value")
	}

	tx, err := solanago.NewTransaction(
		[]solanago.Instruction{system.NewTransferInstruction(lamports, e.pub, to).Build()},
		bh.Value.Blockhash,
		solanago.TransactionPayer(e.pub),
	)
	if err != nil {
		return nil, fmt.Errorf("solana executor: build transfer: %w", err)
	}
	if _, err := tx.Sign(func(k solanago.PublicKey) *solanago.PrivateKey {
		if k.Equals(e.pub) {
			return &e.vault
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("solana executor: sign transfer: %w", err)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("solana executor: encode transfer: %w", err)
	}
	if len(tx.Signatures) == 0 {
		return nil, errors.New("solana executor: signed transaction carries no signature")
	}

	now := e.now().UTC().Format(time.RFC3339Nano)
	rec := &payoutRecord{
		Version:              payoutRecordVersion,
		Chain:                string(solada.ChainSolana),
		WithdrawalID:         p.WithdrawalID,
		ToAddress:            p.ToAddress,
		AmountMinor:          p.AmountMinor,
		Lamports:             lamports,
		From:                 e.pub.String(),
		Signature:            tx.Signatures[0].String(),
		Blockhash:            bh.Value.Blockhash.String(),
		LastValidBlockHeight: bh.Value.LastValidBlockHeight,
		TxBase64:             base64.StdEncoding.EncodeToString(raw),
		Signings:             1,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if prev != nil {
		rec.Signings = prev.Signings + 1
		rec.Broadcasts = prev.Broadcasts
		rec.CreatedAt = prev.CreatedAt
		rec.Abandoned = append(append([]abandonedAttempt{}, prev.Abandoned...), abandonedAttempt{
			Signature:            prev.Signature,
			Blockhash:            prev.Blockhash,
			LastValidBlockHeight: prev.LastValidBlockHeight,
			AbandonedAt:          now,
			Reason:               "blockhash_expired",
		})
	}
	if err := e.save(path, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// broadcast sends the persisted bytes as they are. It never re-encodes the
// transaction: the payload on the wire is byte for byte the one on disk.
func (e *Executor) broadcast(ctx context.Context, path string, rec *payoutRecord) error {
	raw, err := base64.StdEncoding.DecodeString(rec.TxBase64)
	if err != nil {
		return fmt.Errorf("solana executor: withdrawal %s: decode persisted transaction: %w", rec.WithdrawalID, err)
	}
	sig, err := e.cli.SendRawTransactionWithOpts(ctx, raw, e.opts)
	switch {
	case err == nil:
		if sig.String() != rec.Signature {
			return fmt.Errorf("solana executor: cluster returned signature %s for persisted %s", sig, rec.Signature)
		}
	case alreadyProcessed(err):
		// The cluster already has this exact transaction. That is the
		// deduplication doing its job, not a failure: the payout is out.
	default:
		return fmt.Errorf("solana executor: sendTransaction %s: %w", rec.Signature, err)
	}
	rec.Broadcasts++
	rec.UpdatedAt = e.now().UTC().Format(time.RFC3339Nano)
	if err := e.save(path, rec); err != nil {
		// The transaction is out; losing the counter is cosmetic, but say so.
		return fmt.Errorf("solana executor: withdrawal %s broadcast but state not updated: %w", rec.WithdrawalID, err)
	}
	return nil
}

// alreadyProcessed reports whether the node refused a broadcast because it has
// already seen this exact transaction. Rebroadcasting a landed transaction is
// the normal end of the retry loop, so this is a success, not an error.
func alreadyProcessed(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already been processed") || strings.Contains(msg, "alreadyprocessed")
}

// signatureStatus returns the cluster's view of sig, or nil when the cluster
// has never heard of it.
func (e *Executor) signatureStatus(ctx context.Context, sig string) (*rpc.SignatureStatusesResult, error) {
	parsed, err := solanago.SignatureFromBase58(sig)
	if err != nil {
		return nil, fmt.Errorf("solana executor: persisted signature %q: %w", sig, err)
	}
	res, err := e.cli.GetSignatureStatuses(ctx, true, parsed)
	if err != nil {
		if errors.Is(err, rpc.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("solana executor: getSignatureStatuses %s: %w", sig, err)
	}
	if res == nil || len(res.Value) == 0 {
		return nil, nil
	}
	return res.Value[0], nil
}

// expired reports whether rec's transaction can never land, which is the only
// condition under which signing a replacement is safe.
//
// It demands that two independent signals agree, because the endpoint is a
// pool and a member lagging behind can make a perfectly live transaction look
// dead: it has not seen the blockhash yet, so it calls it invalid. That node's
// block height is behind too, and a height that has not passed the
// transaction's last valid block yet is proof of nothing. Both signals wrong
// in the same direction is what a lagging node cannot fake.
func (e *Executor) expired(ctx context.Context, rec *payoutRecord) (bool, error) {
	valid, err := e.blockhashValid(ctx, rec.Blockhash)
	if err != nil {
		return false, err
	}
	if valid {
		return false, nil
	}
	if rec.LastValidBlockHeight == 0 {
		// Nothing to cross check against (a record written before the node
		// reported a last valid height).
		return true, nil
	}
	height, err := e.cli.GetBlockHeight(ctx, finality)
	if err != nil {
		return false, fmt.Errorf("solana executor: getBlockHeight: %w", err)
	}
	return height > rec.LastValidBlockHeight, nil
}

// blockhashValid asks whether a transaction carrying this blockhash could
// still be accepted. It asks at finalized commitment on purpose: a blockhash
// already dropped from the finalized queue is dropped on every fork that can
// descend from it, so "invalid" here means invalid forever.
func (e *Executor) blockhashValid(ctx context.Context, blockhash string) (bool, error) {
	hash, err := solanago.HashFromBase58(blockhash)
	if err != nil {
		return false, fmt.Errorf("solana executor: persisted blockhash %q: %w", blockhash, err)
	}
	res, err := e.cli.IsBlockhashValid(ctx, hash, finality)
	if err != nil {
		return false, fmt.Errorf("solana executor: isBlockhashValid %s: %w", blockhash, err)
	}
	if res == nil {
		return false, fmt.Errorf("solana executor: isBlockhashValid %s: no value", blockhash)
	}
	return res.Value, nil
}

// load reads the record at path, or returns nil when there is none.
func (e *Executor) load(path string) (*payoutRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("solana executor: read %s: %w", path, err)
	}
	var rec payoutRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("solana executor: parse %s: %w", path, err)
	}
	if rec.Version != payoutRecordVersion {
		return nil, fmt.Errorf("solana executor: %s: record version %d not supported", path, rec.Version)
	}
	if rec.Signature == "" || rec.TxBase64 == "" {
		return nil, fmt.Errorf("solana executor: %s: record carries no signed transaction", path)
	}
	return &rec, nil
}

func (e *Executor) save(path string, rec *payoutRecord) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("solana executor: encode record %s: %w", rec.WithdrawalID, err)
	}
	if err := writeFileAtomic(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("solana executor: persist record %s: %w", rec.WithdrawalID, err)
	}
	return nil
}
