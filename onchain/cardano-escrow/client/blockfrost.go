package client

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

// Blockfrost is the read side of the Cardano escrow client: the two endpoints
// the escrow queries need and nothing else. Writes (fund, payout) go through
// the sidecar. It mirrors solada/cardanosign/blockfrost.go so the two Cardano
// integrations read the chain the same way.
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
	return fmt.Sprintf("escrowclient: blockfrost %s: status %d: %s", e.Path, e.Status, msg)
}

// ErrNotFound is what a 404 unwraps to. For a script address with no UTxOs, or
// a datum the indexer has not seen, it is the ordinary answer, not a fault.
var ErrNotFound = errors.New("escrowclient: not found")

// ErrRateLimited is what a 402, 418 or 429 unwraps to.
var ErrRateLimited = errors.New("escrowclient: rate limited")

func (e *APIError) Unwrap() error {
	switch e.Status {
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusPaymentRequired, http.StatusTeapot, http.StatusTooManyRequests:
		return ErrRateLimited
	}
	return nil
}

// Amount is one unit held by a UTxO: lovelace, or a native asset keyed by its
// concatenated policy id and asset name hex.
type Amount struct {
	Unit     string `json:"unit"`
	Quantity string `json:"quantity"`
}

// UTxO is the slice of a Blockfrost address-utxo entry the escrow needs.
type UTxO struct {
	TxHash      string   `json:"tx_hash"`
	OutputIndex int      `json:"output_index"`
	Amount      []Amount `json:"amount"`
	DataHash    string   `json:"data_hash"`
	InlineDatum string   `json:"inline_datum"`
}

// Lovelace returns the lovelace this UTxO holds.
func (u UTxO) Lovelace() (int64, error) {
	for _, a := range u.Amount {
		if a.Unit == "lovelace" {
			v, err := strconv.ParseInt(a.Quantity, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("escrowclient: utxo %s#%d holds lovelace %q: %w", u.TxHash, u.OutputIndex, a.Quantity, err)
			}
			return v, nil
		}
	}
	return 0, nil
}

// PlutusDatum is the Blockfrost "detailed" JSON schema for on-chain data. Only
// the shapes the escrow datum uses are modeled: a constructor with fields, a
// list, and a byte string.
type PlutusDatum struct {
	Bytes       string        `json:"bytes,omitempty"`
	Int         *json.Number  `json:"int,omitempty"`
	List        []PlutusDatum `json:"list,omitempty"`
	Constructor *int          `json:"constructor,omitempty"`
	Fields      []PlutusDatum `json:"fields,omitempty"`
}

func (b *Blockfrost) client() *http.Client {
	if b.HTTP != nil {
		return b.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (b *Blockfrost) get(ctx context.Context, path string, out any) error {
	if b.BaseURL == "" {
		return errors.New("escrowclient: blockfrost base url is required")
	}
	u := strings.TrimSuffix(b.BaseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("escrowclient: blockfrost request: %w", err)
	}
	if b.ProjectID != "" {
		req.Header.Set("project_id", b.ProjectID)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := b.client().Do(req)
	if err != nil {
		return fmt.Errorf("escrowclient: blockfrost %s: %w", path, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("escrowclient: blockfrost %s: read body: %w", path, err)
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
		return fmt.Errorf("escrowclient: blockfrost %s: decode: %w", path, err)
	}
	return nil
}

// AssetUTxOs returns the UTxOs at an address that carry a specific asset. asset
// is the concatenation of the 28-byte policy id hex and the asset name hex, the
// form Blockfrost expects. An address the indexer has never seen, or one with
// no such UTxO, returns an empty slice rather than an error.
func (b *Blockfrost) AssetUTxOs(ctx context.Context, addr, asset string) ([]UTxO, error) {
	if addr == "" {
		return nil, errors.New("escrowclient: empty address")
	}
	if asset == "" {
		return nil, errors.New("escrowclient: empty asset")
	}
	var out []UTxO
	path := "/addresses/" + url.PathEscape(addr) + "/utxos/" + url.PathEscape(asset)
	if err := b.get(ctx, path, &out); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

// Datum returns the on-chain datum for a datum hash, in the detailed JSON
// schema. A hash the indexer has not seen returns ErrNotFound.
func (b *Blockfrost) Datum(ctx context.Context, hash string) (PlutusDatum, error) {
	if hash == "" {
		return PlutusDatum{}, errors.New("escrowclient: empty datum hash")
	}
	var out struct {
		JSONValue PlutusDatum `json:"json_value"`
	}
	path := "/scripts/datum/" + url.PathEscape(hash)
	if err := b.get(ctx, path, &out); err != nil {
		return PlutusDatum{}, err
	}
	return out.JSONValue, nil
}
