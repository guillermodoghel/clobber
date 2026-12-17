package router

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/internal/clog"
)

// defaultPollInterval is how often Client retries after an error, in the fallback loop described
// in the package doc below. Small enough that a router recovers quickly once the control plane
// comes back, large enough not to hammer it while it is down.
const defaultPollInterval = 5 * time.Second

// longPollHTTPTimeout bounds the HTTP round trip for a long-poll request. It must exceed the
// control plane's own long-poll timeout (controlplane.longPollTimeout, 30s) or every long poll
// would time out client side before the server ever gets a chance to answer.
const longPollHTTPTimeout = 40 * time.Second

// RoutingWire is the JSON shape GET /cp/v1/routing answers with (controlplane/server.go
// routingResponse): the current signed table, base64 encoded so it survives JSON untouched. It is
// also what a -static-table file holds for tests and clobberd -all-in-one.
type RoutingWire struct {
	Version      uint64 `json:"version"`
	TableB64     string `json:"table_b64"`
	SignatureB64 string `json:"signature_b64"`
}

// DecodeRoutingWire decodes b, the JSON body of GET /cp/v1/routing (or a -static-table file in
// the same shape), into the routing.Signed it describes. It does not verify the signature; call
// routing.Verify on the result.
func DecodeRoutingWire(b []byte) (routing.Signed, error) {
	var w RoutingWire
	if err := json.Unmarshal(b, &w); err != nil {
		return routing.Signed{}, fmt.Errorf("router: decoding routing table JSON: %w", err)
	}
	table, err := base64.StdEncoding.DecodeString(w.TableB64)
	if err != nil {
		return routing.Signed{}, fmt.Errorf("router: decoding table_b64: %w", err)
	}
	sig, err := base64.StdEncoding.DecodeString(w.SignatureB64)
	if err != nil {
		return routing.Signed{}, fmt.Errorf("router: decoding signature_b64: %w", err)
	}
	return routing.Signed{Bytes: table, Signature: sig}, nil
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// CPURL is the control plane base URL, e.g. "https://cp.clobberhq.com".
	CPURL string
	// CPToken is the bearer token for the control plane's router audience.
	CPToken string
	// Pubkey is the ed25519 public key routing tables are verified against.
	Pubkey ed25519.PublicKey
	// Holder is where every accepted table is installed.
	Holder *Holder
	// Logger receives one warn line per failed refresh and one info line per changed entity in
	// an accepted table (routing.Diff). Defaults to clog.Nop() if the zero value.
	Logger clog.Logger
	// PollInterval is the fallback interval between retries after an error. Defaults to 5s
	// (defaultPollInterval); tests set it small so they do not wait on the real interval.
	PollInterval time.Duration
	// HTTPClient overrides the client Client dials the control plane with. Defaults to one
	// with a timeout comfortably longer than the control plane's long-poll timeout.
	HTTPClient *http.Client
}

// Client fetches the control plane's routing table (P4: GET /cp/v1/routing, long-poll on
// ?after=<version>) and keeps a Holder current with it. It is the router's only source of routing
// state once started; nothing else should call Holder.Set on the same Holder.
//
// Run does one plain GET for the current table, verifies and installs it, then loops on the
// long-poll endpoint: each iteration blocks (server side, up to 30s) until a newer version
// exists or the poll times out and answers 304, in which case Run just asks again. Any error,
// network failure, a non-2xx status other than 304, a signature that does not verify, or a table
// whose version is not strictly greater than the one already held, is logged at warn and Run
// falls back to retrying every PollInterval until a good table arrives, then returns to long
// polling.
type Client struct {
	cpURL   string
	cpToken string
	pubkey  ed25519.PublicKey
	holder  *Holder
	log     clog.Logger

	pollInterval time.Duration
	httpClient   *http.Client

	ready     chan struct{}
	readyOnce sync.Once

	// lastTable is the last table this Client itself accepted, kept only so Diff has an "old"
	// to compare against; the Holder is the source of truth for what the router serves with.
	lastTable routing.Table

	// fails collapses a run of failed refreshes into the first, one line per quiet window, and
	// a recovery. Run's goroutine only, like lastTable.
	fails clog.Streak

	mu                  sync.Mutex
	lastRefresh         time.Time
	consecutiveFailures int
}

