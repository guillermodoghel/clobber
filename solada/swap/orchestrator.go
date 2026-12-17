package swap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/clobber"
	"github.com/clobberhq/clobber/solada/escrow"
)

// AdminAPI is the admin-key half of Clobber that a corridor needs: accounts and
// the credits that move value in and out of them.
type AdminAPI interface {
	CreateAccount(ctx context.Context, reference, idemKey string) (clobber.Account, error)
	AccountByReference(ctx context.Context, reference string) (clobber.Account, bool, error)
	Credit(ctx context.Context, accountID, currency string, amountMinor int64, scale uint8, reason, idemKey string) (clobber.CreditResult, error)
	AvailableMinor(ctx context.Context, accountID, currency string, scale uint8) (int64, error)
}

// TradingAPI is the trading-key half: orders, and the reads a quote needs.
type TradingAPI interface {
	PlaceOrder(ctx context.Context, accountID string, req clobber.OrderRequest, idemKey string) (clobber.Order, error)
	Order(ctx context.Context, accountID, id string) (clobber.Order, error)
	BookAt(ctx context.Context, symbol string, depth int) (clobber.Book, error)
	Market(ctx context.Context, symbol string) (clobber.Market, error)
	Currencies(ctx context.Context) ([]clobber.Currency, error)
}

// Events is the monitor's hook into the machine: one call per moment a counter
// cares about. It is optional (a nil Events is a daemon with no monitor), every
// call happens after the transition is already durable, and an implementation
// must neither block nor fail: a counter is never a reason a swap is slow, and
// never a reason a swap does not happen.
type Events interface {
	// SwapCreated fires once per swap, when its first row is written.
	SwapCreated()
	// SwapEntered fires on every state change, with the state just entered.
	SwapEntered(state State)
	// PayoutSent fires when an executor accepted a payout.
	PayoutSent(chain solada.Chain)
	// ThrottleRejected fires when the daemon's own creation limits refused a
	// caller.
	ThrottleRejected()
}

// Market is the corridor's market, resolved to integers once at startup. Every
// grid the orchestrator computes against lives here, so nothing downstream ever
// parses a decimal string twice.
type Market struct {
	Symbol             string
	BaseCurrency       string
	SettlementCurrency string
	// BaseScale and SettlementScale are the currencies' own scales. For a pair
	// market the gateway forces the quantity grid to be the base currency's
	// grid, so QtyScale is BaseScale and a quantity is a base balance.
	BaseScale       uint8
	SettlementScale uint8
	TickMinor       int64
	LotMinor        int64
	MinPriceMinor   int64
	MaxPriceMinor   int64
	MakerFeeBps     int32
	TakerFeeBps     int32
}

// QtyScale is the scale an order's quantity is expressed in.
func (m Market) QtyScale() uint8 { return m.BaseScale }

// PriceScale is the scale a price is expressed in: the settlement currency's.
func (m Market) PriceScale() uint8 { return m.SettlementScale }

// DiscoverMarket reads the market and the currency scales off the API, which is
// the only honest source: the corridor's grids are the environment's, not this
// daemon's, and a daemon that hardcoded them would trade wrong the day someone
// bootstrapped the tenant differently.
func DiscoverMarket(ctx context.Context, api TradingAPI, symbol string) (Market, error) {
	m, err := api.Market(ctx, symbol)
	if err != nil {
		return Market{}, err
	}
	if m.Kind != "pair" {
		return Market{}, fmt.Errorf("swap: market %s is %s, the corridor needs a pair market", symbol, m.Kind)
	}
	currencies, err := api.Currencies(ctx)
	if err != nil {
		return Market{}, err
	}
	scale := func(code string) (uint8, error) {
		for _, c := range currencies {
			if c.Code == code {
				if c.Scale < 0 || c.Scale > 8 {
					return 0, fmt.Errorf("swap: currency %s has scale %d", code, c.Scale)
				}
				return uint8(c.Scale), nil
			}
		}
		return 0, fmt.Errorf("swap: currency %s is not configured in this environment", code)
	}
	out := Market{
		Symbol:             m.Symbol,
		BaseCurrency:       m.BaseCurrency,
		SettlementCurrency: m.SettlementCurrency,
		MakerFeeBps:        m.MakerFeeBps,
		TakerFeeBps:        m.TakerFeeBps,
	}
	if out.BaseScale, err = scale(m.BaseCurrency); err != nil {
		return Market{}, err
	}
	if out.SettlementScale, err = scale(m.SettlementCurrency); err != nil {
		return Market{}, err
	}
	parse := func(s string, sc uint8, what string) (int64, error) {
		v, perr := clobber.ParseMinor(s, sc)
		if perr != nil {
			return 0, fmt.Errorf("swap: market %s has %s %q: %w", symbol, what, s, perr)
		}
		return v, nil
	}
	if out.TickMinor, err = parse(m.TickSize, out.SettlementScale, "tick_size"); err != nil {
		return Market{}, err
	}
	if out.LotMinor, err = parse(m.LotSize, out.BaseScale, "lot_size"); err != nil {
		return Market{}, err
	}
	if out.MinPriceMinor, err = parse(m.MinPrice, out.SettlementScale, "min_price"); err != nil {
		return Market{}, err
	}
	if out.MaxPriceMinor, err = parse(m.MaxPrice, out.SettlementScale, "max_price"); err != nil {
		return Market{}, err
	}
	return out, nil
}

// ChainSet is one edge of the corridor: the adapters, the Clobber currency the
// chain's asset is credited as, and the policy numbers the page shows.
type ChainSet struct {
	Chain solada.Chain
	// Currency is the Clobber currency code this chain's native asset is
	// credited as.
	Currency string
	// Scale is the chain's minor unit scale, per solada's adapter contract
	// (ScaleSOL, ScaleADA). It is not necessarily the currency's scale.
	Scale uint8
	// Confirmations is what the page shows as confirmations_needed. The
	// watcher only ever reports deposits that already satisfy the chain's
	// finality policy, so this is a display of that policy, not a counter this
	// daemon evaluates.
	Confirmations int
	// ExplorerTx is a format string with one %s, the transaction id.
	ExplorerTx string
	// MinMinor and MaxMinor are the swap bounds the page shows, in this
	// chain's minor units, when this chain is the deposit side.
	MinMinor int64
	MaxMinor int64
	// MinPayoutMinor is what this chain refuses to receive below, in its own
	// minor units: Solana's rent exempt minimum for an account that does not
	// exist yet, Cardano's minimum output. A deposit whose proceeds would land
	// under it is never accepted, because the payout at the end of it cannot
	// succeed.
	MinPayoutMinor int64
	// VaultAddress is the on chain vault this chain's deposits are swept into,
	// the same address the monitor watches. Empty disables sweeping for the
	// chain: with no configured vault there is nowhere to recycle a deposit to,
	// and the deposit sweeper reuses this address rather than inventing one.
	VaultAddress string

	// PayoutMode selects how this chain pays out. Empty means the custodial
	// default (a raw transfer signed and sent by the executor), unchanged from
	// before v2. PayoutModeEscrow drives the v2 non-custodial path, which needs
	// Escrow wired below.
	PayoutMode PayoutMode
	// Escrow is the v2 non-custodial vault for this chain, required only in
	// PayoutModeEscrow. It is the seam the real P3 (Solana) and P4 (Cardano)
	// clients attach at integration; tests drive it with escrow.Fake. In the
	// custodial default it is ignored and never consulted.
	Escrow escrow.Escrow

	Watcher   solada.Watcher
	Executor  solada.Executor
	Addresses solada.AddressSource
}

