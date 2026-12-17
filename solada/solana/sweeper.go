package solana

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/clobberhq/clobber/solada"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
)

// SweepDepositToVault drains a per-swap deposit address into the main vault.
//
// It is the recycling half of the corridor. A deposit lands at a fresh per-swap
// address and is credited to the ledger, but v1 never moved the funds: they pile
// up at scattered addresses while payouts drain a separate vault. This method
// closes the loop, moving a credited deposit into the vault so balanced two-way
// flow becomes self-sustaining. Moving deposit to vault is proof-of-reserves
// neutral (both are summed on the reserve side) and is only ever called after
// the deposit has been credited, so nothing unaccounted moves.
//
// The idempotency story is the payout path's, exactly:
//
//  1. For a swapID never swept before, the transfer is built and signed ONCE
//     and the signed bytes are persisted under the sweep id (sweep-<swapID>)
//     BEFORE the first broadcast.
//  2. Any later call rebroadcasts the SAME bytes: same signature, same
//     transaction, and the cluster deduplicates it.
//  3. The only re-sign is a transaction the cluster has never seen whose
//     blockhash has provably expired (see expired): it can never land, so a
//     replacement cannot double spend. There is never a second live signed sweep
//     transaction for one deposit address.
//
// It returns swept=false with no transaction, and signs nothing, when the
// address holds nothing or only dust below the fee: there is simply nothing to
// move.
func (e *Executor) SweepDepositToVault(ctx context.Context, swapID, vaultAddress string) (txID string, swept bool, err error) {
	if e.keys == nil {
		return "", false, errors.New("solana executor: sweeping is not configured (no keystore)")
	}
	sweepID := sweepID(swapID)
	name, err := fileNameFor(sweepID)
	if err != nil {
		return "", false, fmt.Errorf("solana executor: sweep id: %w", err)
	}
	vault, err := solanago.PublicKeyFromBase58(vaultAddress)
	if err != nil {
		return "", false, fmt.Errorf("solana executor: vault address %q: %w", vaultAddress, err)
	}
	depositKey, err := e.keys.KeyFor(swapID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The deposit key is gone (retention deleted it, or it was never
			// minted): there is nothing this executor can move, and nothing to
			// mark. Not a failure.
			return "", false, nil
		}
		return "", false, fmt.Errorf("solana executor: deposit key %s: %w", swapID, err)
	}
	depositPub := depositKey.PublicKey()
	path := filepath.Join(e.dir, name)

	e.mu.Lock()
	defer e.mu.Unlock()

	rec, err := e.load(path)
	if err != nil {
		return "", false, err
	}
	if rec != nil {
		// A sweep is already signed for this address. Refuse to touch it unless
		// it is the same move: a sweep id whose source or destination changed is
		// a bug upstream, and re-signing it is exactly what this must not do.
		if rec.From != depositPub.String() || rec.ToAddress != vaultAddress {
			return "", false, fmt.Errorf(
				"solana executor: sweep %s already signed for %s to %s, refusing to re-sign for %s to %s",
				sweepID, rec.From, rec.ToAddress, depositPub, vaultAddress)
		}
		known, err := e.signatureStatus(ctx, rec.Signature)
		if err != nil {
			return rec.Signature, true, err
		}
		if known != nil {
			// The cluster has it (landed, in flight, or landed and failed): this
			// signature is the sweep and nothing new may be signed.
			return rec.Signature, true, nil
		}
		dead, err := e.expired(ctx, rec)
		if err != nil {
			return rec.Signature, true, err
		}
		if !dead {
			return rec.Signature, true, e.broadcast(ctx, path, rec)
		}
		// Never seen and its blockhash is gone: signing a replacement for the
		// same amount cannot double spend.
		rec, err = e.signSweep(ctx, path, sweepID, depositKey, depositPub, vault, vaultAddress, rec.Lamports, rec)
		if err != nil {
			return "", false, err
		}
		return rec.Signature, true, e.broadcast(ctx, path, rec)
	}

	// First time for this address: read the balance and decide whether there is
	// anything worth signing. The amount is fixed here and persisted, so every
	// retry rebroadcasts the same bytes rather than chasing a balance that moved.
	bal, err := e.balanceLamports(ctx, depositPub)
	if err != nil {
		return "", false, err
	}
	floor := e.sweepFeeLamports + e.sweepReserveLamports
	if bal <= floor {
		// Zero, or dust that cannot cover the fee: nothing to sweep, no signature.
		return "", false, nil
	}
	amount := bal - floor
	rec, err = e.signSweep(ctx, path, sweepID, depositKey, depositPub, vault, vaultAddress, amount, nil)
	if err != nil {
		return "", false, err
	}
	return rec.Signature, true, e.broadcast(ctx, path, rec)
}