// NewClient validates cfg and returns a Client ready for Run.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.CPURL == "" {
		return nil, fmt.Errorf("router: NewClient: CPURL is required")
	}
	if len(cfg.Pubkey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("router: NewClient: Pubkey is %d bytes, want %d", len(cfg.Pubkey), ed25519.PublicKeySize)
	}
	if cfg.Holder == nil {
		return nil, fmt.Errorf("router: NewClient: Holder is required")
	}
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: longPollHTTPTimeout}
	}
	return &Client{
		cpURL:        cfg.CPURL,
		cpToken:      cfg.CPToken,
		pubkey:       cfg.Pubkey,
		holder:       cfg.Holder,
		log:          cfg.Logger,
		pollInterval: interval,
		httpClient:   httpClient,
		ready:        make(chan struct{}),
	}, nil
}

// Ready returns a channel that closes once the first table has been verified and installed into
// the Holder. cmd/clobber-router waits on this before serving.
func (c *Client) Ready() <-chan struct{} { return c.ready }

// Version reports the version currently held, or 0 before the first accepted table.
func (c *Client) Version() uint64 { return c.holder.Version() }

// LastRefreshAge reports how long ago the last table was accepted, or 0 before the first one.
func (c *Client) LastRefreshAge() time.Duration {
	c.mu.Lock()
	last := c.lastRefresh
	c.mu.Unlock()
	if last.IsZero() {
		return 0
	}
	return time.Since(last)
}

// ConsecutiveFailures reports the number of refreshes that have failed in a row since the last
// accepted table, or 0 if the most recent attempt succeeded.
func (c *Client) ConsecutiveFailures() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.consecutiveFailures
}

// routingSteps is what one refresh of the routing table is made of.
//
//	1 fetch    the current table, or a long poll that came back not modified
//	2 verify   the control plane's signature, and the holder's refusal of a stale version
//	3 install  what changed, one line per difference, which is the only part anyone reads
//
// The bracket is at debug: this loop runs on the poll interval for the life of the process, and
// the news is a table that CHANGED, never a refresh that happened. What reaches info is the diff
// and the two ends of a failure.
const routingSteps = 3

func (c *Client) routine() *clog.Routine {
	return &clog.Routine{
		Name:   "routing",
		Steps:  routingSteps,
		Mark:   "🗺️",
		Glyphs: map[string]string{"fetch": "📡", "verify": "🔏", "install": "✅"},
		Log:    c.log,
	}
}

// Run drives the fetch, verify, install loop described in the Client doc until ctx is done.
func (c *Client) Run(ctx context.Context) {
	for ctx.Err() == nil {
		run := c.routine().Start("boot", clog.F("cp_url", c.cpURL))
		run.AnnounceAt(clog.LevelDebug, "the first routing table, before this router serves anything")
		signed, err := c.fetchCurrent(ctx)
		accepted := false
		if err != nil {
			c.onFailure(run, err)
		} else {
			run.Next("fetch")
			accepted = c.accept(run, signed)
		}
		if accepted {
			break
		}
		if !c.sleepBackoff(ctx) {
			return
		}
	}

	for ctx.Err() == nil {
		run := c.routine().Start("longpoll", clog.F("cp_url", c.cpURL))
		run.AnnounceAt(clog.LevelDebug, "waiting for a version past %d, then every %s",
			c.holder.Version(), c.pollInterval)
		signed, notModified, err := c.fetchAfter(ctx, c.holder.Version())
		switch {
		case err != nil:
			c.onFailure(run, err)
			if !c.sleepBackoff(ctx) {
				return
			}
		case notModified:
			// The server already spent up to its long-poll timeout waiting; ask again
			// immediately.
			run.Next("fetch")
			run.Send(run.DoneAt(clog.LevelDebug).Uint64("version", c.holder.Version()),
				"routing: not modified, asking again")
		default:
			run.Next("fetch")
			if !c.accept(run, signed) && !c.sleepBackoff(ctx) {
				return
			}
		}
	}
}