// Config wires an orchestrator. Everything with a sensible default has one; the
// rest (store, market, chains, the two API halves) has to be supplied.
type Config struct {
	Store   *Store
	Market  Market
	Admin   AdminAPI
	Trading TradingAPI
	Chains  map[solada.Chain]ChainSet

	// SwapTTL is how long a quote holds a deposit address open.
	SwapTTL time.Duration
	// LateDepositGrace keeps watching an expired swap's address for this long,
	// so a deposit that lost a race with the clock is still honoured.
	LateDepositGrace time.Duration
	// TerminalRetention is how long an ended swap (Done, Failed or Expired) is
	// kept before the retention sweep deletes its deposit key file and removes
	// its row. It bounds disk on a corridor that no longer resets. It must stay
	// well above LateDepositGrace so the sweep can never race a still-watched or
	// recoverable swap, and New enforces that. A non-positive value disables the
	// sweep.
	TerminalRetention time.Duration
	// SweepDeposits turns on the deposit sweeper: the maintenance loop drains
	// each credited swap's per-swap deposit address into the chain's configured
	// vault (ChainSet.VaultAddress) once, closing the recycling loop so a
	// balanced two-way corridor stops draining one vault. It is off by default at
	// the library level; the daemon opts in with -sweep-deposits. When off, no
	// deposit is ever swept and the retention sweep keeps its plain key-deletion
	// behavior.
	SweepDeposits bool
	// SlippageBps widens the limit price away from the top of book, bounding
	// the worst rate a swap can execute at.
	SlippageBps int64
	// OrderMode is "limit_ioc" (the default and what the plan pins) or
	// "market", which sends a market order with max_slippage_bps instead.
	OrderMode string
	// RefUSDT is the reference cross rate the page displays next to the book,
	// as a decimal string. Empty means the page shows none.
	RefUSDT string
	// AccountPrefix starts every swap account's reference.
	AccountPrefix string
	// MaxOpenSwaps caps how many swaps may be in flight at once across the
	// whole daemon. POST /swaps is public and unauthenticated (the dashboard
	// proxies it), and every call mints a chain address, so the cap is what
	// stands between the demo and a stranger's loop.
	MaxOpenSwaps int
	// MaxOpenSwapsPerIP caps in-flight swaps from one client address.
	MaxOpenSwapsPerIP int
	// MaxSwapsPerIPWindow caps how many swaps one client address may create
	// inside CreationWindow, terminal ones included.
	MaxSwapsPerIPWindow int
	// CreationWindow is the window MaxSwapsPerIPWindow counts over.
	CreationWindow time.Duration
	// TrustedClientIPHeader names the ONE request header the per-IP creation
	// limit reads the client address from, and it must be a header the trusted
	// front (the Cloudflare tunnel) sets and overwrites, never one the client
	// can supply. Default "CF-Connecting-IP". X-Forwarded-For is deliberately
	// never trusted: a client can prepend a forged first hop and rotate the
	// limit key at will, and soladad's public hostname is reachable directly,
	// not only through the dashboard proxy. Set to "-" to trust no header and
	// key the limit on the connection's RemoteAddr alone.
	TrustedClientIPHeader string
	// PayoutFloorMarginBps is the head room a minimum deposit leaves on top of
	// the fee and the slippage allowance, so a rate that moved between the
	// quote and the fill does not land the payout under the destination
	// chain's floor.
	PayoutFloorMarginBps int64
	// PayoutRetryGrace is how long a payout whose send did not resolve is left
	// alone before it is sent again. An executor can answer that an earlier
	// attempt may still be sitting in a mempool the chain index cannot see;
	// the honest response to that is to wait it out and keep asking Status,
	// not to broadcast another one.
	PayoutRetryGrace time.Duration
	// QuoteTTL caches the book read behind GET /quote.
	QuoteTTL time.Duration

	// Tenant is the Clobber tenant the corridor's fills belong to. The escrow
	// path passes it to the cell signer so the signer scopes its fill
	// confirmation to this tenant (the simplified P5 endpoint requires it, and a
	// projection read is tenant-scoped so one tenant can never confirm another's
	// fill). Only the escrow path reads it; custodial mode leaves it empty.
	Tenant string
	// Attestor is the cell signer (P5): the client that turns an
	// AttestationRequest into a cell-signed attest.Signed. It is required only
	// when a chain runs in PayoutModeEscrow, and shared across chains because one
	// cell signs for the whole corridor. soladad never holds the cell key; it
	// relays what this client returns. Tests wire a mock; production wires
	// NewHTTPAttestationClient against clobberd's admin listener.
	Attestor AttestationClient
	// AttestationTTL is how long an attestation the signer mints should stay
	// valid before the escrow must refuse it. It bounds the window a leaked
	// attestation could be replayed inside; it must comfortably exceed the time
	// to submit a payout to the chain. Defaults to 5 minutes. Only the escrow
	// path reads it.
	AttestationTTL time.Duration
	// Generation is the demo reset marker. When it differs from the one in the
	// state file, in-flight swaps are expired at startup, which is the daily
	// reset the plan describes.
	Generation string

	// Events, when set, receives the counted moments of the machine. It is the
	// monitor's only hook into this package.
	Events Events

	Now   func() time.Time
	NewID func() string
	Log   *slog.Logger
}

// Order modes.
const (
	OrderModeLimitIOC = "limit_ioc"
	OrderModeMarket   = "market"
)

// Orchestrator runs the state machine. One instance owns one state file.
type Orchestrator struct {
	cfg   Config
	store *Store

	quoteMu         sync.Mutex
	quote           Quote
	quoteSpr        int64
	quoteAt         time.Time
	quoteErr        error
	chainByCurrency map[string]solada.Chain

	// pollMu guards lastPoll: when each chain's watcher last completed a pass.
	// It is read by the monitor's staleness gauge and written by the poll loop,
	// which are two goroutines.
	pollMu   sync.Mutex
	lastPoll map[solada.Chain]time.Time

	// payoutSem is a daemon-wide semaphore of one around every executor Send,
	// across both chains and regardless of withdrawal id. An executor is
	// allowed to be expensive (the Cardano one starts a Node sidecar that
	// peaks north of 200 MiB), and the box this runs on has a gigabyte, so
	// exactly one payout is in flight at a time and the rest queue. The escrow
	// payout path holds it too, so v2 never runs an expensive chain client twice.
	payoutSem chan struct{}

	// payoutModes is the resolved payout mode per chain, validated once at New so
	// the hot path never re-checks. A chain absent here is custodial by default.
	payoutModes map[solada.Chain]PayoutMode
}

