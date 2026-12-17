package cardano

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

// DefaultBaseURL is the Blockfrost preprod endpoint. Point it elsewhere with
// WithBaseURL to reach mainnet, a private instance, or a test server.
const DefaultBaseURL = "https://cardano-preprod.blockfrost.io/api/v0"

// Retry defaults. The free tier is a shared budget, so a 429 is answered with
// a wait and not with a tighter loop.
const (
	DefaultMaxRetries  = 4
	DefaultBackoffBase = 1 * time.Second
	DefaultBackoffMax  = 30 * time.Second
)

// MaxPageSize is the largest count Blockfrost accepts on a paginated endpoint.
const MaxPageSize = 100

// maxBodyBytes caps how much of a response body is read. A transaction with a
// few hundred outputs is tens of kilobytes; anything near this cap is a bug or
// a hostile endpoint.
const maxBodyBytes = 16 << 20

// ErrNotFound is returned for HTTP 404. On the address endpoints it is the
// normal answer for an address the indexer has never seen, which is exactly
// what a freshly minted deposit address looks like.
var ErrNotFound = errors.New("blockfrost: not found")

// APIError is the JSON error body Blockfrost returns, plus the status code.
type APIError struct {
	StatusCode int    `json:"-"`
	Status     int    `json:"status_code"`
	Kind       string `json:"error"`
	Message    string `json:"message"`
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = e.Kind
	}
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	return fmt.Sprintf("blockfrost: http %d: %s", e.StatusCode, msg)
}

// Retryable reports whether waiting and repeating the request could plausibly
// change the answer: rate limiting (429) and server-side failures (5xx).
func (e *APIError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// Block is the subset of a Blockfrost block we use. Height is the field the
// depth policy is measured in.
type Block struct {
	Hash   string `json:"hash"`
	Height int64  `json:"height"`
	Slot   int64  `json:"slot"`
	Epoch  int    `json:"epoch"`
	Time   int64  `json:"time"`
}

// AddressTx is one entry of an address transaction history. Blockfrost orders
// these by (BlockHeight, TxIndex), which is also the order the cursor tracks.
type AddressTx struct {
	TxHash      string `json:"tx_hash"`
	TxIndex     int    `json:"tx_index"`
	BlockHeight int64  `json:"block_height"`
	BlockTime   int64  `json:"block_time"`
}

// Amount is one asset inside a transaction output. Unit "lovelace" is ADA;
// every other unit is a native asset this corridor does not accept.
type Amount struct {
	Unit     string `json:"unit"`
	Quantity string `json:"quantity"`
}

// TxOutput is one output of a transaction.
type TxOutput struct {
	Address string   `json:"address"`
	Amount  []Amount `json:"amount"`
	// OutputIndex is absent on older Blockfrost responses, where the array
	// position is the index; a pointer keeps those two cases apart.
	OutputIndex *int `json:"output_index"`
	// Collateral marks the collateral return of a failed script transaction.
	// Those funds are not a payment to the address and are never credited.
	Collateral bool `json:"collateral"`
}

// TxUTxOs is the /txs/{hash}/utxos response. Inputs are not modeled: a deposit
// is defined entirely by the outputs.
type TxUTxOs struct {
	Hash    string     `json:"hash"`
	Outputs []TxOutput `json:"outputs"`
}

// AddressTxParams are the query parameters of an address history request.
// From and To are Blockfrost block positions, "height" or "height:txindex",
// both inclusive.
type AddressTxParams struct {
	From  string
	To    string
	Page  int
	Count int
	Order string
}

func (p AddressTxParams) values() url.Values {
	q := url.Values{}
	if p.From != "" {
		q.Set("from", p.From)
	}
	if p.To != "" {
		q.Set("to", p.To)
	}
	if p.Page > 0 {
		q.Set("page", strconv.Itoa(p.Page))
	}
	if p.Count > 0 {
		q.Set("count", strconv.Itoa(p.Count))
	}
	if p.Order != "" {
		q.Set("order", p.Order)
	}
	return q
}

// Client is a minimal Blockfrost REST client: the three endpoints the watcher
// needs, plus the retry policy the free tier requires. It is safe for
// concurrent use.
type Client struct {
	baseURL     string
	projectID   string
	hc          *http.Client
	maxRetries  int
	backoffBase time.Duration
	backoffMax  time.Duration
	sleep       func(context.Context, time.Duration) error
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithBaseURL overrides DefaultBaseURL. A trailing slash is trimmed.
func WithBaseURL(u string) ClientOption {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithHTTPClient supplies the http.Client to use, for timeouts and transports.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.hc = hc
		}
	}
}

// WithRetryPolicy sets how many times a retryable failure is repeated and the
// backoff schedule between attempts (base doubles per attempt, capped at max).
// A Retry-After header, when present, wins over the schedule.
func WithRetryPolicy(maxRetries int, base, maxWait time.Duration) ClientOption {
	return func(c *Client) {
		if maxRetries >= 0 {
			c.maxRetries = maxRetries
		}
		if base > 0 {
			c.backoffBase = base
		}
		if maxWait > 0 {
			c.backoffMax = maxWait
		}
	}
}

// withSleep replaces the wait between retries. Tests use it to observe the
// backoff schedule without spending it.
func withSleep(f func(context.Context, time.Duration) error) ClientOption {
	return func(c *Client) {
		if f != nil {
			c.sleep = f
		}
	}
}

