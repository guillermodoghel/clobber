package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/clobberhq/clobber/solada"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

var _ solada.Watcher = (*Watcher)(nil)

// Watcher tails Solana for native SOL arriving at the watched deposit
// addresses. It implements solada.Watcher.
//
// Every read is at finalized commitment, which is the entire finality policy:
// getSignaturesForAddress lists only finalized signatures, getTransaction
// reads the finalized transaction, and the amount is the watched account's
// postBalance minus its preBalance, which is robust against how the lamports
// arrived (a plain system transfer, a CPI, several instructions in one
// transaction) because it reads the settled effect rather than the intent.
type Watcher struct {
	cli *rpc.Client

	pageLimit int
	maxPages  int
}

// WatcherConfig configures a Watcher.
type WatcherConfig struct {
	// RPCURL is the JSON-RPC endpoint. Empty means DefaultRPCURL (devnet).
	RPCURL string
	// HTTPTimeout bounds one RPC call. Zero means DefaultHTTPTimeout.
	HTTPTimeout time.Duration
	// PageLimit is the getSignaturesForAddress page size, 1 to 1000.
	// Zero means 1000.
	PageLimit int
	// MaxPages caps how far one Poll walks back per address. Zero means 10.
	// Hitting the cap is an error rather than a silent truncation: a
	// truncated backfill would skip deposits.
	MaxPages int
}

// NewWatcher builds a Watcher from cfg.
func NewWatcher(cfg WatcherConfig) (*Watcher, error) {
	limit := cfg.PageLimit
	if limit == 0 {
		limit = 1000
	}
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("solana watcher: PageLimit %d out of range 1..1000", limit)
	}
	pages := cfg.MaxPages
	if pages == 0 {
		pages = 10
	}
	if pages < 1 {
		return nil, fmt.Errorf("solana watcher: MaxPages %d must be positive", pages)
	}
	return &Watcher{
		cli:       newRPCClient(cfg.RPCURL, cfg.HTTPTimeout),
		pageLimit: limit,
		maxPages:  pages,
	}, nil
}

// cursorState is the opaque cursor: the last signature processed per address.
// It is JSON so the orchestrator can persist it in its state file as bytes and
// a human can read it during an incident.
type cursorState struct {
	V    int               `json:"v"`
	Last map[string]string `json:"last"`
}

const cursorVersion = 1

func decodeCursor(cur solada.Cursor) (cursorState, error) {
	st := cursorState{V: cursorVersion, Last: map[string]string{}}
	if len(cur) == 0 {
		return st, nil
	}
	var got cursorState
	if err := json.Unmarshal(cur, &got); err != nil {
		return st, fmt.Errorf("solana watcher: decode cursor: %w", err)
	}
	if got.V != cursorVersion {
		return st, fmt.Errorf("solana watcher: cursor version %d not supported", got.V)
	}
	if got.Last == nil {
		got.Last = map[string]string{}
	}
	return got, nil
}

func encodeCursor(st cursorState) (solada.Cursor, error) {
	st.V = cursorVersion
	if st.Last == nil {
		st.Last = map[string]string{}
	}
	// encoding/json sorts map keys, so the same state always encodes to the
	// same bytes: the caller can compare cursors to see whether it moved.
	b, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("solana watcher: encode cursor: %w", err)
	}
	return solada.Cursor(b), nil
}