// New validates a config, applies defaults and returns an orchestrator ready to
// serve. It also applies the generation drop, so a daemon restarted by the
// daily reset does not resume yesterday's swaps against a tenant that no longer
// has their accounts.
func New(cfg Config) (*Orchestrator, error) {
	if cfg.Store == nil {
		return nil, errors.New("swap: a state store is required")
	}
	if cfg.Admin == nil || cfg.Trading == nil {
		return nil, errors.New("swap: both API halves (admin, trading) are required")
	}
	if cfg.Market.Symbol == "" || cfg.Market.LotMinor <= 0 || cfg.Market.TickMinor <= 0 {
		return nil, errors.New("swap: the market must be discovered before the orchestrator starts")
	}
	if len(cfg.Chains) == 0 {
		return nil, errors.New("swap: at least one chain adapter set is required")
	}
	payoutModes := map[solada.Chain]PayoutMode{}
	needAttestor := false
	for chain, set := range cfg.Chains {
		if set.Watcher == nil || set.Executor == nil || set.Addresses == nil {
			return nil, fmt.Errorf("swap: chain %s needs a watcher, an executor and an address source", chain)
		}
		if set.Currency == "" {
			return nil, fmt.Errorf("swap: chain %s needs the Clobber currency its asset is credited as", chain)
		}
		if set.Currency != cfg.Market.BaseCurrency && set.Currency != cfg.Market.SettlementCurrency {
			return nil, fmt.Errorf("swap: chain %s carries %s, which market %s does not trade",
				chain, set.Currency, cfg.Market.Symbol)
		}
		mode, err := resolvePayoutMode(chain, set)
		if err != nil {
			return nil, err
		}
		payoutModes[chain] = mode
		if mode == PayoutModeEscrow {
			needAttestor = true
		}
	}
	if needAttestor && cfg.Attestor == nil {
		return nil, errors.New("swap: a chain runs in escrow payout mode but no attestation client (the cell signer) is wired")
	}
	if cfg.SwapTTL <= 0 {
		cfg.SwapTTL = 30 * time.Minute
	}
	if cfg.LateDepositGrace <= 0 {
		cfg.LateDepositGrace = time.Hour
	}
	if cfg.TerminalRetention == 0 {
		// A safe default, far above the default grace, so the sweep never races
		// a swap that could still take a late deposit. If an operator set an
		// unusually long grace, keep the default clear of it too.
		cfg.TerminalRetention = 48 * time.Hour
		if floor := 24 * cfg.LateDepositGrace; cfg.TerminalRetention < floor {
			cfg.TerminalRetention = floor
		}
	}
	if cfg.TerminalRetention > 0 && cfg.TerminalRetention <= cfg.LateDepositGrace {
		return nil, fmt.Errorf("swap: TerminalRetention (%s) must be well above LateDepositGrace (%s), so the retention sweep never races a recoverable swap",
			cfg.TerminalRetention, cfg.LateDepositGrace)
	}
	if cfg.SlippageBps <= 0 {
		cfg.SlippageBps = 50
	}
	if cfg.OrderMode == "" {
		cfg.OrderMode = OrderModeLimitIOC
	}
	if cfg.OrderMode != OrderModeLimitIOC && cfg.OrderMode != OrderModeMarket {
		return nil, fmt.Errorf("swap: order mode %q is neither %s nor %s", cfg.OrderMode, OrderModeLimitIOC, OrderModeMarket)
	}
	if cfg.AccountPrefix == "" {
		cfg.AccountPrefix = "solada"
	}
	if cfg.QuoteTTL <= 0 {
		cfg.QuoteTTL = time.Second
	}
	if cfg.MaxOpenSwaps <= 0 {
		cfg.MaxOpenSwaps = 50
	}
	if cfg.MaxOpenSwapsPerIP <= 0 {
		cfg.MaxOpenSwapsPerIP = 3
	}
	if cfg.MaxSwapsPerIPWindow <= 0 {
		cfg.MaxSwapsPerIPWindow = 10
	}
	if cfg.CreationWindow <= 0 {
		cfg.CreationWindow = time.Hour
	}
	if cfg.TrustedClientIPHeader == "" {
		cfg.TrustedClientIPHeader = "CF-Connecting-IP"
	}
	if cfg.PayoutFloorMarginBps <= 0 {
		cfg.PayoutFloorMarginBps = 1_000
	}
	if cfg.PayoutRetryGrace <= 0 {
		cfg.PayoutRetryGrace = 5 * time.Minute
	}
	if cfg.AttestationTTL <= 0 {
		cfg.AttestationTTL = 5 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NewID == nil {
		cfg.NewID = newID
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	o := &Orchestrator{
		cfg: cfg, store: cfg.Store,
		chainByCurrency: map[string]solada.Chain{},
		lastPoll:        map[solada.Chain]time.Time{},
		payoutSem:       make(chan struct{}, 1),
		payoutModes:     payoutModes,
	}
	for chain, set := range cfg.Chains {
		o.chainByCurrency[set.Currency] = chain
		// Seeded at startup rather than left zero, so a watcher that has never
		// managed a pass reads as an age growing since boot instead of as a
		// series that does not exist.
		o.lastPoll[chain] = cfg.Now()
	}
	if err := o.applyGeneration(); err != nil {
		return nil, err
	}
	return o, nil
}

// applyGeneration expires everything in flight when the configured generation
// differs from the file's, then stamps the new one.
func (o *Orchestrator) applyGeneration() error {
	if o.cfg.Generation == "" || o.cfg.Generation == o.store.Generation() {
		return nil
	}
	now := o.cfg.Now()
	return o.store.Mutate(func(f *File) error {
		for _, sw := range f.Swaps {
			if !sw.State.Terminal() && sw.State != StateExpired {
				sw.State = StateExpired
				sw.FailReason = "demo reset"
				sw.UpdatedAt = now
				// This path bypasses put, so it stamps the ended time itself,
				// which is what the retention sweep measures a swap's age from.
				sw.TerminalAt = now
			}
		}
		f.Generation = o.cfg.Generation
		return nil
	})
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on the platforms this runs on, and a swap
		// id that is not unique is worse than a crash.
		panic("swap: no randomness for a swap id: " + err.Error())
	}
	return "sw_" + hex.EncodeToString(b[:])
}

// CreateRequest is POST /swaps, in the plan's field names. ClientIP is filled
// by the handler from the proxy's forwarded address and never from the body: a
// caller that could name its own address could walk around the creation limit.
type CreateRequest struct {
	Direction  Direction `json:"direction"`
	ToAddress  string    `json:"to_address"`
	RefundNote string    `json:"refund_note"`
	ClientIP   string    `json:"-"`
}

// admit applies the two creation limits. POST /swaps is public and
// unauthenticated by design (the dashboard proxies it straight through), and
// every accepted call mints an address on a real chain, so the limits are the
// only thing between the demo and a stranger's for loop.
func (o *Orchestrator) admit(ip string, now time.Time) error {
	open, openFromIP, recentFromIP := 0, 0, 0
	for _, sw := range o.store.List() {
		terminal := sw.State.Terminal() || sw.State == StateExpired
		if !terminal {
			open++
		}
		if ip == "" || sw.CreatorIP != ip {
			continue
		}
		if !terminal {
			openFromIP++
		}
		if now.Sub(sw.CreatedAt) < o.cfg.CreationWindow {
			recentFromIP++
		}
	}
	if open >= o.cfg.MaxOpenSwaps {
		return &APIError{Status: http.StatusTooManyRequests, Code: "too_many_swaps",
			Message: "the corridor already has as many swaps in flight as this demo carries, try again in a few minutes"}
	}
	if ip != "" && openFromIP >= o.cfg.MaxOpenSwapsPerIP {
		return &APIError{Status: http.StatusTooManyRequests, Code: "too_many_swaps",
			Message: "you already have as many swaps open as this demo allows, finish or let one expire first"}
	}
	if ip != "" && recentFromIP >= o.cfg.MaxSwapsPerIPWindow {
		return &APIError{Status: http.StatusTooManyRequests, Code: "too_many_swaps",
			Message: "too many swaps created from this address recently, try again later"}
	}
	return nil
}

// Create quotes a swap, opens a fresh deposit address for it and journals it
// before it answers. The account and the address are minted inside the request
// because a visitor who gets a deposit address must be able to fund it, and a
// crash before the answer leaves a quoted row nobody was told about.
func (o *Orchestrator) Create(ctx context.Context, req CreateRequest) (Swap, error) {
	if !req.Direction.Valid() {
		return Swap{}, &APIError{Status: http.StatusBadRequest, Code: "invalid_request",
			Message: "direction must be ada_to_sol or sol_to_ada"}
	}
	if strings.TrimSpace(req.ToAddress) == "" {
		return Swap{}, &APIError{Status: http.StatusBadRequest, Code: "invalid_request",
			Message: "to_address is required: it is where the payout goes"}
	}
	if len(req.ToAddress) > 256 || len(req.RefundNote) > 256 {
		return Swap{}, &APIError{Status: http.StatusBadRequest, Code: "invalid_request",
			Message: "to_address and refund_note hold up to 256 characters"}
	}

	depositCurrency, payoutCurrency := o.currencies(req.Direction)
	depositChain, ok := o.chainOf(depositCurrency)
	if !ok {
		return Swap{}, &APIError{Status: http.StatusServiceUnavailable, Code: "chain_unavailable",
			Message: "no chain adapter is configured for " + depositCurrency}
	}
	payoutChain, ok := o.chainOf(payoutCurrency)
	if !ok {
		return Swap{}, &APIError{Status: http.StatusServiceUnavailable, Code: "chain_unavailable",
			Message: "no chain adapter is configured for " + payoutCurrency}
	}
	// The earliest honest point to refuse a payout address that would lock
	// funds: before a limit is spent, an address is minted, or a deposit is
	// taken, so the visitor is told immediately rather than after depositing.
	if err := o.validatePayoutAddress(payoutChain, req.ToAddress); err != nil {
		return Swap{}, err
	}

	if err := o.admit(req.ClientIP, o.cfg.Now()); err != nil {
		if o.cfg.Events != nil {
			o.cfg.Events.ThrottleRejected()
		}
		return Swap{}, err
	}

	quote, _, err := o.Quote(ctx)
	if err != nil {
		return Swap{}, &APIError{Status: http.StatusServiceUnavailable, Code: "quote_unavailable",
			Message: "the corridor has no quote right now"}
	}
	// Refuse to take a deposit the book cannot fill: the side this swap will
	// hit has to be there before a visitor sends money at it.
	if (req.Direction == ADAToSOL && quote.Ask == "") || (req.Direction == SOLToADA && quote.Bid == "") {
		return Swap{}, &APIError{Status: http.StatusServiceUnavailable, Code: "no_liquidity",
			Message: "the corridor has no resting liquidity on the side this swap would take"}
	}

	now := o.cfg.Now()
	sw := Swap{
		ID:                  o.cfg.NewID(),
		Direction:           req.Direction,
		State:               StateQuoted,
		CreatedAt:           now,
		UpdatedAt:           now,
		ExpiresAt:           now.Add(o.cfg.SwapTTL),
		ToAddress:           req.ToAddress,
		RefundNote:          req.RefundNote,
		CreatorIP:           req.ClientIP,
		DepositChain:        depositChain,
		PayoutChain:         payoutChain,
		DepositCurrency:     depositCurrency,
		PayoutCurrency:      payoutCurrency,
		ConfirmationsNeeded: o.cfg.Chains[depositChain].Confirmations,
		Quote:               quote,
	}
	sw.AccountRef = o.cfg.AccountPrefix + "-" + sw.ID
	minDeposit, err := o.minDeposit(req.Direction, quote)
	if err != nil {
		return Swap{}, &APIError{Status: http.StatusServiceUnavailable, Code: "quote_unavailable",
			Message: "the corridor cannot price its own minimum right now"}
	}
	sw.MinDepositChainMinor = minDeposit
	sw.MaxDepositChainMinor = o.cfg.Chains[depositChain].MaxMinor
	if err := o.put(sw); err != nil {
		return Swap{}, err
	}
	out, err := o.openSwap(ctx, sw)
	if err != nil {
		return Swap{}, err
	}
	return out, nil
}

// minDeposit is the smallest deposit this direction can honour, in the deposit
// chain's minor units: whatever the operator configured, and never less than
// the deposit that still clears the destination chain's payout floor once the
// fee, the slippage allowance and a margin have been taken out of it. A payout
// under that floor is refused by the chain itself, so accepting the deposit
// that leads to one would be promising a swap that cannot end.
func (o *Orchestrator) minDeposit(d Direction, q Quote) (int64, error) {
	m := o.cfg.Market
	depositCurrency, payoutCurrency := o.currencies(d)
	depositChain, _ := o.chainOf(depositCurrency)
	payoutChain, _ := o.chainOf(payoutCurrency)
	depositSet, payoutSet := o.cfg.Chains[depositChain], o.cfg.Chains[payoutChain]

	floor := depositSet.MinMinor
	if payoutSet.MinPayoutMinor <= 0 {
		return floor, nil
	}
	// The head room: the taker fee comes out of the proceeds, the slippage
	// allowance is how much worse than the quote the fill may be, and the
	// margin covers the rate moving while the deposit confirms.
	head := o.cfg.SlippageBps + o.cfg.PayoutFloorMarginBps
	if m.TakerFeeBps > 0 {
		head += int64(m.TakerFeeBps)
	}

	// The payout floor, in the payout currency's Clobber minor units.
	payoutScale := o.scaleOf(payoutCurrency)
	floorMinor, err := ScaleCeil(payoutSet.MinPayoutMinor, payoutSet.Scale, payoutScale)
	if err != nil {
		return 0, err
	}
	depositScale := o.scaleOf(depositCurrency)

	var needMinor int64
	if d.Side() == "buy" {
		// Buying the base: the floor is a base amount, and what it costs at
		// the ask is the deposit it takes to reach it.
		price, perr := clobber.ParseMinor(q.Ask, m.PriceScale())
		if perr != nil || price <= 0 {
			return 0, fmt.Errorf("swap: pricing the minimum needs an ask, got %q", q.Ask)
		}
		if needMinor, err = CostCeil(price, floorMinor, m.QtyScale()); err != nil {
			return 0, err
		}
	} else {
		// Selling the base: the floor is a settlement amount, and the base it
		// takes to raise it at the bid is the deposit.
		price, perr := clobber.ParseMinor(q.Bid, m.PriceScale())
		if perr != nil || price <= 0 {
			return 0, fmt.Errorf("swap: pricing the minimum needs a bid, got %q", q.Bid)
		}
		if needMinor, err = QtyCeil(floorMinor, price, m.QtyScale()); err != nil {
			return 0, err
		}
	}
	if needMinor, err = Inflate(needMinor, head); err != nil {
		return 0, err
	}
	// One lot is the smallest thing the market will trade, so a minimum below
	// it is not a minimum.
	if d.Side() == "sell" && needMinor < m.LotMinor {
		needMinor = m.LotMinor
	}
	needChain, err := ScaleCeil(needMinor, depositScale, depositSet.Scale)
	if err != nil {
		return 0, err
	}
	if needChain > floor {
		floor = needChain
	}
	return floor, nil
}

// openSwap gives a quoted swap its account and its deposit address, then moves
// it to awaiting_deposit. It is also the resume path: a swap found in quoted
// after a restart runs through here again, and both calls are idempotent (the
// account by its reference, the address by its swap id).
func (o *Orchestrator) openSwap(ctx context.Context, sw Swap) (Swap, error) {
	if sw.Account == "" {
		acct, err := o.cfg.Admin.CreateAccount(ctx, sw.AccountRef, "acct-"+sw.ID)
		switch {
		case err == nil:
			sw.Account = acct.ID
		case clobber.IsCode(err, "already_exists"):
			existing, found, lookupErr := o.cfg.Admin.AccountByReference(ctx, sw.AccountRef)
			if lookupErr != nil {
				return Swap{}, lookupErr
			}
			if !found {
				return Swap{}, fmt.Errorf("swap: account %s exists and does not resolve", sw.AccountRef)
			}
			sw.Account = existing.ID
		default:
			return Swap{}, err
		}
	}
	if sw.DepositAddress == "" {
		addr, err := o.cfg.Chains[sw.DepositChain].Addresses.NewDepositAddress(ctx, sw.ID)
		if err != nil {
			return Swap{}, err
		}
		sw.DepositAddress = addr
	}
	sw.State = StateAwaitingDeposit
	if err := o.put(sw); err != nil {
		return Swap{}, err
	}
	return sw, nil
}

// put writes one swap, stamping the time it changed. Every transition in this
// package goes through here, and every action that follows one runs after it
// has returned.
func (o *Orchestrator) put(sw Swap) error {
	prev, existed := o.store.Get(sw.ID)
	now := o.cfg.Now()
	sw.UpdatedAt = now
	// Stamp, or clear, the moment the swap entered an ended state, so the
	// retention sweep can measure its age from the transition rather than from
	// CreatedAt. Entering an ended state from a non-ended one stamps now; leaving
	// one (an expired swap revived by a late deposit) clears it; a swap re-put
	// while already ended keeps its first stamp, which is the age that matters.
	switch {
	case sw.State.Ended() && (!existed || !prev.State.Ended()):
		sw.TerminalAt = now
	case !sw.State.Ended():
		sw.TerminalAt = time.Time{}
	}
	if err := o.store.Mutate(func(f *File) error {
		copied := sw
		f.Swaps[sw.ID] = &copied
		return nil
	}); err != nil {
		return err
	}
	// The counters come after the write, never inside it: a transition that
	// failed to persist did not happen, and counting it would be the monitor
	// lying about the machine it watches.
	if o.cfg.Events != nil {
		switch {
		case !existed:
			o.cfg.Events.SwapCreated()
		case prev.State != sw.State:
			o.cfg.Events.SwapEntered(sw.State)
		}
	}
	// One wide event per durable transition, for the same reason and after the same write: a
	// transition that did not persist did not happen. See log.go.
	o.logTransition(prev, existed, sw)
	return nil
}

// payoutAddressValidator is an optional capability a chain's Executor may
// advertise: validate a destination address at swap creation, the earliest
// honest point, so a visitor hears "no" before funding a deposit rather than
// after. The Cardano executor implements it to refuse script addresses, whose
// payouts can be permanently locked.
type payoutAddressValidator interface {
	ValidatePayoutAddress(addr string) error
}

// validatePayoutAddress refuses a destination the payout chain would not pay,
// while the swap is only a request: no address minted, no deposit taken. It
// leans on the payout chain's Executor when that Executor advertises the check,
// and passes silently when it does not, so the fakes and any chain without the
// capability stay valid. An error the validator marks with a Code becomes that
// API error code; everything else is a generic invalid_address.
func (o *Orchestrator) validatePayoutAddress(chain solada.Chain, addr string) error {
	set, ok := o.cfg.Chains[chain]
	if !ok || set.Executor == nil {
		return nil
	}
	v, ok := set.Executor.(payoutAddressValidator)
	if !ok {
		return nil
	}
	if err := v.ValidatePayoutAddress(addr); err != nil {
		code := "invalid_address"
		var coded interface{ Code() string }
		if errors.As(err, &coded) && coded.Code() != "" {
			code = coded.Code()
		}
		return &APIError{Status: http.StatusBadRequest, Code: code, Message: err.Error()}
	}
	return nil
}

// currencies maps a direction to the currency deposited and the one paid out.
// Buying the base means depositing settlement; selling it is the mirror.
func (o *Orchestrator) currencies(d Direction) (deposit, payout string) {
	if d.Side() == "buy" {
		return o.cfg.Market.SettlementCurrency, o.cfg.Market.BaseCurrency
	}
	return o.cfg.Market.BaseCurrency, o.cfg.Market.SettlementCurrency
}

func (o *Orchestrator) chainOf(currency string) (solada.Chain, bool) {
	c, ok := o.chainByCurrency[currency]
	return c, ok
}

func (o *Orchestrator) scaleOf(currency string) uint8 {
	if currency == o.cfg.Market.BaseCurrency {
		return o.cfg.Market.BaseScale
	}
	return o.cfg.Market.SettlementScale
}

// Get returns one swap.
func (o *Orchestrator) Get(id string) (Swap, bool) { return o.store.Get(id) }

// Market exposes the resolved market, for the API surface and for tests.
func (o *Orchestrator) Market() Market { return o.cfg.Market }

// ChainSet exposes one chain's configuration.
func (o *Orchestrator) ChainSet(c solada.Chain) (ChainSet, bool) {
	set, ok := o.cfg.Chains[c]
	return set, ok
}

// Quote reads the top of book, cached for QuoteTTL so a page that polls does
// not turn into a rate limit problem. The spread is in basis points of the mid,
// computed in integers like everything else here.
func (o *Orchestrator) Quote(ctx context.Context) (Quote, int64, error) {
	o.quoteMu.Lock()
	defer o.quoteMu.Unlock()
	now := o.cfg.Now()
	if !o.quoteAt.IsZero() && now.Sub(o.quoteAt) < o.cfg.QuoteTTL {
		return o.quote, o.quoteSpr, o.quoteErr
	}
	book, err := o.cfg.Trading.BookAt(ctx, o.cfg.Market.Symbol, 1)
	o.quoteAt = now
	if err != nil {
		o.quote, o.quoteSpr, o.quoteErr = Quote{}, 0, err
		return o.quote, 0, err
	}
	q := Quote{RefUSDT: o.cfg.RefUSDT}
	if bid, _, ok := book.BestBid(); ok {
		q.Bid = bid
	}
	if ask, _, ok := book.BestAsk(); ok {
		q.Ask = ask
	}
	spread := int64(0)
	if q.Bid != "" && q.Ask != "" {
		scale := o.cfg.Market.PriceScale()
		bid, berr := clobber.ParseMinor(q.Bid, scale)
		ask, aerr := clobber.ParseMinor(q.Ask, scale)
		if berr == nil && aerr == nil && bid+ask > 0 {
			spread = (ask - bid) * 2 * 10_000 / (ask + bid)
		}
	}
	o.quote, o.quoteSpr, o.quoteErr = q, spread, nil
	return q, spread, nil
}

// Run steps the machine on an interval until the context is done.
func (o *Orchestrator) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := o.Step(ctx); err != nil {
				o.cfg.Log.Error("soladad step", "err", err)
			}
		}
	}
}