// NewClient builds a client for the given Blockfrost project key.
func NewClient(projectID string, opts ...ClientOption) (*Client, error) {
	c := &Client{
		baseURL:     DefaultBaseURL,
		projectID:   projectID,
		hc:          &http.Client{Timeout: 30 * time.Second},
		maxRetries:  DefaultMaxRetries,
		backoffBase: DefaultBackoffBase,
		backoffMax:  DefaultBackoffMax,
		sleep:       sleepCtx,
	}
	for _, o := range opts {
		o(c)
	}
	if c.projectID == "" {
		return nil, errors.New("cardano: blockfrost project id is required")
	}
	if c.baseURL == "" {
		return nil, errors.New("cardano: blockfrost base url is required")
	}
	if _, err := url.Parse(c.baseURL); err != nil {
		return nil, fmt.Errorf("cardano: blockfrost base url: %w", err)
	}
	return c, nil
}

// LatestBlock returns the current tip. Its Height is the number every depth
// decision is measured against.
func (c *Client) LatestBlock(ctx context.Context) (Block, error) {
	var b Block
	if err := c.get(ctx, "/blocks/latest", nil, &b); err != nil {
		return Block{}, err
	}
	return b, nil
}

// AddressTransactions returns one page of an address transaction history.
// ErrNotFound means the indexer has no record of the address, which is the
// same thing as an empty history for our purposes.
func (c *Client) AddressTransactions(ctx context.Context, addr string, p AddressTxParams) ([]AddressTx, error) {
	if addr == "" {
		return nil, errors.New("cardano: empty address")
	}
	var out []AddressTx
	path := "/addresses/" + url.PathEscape(addr) + "/transactions"
	if err := c.get(ctx, path, p.values(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// TxUTxOs returns the inputs and outputs of one transaction.
func (c *Client) TxUTxOs(ctx context.Context, hash string) (TxUTxOs, error) {
	if hash == "" {
		return TxUTxOs{}, errors.New("cardano: empty transaction hash")
	}
	var out TxUTxOs
	path := "/txs/" + url.PathEscape(hash) + "/utxos"
	if err := c.get(ctx, path, nil, &out); err != nil {
		return TxUTxOs{}, err
	}
	return out, nil
}

// AddressLovelace returns what an address holds right now, in lovelace. ADA is
// scale 6 and one lovelace is one minor unit, so the number is both at once.
//
// An address the indexer has never seen holds nothing: Blockfrost answers 404
// and this answers zero, which is the truth for a vault that has not been
// funded yet rather than an error to alert on.
//
// It takes an address and not a key: the monitor that calls this watches the
// vault without ever opening the vault's key file.
func (c *Client) AddressLovelace(ctx context.Context, addr string) (int64, error) {
	if addr == "" {
		return 0, errors.New("cardano: empty address")
	}
	var out struct {
		Address string   `json:"address"`
		Amount  []Amount `json:"amount"`
	}
	path := "/addresses/" + url.PathEscape(addr)
	if err := c.get(ctx, path, nil, &out); err != nil {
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
			return 0, fmt.Errorf("cardano: address %s holds lovelace %q: %w", addr, a.Quantity, err)
		}
		return v, nil
	}
	return 0, nil
}

// get performs one GET with retries. Retryable failures (429, 5xx, transport
// errors) are repeated up to maxRetries times; everything else fails at once.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	target := c.baseURL + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		wait, err := c.attempt(ctx, target, out)
		if err == nil {
			return nil
		}
		if !isRetryable(err) {
			return err
		}
		lastErr = err
		if attempt >= c.maxRetries {
			return fmt.Errorf("blockfrost: GET %s: giving up after %d attempts: %w", path, attempt+1, lastErr)
		}
		if wait <= 0 {
			wait = c.backoffFor(attempt)
		}
		if wait > c.backoffMax {
			wait = c.backoffMax
		}
		if err := c.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// attempt performs a single request. The returned duration is a server
// supplied Retry-After, zero when there is none.
func (c *Client) attempt(ctx context.Context, target string, out any) (time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("project_id", c.projectID)
	req.Header.Set("Accept", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, &transportError{err: err}
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))

	switch {
	case resp.StatusCode == http.StatusOK:
		if readErr != nil {
			return 0, &transportError{err: fmt.Errorf("read body: %w", readErr)}
		}
		if out == nil {
			return 0, nil
		}
		if err := json.Unmarshal(body, out); err != nil {
			return 0, fmt.Errorf("blockfrost: decode response: %w", err)
		}
		return 0, nil
	case resp.StatusCode == http.StatusNotFound:
		return 0, ErrNotFound
	default:
		return retryAfter(resp.Header.Get("Retry-After")), parseAPIError(resp.StatusCode, body)
	}
}

func (c *Client) backoffFor(attempt int) time.Duration {
	d := c.backoffBase
	for i := 0; i < attempt; i++ {
		d *= 2
		if d >= c.backoffMax {
			return c.backoffMax
		}
	}
	return d
}

// transportError marks a failure below HTTP: dial, TLS, timeout, truncated
// body. Repeating those is worth one more attempt.
type transportError struct{ err error }

func (e *transportError) Error() string { return "blockfrost: transport: " + e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

func isRetryable(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Retryable()
	}
	return false
}

func parseAPIError(status int, body []byte) *APIError {
	e := &APIError{StatusCode: status}
	if len(body) > 0 {
		// A non-JSON body (a proxy error page, say) leaves the fields empty,
		// which Error handles.
		_ = json.Unmarshal(body, e)
	}
	e.StatusCode = status
	return e
}

// retryAfter reads the delta-seconds form of Retry-After. The HTTP-date form
// is ignored on purpose: Blockfrost sends seconds, and guessing at clock skew
// buys nothing over the local backoff schedule.
func retryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	secs, err := strconv.Atoi(h)
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