// Poll returns the finalized deposits into addrs that appear after cur, plus
// the cursor to hand back next time.
//
// Calling it again with the same cursor is safe: it re-reads the same window
// and returns the same deposits, identified by (TxID, OutIndex), for the
// caller to dedupe. Any RPC failure returns the incoming cursor unchanged and
// no deposits, so the next poll retries the whole window rather than stepping
// over an address it could not read. The returned cursor carries only the
// addresses passed in: dropping an address forgets its position, and adding it
// back re-emits its history for the caller to dedupe.
func (w *Watcher) Poll(ctx context.Context, cur solada.Cursor, addrs []string) ([]solada.Deposit, solada.Cursor, error) {
	prev, err := decodeCursor(cur)
	if err != nil {
		return nil, cur, err
	}
	next := cursorState{V: cursorVersion, Last: make(map[string]string, len(addrs))}

	var out []solada.Deposit
	for _, addr := range addrs {
		if _, done := next.Last[addr]; done {
			// The same address listed twice would otherwise be read twice.
			continue
		}
		pub, err := solanago.PublicKeyFromBase58(addr)
		if err != nil {
			return nil, cur, fmt.Errorf("solana watcher: address %q: %w", addr, err)
		}
		// Carry the position forward even if this poll finds nothing new.
		next.Last[addr] = prev.Last[addr]

		sigs, err := w.newSignatures(ctx, pub, prev.Last[addr])
		if err != nil {
			return nil, cur, err
		}
		for _, sig := range sigs {
			if sig.Err != nil {
				// A failed transaction moved no lamports.
				continue
			}
			dep, ok, err := w.deposit(ctx, addr, pub, sig.Signature)
			if err != nil {
				return nil, cur, err
			}
			if ok {
				out = append(out, dep)
			}
		}
		if n := len(sigs); n > 0 {
			next.Last[addr] = sigs[n-1].Signature.String()
		}
	}

	nextCur, err := encodeCursor(next)
	if err != nil {
		return nil, cur, err
	}
	return out, nextCur, nil
}

// Balance returns what an address holds right now, in SOL minor units
// (solada.ScaleSOL), read at finalized commitment like everything else in this
// package. The sub-minor remainder floors away exactly as a deposit's does, so
// a vault balance and a credited deposit are the same arithmetic and a proof of
// reserves comparison never reads high.
//
// It takes an address and not a key: the monitor that calls this watches the
// vault without ever opening the vault's key file.
func (w *Watcher) Balance(ctx context.Context, address string) (int64, error) {
	pub, err := solanago.PublicKeyFromBase58(address)
	if err != nil {
		return 0, fmt.Errorf("solana balance: address %q: %w", address, err)
	}
	res, err := w.cli.GetBalance(ctx, pub, finality)
	if err != nil {
		return 0, fmt.Errorf("solana balance: getBalance %s: %w", pub, err)
	}
	if res == nil {
		return 0, fmt.Errorf("solana balance: getBalance %s: empty answer", pub)
	}
	if res.Value > math.MaxInt64 {
		return 0, fmt.Errorf("solana balance: %s holds %d lamports, which overflows int64", pub, res.Value)
	}
	return minorFromLamports(int64(res.Value)), nil
}

// newSignatures returns the finalized signatures for pub that are newer than
// untilSig, oldest first. It pages backwards with `before` so a burst larger
// than one page is not silently truncated.
func (w *Watcher) newSignatures(ctx context.Context, pub solanago.PublicKey, untilSig string) ([]*rpc.TransactionSignature, error) {
	var until solanago.Signature
	if untilSig != "" {
		var err error
		until, err = solanago.SignatureFromBase58(untilSig)
		if err != nil {
			return nil, fmt.Errorf("solana watcher: cursor signature %q: %w", untilSig, err)
		}
	}

	var (
		newestFirst []*rpc.TransactionSignature
		before      solanago.Signature
		complete    bool
	)
	limit := w.pageLimit
	for page := 0; page < w.maxPages; page++ {
		opts := &rpc.GetSignaturesForAddressOpts{
			Limit:      &limit,
			Commitment: finality,
			Until:      until,
			Before:     before,
		}
		got, err := w.cli.GetSignaturesForAddressWithOpts(ctx, pub, opts)
		if err != nil {
			return nil, fmt.Errorf("solana watcher: getSignaturesForAddress %s: %w", pub, err)
		}
		newestFirst = append(newestFirst, got...)
		if len(got) < limit {
			complete = true
			break
		}
		before = got[len(got)-1].Signature
	}
	if !complete {
		return nil, fmt.Errorf(
			"solana watcher: address %s has more than %d new signatures, refusing to truncate the backfill",
			pub, w.maxPages*limit)
	}

	oldestFirst := make([]*rpc.TransactionSignature, 0, len(newestFirst))
	for i := len(newestFirst) - 1; i >= 0; i-- {
		oldestFirst = append(oldestFirst, newestFirst[i])
	}
	return oldestFirst, nil
}