// sweepID is the withdrawal-style id a swap's sweep is persisted and (if ever)
// recovered under. It mirrors the payout key shape, wd-<id>, with its own prefix
// so a sweep and a payout for one swap never share a state file.
func sweepID(swapID string) string { return "sweep-" + swapID }

// balanceLamports reads what an address holds right now, at finalized commitment
// like every other read in this package, guarding the int64 conversion the
// signing arithmetic depends on.
func (e *Executor) balanceLamports(ctx context.Context, pub solanago.PublicKey) (uint64, error) {
	res, err := e.cli.GetBalance(ctx, pub, finality)
	if err != nil {
		return 0, fmt.Errorf("solana executor: getBalance %s: %w", pub, err)
	}
	if res == nil {
		return 0, fmt.Errorf("solana executor: getBalance %s: empty answer", pub)
	}
	if res.Value > math.MaxInt64 {
		return 0, fmt.Errorf("solana executor: %s holds %d lamports, which overflows int64", pub, res.Value)
	}
	return res.Value, nil
}

// signSweep builds, signs and persists a transfer of lamports from the deposit
// key to the vault, with the deposit key as the fee payer and only signer. prev,
// when set, is the attempt being replaced after its blockhash expired; it is
// recorded as abandoned in the same write. The record hits the disk before any
// broadcast: that ordering is what makes a crash recoverable.
func (e *Executor) signSweep(
	ctx context.Context,
	path, sweepID string,
	key solanago.PrivateKey,
	from, to solanago.PublicKey,
	toAddr string,
	lamports uint64,
	prev *payoutRecord,
) (*payoutRecord, error) {
	if lamports == 0 {
		return nil, errors.New("solana executor: refusing to sign a zero-lamport sweep")
	}
	bh, err := e.cli.GetLatestBlockhash(ctx, finality)
	if err != nil {
		return nil, fmt.Errorf("solana executor: getLatestBlockhash: %w", err)
	}
	if bh == nil || bh.Value == nil {
		return nil, errors.New("solana executor: getLatestBlockhash returned no value")
	}

	tx, err := solanago.NewTransaction(
		[]solanago.Instruction{system.NewTransferInstruction(lamports, from, to).Build()},
		bh.Value.Blockhash,
		solanago.TransactionPayer(from),
	)
	if err != nil {
		return nil, fmt.Errorf("solana executor: build sweep: %w", err)
	}
	if _, err := tx.Sign(func(k solanago.PublicKey) *solanago.PrivateKey {
		if k.Equals(from) {
			return &key
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("solana executor: sign sweep: %w", err)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("solana executor: encode sweep: %w", err)
	}
	if len(tx.Signatures) == 0 {
		return nil, errors.New("solana executor: signed sweep carries no signature")
	}

	now := e.now().UTC().Format(time.RFC3339Nano)
	rec := &payoutRecord{
		Version:              payoutRecordVersion,
		Kind:                 "sweep",
		Chain:                string(solada.ChainSolana),
		WithdrawalID:         sweepID,
		ToAddress:            toAddr,
		AmountMinor:          minorFromLamports(int64(lamports)),
		Lamports:             lamports,
		From:                 from.String(),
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
