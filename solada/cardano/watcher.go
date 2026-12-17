package cardano

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/clobberhq/clobber/solada"
)

// Watcher policy defaults. Depth is the one that costs money if it is wrong.
const (
	// DefaultDepth is the confirmation depth from docs/solada-demo-plan.md:
	// Cardano finality is probabilistic, and 15 blocks is the demo's stated
	// tolerance. Raising it is always safe; lowering it trades solvency for
	// latency.
	DefaultDepth = 15
	// DefaultPageSize is the address history page size. Blockfrost caps a
	// page at MaxPageSize, and a full page is one request instead of ten.
	DefaultPageSize = MaxPageSize
	// DefaultMinPollInterval is the floor between two polls that reach the
	// network, matching the plan's ">= 10 s" free tier budget.
	DefaultMinPollInterval = 10 * time.Second
	// defaultMaxPages bounds one address scan. An address with more than
	// this much unread history is not a deposit address, and looping forever
	// on it would burn the request budget.
	defaultMaxPages = 1000
)

// Watcher reports finalized deposits into watched addresses on Cardano.
// It implements solada.Watcher.
type Watcher struct {
	client      *Client
	depth       int64
	pageSize    int
	startHeight int64
	minInterval time.Duration
	maxPages    int

	now func() time.Time

	mu       sync.Mutex
	lastPoll time.Time
}

var _ solada.Watcher = (*Watcher)(nil)

// WatcherOption configures a Watcher.
type WatcherOption func(*Watcher)

// WithDepth sets the confirmation depth in blocks. This is the solvency dial:
// a deposit is credited only once its block is this far behind the tip, so a
// rollback shallower than this can never have been paid out.
func WithDepth(blocks int64) WatcherOption {
	return func(w *Watcher) {
		if blocks >= 0 {
			w.depth = blocks
		}
	}
}

// WithPageSize sets the address history page size, capped at MaxPageSize.
func WithPageSize(n int) WatcherOption {
	return func(w *Watcher) {
		if n > 0 {
			if n > MaxPageSize {
				n = MaxPageSize
			}
			w.pageSize = n
		}
	}
}

// WithStartHeight sets the block height from which an address with no cursor
// entry is scanned. The default, 0, reads an address history from its
// beginning, which is right for freshly minted per-swap deposit addresses. Set
// it to the corridor's opening height when watching an address that predates
// the demo, so its old history is not replayed as deposits.
func WithStartHeight(h int64) WatcherOption {
	return func(w *Watcher) {
		if h > 0 {
			w.startHeight = h
		}
	}
}

// WithMinPollInterval sets the floor between two polls that reach the network.
// Poll called sooner returns no deposits, the cursor unchanged, and no error.
// Zero disables the guard, which is what tests want and production does not.
func WithMinPollInterval(d time.Duration) WatcherOption {
	return func(w *Watcher) {
		if d >= 0 {
			w.minInterval = d
		}
	}
}

// withClock replaces the clock behind the poll interval guard, for tests.
func withClock(now func() time.Time) WatcherOption {
	return func(w *Watcher) {
		if now != nil {
			w.now = now
		}
	}
}

// NewWatcher builds a Watcher over a Blockfrost client.
func NewWatcher(c *Client, opts ...WatcherOption) (*Watcher, error) {
	if c == nil {
		return nil, errors.New("cardano: nil blockfrost client")
	}
	w := &Watcher{
		client:      c,
		depth:       DefaultDepth,
		pageSize:    DefaultPageSize,
		minInterval: DefaultMinPollInterval,
		maxPages:    defaultMaxPages,
		now:         time.Now,
	}
	for _, o := range opts {
		o(w)
	}
	return w, nil
}

