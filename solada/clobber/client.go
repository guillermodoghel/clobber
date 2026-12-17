package clobber

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to one Clobber environment with one API key. Keys are
// role-scoped (admin issues credits, trading places orders), so a daemon that
// needs both holds one Client per key rather than one key with too much power.
//
// A Client is safe for concurrent use.
type Client struct {
	baseURL     string
	key         string
	hc          *http.Client
	ua          string
	maxAttempts int
	sleep       func(time.Duration)
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient swaps the underlying http.Client, which is where timeouts and
// connection limits belong.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// WithUserAgent sets the User-Agent this client sends.
func WithUserAgent(ua string) Option { return func(c *Client) { c.ua = ua } }

// WithMaxAttempts bounds how many times a retry-safe request is sent, including
// the first. One disables retrying.
func WithMaxAttempts(n int) Option {
	return func(c *Client) {
		if n > 0 {
			c.maxAttempts = n
		}
	}
}

// WithSleep replaces the backoff sleep, so tests do not wait in real time.
func WithSleep(f func(time.Duration)) Option { return func(c *Client) { c.sleep = f } }

// New builds a client for a base URL like https://api-sandbox.clobberhq.com,
// with or without a trailing slash, and the API key it authenticates with.
func New(baseURL, key string, opts ...Option) *Client {
	c := &Client{
		baseURL:     strings.TrimRight(baseURL, "/"),
		key:         key,
		hc:          &http.Client{Timeout: 20 * time.Second},
		ua:          "soladad/1 (+clobber solada demo)",
		maxAttempts: 3,
		sleep:       time.Sleep,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Error is a Clobber API error, decoded from the contract's error envelope. The
// code is the stable machine-readable field to branch on; the message is for
// humans and logs, never for parsing.
type Error struct {
	Status    int
	Code      string
	Message   string
	Param     string
	RequestID string

	// retryAfter carries a 429's Retry-After header to the backoff. It is not
	// part of the contract's error body, so it stays unexported.
	retryAfter time.Duration
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "clobber: %d %s", e.Status, e.Code)
	if e.Param != "" {
		fmt.Fprintf(&b, " (param %s)", e.Param)
	}
	if e.Message != "" {
		fmt.Fprintf(&b, ": %s", e.Message)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, " [%s]", e.RequestID)
	}
	return b.String()
}

// CodeOf returns the API error code carried by err, or the empty string when
// err is not a Clobber API error.
func CodeOf(err error) string {
	var e *Error
	if ok := asError(err, &e); ok {
		return e.Code
	}
	return ""
}

// IsCode reports whether err is a Clobber API error with this code.
func IsCode(err error, code string) bool { return CodeOf(err) == code }

func asError(err error, target **Error) bool {
	for err != nil {
		if e, ok := err.(*Error); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// request is one call: method, path under the base URL, optional query, optional
// JSON body, and the headers the contract puts on order and write endpoints.
type request struct {
	method  string
	path    string
	query   url.Values
	body    any
	account string // Clobber-Account
	idemKey string // Idempotency-Key
}

// retrySafe reports whether repeating this request cannot double an effect: a
// read always can be repeated, and a write can when it carries an idempotency
// key, which is exactly the contract's advice on a timeout.
func (r request) retrySafe() bool {
	return r.method == http.MethodGet || r.idemKey != ""
}

const maxBodyBytes = 1 << 20

func (c *Client) do(ctx context.Context, r request, out any) error {
	var payload []byte
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return fmt.Errorf("clobber: encoding %s %s: %w", r.method, r.path, err)
		}
		payload = b
	}
	u := c.baseURL + r.path
	if len(r.query) > 0 {
		u += "?" + r.query.Encode()
	}

	attempts := 1
	if r.retrySafe() {
		attempts = c.maxAttempts
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := c.wait(ctx, backoff(attempt, lastErr)); err != nil {
				return err
			}
		}
		status, body, retryAfter, err := c.send(ctx, r, u, payload)
		if err != nil {
			lastErr = err
			continue
		}
		if status >= 200 && status < 300 {
			if out == nil || len(body) == 0 {
				return nil
			}
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("clobber: decoding %s %s: %w", r.method, r.path, err)
			}
			return nil
		}
		apiErr := decodeError(status, body)
		apiErr.retryAfter = retryAfter
		if !retryableStatus(status) {
			return apiErr
		}
		lastErr = apiErr
	}
	return lastErr
}

func (c *Client) send(ctx context.Context, r request, u string, payload []byte) (int, []byte, time.Duration, error) {
	var rdr io.Reader
	if payload != nil {
		rdr = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, u, rdr)
	if err != nil {
		return 0, nil, 0, fmt.Errorf("clobber: %s %s: %w", r.method, r.path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.ua)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.account != "" {
		req.Header.Set("Clobber-Account", r.account)
	}
	if r.idemKey != "" {
		req.Header.Set("Idempotency-Key", r.idemKey)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, 0, fmt.Errorf("clobber: %s %s: %w", r.method, r.path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return 0, nil, 0, fmt.Errorf("clobber: reading %s %s: %w", r.method, r.path, err)
	}
	// Retry-After rides back with the response so the backoff can honour it.
	return resp.StatusCode, body, parseRetryAfter(resp.Header.Get("Retry-After")), nil
}

func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

// backoff waits longer each attempt, and honours a 429's Retry-After when the
// server named one. No jitter and no randomness: one daemon with one swap queue
// is not a fleet, and a deterministic backoff is a testable backoff.
func backoff(attempt int, last error) time.Duration {
	var e *Error
	if asError(last, &e) && e.Status == http.StatusTooManyRequests && e.retryAfter > 0 {
		if e.retryAfter > 30*time.Second {
			return 30 * time.Second
		}
		return e.retryAfter
	}
	d := 200 * time.Millisecond
	for i := 1; i < attempt; i++ {
		d *= 2
	}
	if d > 5*time.Second {
		d = 5 * time.Second
	}
	return d
}

func (c *Client) wait(ctx context.Context, d time.Duration) error {
	done := make(chan struct{})
	go func() {
		c.sleep(d)
		close(done)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

func decodeError(status int, body []byte) *Error {
	var env struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Param     string `json:"param"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	e := &Error{Status: status}
	if err := json.Unmarshal(body, &env); err == nil && env.Error.Code != "" {
		e.Code, e.Message = env.Error.Code, env.Error.Message
		e.Param, e.RequestID = env.Error.Param, env.Error.RequestID
		return e
	}
	e.Code = "unknown"
	e.Message = strings.TrimSpace(string(body))
	if len(e.Message) > 200 {
		e.Message = e.Message[:200]
	}
	return e
}

// parseRetryAfter reads the seconds form of Retry-After, which is what the
// contract's rate limiter sends. An HTTP-date form or garbage answers zero and
// the caller falls back to its own backoff.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}
