package cardano

import (
	"encoding/json"
	"fmt"

	"github.com/clobberhq/clobber/solada"
)

// cursorVersion is bumped whenever the encoding changes shape. An older or
// newer cursor is rejected rather than misread: a wrong cursor either rescans
// (harmless) or skips (a missed deposit), and only one of those is survivable.
const cursorVersion = 1

// cursorChain guards against a cursor from another chain's watcher being fed
// to this one, which would silently look like "no progress yet".
const cursorChain = string(solada.ChainCardano)

// position is the next place to read, inclusive: the scan resumes at
// transaction TxIndex of block Height. Blockfrost orders an address history by
// exactly this pair, so it is enough to resume anywhere.
type position struct {
	Height  int64 `json:"h"`
	TxIndex int   `json:"i"`
}

// atLeast reports whether tx sits at or after p in history order.
func (p position) atLeast(tx AddressTx) bool {
	if tx.BlockHeight != p.Height {
		return tx.BlockHeight > p.Height
	}
	return tx.TxIndex >= p.TxIndex
}

// cursorState is the decoded cursor: one position per watched address. Only
// the addresses passed to the most recent Poll are kept, so the cursor stays
// the size of the active swap set instead of growing forever.
type cursorState struct {
	Version int                 `json:"v"`
	Chain   string              `json:"chain"`
	Addrs   map[string]position `json:"addrs"`
}

func newCursorState() cursorState {
	return cursorState{Version: cursorVersion, Chain: cursorChain, Addrs: map[string]position{}}
}

func decodeCursor(cur solada.Cursor) (cursorState, error) {
	if len(cur) == 0 {
		return newCursorState(), nil
	}
	var s cursorState
	if err := json.Unmarshal(cur, &s); err != nil {
		return cursorState{}, fmt.Errorf("cardano: decode cursor: %w", err)
	}
	if s.Version != cursorVersion {
		return cursorState{}, fmt.Errorf("cardano: cursor version %d, want %d", s.Version, cursorVersion)
	}
	if s.Chain != cursorChain {
		return cursorState{}, fmt.Errorf("cardano: cursor chain %q, want %q", s.Chain, cursorChain)
	}
	if s.Addrs == nil {
		s.Addrs = map[string]position{}
	}
	return s, nil
}

// encode marshals the state. encoding/json sorts map keys, so the same state
// always produces the same bytes: a caller diffing cursors sees real progress
// and not encoding noise.
func (s cursorState) encode() (solada.Cursor, error) {
	if s.Addrs == nil {
		s.Addrs = map[string]position{}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("cardano: encode cursor: %w", err)
	}
	return solada.Cursor(b), nil
}