// deposit reads one finalized transaction and reports what it credited to the
// watched address. ok is false when the transaction credited nothing (an
// outgoing or neutral balance delta) or credited less than one minor unit.
func (w *Watcher) deposit(ctx context.Context, addr string, pub solanago.PublicKey, sig solanago.Signature) (solada.Deposit, bool, error) {
	maxVersion := uint64(0)
	res, err := w.cli.GetTransaction(ctx, sig, &rpc.GetTransactionOpts{
		Encoding:                       solanago.EncodingJSON,
		Commitment:                     finality,
		MaxSupportedTransactionVersion: &maxVersion,
	})
	if err != nil {
		if errors.Is(err, rpc.ErrNotFound) {
			// The signature came back as finalized a moment ago, so a node
			// that cannot serve the transaction is lagging behind the one
			// that listed it (public devnet is a pool). Fail the poll: the
			// cursor does not advance and the next poll retries. Skipping it
			// would step over a deposit.
			return solada.Deposit{}, false, fmt.Errorf(
				"solana watcher: getTransaction %s: not found at finalized commitment", sig)
		}
		return solada.Deposit{}, false, fmt.Errorf("solana watcher: getTransaction %s: %w", sig, err)
	}
	if res.Meta == nil {
		return solada.Deposit{}, false, fmt.Errorf("solana watcher: getTransaction %s: no meta", sig)
	}
	if res.Meta.Err != nil {
		return solada.Deposit{}, false, nil
	}
	if res.Transaction == nil {
		return solada.Deposit{}, false, fmt.Errorf("solana watcher: getTransaction %s: no transaction", sig)
	}
	tx, err := res.Transaction.GetTransaction()
	if err != nil {
		return solada.Deposit{}, false, fmt.Errorf("solana watcher: getTransaction %s: decode: %w", sig, err)
	}
	if tx == nil {
		return solada.Deposit{}, false, fmt.Errorf("solana watcher: getTransaction %s: empty transaction", sig)
	}

	keys := accountKeys(tx, res.Meta)
	idx := -1
	for i, k := range keys {
		if k.Equals(pub) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return solada.Deposit{}, false, fmt.Errorf(
			"solana watcher: getTransaction %s: watched address %s not among the account keys", sig, pub)
	}
	if len(res.Meta.PreBalances) != len(keys) || len(res.Meta.PostBalances) != len(keys) {
		return solada.Deposit{}, false, fmt.Errorf(
			"solana watcher: getTransaction %s: balance arrays (%d pre, %d post) do not match %d account keys",
			sig, len(res.Meta.PreBalances), len(res.Meta.PostBalances), len(keys))
	}

	delta := int64(res.Meta.PostBalances[idx]) - int64(res.Meta.PreBalances[idx])
	minor := minorFromLamports(delta)
	if minor <= 0 {
		// Outgoing, neutral, or dust below one minor unit: nothing to credit.
		return solada.Deposit{}, false, nil
	}
	return solada.Deposit{
		Chain:       solada.ChainSolana,
		Address:     addr,
		TxID:        sig.String(),
		OutIndex:    0,
		AmountMinor: minor,
	}, true, nil
}

// accountKeys returns the account list in the order the balance arrays are
// indexed: the message's static keys, then the addresses a versioned
// transaction loaded from lookup tables, writable before readonly.
func accountKeys(tx *solanago.Transaction, meta *rpc.TransactionMeta) []solanago.PublicKey {
	keys := make([]solanago.PublicKey, 0, len(tx.Message.AccountKeys)+len(meta.LoadedAddresses.Writable)+len(meta.LoadedAddresses.ReadOnly))
	keys = append(keys, tx.Message.AccountKeys...)
	keys = append(keys, meta.LoadedAddresses.Writable...)
	keys = append(keys, meta.LoadedAddresses.ReadOnly...)
	return keys
}
