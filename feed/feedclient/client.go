// Package feedclient is the reference consumer of the Clobber WebSocket feed. It speaks only
// the published protocol: the auth and subscribe frames in, the documented frames out, prev
// chain gap detection, and the documented resync (GET /v1/markets/{symbol}/book over REST, or a
// repeated subscribe when the credential cannot call REST, which is the publishable key's path).
//
// It deliberately imports nothing from this repository: no engine, no gateway, no journal, no
// store. A test in difftest holds that to account with go list. If this client needs a fact, the
// fact must be on the wire, which is what makes it a proof that the protocol is complete: the
// M2 convergence gate runs THIS client against a live cell and compares books.
//
// Concurrency: one reader goroutine (Run), which owns all state. Public accessors copy under a
// mutex. Resyncs run on the reader goroutine too: the REST snapshot is fetched while frames
// buffer in the websocket's own receive queue, which is the contract's "buffer incoming frames
// rather than pausing your reader" advice applied with the simplest possible mechanics.
package feedclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Config wires a Client. FeedURL is the ws:// or wss:// endpoint. Exactly one credential: Key
// (ck_ or pk_) or FeedToken (ft_). RESTBase plus a ck_ Key enables REST resync; without it the
// client resyncs by re-subscribing.
type Config struct {
	FeedURL   string
	RESTBase  string
	Key       string
	FeedToken string
	Account   string

	// OnFrame, when set, sees every raw frame before the client processes it. Diagnostics only.
	OnFrame func(raw []byte)
	// DropFrame, when set, may return true to discard a frame BEFORE processing, simulating a
	// consumer that swallowed it. The difftest gate uses this to force a detectable gap.
	DropFrame func(raw []byte) bool
}

// Book is one market's state as the client sees it: absolute sizes by price, decimal strings
// exactly as the wire carries them.
type Book struct {
	Seq  uint64
	Bids map[string]string
	Asks map[string]string
}

// clone deep-copies for the public accessor.
func (b *Book) clone() Book {
	out := Book{Seq: b.Seq, Bids: make(map[string]string, len(b.Bids)), Asks: make(map[string]string, len(b.Asks))}
	for k, v := range b.Bids {
		out.Bids[k] = v
	}
	for k, v := range b.Asks {
		out.Asks[k] = v
	}
	return out
}

// Client is one connection. Create with Dial, subscribe, then Run.
type Client struct {
	cfg Config
	ws  *websocket.Conn

	mu      sync.Mutex
	books   map[string]*Book
	chain   map[string]chainState // prev chain per market
	lastEnv uint64
	resyncs int
	gaps    int // chain breaks detected (each triggers a resync when the market has a book)

	subAcks []chan struct{} // FIFO: the server answers subscribes in order

	httpc *http.Client
}

// chainState is one market's position in the prev chain. loose marks the state right after a
// REST resync: the server's chain did not re-anchor (it never learned we lost anything), so the
// next acceptable frame is the first one that BRIDGES the snapshot, prev at or below it and seq
// above it, per the contract's step 3. A WebSocket snapshot re-anchors exactly instead.
type chainState struct {
	last  uint64
	loose bool
}

// frame is the superset decoder for every server frame.
type frame struct {
	Type    string `json:"type,omitempty"`
	Channel string `json:"channel,omitempty"`
	Market  string `json:"market,omitempty"`
	Symbol  string `json:"symbol,omitempty"`
	Seq     uint64 `json:"seq,omitempty"`
	Prev    uint64 `json:"prev,omitempty"`
	Event   string `json:"event,omitempty"`

	Bids [][2]string `json:"bids,omitempty"`
	Asks [][2]string `json:"asks,omitempty"`
}

// Dial connects and authenticates. The server's authenticated frame is awaited here, so a
// returned Client is identified and ready to subscribe.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	ws, _, err := websocket.Dial(ctx, cfg.FeedURL, nil)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(1 << 24) // snapshots of deep books exceed the library's 32K default
	c := &Client{
		cfg:   cfg,
		ws:    ws,
		books: make(map[string]*Book),
		chain: make(map[string]chainState),
		httpc: &http.Client{Timeout: 10 * time.Second},
	}
	auth := map[string]string{"op": "auth"}
	if cfg.FeedToken != "" {
		auth["feed_token"] = cfg.FeedToken
	} else {
		auth["key"] = cfg.Key
	}
	if cfg.Account != "" {
		auth["account"] = cfg.Account
	}
	if err := c.send(ctx, auth); err != nil {
		ws.CloseNow()
		return nil, err
	}
	_, raw, err := ws.Read(ctx)
	if err != nil {
		ws.CloseNow()
		return nil, fmt.Errorf("waiting for authenticated: %w", err)
	}
	var f frame
	if err := json.Unmarshal(raw, &f); err != nil || f.Type != "authenticated" {
		ws.CloseNow()
		return nil, fmt.Errorf("expected an authenticated frame, got %s", raw)
	}
	return c, nil
}