// Poll returns every deposit into addrs that is at least Depth blocks behind
// the tip and sits at or after the cursor position, along with the cursor to
// pass next time.
//
// Guarantees, in the order they matter:
//
//   - Nothing shallower than Depth is ever returned, on any path. A tip that
//     moves backwards, or a server that ignores the range parameters, costs a
//     wasted request and not a premature credit.
//   - On any error the original cursor comes back unchanged with no deposits.
//     Progress is all or nothing, so a caller that stores the cursor and drops
//     the error can rescan but can never skip.
//   - Re-polling with a stale cursor re-returns deposits already reported; the
//     caller dedupes by TxID plus OutIndex. A fresh cursor advances past what
//     was returned, so the steady state does not re-read old history.
//
// Addresses absent from addrs are dropped from the returned cursor, which
// keeps it the size of the active swap set. Re-adding one later rescans its
// history from StartHeight.
//
// Poll is safe for concurrent use and serializes: two callers do not double
// the request budget, they queue.
func (w *Watcher) Poll(ctx context.Context, cur solada.Cursor, addrs []string) ([]solada.Deposit, solada.Cursor, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	state, err := decodeCursor(cur)
	if err != nil {
		return nil, cur, err
	}
	watched := uniqueAddrs(addrs)
	if len(watched) == 0 {
		next, err := newCursorState().encode()
		if err != nil {
			return nil, cur, err
		}
		return nil, next, nil
	}
	if w.throttled() {
		return nil, cur, nil
	}

	// The budget is spent on the attempt, not on the answer, so a poll that
	// fails still counts against the interval.
	w.markPolled()
	tip, err := w.client.LatestBlock(ctx)
	if err != nil {
		return nil, cur, err
	}
	if tip.Height <= 0 {
		return nil, cur, fmt.Errorf("cardano: blockfrost reported tip height %d", tip.Height)
	}

	// The policy line: the deepest block that counts as final. A block at
	// exactly this height is Depth blocks behind the tip.
	maxHeight := tip.Height - w.depth
	if maxHeight < w.startHeight {
		// Nothing has aged into finality yet. Keep the caller's positions.
		next, err := prune(state, watched).encode()
		if err != nil {
			return nil, cur, err
		}
		return nil, next, nil
	}

	next := prune(state, watched)
	bodies := map[string]TxUTxOs{}
	var deposits []solada.Deposit

	for _, addr := range watched {
		from, ok := next.Addrs[addr]
		if !ok {
			from = position{Height: w.startHeight}
		}
		if from.Height > maxHeight {
			// Already scanned past the policy line for this address.
			continue
		}
		txs, err := w.addressTxs(ctx, addr, from, maxHeight)
		if err != nil {
			return nil, cur, err
		}
		for _, tx := range txs {
			body, ok := bodies[tx.TxHash]
			if !ok {
				body, err = w.client.TxUTxOs(ctx, tx.TxHash)
				if err != nil {
					return nil, cur, fmt.Errorf("cardano: tx %s: %w", tx.TxHash, err)
				}
				bodies[tx.TxHash] = body
			}
			deposits = append(deposits, depositsFrom(addr, tx.TxHash, body)...)
		}
		// The window [from, maxHeight] was read to the end, so everything up
		// to maxHeight is done regardless of what was in it.
		next.Addrs[addr] = position{Height: maxHeight + 1}
	}

	encoded, err := next.encode()
	if err != nil {
		return nil, cur, err
	}
	return deposits, encoded, nil
}