// accept verifies signed, installs it into the Holder, and on success logs routing.Diff and
// marks readiness. It reports whether the table was accepted.
func (c *Client) accept(run *clog.Run, signed routing.Signed) bool {
	table, err := routing.Verify(c.pubkey, signed)
	if err != nil {
		c.onFailure(run, fmt.Errorf("verifying routing table: %w", err))
		return false
	}
	run.Next("verify")
	if err := c.holder.Set(table); err != nil {
		c.onFailure(run, fmt.Errorf("routing table refused: %w", err))
		return false
	}

	old := c.lastTable
	diff := routing.Diff(old, table)
	for _, line := range diff {
		run.Send(run.At(routingSteps, "install").Info().Uint64("version", table.Version),
			"routing.Diff: %s", line)
	}
	c.lastTable = table

	c.mu.Lock()
	c.lastRefresh = time.Now()
	c.consecutiveFailures = 0
	c.mu.Unlock()

	// A table that came back after a control plane outage is news even when it is identical
	// to the one this router already held.
	if n, since, ok := c.fails.Recovered(); ok {
		run.Send(run.At(routingSteps, "install").Info().Int("failed_refreshes", n).
			Float64("failing_for_ms", clog.MS(since)).Uint64("version", table.Version),
			"✅ router: the routing table is refreshing again")
	} else if len(diff) == 0 {
		run.Send(run.DoneAt(clog.LevelDebug).Uint64("version", table.Version),
			"routing: table accepted, nothing changed")
	}

	c.readyOnce.Do(func() { close(c.ready) })
	return true
}

// onFailure records a failed refresh and logs it at warn: network errors, non-2xx statuses other
// than 304, signature failures and stale-table refusals all land here, per the Client doc.
func (c *Client) onFailure(run *clog.Run, err error) {
	c.mu.Lock()
	c.consecutiveFailures++
	n := c.consecutiveFailures
	c.mu.Unlock()
	// A control plane this router cannot reach fails every refresh, on the poll interval, for
	// as long as it is away: one warn per interval is a wall, and the two facts worth having
	// (when it started, how long it has been) were in none of them.
	if rep := c.fails.Fail(err.Error()); rep.Say {
		run.FailAt(rep.Level, err, "router: routing table refresh failed, falling back to poll",
			clog.F("consecutive_failures", n), clog.F("failing_for_ms", clog.MS(rep.Since)))
	}
}

// sleepBackoff waits PollInterval, or returns false early if ctx is done first.
func (c *Client) sleepBackoff(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(c.pollInterval):
		return true
	}
}

// fetchCurrent does the one plain GET /cp/v1/routing: the current table, no long-poll.
func (c *Client) fetchCurrent(ctx context.Context) (routing.Signed, error) {
	resp, err := c.get(ctx, c.cpURL+"/cp/v1/routing")
	if err != nil {
		return routing.Signed{}, fmt.Errorf("GET /cp/v1/routing: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return routing.Signed{}, fmt.Errorf("GET /cp/v1/routing: status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return routing.Signed{}, fmt.Errorf("reading routing table response: %w", err)
	}
	return DecodeRoutingWire(b)
}

// fetchAfter does GET /cp/v1/routing?after=version: the long-poll call. notModified reports a
// 304 (the poll timed out server side with nothing newer than version).
func (c *Client) fetchAfter(ctx context.Context, version uint64) (signed routing.Signed, notModified bool, err error) {
	url := c.cpURL + "/cp/v1/routing?after=" + strconv.FormatUint(version, 10)
	resp, err := c.get(ctx, url)
	if err != nil {
		return routing.Signed{}, false, fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		io.Copy(io.Discard, resp.Body)
		return routing.Signed{}, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return routing.Signed{}, false, fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return routing.Signed{}, false, fmt.Errorf("reading routing table response: %w", err)
	}
	signed, err = DecodeRoutingWire(b)
	return signed, false, err
}

func (c *Client) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if c.cpToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.cpToken)
	}
	return c.httpClient.Do(req)
}