// Subscribe sends one subscribe op. The ack is routed by Run, so Run must already be going; the
// returned channel closes when the subscribed confirmation arrives.
func (c *Client) Subscribe(ctx context.Context, channels, markets []string) (<-chan struct{}, error) {
	ack := make(chan struct{})
	c.mu.Lock()
	c.subAcks = append(c.subAcks, ack)
	c.mu.Unlock()
	req := map[string]any{"op": "subscribe", "channels": channels}
	if len(markets) > 0 {
		req["markets"] = markets
	}
	if err := c.send(ctx, req); err != nil {
		return nil, err
	}
	return ack, nil
}

// Run is the reader loop. It returns the websocket's terminal error; a server close code is
// recoverable from it with websocket.CloseStatus.
func (c *Client) Run(ctx context.Context) error {
	for {
		_, raw, err := c.ws.Read(ctx)
		if err != nil {
			return err
		}
		if c.cfg.OnFrame != nil {
			c.cfg.OnFrame(raw)
		}
		if c.cfg.DropFrame != nil && c.cfg.DropFrame(raw) {
			continue
		}
		var f frame
		if err := json.Unmarshal(raw, &f); err != nil {
			return fmt.Errorf("unparseable frame: %w", err)
		}
		if err := c.apply(ctx, &f); err != nil {
			return err
		}
	}
}

// Close tears the connection down.
func (c *Client) Close() error { return c.ws.Close(websocket.StatusNormalClosure, "") }

// BookOf returns a copy of the client's book for a market and whether one exists yet.
func (c *Client) BookOf(symbol string) (Book, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.books[symbol]
	if !ok {
		return Book{}, false
	}
	return b.clone(), true
}

// Resyncs reports how many resyncs this client performed.
func (c *Client) Resyncs() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resyncs
}

// Gaps reports how many chain breaks the client detected.
func (c *Client) Gaps() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gaps
}

func (c *Client) send(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.ws.Write(ctx, websocket.MessageText, data)
}