// addressTxs reads one address history over the window [from, maxHeight],
// following pagination. The range is asked of Blockfrost and then enforced
// again locally: the depth guarantee does not depend on the server honoring a
// query parameter.
func (w *Watcher) addressTxs(ctx context.Context, addr string, from position, maxHeight int64) ([]AddressTx, error) {
	p := AddressTxParams{
		To:    strconv.FormatInt(maxHeight, 10),
		Count: w.pageSize,
		Order: "asc",
	}
	if from.Height > 0 || from.TxIndex > 0 {
		p.From = strconv.FormatInt(from.Height, 10) + ":" + strconv.Itoa(from.TxIndex)
	}
	var out []AddressTx
	for page := 1; page <= w.maxPages; page++ {
		p.Page = page
		txs, err := w.client.AddressTransactions(ctx, addr, p)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				// The indexer has never seen this address: an empty history,
				// which is what a deposit address looks like before its
				// deposit lands.
				return out, nil
			}
			return nil, fmt.Errorf("cardano: address %s history: %w", addr, err)
		}
		for _, tx := range txs {
			if tx.BlockHeight > maxHeight {
				// Shallower than the depth policy. Never reported.
				continue
			}
			if !from.atLeast(tx) {
				continue
			}
			out = append(out, tx)
		}
		if len(txs) < w.pageSize {
			return out, nil
		}
	}
	return nil, fmt.Errorf("cardano: address %s history exceeded %d pages", addr, w.maxPages)
}

// depositsFrom turns one transaction body into the deposits it makes to addr.
// A transaction may pay the same address several times; each output is its own
// deposit, told apart by OutIndex.
func depositsFrom(addr, txID string, body TxUTxOs) []solada.Deposit {
	var out []solada.Deposit
	for i, o := range body.Outputs {
		if o.Address != addr {
			continue
		}
		if o.Collateral {
			// The collateral return of a failed script transaction is not a
			// payment to the address.
			continue
		}
		lovelace, ok := lovelaceOf(o)
		if !ok || lovelace <= 0 {
			// Pure native-asset outputs and unparsable amounts are not ADA
			// deposits. This corridor accepts ADA only.
			continue
		}
		idx := i
		if o.OutputIndex != nil {
			idx = *o.OutputIndex
		}
		out = append(out, solada.Deposit{
			Chain:       solada.ChainCardano,
			Address:     addr,
			TxID:        txID,
			OutIndex:    idx,
			AmountMinor: lovelaceToMinor(lovelace),
		})
	}
	return out
}

// lovelaceOf extracts the lovelace amount of an output, ignoring any native
// assets riding along in the same output.
func lovelaceOf(o TxOutput) (int64, bool) {
	for _, a := range o.Amount {
		if a.Unit != "lovelace" {
			continue
		}
		v, err := strconv.ParseInt(a.Quantity, 10, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

// lovelaceToMinor converts a chain amount to the demo tenant's ADA minor
// units. ADA is solada.ScaleADA (6) and a lovelace is 1e-6 ADA, so this is the
// identity: it exists to name the conversion that the SOL side does not get
// for free (lamports are 1e-9 against scale 8), and to give the guard below
// something to guard.
func lovelaceToMinor(lovelace int64) int64 {
	return lovelace
}

// Compile-time guard on that identity: a negative array length does not
// compile, so this pair of declarations fails the build if ADA ever stops
// being scale 6 and the conversion above stops being free.
var (
	_ [solada.ScaleADA - 6]struct{}
	_ [6 - solada.ScaleADA]struct{}
)

// throttled reports whether the last network-reaching poll is too recent.
func (w *Watcher) throttled() bool {
	if w.minInterval <= 0 || w.lastPoll.IsZero() {
		return false
	}
	return w.now().Sub(w.lastPoll) < w.minInterval
}

func (w *Watcher) markPolled() { w.lastPoll = w.now() }

// uniqueAddrs drops empties and duplicates while keeping the caller's order,
// so a repeated address is scanned once and reported once.
func uniqueAddrs(addrs []string) []string {
	seen := make(map[string]struct{}, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a == "" {
			continue
		}
		if _, dup := seen[a]; dup {
			continue
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	return out
}

// prune keeps only the positions of currently watched addresses.
func prune(s cursorState, watched []string) cursorState {
	next := newCursorState()
	for _, a := range watched {
		if p, ok := s.Addrs[a]; ok {
			next.Addrs[a] = p
		}
	}
	return next
}
