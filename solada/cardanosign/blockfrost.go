package cardanosign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Blockfrost is the read side of the Cardano executor: the three endpoints the
// payout state machine needs and nothing else. Writes go through the sidecar.
type Blockfrost struct {
	// BaseURL is the API root, for example
	// https://cardano-preprod.blockfrost.io/api/v0 (no trailing slash).
	BaseURL string
	// ProjectID is the Blockfrost project key, sent as the project_id header.
	ProjectID string
	// HTTP is optional; a 30 second client is used when it is nil.
	HTTP *http.Client
}

// APIError is a non 2xx answer from Blockfrost.
type APIError struct {
	Status  int
	Code    string
	Message string
	Path    string
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = e.Code
	}
	return fmt.Sprintf("cardanosign: blockfrost %s: status %d: %s", e.Path, e.Status, msg)
}

// ErrNotFound is what a 404 from Blockfrost unwraps to. On /txs/{hash} it is
// the ordinary answer for a transaction that is not on chain yet, not a fault.
var ErrNotFound = errors.New("cardanosign: not found")

// ErrRateLimited is what a 402, 418 or 429 unwraps to: the free tier budget or
// the burst limit is spent. Callers back off.
var ErrRateLimited = errors.New("cardanosign: rate limited")

func (e *APIError) Unwrap() error {
	switch e.Status {
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusPaymentRequired, http.StatusTeapot, http.StatusTooManyRequests:
		return ErrRateLimited
	}
	return nil
}

// Tx is the slice of Blockfrost's tx_content the depth check needs.
type Tx struct {
	Hash        string `json:"hash"`
	Block       string `json:"block"`
	BlockHeight int64  `json:"block_height"`
	BlockTime   int64  `json:"block_time"`
}

// Block is the slice of Blockfrost's block_content the depth check needs.
type Block struct {
	Hash   string `json:"hash"`
	Height int64  `json:"height"`
	Slot   int64  `json:"slot"`
}

// MetadataEntry is one element of GET /metadata/txs/labels/{label}.
type MetadataEntry struct {
	TxHash string          `json:"tx_hash"`
	JSON   json.RawMessage `json:"json_metadata"`
}

func (b *Blockfrost) client() *http.Client {
	if b.HTTP != nil {
		return b.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (b *Blockfrost) get(ctx context.Context, path string, query url.Values, out any) error {
	if b.BaseURL == "" {
		return errors.New("cardanosign: blockfrost base url is required")
	}
	u := strings.TrimSuffix(b.BaseURL, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("cardanosign: blockfrost request: %w", err)
	}
	if b.ProjectID != "" {
		req.Header.Set("project_id", b.ProjectID)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := b.client().Do(req)
	if err != nil {
		return fmt.Errorf("cardanosign: blockfrost %s: %w", path, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("cardanosign: blockfrost %s: read body: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &APIError{Status: resp.StatusCode, Path: path}
		var decoded struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &decoded) == nil {
			apiErr.Code = decoded.Error
			apiErr.Message = decoded.Message
		}
		return apiErr
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("cardanosign: blockfrost %s: decode: %w", path, err)
	}
	return nil
}

// Tx fetches one transaction by hash. A transaction that is not on chain
// (never submitted, still in the mempool, or dropped) returns ErrNotFound.
func (b *Blockfrost) Tx(ctx context.Context, hash string) (*Tx, error) {
	if hash == "" {
		return nil, errors.New("cardanosign: empty transaction hash")
	}
	var tx Tx
	if err := b.get(ctx, "/txs/"+url.PathEscape(hash), nil, &tx); err != nil {
		return nil, err
	}
	return &tx, nil
}

// LatestBlock fetches the chain tip, the other half of the depth computation.
func (b *Blockfrost) LatestBlock(ctx context.Context) (*Block, error) {
	var blk Block
	if err := b.get(ctx, "/blocks/latest", nil, &blk); err != nil {
		return nil, err
	}
	return &blk, nil
}

// AddressLovelace returns what an address holds right now, in lovelace, which
// on the demo tenant (ADA is scale 6) is also its minor units. The sweeper reads
// it to decide whether a deposit address is worth draining at all.
//
// An address the indexer has never seen holds nothing: Blockfrost answers 404
// and this answers zero, which is the truth for an unfunded deposit address
// rather than an error.
func (b *Blockfrost) AddressLovelace(ctx context.Context, addr string) (int64, error) {
	if addr == "" {
		return 0, errors.New("cardanosign: empty address")
	}
	var out struct {
		Amount []struct {
			Unit     string `json:"unit"`
			Quantity string `json:"quantity"`
		} `json:"amount"`
	}
	if err := b.get(ctx, "/addresses/"+url.PathEscape(addr), nil, &out); err != nil {
		if errors.Is(err, ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	for _, a := range out.Amount {
		if a.Unit != "lovelace" {
			// Native assets ride in the same array and are not ADA.
			continue
		}
		v, err := strconv.ParseInt(a.Quantity, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("cardanosign: address %s holds lovelace %q: %w", addr, a.Quantity, err)
		}
		return v, nil
	}
	return 0, nil
}

// MetadataByLabel returns one page of the transactions that carry metadata
// under label. page is 1 based, count is capped at 100 by the API, and order
// is "asc" (oldest first, the API default) or "desc".
func (b *Blockfrost) MetadataByLabel(ctx context.Context, label string, page, count int, order string) ([]MetadataEntry, error) {
	if label == "" {
		return nil, errors.New("cardanosign: empty metadata label")
	}
	if page < 1 {
		page = 1
	}
	if count < 1 || count > 100 {
		count = 100
	}
	if order != "asc" && order != "desc" {
		order = "desc"
	}
	q := url.Values{}
	q.Set("page", strconv.Itoa(page))
	q.Set("count", strconv.Itoa(count))
	q.Set("order", order)
	var entries []MetadataEntry
	err := b.get(ctx, "/metadata/txs/labels/"+url.PathEscape(label), q, &entries)
	if err != nil {
		// A label nothing has ever used answers 404, which means "no
		// transactions", not a fault.
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return entries, nil
}