// Step is one pass of the machine: poll each chain for deposits into the
// addresses it watches, then advance every swap that is not terminal. It is
// safe to call it as often as you like; every action inside is idempotent.
func (o *Orchestrator) Step(ctx context.Context) error {
	var errs []error
	if err := o.pollChains(ctx); err != nil {
		errs = append(errs, err)
	}
	swaps := o.store.List()
	sort.Slice(swaps, func(i, j int) bool { return swaps[i].CreatedAt.Before(swaps[j].CreatedAt) })
	for _, sw := range swaps {
		if err := o.advance(ctx, sw); err != nil {
			errs = append(errs, fmt.Errorf("swap %s: %w", sw.ID, err))
		}
	}
	// The deposit sweep and the retention sweep both ride the same pass, so the
	// daemon stays one goroutine. The deposit sweep runs first: it recycles
	// credited deposit addresses into the vault, and running it before retention
	// means a swap that reached retention still gets its funds home before its key
	// is ever considered for deletion.
	if err := o.sweepDeposits(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := o.reapTerminal(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// reapTerminal is the retention sweep. It bounds disk on a corridor that no
// longer resets by deleting the deposit key file and removing the store row of
// every swap that ended (State.Ended) more than TerminalRetention ago.
//
// TerminalRetention sits far above LateDepositGrace, so a swept swap's address
// was dropped from the watch set long before, and a late deposit can no longer
// revive it. The order is crash-safe: the key file is deleted first, the row
// second, and a missing key file is a no-op, so a crash between the two resumes
// cleanly on the next pass and running the sweep twice reaps nothing new.
//
// Coordination with the deposit sweeper: deleting a deposit KEY abandons any
// funds still at that address. That is fine for a swap whose credited deposit was
// already swept into the vault (or one on a chain the sweeper does not run for,
// where v1's abandon-the-dust behavior stands, harmless on testnet but real money
// on mainnet). It is NOT fine for a credited swap the sweeper still owes: this
// sweeps it first, and if it still is not swept (a transient error), it leaves
// the row for the next pass rather than delete-then-strand.
func (o *Orchestrator) reapTerminal(ctx context.Context) error {
	if o.cfg.TerminalRetention <= 0 {
		return nil
	}
	now := o.cfg.Now()
	var reaped, keysRemoved int
	var errs []error
	for _, sw := range o.store.List() {
		if !sw.State.Ended() || sw.TerminalAt.IsZero() {
			// Not ended, or ended without a stamp (older state written before
			// this feature): leave it, and never guess its age from CreatedAt.
			continue
		}
		if now.Sub(sw.TerminalAt) < o.cfg.TerminalRetention {
			continue
		}
		if o.sweepPending(sw) {
			// The sweeper owns this swap's credited deposit and has not moved it
			// yet. Move it before the key that controls it can be deleted.
			if _, err := o.sweepOne(ctx, sw); err != nil {
				errs = append(errs, fmt.Errorf("swap %s: sweeping before retention: %w", sw.ID, err))
				continue
			}
			cur, ok := o.store.Get(sw.ID)
			if !ok {
				continue
			}
			if !cur.Swept {
				// The sweep did not complete (it should have marked the swap, so
				// this is defensive): hold the key rather than strand the deposit.
				o.cfg.Log.Warn("retention holding a swap whose deposit is not swept yet",
					"swap", sw.ID, "chain", sw.DepositChain)
				continue
			}
			sw = cur
		}
		removed, err := o.removeDepositKey(sw)
		if err != nil {
			errs = append(errs, fmt.Errorf("swap %s: removing deposit key: %w", sw.ID, err))
			continue
		}
		if err := o.store.Remove(sw.ID); err != nil {
			errs = append(errs, fmt.Errorf("swap %s: removing row: %w", sw.ID, err))
			continue
		}
		reaped++
		if removed {
			keysRemoved++
		}
	}
	if reaped > 0 {
		o.cfg.Log.Info("soladad retention sweep",
			"swaps_reaped", reaped, "key_files_removed", keysRemoved,
			"retention", o.cfg.TerminalRetention.String())
	}
	return errors.Join(errs...)
}

// removeDepositKey asks the deposit chain's address source to delete the key
// file for sw, when it advertises that capability. It reports whether a delete
// was performed. An address source that does not implement RemoveKey (the fakes,
// any future adapter) is not an error: the row is still removed, only the key
// file is left behind. A missing key file is likewise not an error, which is
// what keeps the sweep crash-safe.
func (o *Orchestrator) removeDepositKey(sw Swap) (bool, error) {
	set, ok := o.cfg.Chains[sw.DepositChain]
	if !ok || set.Addresses == nil {
		return false, nil
	}
	remover, ok := set.Addresses.(interface{ RemoveKey(string) error })
	if !ok {
		return false, nil
	}
	if err := remover.RemoveKey(sw.ID); err != nil {
		return false, err
	}
	return true, nil
}

// depositSweeper is the optional capability a chain's Executor may advertise to
// drain a per-swap deposit address into the vault. It is discovered by interface
// assertion on the payout chain's Executor, exactly like ValidatePayoutAddress,
// so a chain without it (the fakes, any future adapter) simply never sweeps and
// nothing here changes for it. The Solana and Cardano executors implement it.
type depositSweeper interface {
	SweepDepositToVault(ctx context.Context, swapID, vaultAddress string) (txID string, swept bool, err error)
}

// chainSweeps reports whether a chain can recycle deposits: the sweeper is
// configured (a vault address to move funds to) and its Executor advertises the
// capability. Without a vault there is nowhere to sweep to, so it is off.
func (o *Orchestrator) chainSweeps(chain solada.Chain) bool {
	set, ok := o.cfg.Chains[chain]
	if !ok || set.VaultAddress == "" || set.Executor == nil {
		return false
	}
	_, ok = set.Executor.(depositSweeper)
	return ok
}

// sweepPending reports whether a swap's credited deposit is one the sweeper owes
// but has not moved yet. It is both the deposit sweep's candidate test and the
// retention sweep's guard: a swap that is sweepPending must not have its deposit
// key deleted.
func (o *Orchestrator) sweepPending(sw Swap) bool {
	return o.cfg.SweepDeposits && sw.Credited && !sw.Swept && sw.DepositAddress != "" &&
		o.chainSweeps(sw.DepositChain)
}

// sweepDeposits drains every credited-and-not-yet-swept deposit address into its
// chain's vault. It is the recycling pass of the maintenance loop: an error on
// one swap is logged through the join and retried next pass, never fatal.
func (o *Orchestrator) sweepDeposits(ctx context.Context) error {
	if !o.cfg.SweepDeposits {
		return nil
	}
	var errs []error
	var moved, empty int
	for _, sw := range o.store.List() {
		if !o.sweepPending(sw) {
			continue
		}
		swept, err := o.sweepOne(ctx, sw)
		if err != nil {
			errs = append(errs, fmt.Errorf("swap %s: %w", sw.ID, err))
			continue
		}
		if swept {
			moved++
		} else {
			empty++
		}
	}
	if moved+empty > 0 {
		o.cfg.Log.Info("soladad deposit sweep", "swept", moved, "found_empty", empty)
	}
	return errors.Join(errs...)
}

// sweepOne drains one swap's deposit address into its chain's vault and marks the
// swap swept once the send is durable. It returns whether a transaction actually
// moved (false when the address held nothing). The mark is written only AFTER the
// sweeper returns, so a crash before it resumes by re-sweeping, which the chain
// sweeper makes idempotent (same signed bytes on Solana, the sweep id in metadata
// on Cardano). Both a real move and an empty address mark the swap swept: in both
// cases the address is accounted for and its key may be reclaimed.
func (o *Orchestrator) sweepOne(ctx context.Context, sw Swap) (bool, error) {
	set, ok := o.cfg.Chains[sw.DepositChain]
	if !ok || set.VaultAddress == "" {
		return false, nil
	}
	sweeper, ok := set.Executor.(depositSweeper)
	if !ok {
		return false, nil
	}
	start := o.cfg.Now()
	txid, swept, err := o.sweep(ctx, sweeper, sw.ID, set.VaultAddress)
	if swept || err != nil {
		// An address that held nothing is not a send and gets no line; the pass reports the
		// empties in its own summary.
		o.logChainSend("sweep", sw.DepositChain, sw.ID, "", set.VaultAddress,
			sw.DepositedChainMinor, txid, o.cfg.Now().Sub(start), err)
	}
	if err != nil {
		return false, err
	}
	// Re-read: a swap can advance between the candidate scan and here, and the
	// mark has to land on the current row, not the copy the scan handed us.
	cur, ok := o.store.Get(sw.ID)
	if !ok {
		return swept, nil
	}
	cur.Swept = true
	cur.SweptAt = o.cfg.Now()
	if txid != "" {
		cur.SweepTxID = txid
	}
	if err := o.put(cur); err != nil {
		return swept, err
	}
	return swept, nil
}

// sweep is the only place a deposit is swept, and it holds the daemon-wide payout
// semaphore while it does: one on-chain send in flight at a time, sweeps and
// payouts alike, so the Cardano sidecar (north of 200 MiB) never runs twice at
// once on the box. The sweep pass reports its counts through a log line per pass
// (see sweepDeposits), the way the retention sweep does, rather than a metric:
// the corridor's Datadog dashboard lives outside this module and a metric drawn
// nowhere is a silent hole, so a sweep counter waits for the dashboard to grow a
// widget for it.
func (o *Orchestrator) sweep(ctx context.Context, s depositSweeper, swapID, vault string) (string, bool, error) {
	select {
	case o.payoutSem <- struct{}{}:
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
	defer func() { <-o.payoutSem }()
	return s.SweepDepositToVault(ctx, swapID, vault)
}

// pollChains asks each chain's watcher for deposits into the addresses that are
// still worth watching, journals what it finds, and only then stores the new
// cursor: a cursor written before the deposits it covers is a lost deposit,
// while one written after costs at most a duplicate the dedupe throws away.
func (o *Orchestrator) pollChains(ctx context.Context) error {
	var errs []error
	for chain, set := range o.cfg.Chains {
		addrs := o.watchedAddresses(chain)
		if len(addrs) == 0 {
			// A pass with nothing to ask is a pass that succeeded: an idle
			// corridor must not read as a stalled watcher on the staleness
			// gauge, or the alarm fires every quiet night.
			o.markPolled(chain)
			continue
		}
		deposits, next, err := set.Watcher.Poll(ctx, o.store.Cursor(chain), addrs)
		if err != nil {
			errs = append(errs, fmt.Errorf("polling %s: %w", chain, err))
			continue
		}
		o.markPolled(chain)
		for _, d := range deposits {
			if err := o.onDeposit(chain, d); err != nil {
				errs = append(errs, fmt.Errorf("deposit %s: %w", d.TxID, err))
			}
		}
		if next != nil {
			if err := o.store.SetCursor(chain, next); err != nil {
				errs = append(errs, fmt.Errorf("cursor %s: %w", chain, err))
			}
		}
	}
	return errors.Join(errs...)
}

// markPolled records that a chain's watcher completed a pass just now.
func (o *Orchestrator) markPolled(chain solada.Chain) {
	now := o.cfg.Now()
	o.pollMu.Lock()
	o.lastPoll[chain] = now
	o.pollMu.Unlock()
}

// LastPolls is when each chain last completed a poll, for the monitor's
// staleness gauge. Every configured chain is in the map from startup, so a
// chain whose watcher has never answered shows an age instead of nothing.
func (o *Orchestrator) LastPolls() map[solada.Chain]time.Time {
	o.pollMu.Lock()
	defer o.pollMu.Unlock()
	out := make(map[solada.Chain]time.Time, len(o.lastPoll))
	for chain, at := range o.lastPoll {
		out[chain] = at
	}
	return out
}

// watchedAddresses is the complete active set for a chain, and it is complete
// on purpose: the real watchers prune their cursor to the addresses they are
// handed, so an address dropped from one call and added back to the next
// rescans the chain from the beginning. An address therefore stays in the set
// from the moment the swap is created until the swap reaches a terminal state,
// or until an expired swap outlives the late deposit grace, and is then dropped
// once and never re-added.
func (o *Orchestrator) watchedAddresses(chain solada.Chain) []string {
	now := o.cfg.Now()
	var out []string
	for _, sw := range o.store.List() {
		if sw.DepositChain != chain || sw.DepositAddress == "" {
			continue
		}
		switch {
		case sw.State.Terminal():
			// Done or failed: the address has no future.
		case sw.State == StateExpired && now.Sub(sw.ExpiresAt) >= o.cfg.LateDepositGrace:
			// Expired long enough ago that a late deposit is an operator's
			// problem, not the daemon's.
		default:
			out = append(out, sw.DepositAddress)
		}
	}
	sort.Strings(out)
	return out
}

// onDeposit journals a finalized deposit against its swap. The identity the
// contract promises (transaction id plus output index) is what dedupes it, and
// what the credit's idempotency key is built from, so a watcher that reports
// the same deposit twice cannot credit twice.
func (o *Orchestrator) onDeposit(chain solada.Chain, d solada.Deposit) error {
	sw, ok := o.store.SwapAt(chain, d.Address)
	if !ok {
		o.cfg.Log.Warn("deposit into an address no swap owns", "chain", chain, "address", d.Address, "txid", d.TxID)
		return nil
	}
	if sw.DepositTxID != "" {
		// First deposit wins. A second one into the same address is not lost,
		// it is just not this swap's business: the vault owns the address and
		// an operator can sweep it.
		if sw.DepositTxID != d.TxID || sw.DepositOutIndex != d.OutIndex {
			o.cfg.Log.Warn("extra deposit into a funded swap address",
				"swap", sw.ID, "txid", d.TxID, "out_index", d.OutIndex)
		}
		return nil
	}
	if d.AmountMinor <= 0 {
		return nil
	}
	if sw.MinDepositChainMinor > 0 && d.AmountMinor < sw.MinDepositChainMinor {
		// Under the minimum the payout chain would refuse the transfer at the
		// end of this, so the swap does not start: it stays where it is and
		// expires on its own timer. The amount is recorded so the page can say
		// what arrived and why it was not enough, and no transaction id is
		// stored, so a second, adequate deposit into the same address is still
		// this swap's deposit.
		o.cfg.Log.Warn("deposit below the corridor minimum",
			"swap", sw.ID, "txid", d.TxID, "amount", d.AmountMinor, "minimum", sw.MinDepositChainMinor)
		sw.DepositedChainMinor = d.AmountMinor
		sw.FailReason = fmt.Sprintf("the deposit is below this corridor's minimum of %d, which is what the payout chain will accept",
			sw.MinDepositChainMinor)
		return o.put(sw)
	}
	sw.State = StateConfirming
	sw.DepositTxID = d.TxID
	sw.DepositOutIndex = d.OutIndex
	sw.DepositedChainMinor = d.AmountMinor
	sw.Confirmations = sw.ConfirmationsNeeded
	sw.FailReason = ""
	return o.put(sw)
}

// advance runs the one action a swap's state calls for. Each branch journals
// its transition first and acts second.
func (o *Orchestrator) advance(ctx context.Context, sw Swap) error {
	switch sw.State {
	case StateQuoted:
		_, err := o.openSwap(ctx, sw)
		return err
	case StateAwaitingDeposit:
		if o.cfg.Now().After(sw.ExpiresAt) {
			sw.State = StateExpired
			sw.FailReason = "no deposit before the quote expired"
			return o.put(sw)
		}
		return nil
	case StateConfirming:
		return o.credit(ctx, sw)
	case StateCredited:
		return o.startFill(ctx, sw)
	case StateFilling:
		return o.finishFill(ctx, sw)
	case StateFilled:
		return o.startPayout(ctx, sw)
	case StatePaying:
		return o.finishPayout(ctx, sw)
	default:
		return nil
	}
}

// credit turns a finalized deposit into a Clobber balance. The key is the one
// the plan pins, dep-<txid>-<ix>, so the retry after a crash is the same call.
func (o *Orchestrator) credit(ctx context.Context, sw Swap) error {
	set := o.cfg.Chains[sw.DepositChain]
	scale := o.scaleOf(sw.DepositCurrency)
	amount, err := ToCurrencyMinor(sw.DepositedChainMinor, set.Scale, scale)
	if err != nil {
		return o.fail(sw, "deposit amount does not convert: "+err.Error())
	}
	if amount <= 0 {
		return o.fail(sw, "deposit is smaller than one minor unit of "+sw.DepositCurrency)
	}
	key := fmt.Sprintf("dep-%s-%d", sw.DepositTxID, sw.DepositOutIndex)
	_, err = o.cfg.Admin.Credit(ctx, sw.Account, sw.DepositCurrency, amount, scale,
		"solada deposit "+sw.DepositTxID, key)
	if err != nil {
		if permanent(err) {
			return o.fail(sw, "credit refused: "+err.Error())
		}
		return err
	}
	sw.CreditedMinor = amount
	sw.Credited = true
	sw.State = StateCredited
	return o.put(sw)
}

// startFill sizes the order against the live book and journals the intent
// before sending it. Sizing happens here, not at quote time, because the book
// that matters is the one standing when the money is actually there.
func (o *Orchestrator) startFill(ctx context.Context, sw Swap) error {
	m := o.cfg.Market
	book, err := o.cfg.Trading.BookAt(ctx, m.Symbol, 1)
	if err != nil {
		return err
	}
	side := sw.Direction.Side()
	var limit int64
	if side == "buy" {
		ask, _, ok := book.BestAsk()
		if !ok {
			// No offer to lift. Wait: the key for this order can only be spent
			// once, so it is not spent on an order that cannot fill.
			return nil
		}
		askMinor, perr := clobber.ParseMinor(ask, m.PriceScale())
		if perr != nil {
			return fmt.Errorf("swap: best ask %q: %w", ask, perr)
		}
		if limit, err = WorstBuyPrice(askMinor, o.cfg.SlippageBps, m.TickMinor, m.MaxPriceMinor); err != nil {
			return err
		}
	} else {
		bid, _, ok := book.BestBid()
		if !ok {
			return nil
		}
		bidMinor, perr := clobber.ParseMinor(bid, m.PriceScale())
		if perr != nil {
			return fmt.Errorf("swap: best bid %q: %w", bid, perr)
		}
		if limit, err = WorstSellPrice(bidMinor, o.cfg.SlippageBps, m.TickMinor, m.MinPriceMinor); err != nil {
			return err
		}
	}
	if limit <= 0 {
		return nil
	}

	// Size against the balance, not against the credit: the balance is what the
	// engine will check, and reading it keeps a re-credit or a leftover from
	// silently changing the arithmetic.
	available, err := o.cfg.Admin.AvailableMinor(ctx, sw.Account, sw.DepositCurrency, o.scaleOf(sw.DepositCurrency))
	if err != nil {
		return err
	}
	var qty int64
	if side == "buy" {
		qty, err = SizeBuy(available, limit, m.LotMinor, m.QtyScale(), WorstFeeBps(m.MakerFeeBps, m.TakerFeeBps))
		if err != nil {
			return o.fail(sw, "sizing the order: "+err.Error())
		}
	} else {
		qty = SizeSell(available, m.LotMinor)
	}
	if qty <= 0 {
		return o.fail(sw, "the deposit is smaller than one lot of "+m.Symbol)
	}

	sw.LimitMinor = limit
	sw.OrderQtyMinor = qty
	sw.State = StateFilling
	if err := o.put(sw); err != nil {
		return err
	}
	return o.finishFill(ctx, sw)
}

// finishFill sends the order the swap already journaled, or asks Clobber what
// became of it. The idempotency key is swap-<id>, so a resend after a crash
// replays the original ack rather than trading twice.
func (o *Orchestrator) finishFill(ctx context.Context, sw Swap) error {
	m := o.cfg.Market
	req := clobber.OrderRequest{
		Market:        m.Symbol,
		Side:          sw.Direction.Side(),
		Type:          "limit",
		PriceMinor:    sw.LimitMinor,
		QtyMinor:      sw.OrderQtyMinor,
		PriceScale:    m.PriceScale(),
		QtyScale:      m.QtyScale(),
		TimeInForce:   "ioc",
		ClientOrderID: "swap-" + sw.ID,
	}
	if o.cfg.OrderMode == OrderModeMarket {
		req.Type = "market"
		req.PriceMinor = 0
		req.TimeInForce = ""
		req.MaxSlippageBps = int32(o.cfg.SlippageBps)
	}
	order, err := o.cfg.Trading.PlaceOrder(ctx, sw.Account, req, "swap-"+sw.ID)
	if err != nil {
		if permanent(err) {
			return o.fail(sw, "order refused: "+err.Error())
		}
		return err
	}
	filled, err := clobber.ParseMinor(order.FilledQty, m.QtyScale())
	if err != nil {
		return fmt.Errorf("swap: filled_qty %q: %w", order.FilledQty, err)
	}
	fee := int64(0)
	if order.FeesPaid != "" {
		if fee, err = clobber.ParseMinor(order.FeesPaid, m.PriceScale()); err != nil {
			return fmt.Errorf("swap: fees_paid %q: %w", order.FeesPaid, err)
		}
	}
	sw.OrderID = order.ID
	sw.OrderStatus = order.Status
	sw.FilledQtyMinor = filled
	sw.Rate = order.AvgFillPrice
	sw.FeeMinor = fee
	// The ack's seq is the fill's journal seq, the anchor the v2 escrow
	// attestation settles against. It is read here whatever the payout mode, so a
	// swap that switches to escrow already carries it.
	sw.SettleSeq = order.Seq
	if filled <= 0 {
		sw.State = StateFailed
		sw.FailReason = "the order found no liquidity it could take, the balance stays credited"
		return o.put(sw)
	}
	sw.State = StateFilled
	return o.put(sw)
}

// startPayout reads what the fill produced and journals the payout, withdrawal
// id included, before a single minor unit moves.
func (o *Orchestrator) startPayout(ctx context.Context, sw Swap) error {
	scale := o.scaleOf(sw.PayoutCurrency)
	available, err := o.cfg.Admin.AvailableMinor(ctx, sw.Account, sw.PayoutCurrency, scale)
	if err != nil {
		return err
	}
	if available <= 0 {
		return o.fail(sw, "the fill left nothing to pay out")
	}
	set := o.cfg.Chains[sw.PayoutChain]
	chainAmount, err := ToChainMinor(available, scale, set.Scale)
	if err != nil {
		return o.fail(sw, "payout amount does not convert: "+err.Error())
	}
	if chainAmount <= 0 {
		return o.fail(sw, "the payout is smaller than one minor unit on "+string(sw.PayoutChain))
	}
	sw.PayoutMinor = available
	sw.PayoutChainMinor = chainAmount
	sw.WithdrawalID = "wd-" + sw.ID
	sw.PayoutState = solada.PayoutUnknown
	sw.State = StatePaying
	if err := o.put(sw); err != nil {
		return err
	}
	return o.finishPayout(ctx, sw)
}

// finishPayout debits the ledger and then pays the chain, in that order. The
// order is the conservative one: a crash between them leaves a balance already
// debited and a payout the executor will still make when it is asked again,
// while paying first would leave the ledger claiming value that had left.
func (o *Orchestrator) finishPayout(ctx context.Context, sw Swap) error {
	set := o.cfg.Chains[sw.PayoutChain]
	if !sw.Debited {
		scale := o.scaleOf(sw.PayoutCurrency)
		_, err := o.cfg.Admin.Credit(ctx, sw.Account, sw.PayoutCurrency, -sw.PayoutMinor, scale,
			"solada payout "+sw.WithdrawalID, sw.WithdrawalID)
		if err != nil {
			if permanent(err) {
				return o.fail(sw, "debit refused: "+err.Error())
			}
			return err
		}
		sw.Debited = true
		if err := o.put(sw); err != nil {
			return err
		}
	}

	// The debit is done and identical in both modes; only how the value leaves
	// the chain differs. Multisig is refused at New, so only these two reach here.
	switch o.payoutModes[sw.PayoutChain] {
	case PayoutModeEscrow:
		return o.finishPayoutEscrow(ctx, sw, set)
	default:
		return o.finishPayoutCustodial(ctx, sw, set)
	}
}

// finishPayoutCustodial is the v0 payout: the executor signs and sends a raw
// transfer from the vault, and Status recovers where it stands after a crash.
// It is the default and unchanged from before v2. finishPayout has already taken
// the debit; this is the send-and-confirm half, under the global payout
// semaphore for the send itself.
func (o *Orchestrator) finishPayoutCustodial(ctx context.Context, sw Swap, set ChainSet) error {
	status, err := set.Executor.Status(ctx, sw.WithdrawalID)
	if err != nil {
		return err
	}
	if status.State == solada.PayoutUnknown {
		// An earlier attempt may still be in a mempool the chain index cannot
		// see, so a send that did not resolve is given room before another one
		// goes out. Status keeps being asked in the meantime.
		if !sw.PayoutSentAt.IsZero() && o.cfg.Now().Sub(sw.PayoutSentAt) < o.cfg.PayoutRetryGrace {
			return nil
		}
		// Journal the attempt before making it: a crash in the middle must
		// come back knowing a transaction may exist.
		sw.PayoutSentAt = o.cfg.Now()
		sw.PayoutAttempts++
		if err := o.put(sw); err != nil {
			return err
		}
		txid, sendErr := o.send(ctx, set.Executor, solada.Payout{
			Chain:        sw.PayoutChain,
			WithdrawalID: sw.WithdrawalID,
			ToAddress:    sw.ToAddress,
			AmountMinor:  sw.PayoutChainMinor,
		})
		if sendErr != nil {
			// Ask the chain what happened rather than assume: an executor that
			// errored may still have landed the transaction.
			status, err = set.Executor.Status(ctx, sw.WithdrawalID)
			if err != nil || status.State == solada.PayoutUnknown {
				if unresolved(sendErr) {
					// Not a failure, an unfinished question. The swap stays in
					// paying and the next pass asks again.
					o.cfg.Log.Info("payout unresolved, waiting it out",
						"swap", sw.ID, "withdrawal", sw.WithdrawalID, "err", sendErr)
					return nil
				}
				return sendErr
			}
		} else {
			sw.PayoutTxID = txid
			sw.PayoutState = solada.PayoutPending
			if err := o.put(sw); err != nil {
				return err
			}
			if status, err = set.Executor.Status(ctx, sw.WithdrawalID); err != nil {
				return err
			}
		}
	}

	if status.TxID != "" {
		sw.PayoutTxID = status.TxID
	}
	sw.PayoutState = status.State
	switch status.State {
	case solada.PayoutFinal:
		sw.State = StateDone
		return o.put(sw)
	case solada.PayoutFailed:
		// The plan's failed state says the balance stays credited and visible.
		// It was debited a moment ago, so put it back before saying so.
		if sw.Debited {
			scale := o.scaleOf(sw.PayoutCurrency)
			if _, err := o.cfg.Admin.Credit(ctx, sw.Account, sw.PayoutCurrency, sw.PayoutMinor, scale,
				"solada payout reversal "+sw.WithdrawalID, sw.WithdrawalID+"-reversal"); err != nil {
				return err
			}
			sw.Debited = false
		}
		sw.State = StateFailed
		sw.FailReason = "the payout failed on chain, the balance stays credited"
		return o.put(sw)
	default:
		return o.put(sw)
	}
}

// send is the only place an executor is asked to pay, and it holds the
// daemon-wide payout semaphore while it does: one payout in flight at a time,
// across both chains, whatever the withdrawal ids are.
func (o *Orchestrator) send(ctx context.Context, ex solada.Executor, p solada.Payout) (string, error) {
	select {
	case o.payoutSem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-o.payoutSem }()
	start := o.cfg.Now()
	txID, err := ex.Send(ctx, p)
	o.logChainSend("payout", p.Chain, strings.TrimPrefix(p.WithdrawalID, "wd-"), p.WithdrawalID,
		p.ToAddress, p.AmountMinor, txID, o.cfg.Now().Sub(start), err)
	if err == nil && o.cfg.Events != nil {
		o.cfg.Events.PayoutSent(p.Chain)
	}
	return txID, err
}

// unresolved reports whether an executor is saying it does not know yet, rather
// than that the payout failed. An executor declares it either with a method or
// with the word itself; both are honoured because the executors live in their
// own packages and this one refuses to import them.
func unresolved(err error) bool {
	if err == nil {
		return false
	}
	var u interface{ Unresolved() bool }
	if errors.As(err, &u) {
		return u.Unresolved()
	}
	return strings.Contains(strings.ToLower(err.Error()), "unresolved")
}

// fail parks a swap with a reason. It is used for the refusals that will not
// get better by being retried; everything else stays in its state and is tried
// again next pass.
func (o *Orchestrator) fail(sw Swap, reason string) error {
	sw.State = StateFailed
	sw.FailReason = reason
	// No line here: put writes the swap's own event at error level, with the reason and every
	// other fact about the swap on it, which is strictly more than this line used to say.
	return o.put(sw)
}

// permanent reports whether a Clobber error will still be an error next time.
// Client errors are the daemon's fault or the tenant's configuration; rate
// limits and server errors are weather.
func permanent(err error) bool {
	var e *clobber.Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests
}

// ExplorerURL renders a chain's explorer link for a transaction, empty when the
// chain has no template or there is no transaction yet.
func (o *Orchestrator) ExplorerURL(chain solada.Chain, txid string) string {
	set, ok := o.cfg.Chains[chain]
	if !ok || txid == "" || set.ExplorerTx == "" {
		return ""
	}
	if !strings.Contains(set.ExplorerTx, "%s") {
		return set.ExplorerTx + txid
	}
	return fmt.Sprintf(set.ExplorerTx, txid)
}

// minorString renders a minor unit amount the way the plan's API asks for it:
// an integer, as a string.
func minorString(v int64) string { return strconv.FormatInt(v, 10) }
