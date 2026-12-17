package cardanosign

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/clobberhq/clobber/solada"
)

// SweepDepositToVault drains a per-swap deposit address into the main vault.
//
// It is the recycling half of the corridor: a deposit lands at a fresh per-swap
// address and is credited to the ledger, but v1 never moved the funds. This
// spends the deposit address's UTxOs to the vault, everything minus the fee, so
// balanced two-way flow becomes self-sustaining. Deposit to vault is proof of
// reserves neutral (both are summed on the reserve side) and is only ever called
// after the deposit has been credited.
//
// Idempotency is the payout path's, exactly: an intent record keyed by the sweep
// id (sweep-<swapID>) is written to disk BEFORE the sidecar runs; the sweep id is
// stamped into the transaction's metadata so the chain itself remembers it; and
// a record whose outcome is unknown refuses to run a second sidecar until the
// recovery grace has passed and the metadata search has come up empty. The
// caller holds the daemon-wide payout semaphore, so a sweep and a payout never
// spawn two sidecars at once on the box.
//
// It returns swept=false with no transaction, and runs no sidecar, when the
// address holds nothing or only dust below SweepMinLovelace.
func (e *Executor) SweepDepositToVault(ctx context.Context, swapID, vaultAddress string) (txID string, swept bool, err error) {
	if e.cfg.Keystore == nil {
		return "", false, errors.New("cardanosign: sweeping is not configured (no keystore)")
	}
	if err := checkID(swapID); err != nil {
		return "", false, err
	}
	if vaultAddress == "" {
		return "", false, errors.New("cardanosign: sweep needs a vault address")
	}
	// The vault is a destination the sidecar will pay, so gate it exactly as a
	// payout destination: right network, no script credential that could lock it.
	if err := e.ValidatePayoutAddress(vaultAddress); err != nil {
		return "", false, fmt.Errorf("cardanosign: sweep destination: %w", err)
	}
	sweepID := "sweep-" + swapID
	if err := checkID(sweepID); err != nil {
		return "", false, fmt.Errorf("cardanosign: sweep id: %w", err)
	}
	keyFile, err := e.cfg.Keystore.KeyPath(swapID)
	if err != nil {
		return "", false, err
	}
	depositAddr, err := e.cfg.Keystore.AddressFor(swapID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// No deposit key on disk (never minted, or already reaped): nothing to
			// move, nothing to mark. Not a failure.
			return "", false, nil
		}
		return "", false, err
	}

	lock := e.lockFor(sweepID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := e.store.load(sweepID)
	switch {
	case err == nil:
		if rec.ToAddress != vaultAddress {
			return "", false, fmt.Errorf("%w: sweep %s was to %s, now %s", ErrConflict, sweepID, rec.ToAddress, vaultAddress)
		}
	case errors.Is(err, os.ErrNotExist):
		// No local trace. The chain is the authority (a restored state dir could
		// be younger than the sweep), so ask it before minting an intent.
		txID, err := e.searchMetadata(ctx, sweepID)
		if err != nil {
			return "", false, err
		}
		now := e.now().UTC()
		rec = e.newSweepRecord(sweepID, vaultAddress, 0, now)
		if txID != "" {
			// Someone already swept this address: adopt it, never sweep twice.
			rec.State = stateSubmitted
			rec.TxID = txID
			if err := e.store.save(rec); err != nil {
				return "", false, err
			}
			return txID, true, nil
		}
		// Only now spend a Blockfrost read on the balance: if the address is empty
		// or holds only dust, there is nothing to sweep and no intent is minted.
		bal, err := e.bf.AddressLovelace(ctx, depositAddr)
		if err != nil {
			return "", false, err
		}
		if bal < e.cfg.SweepMinLovelace {
			return "", false, nil
		}
		rec.AmountLovelace = bal
		if err := e.store.save(rec); err != nil {
			return "", false, err
		}
	default:
		return "", false, err
	}

	if rec.State != stateIntent {
		// An earlier attempt exists. Let the chain speak first, and never spawn a
		// second sidecar while an unresolved one might still be in the mempool.
		status, err := e.resolve(ctx, rec)
		if err != nil {
			return "", false, err
		}
		switch status.State {
		case solada.PayoutFinal, solada.PayoutPending:
			return status.TxID, true, nil
		default:
			if !rec.State.settled() {
				if rec.LastAttemptAt.IsZero() {
					return "", false, fmt.Errorf("%w: %s is in state %s with no attempt time",
						ErrUnresolved, rec.WithdrawalID, rec.State)
				}
				if e.now().Sub(rec.LastAttemptAt) < e.cfg.RecoveryGrace {
					return "", false, fmt.Errorf("%w: %s (state %s, retry after %s)",
						ErrUnresolved, rec.WithdrawalID, rec.State, e.cfg.RecoveryGrace)
				}
			}
		}
	}

	txID, err = e.attemptSweep(ctx, rec, keyFile)
	if err != nil {
		return "", false, err
	}
	return txID, true, nil
}

// newSweepRecord is the intent for one sweep, mirroring a payout intent but
// stamped as a sweep and carrying the vault as the destination.
func (e *Executor) newSweepRecord(sweepID, vault string, lovelace int64, now time.Time) *record {
	return &record{
		WithdrawalID:   sweepID,
		Chain:          string(solada.ChainCardano),
		Network:        string(e.cfg.Network),
		Kind:           "sweep",
		ToAddress:      vault,
		AmountLovelace: lovelace,
		MetadataLabel:  e.cfg.MetadataLabel,
		State:          stateIntent,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
}

// attemptSweep runs the sidecar in sweep mode exactly once: the swap's deposit
// key is the source wallet, the vault is the destination, and the sidecar drains
// everything minus the fee. It shares dispatch with the payout path, so the
// intent is durable before the sidecar runs and its phase is read back the same
// way.
func (e *Executor) attemptSweep(ctx context.Context, rec *record, depositKeyFile string) (string, error) {
	return e.dispatch(ctx, rec, "sweep", sidecarRequest{
		Network:       string(e.cfg.Network),
		BlockfrostKey: e.cfg.BlockfrostKey,
		BlockfrostURL: e.cfg.BlockfrostURL,
		VaultKeyFile:  depositKeyFile,
		ToAddress:     rec.ToAddress,
		WithdrawalID:  rec.WithdrawalID,
		MetadataLabel: rec.MetadataLabel,
		Sweep:         true,
	})
}