// apply processes one frame: acks, snapshots, chain accounting, book maintenance, resync.
func (c *Client) apply(ctx context.Context, f *frame) error {
	switch {
	case f.Type == "subscribed":
		c.mu.Lock()
		if len(c.subAcks) > 0 {
			close(c.subAcks[0])
			c.subAcks = c.subAcks[1:]
		}
		c.mu.Unlock()
		return nil

	case f.Channel == "book" && f.Type == "snapshot":
		c.mu.Lock()
		c.installSnapshot(f)
		c.mu.Unlock()
		return nil

	case f.Channel == "ticker" || f.Channel == "" || f.Seq == 0:
		// Derived frames and rejected order frames are exempt from gap checking.
		return nil

	case f.Market == "":
		// The environment stream: chain-checked, no book to resync.
		c.mu.Lock()
		if c.lastEnv != 0 && f.Prev != c.lastEnv {
			c.gaps++
		}
		c.lastEnv = f.Seq
		c.mu.Unlock()
		return nil
	}

	// A sequenced market frame. Verify the chain, then let the book frames mutate state.
	c.mu.Lock()
	st, tracked := c.chain[f.Market]
	if tracked && f.Seq <= st.last {
		// Already inside a snapshot we hold. Around subscribes and resyncs only.
		c.mu.Unlock()
		return nil
	}
	intact := !tracked ||
		(st.loose && f.Prev <= st.last) || // bridging frame after a REST resync
		(!st.loose && f.Prev == st.last)
	hasBook := c.books[f.Market] != nil
	if intact {
		c.chain[f.Market] = chainState{last: f.Seq}
		if f.Channel == "book" && hasBook {
			applyDelta(c.books[f.Market], f)
		}
		c.mu.Unlock()
		return nil
	}
	c.gaps++
	if !hasBook {
		// A gap on a bookless subscription is recorded, the chain restarts here, life goes on:
		// there is no book to have corrupted and nothing REST could rebuild.
		c.chain[f.Market] = chainState{last: f.Seq}
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	return c.resync(ctx, f)
}

// installSnapshot replaces the market's book and re-anchors its chain, under c.mu. A WebSocket
// snapshot re-anchors the SERVER side chain too, so the next frame's prev equals this seq
// exactly: no loose mode.
func (c *Client) installSnapshot(f *frame) {
	b := &Book{Seq: f.Seq, Bids: make(map[string]string), Asks: make(map[string]string)}
	for _, l := range f.Bids {
		b.Bids[l[0]] = l[1]
	}
	for _, l := range f.Asks {
		b.Asks[l[0]] = l[1]
	}
	c.books[f.Market] = b
	c.chain[f.Market] = chainState{last: f.Seq}
}

// applyDelta assigns absolute sizes; zero means the level is gone. Under c.mu.
func applyDelta(b *Book, f *frame) {
	assign := func(side map[string]string, levels [][2]string) {
		for _, l := range levels {
			if isZero(l[1]) {
				delete(side, l[0])
			} else {
				side[l[0]] = l[1]
			}
		}
	}
	assign(b.Bids, f.Bids)
	assign(b.Asks, f.Asks)
	b.Seq = f.Seq
}

func isZero(dec string) bool {
	for _, r := range dec {
		if r != '0' && r != '.' {
			return false
		}
	}
	return true
}

// resync is the contract's three step recovery, entered after the chain broke at frame f. The
// broken frame itself is NOT applied: everything at or below the fresh snapshot's seq is inside
// it, and frames above it arrive later and chain from it (the snapshot re-anchored last).
func (c *Client) resync(ctx context.Context, f *frame) error {
	c.mu.Lock()
	c.resyncs++
	market := f.Market
	c.mu.Unlock()

	if c.cfg.RESTBase != "" && len(c.cfg.Key) >= 3 && c.cfg.Key[:3] == "ck_" {
		snap, err := c.fetchBookREST(ctx, market)
		if err != nil {
			return fmt.Errorf("resync %s: %w", market, err)
		}
		c.mu.Lock()
		// Steps 1 and 2 happened; step 3 is the loose chain state: frames at or below the
		// snapshot's seq are discarded, the first frame bridging it is accepted, chaining is
		// exact again from there. The frame in hand goes through the same rule.
		c.books[market] = snap
		c.chain[market] = chainState{last: snap.Seq, loose: true}
		if f.Seq > snap.Seq && f.Prev <= snap.Seq {
			if f.Channel == "book" {
				applyDelta(c.books[market], f)
			}
			c.chain[market] = chainState{last: f.Seq}
		}
		c.mu.Unlock()
		return nil
	}

	// No REST credential: the publishable key's path. Re-subscribe; the fresh snapshot that
	// answers re-anchors the chain, and until it arrives untracked frames touch nothing (the
	// book is gone and a bookless chain restart is harmless).
	c.mu.Lock()
	delete(c.books, market) // cold, per the contract
	delete(c.chain, market) // the snapshot will re-anchor
	c.mu.Unlock()
	_, err := c.Subscribe(ctx, []string{"book"}, []string{market})
	return err
}

// restBook is the REST body of GET /v1/markets/{symbol}/book.
type restBook struct {
	Symbol string      `json:"symbol"`
	Seq    uint64      `json:"seq"`
	Bids   [][2]string `json:"bids"`
	Asks   [][2]string `json:"asks"`
}

func (c *Client) fetchBookREST(ctx context.Context, market string) (*Book, error) {
	url := fmt.Sprintf("%s/v1/markets/%s/book?depth=500", c.cfg.RESTBase, market)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Key)
	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET book: %s", resp.Status)
	}
	var rb restBook
	if err := json.NewDecoder(resp.Body).Decode(&rb); err != nil {
		return nil, err
	}
	b := &Book{Seq: rb.Seq, Bids: make(map[string]string), Asks: make(map[string]string)}
	for _, l := range rb.Bids {
		b.Bids[l[0]] = l[1]
	}
	for _, l := range rb.Asks {
		b.Asks[l[0]] = l[1]
	}
	return b, nil
}

// SortedLevels renders one side of a book as sorted [price, size] pairs, for comparisons.
func SortedLevels(side map[string]string) [][2]string {
	out := make([][2]string, 0, len(side))
	for p, q := range side {
		out = append(out, [2]string{p, q})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}
