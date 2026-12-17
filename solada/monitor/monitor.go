// Package monitor is soladad's liquidity monitor: the numbers that say whether
// the corridor is solvent, and the two ways they leave the process.
//
// The number this exists for is the reconciliation inequality from
// docs/solada-demo-plan.md: what the vaults (plus, in escrow payout mode,
// each chain's escrow contract) hold on chain must together be at least what
// the Clobber ledger owes. solada.por_margin is that subtraction, per
// currency, and its sign is the whole point. Positive is a demo that can pay
// everyone; negative is one that cannot, and the corridor has to stop.
//
// Nothing here sits on the request path. A collection reads two chains and a
// handful of Clobber balances, which is slow and rate limited on free tiers, so
// it happens at most once every CollectEvery (60s) and only when someone asks:
// the Datadog pusher on its 15s cadence, or a GET /metrics scrape. With no
// Datadog key there is no goroutine and no request until a scrape arrives,
// which is the free path an operator gets without paying Datadog anything.
//
// The wire format mirrors the cell's own exporter (gateway/metricspush.go) exactly,
// because an operator who knows one should not have to learn another: gauges go
// out as solada.<name>, counters as per-interval deltas under
// solada.<name>.count (so as_rate() is honest), every series tagged. The same
// readings render as Prometheus text on /metrics, where counters keep the
// _total suffix and their lifetime value.
//
// Floats appear here and nowhere else in the corridor. A gauge is a picture,
// not a ledger entry: every amount is collected as an int64 in minor units and
// divided by the currency's scale exactly once, on the way out.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/clobber"
	"github.com/clobberhq/clobber/solada/swap"
)

// DefaultCollectEvery is how often the chains and the ledger are actually read.
// Blockfrost's free tier and the public devnet RPC are shared budgets and this
// is a demo with a handful of swaps an hour: a minute is plenty, and a push
// between collections repeats the last reading rather than paying for a new one.
const DefaultCollectEvery = 60 * time.Second

// DefaultCollectTimeout bounds one collection. It is generous because a
// collection is two chain reads plus one Clobber call per account, and mean
// because a collection that hangs must not hold the next one behind it.
const DefaultCollectTimeout = 20 * time.Second

// The metric names, in one place, because the dashboard's queries are checked
// against exactly this list (see dashboard_test.go). Prefix and suffix are
// added at render time: solada.<name> on the wire, solada_<name> on /metrics.
const (
	// Gauges.
	MetricVaultOnchain  = "vault_onchain"
	MetricEscrowOnchain = "escrow_onchain"
	MetricLedgerTotal   = "ledger_total"
	MetricPorMargin     = "por_margin"
	MetricMMInventory   = "mm_inventory"
	MetricSwaps         = "swaps"
	MetricWatcherAge    = "watcher_last_success_age_seconds"
	MetricQuoteMid      = "quote_mid"
	MetricQuoteSpread   = "quote_spread_bps"

	// Counters.
	MetricSwapsCreated       = "swaps_created"
	MetricSwapsDone          = "swaps_done"
	MetricSwapsFailed        = "swaps_failed"
	MetricSwapsExpired       = "swaps_expired"
	MetricPayouts            = "payouts"
	MetricThrottleRejections = "throttle_rejections"
)

// help is the one line each metric carries into both formats. A name missing
// from here still ships; it just goes out undocumented, which is a bug worth
// noticing in a review rather than a panic at runtime.
var help = map[string]string{
	MetricVaultOnchain:  "What the corridor's vault holds on chain, in whole units of the currency.",
	MetricEscrowOnchain: "What the chain's escrow contract holds for this currency, in whole units. Ships only in escrow payout mode.",
	MetricLedgerTotal:   "What the Clobber ledger owes across every account soladad knows: the market maker's plus every swap's.",
	MetricPorMargin:     "vault_onchain plus escrow_onchain (when present) minus ledger_total. Negative means the corridor owes more than it holds.",
	MetricMMInventory:   "What the market maker accounts hold, the part of ledger_total that is inventory rather than a visitor's money.",
	MetricSwaps:         "Swaps in the state file, by state.",
	MetricWatcherAge:    "Seconds since this chain's watcher last completed a poll.",
	MetricQuoteMid:      "Mid of the corridor's book, in settlement currency per unit of base.",
	MetricQuoteSpread:   "Spread of the corridor's book, in basis points of the mid.",

	MetricSwapsCreated:       "Swaps created.",
	MetricSwapsDone:          "Swaps that reached done: paid out on chain.",
	MetricSwapsFailed:        "Swaps that reached failed. The balance stays credited and visible.",
	MetricSwapsExpired:       "Swaps that expired without a deposit, the demo reset included.",
	MetricPayouts:            "Payouts an executor accepted, by chain.",
	MetricThrottleRejections: "Creations refused by the daemon's own limits, which is what stands between a public endpoint and a stranger's loop.",
}

// SwapSource is the state file, as the monitor reads it. Terminal swaps count
// too: a remainder left in a terminal swap's account is still a balance the
// ledger owes, and it lives there until the daily reset.
type SwapSource interface {
	List() []swap.Swap
}

// LedgerAPI is the admin-key half of Clobber the monitor needs: resolve the
// market maker references once, then read balances. *clobber.Client satisfies
// it, and the monitor only ever reads.
type LedgerAPI interface {
	AccountByReference(ctx context.Context, reference string) (clobber.Account, bool, error)
	Balances(ctx context.Context, accountID string) ([]clobber.Balance, error)
}

// VaultFunc reads one vault's on chain balance, in the Clobber currency's minor
// units, so it can be subtracted from a ledger total without a second
// conversion. Nil means no vault address was configured for that chain, and
// then neither vault_onchain nor por_margin ships for it.
type VaultFunc func(ctx context.Context) (int64, error)

// Currency is one leg of the corridor as the monitor sees it.
type Currency struct {
	// Code is the Clobber currency code, SOL or ADA.
	Code string
	// Chain is the chain that currency lives on, for the vault's tag.
	Chain solada.Chain
	// Scale is the Clobber currency's scale: what the ledger's minor units are
	// in, what the vault reader must answer in, and what the gauges divide by.
	Scale uint8
	// Vault reads the on chain balance. Nil when no address is configured.
	Vault VaultFunc
	// Escrow reads the chain's escrow contract balance for this currency, in
	// the Clobber currency's minor units, same convention as Vault. Nil
	// outside escrow payout mode: the custodial default has no separate
	// escrow pool to add.
	Escrow VaultFunc
}

// Config wires a monitor. Every field is optional except Corridor: a monitor
// missing a source reports the metrics it can and stays quiet about the rest,
// because half a picture beats a daemon that will not start.
type Config struct {
	// Corridor is the market symbol, and the corridor:<market> tag every series
	// carries.
	Corridor string
	// Currencies is one entry per configured chain.
	Currencies []Currency
	// MMRefs are the market maker account references, resolved to account ids
	// once and then cached: a reference is stable for the life of a tenant.
	MMRefs []string
	// Swaps is the state file.
	Swaps SwapSource
	// Ledger is the Clobber admin client.
	Ledger LedgerAPI
	// Quote is the orchestrator's own cached quote, the same read GET /quote
	// serves, so the monitor never adds a book read of its own.
	Quote func(ctx context.Context) (swap.Quote, int64, error)
	// LastPolls is when each chain's watcher last completed a poll.
	LastPolls func() map[solada.Chain]time.Time
	// PriceScale is the settlement currency's scale, for parsing the quote.
	PriceScale uint8

	// CollectEvery is the freshness cap on a collection. Zero means
	// DefaultCollectEvery.
	CollectEvery time.Duration
	// CollectTimeout bounds one collection. Zero means DefaultCollectTimeout.
	CollectTimeout time.Duration

	Now func() time.Time
	Log *slog.Logger
}

// Liquidity is one currency's picture, in minor units at the currency's scale.
type Liquidity struct {
	Currency string
	Chain    solada.Chain
	Scale    uint8
	// VaultMinor is what the chain says the vault holds; VaultOK is false when
	// there is no vault reader or the read failed, and then the gauge and the
	// margin both stay off the wire rather than shipping a zero that would read
	// as an empty vault.
	VaultMinor int64
	VaultOK    bool
	// EscrowMinor is what the chain's escrow contract holds for this
	// currency; EscrowOK false means no escrow reader (custodial mode) or a
	// failed read, and then it is excluded from por_margin rather than
	// counted as zero reserves. Excluding it on failure understates the
	// margin, never overstates it, matching the rule below.
	EscrowMinor int64
	EscrowOK    bool
	// LedgerMinor is the sum of every known account's total balance in this
	// currency, held funds included: held money is still owed.
	LedgerMinor int64
	// MMMinor is the market maker accounts' share of that sum.
	MMMinor int64
}

// Snapshot is one collection.
type Snapshot struct {
	At         time.Time
	Currencies []Liquidity
	States     map[swap.State]int
	Ages       map[solada.Chain]float64
	Mid        float64
	SpreadBps  float64
	QuoteOK    bool
	// LedgerOK is false when any balance read failed. A partial sum understates
	// what the corridor owes, which would overstate por_margin, which is the one
	// error this monitor must never make: so a partial ledger ships nothing.
	LedgerOK bool
}

// counterKey identifies one counter series: its name and its tags, joined, so
// payouts by chain are two series and not one.
type counterKey struct {
	name string
	tags string
}

// Monitor collects the corridor's liquidity picture and renders it. Build one
// with New, hand it to the orchestrator as its Events sink, serve Handler on
// /metrics, and optionally give it to NewNewRelic.
type Monitor struct {
	cfg Config

	mu     sync.Mutex
	snap   Snapshot
	snapAt time.Time
	mmIDs  map[string]string // reference -> account id, resolved once

	countMu sync.Mutex
	counts  map[counterKey]uint64

	// push is the exporter, when one was built on this monitor. It exists here
	// only so /metrics can report whether the export is shipping or failing,
	// exactly as the cell's own does.
	push *MetricsPush
}

// New validates a config and returns a monitor that has not read anything yet
// and has started nothing. The first collection happens on the first Snapshot,
// which is the first push or the first scrape.
func New(cfg Config) (*Monitor, error) {
	if cfg.Corridor == "" {
		return nil, errors.New("monitor: the corridor (the market symbol) is required: it is the tag every series carries")
	}
	if cfg.CollectEvery <= 0 {
		cfg.CollectEvery = DefaultCollectEvery
	}
	if cfg.CollectTimeout <= 0 {
		cfg.CollectTimeout = DefaultCollectTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	for _, c := range cfg.Currencies {
		if c.Code == "" {
			return nil, errors.New("monitor: every currency needs its Clobber code")
		}
	}
	m := &Monitor{
		cfg:    cfg,
		mmIDs:  map[string]string{},
		counts: map[counterKey]uint64{},
	}
	// Register every counter at zero, so a series exists from the first push
	// rather than from the first event: a graph that starts when something
	// finally happened cannot show that nothing was happening.
	for _, name := range []string{MetricSwapsCreated, MetricSwapsDone, MetricSwapsFailed, MetricSwapsExpired, MetricThrottleRejections} {
		m.count(name, 0)
	}
	for _, c := range cfg.Currencies {
		if c.Chain != "" {
			m.count(MetricPayouts, 0, "chain:"+string(c.Chain))
		}
	}
	return m, nil
}

// The Events side: the orchestrator calls these as the moments happen. They
// take a lock and a map write, nothing else, because they are called from the
// swap machine and must never be the reason a swap is slow.

// SwapCreated counts one swap coming into existence.
func (m *Monitor) SwapCreated() { m.count(MetricSwapsCreated, 1) }

// SwapEntered counts the three ends a swap can reach. The states in between
// are already visible as the solada.swaps gauge; counting them too would only
// invite someone to add them up twice.
func (m *Monitor) SwapEntered(state swap.State) {
	switch state {
	case swap.StateDone:
		m.count(MetricSwapsDone, 1)
	case swap.StateFailed:
		m.count(MetricSwapsFailed, 1)
	case swap.StateExpired:
		m.count(MetricSwapsExpired, 1)
	}
}

// PayoutSent counts one payout an executor accepted.
func (m *Monitor) PayoutSent(chain solada.Chain) {
	m.count(MetricPayouts, 1, "chain:"+string(chain))
}

// ThrottleRejected counts one creation the daemon's own limits refused.
func (m *Monitor) ThrottleRejected() { m.count(MetricThrottleRejections, 1) }

// count adds to a counter series, creating it at zero the first time.
func (m *Monitor) count(name string, delta uint64, tags ...string) {
	key := counterKey{name: name, tags: strings.Join(m.tagsWith(tags...), ",")}
	m.countMu.Lock()
	m.counts[key] += delta
	m.countMu.Unlock()
}

// tagsWith merges the corridor tag into a series' own tags, sorted, so a series
// key is stable whatever order the caller passed them in.
func (m *Monitor) tagsWith(tags ...string) []string {
	out := make([]string, 0, len(tags)+1)
	out = append(out, "corridor:"+m.cfg.Corridor)
	out = append(out, tags...)
	sort.Strings(out)
	return out
}

// Snapshot returns the current reading, collecting a fresh one when the last is
// older than CollectEvery. Callers share one collection: the pusher's 15s
// cadence and a scrape both land here, and only one in four pushes pays for the
// chain reads.
func (m *Monitor) Snapshot(ctx context.Context) Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.cfg.Now()
	if !m.snapAt.IsZero() && now.Sub(m.snapAt) < m.cfg.CollectEvery {
		return m.snap
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.CollectTimeout)
	defer cancel()
	m.snap = m.collect(cctx, now)
	m.snapAt = now
	return m.snap
}

// collect reads everything once. It never returns an error: a source that
// failed is a source that ships no series this cycle, a hole in a graph rather
// than a number nobody can trust.
func (m *Monitor) collect(ctx context.Context, now time.Time) Snapshot {
	s := Snapshot{
		At:     now,
		States: map[swap.State]int{},
		Ages:   map[solada.Chain]float64{},
	}

	// The state file first: it is local, it cannot fail, and it names the
	// accounts the ledger sum has to cover.
	var accounts []string
	seen := map[string]bool{}
	if m.cfg.Swaps != nil {
		for _, sw := range m.cfg.Swaps.List() {
			s.States[sw.State]++
			if sw.Account != "" && !seen[sw.Account] {
				seen[sw.Account] = true
				accounts = append(accounts, sw.Account)
			}
		}
	}

	scaleOf := make(map[string]uint8, len(m.cfg.Currencies))
	for _, c := range m.cfg.Currencies {
		scaleOf[c.Code] = c.Scale
	}

	total := map[string]int64{}
	mm := map[string]int64{}
	ledgerOK := m.cfg.Ledger != nil
	if m.cfg.Ledger != nil {
		mmIDs := m.resolveMM(ctx, &ledgerOK)
		for _, id := range mmIDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			m.sumAccount(ctx, id, scaleOf, total, mm, &ledgerOK)
		}
		for _, id := range accounts {
			m.sumAccount(ctx, id, scaleOf, total, nil, &ledgerOK)
		}
	}
	s.LedgerOK = ledgerOK

	for _, c := range m.cfg.Currencies {
		row := Liquidity{
			Currency:    c.Code,
			Chain:       c.Chain,
			Scale:       c.Scale,
			LedgerMinor: total[c.Code],
			MMMinor:     mm[c.Code],
		}
		if c.Vault != nil {
			v, err := c.Vault(ctx)
			if err != nil {
				m.cfg.Log.Warn("reading the vault balance", "chain", c.Chain, "currency", c.Code, "err", err)
			} else {
				row.VaultMinor, row.VaultOK = v, true
			}
		}
		if c.Escrow != nil {
			e, err := c.Escrow(ctx)
			if err != nil {
				m.cfg.Log.Warn("reading the escrow balance", "chain", c.Chain, "currency", c.Code, "err", err)
			} else {
				row.EscrowMinor, row.EscrowOK = e, true
			}
		}
		s.Currencies = append(s.Currencies, row)
	}

	if m.cfg.LastPolls != nil {
		for chain, at := range m.cfg.LastPolls() {
			if at.IsZero() {
				continue
			}
			s.Ages[chain] = now.Sub(at).Seconds()
		}
	}

	if m.cfg.Quote != nil {
		q, spread, err := m.cfg.Quote(ctx)
		switch {
		case err != nil:
			m.cfg.Log.Warn("reading the corridor quote", "err", err)
		case q.Bid == "" || q.Ask == "":
			// One side of the book is empty: there is no mid to report and a
			// spread against a missing side would be a made up number.
		default:
			bid, berr := clobber.ParseMinor(q.Bid, m.cfg.PriceScale)
			ask, aerr := clobber.ParseMinor(q.Ask, m.cfg.PriceScale)
			if berr != nil || aerr != nil {
				m.cfg.Log.Warn("parsing the corridor quote", "bid", q.Bid, "ask", q.Ask)
				break
			}
			s.Mid = whole(bid+ask, m.cfg.PriceScale) / 2
			s.SpreadBps = float64(spread)
			s.QuoteOK = true
		}
	}
	return s
}

// resolveMM turns the market maker references into account ids, remembering
// what it learns: a reference is stable for the life of a tenant, so this is
// one call per reference per process, not one per collection.
func (m *Monitor) resolveMM(ctx context.Context, ok *bool) []string {
	var out []string
	for _, ref := range m.cfg.MMRefs {
		if id := m.mmIDs[ref]; id != "" {
			out = append(out, id)
			continue
		}
		acct, found, err := m.cfg.Ledger.AccountByReference(ctx, ref)
		switch {
		case err != nil:
			m.cfg.Log.Warn("resolving a market maker account", "reference", ref, "err", err)
			*ok = false
		case !found:
			// Before the daily bootstrap has run there is no such account yet,
			// and an empty inventory is the truth rather than a failure.
			m.cfg.Log.Debug("no market maker account yet", "reference", ref)
		default:
			m.mmIDs[ref] = acct.ID
			out = append(out, acct.ID)
		}
	}
	return out
}

// sumAccount adds one account's balances into the running totals. Total, not
// available: held money is money the ledger still owes, and proof of reserves
// has to cover it.
func (m *Monitor) sumAccount(ctx context.Context, id string, scaleOf map[string]uint8, total, mm map[string]int64, ok *bool) {
	rows, err := m.cfg.Ledger.Balances(ctx, id)
	if err != nil {
		m.cfg.Log.Warn("reading account balances", "account", id, "err", err)
		*ok = false
		return
	}
	for _, b := range rows {
		scale, known := scaleOf[b.Currency]
		if !known {
			continue // a currency this corridor does not carry
		}
		v, perr := clobber.ParseMinor(b.Total, scale)
		if perr != nil {
			m.cfg.Log.Warn("parsing an account balance", "account", id, "currency", b.Currency, "total", b.Total)
			*ok = false
			continue
		}
		total[b.Currency] += v
		if mm != nil {
			mm[b.Currency] += v
		}
	}
}

// seriesKind separates the two wire treatments: a gauge ships as it stands, a
// counter ships as the delta since the last push and keeps Prometheus's _total
// suffix and lifetime value on /metrics.
type seriesKind int

const (
	kindGauge seriesKind = iota
	kindCounter
)

// series is one reading on its way out, in whichever format asks for it.
type series struct {
	name  string // the bare name, no prefix and no suffix
	kind  seriesKind
	tags  []string // "k:v", sorted, corridor included
	value float64
}

// readings renders a snapshot plus the counters as the flat series list both
// formats are built from. It is the single place a metric name and its tags are
// decided, which is what keeps /metrics and Datadog from drifting apart.
func (m *Monitor) readings(ctx context.Context) []series {
	s := m.Snapshot(ctx)
	var out []series

	for _, c := range s.Currencies {
		byCurrency := []string{"currency:" + c.Currency}
		if c.VaultOK {
			out = append(out, series{
				name:  MetricVaultOnchain,
				tags:  m.tagsWith("chain:"+string(c.Chain), "currency:"+c.Currency),
				value: whole(c.VaultMinor, c.Scale),
			})
		}
		if c.EscrowOK {
			out = append(out, series{
				name:  MetricEscrowOnchain,
				tags:  m.tagsWith("chain:"+string(c.Chain), "currency:"+c.Currency),
				value: whole(c.EscrowMinor, c.Scale),
			})
		}
		if !s.LedgerOK {
			continue
		}
		out = append(out, series{
			name: MetricLedgerTotal, tags: m.tagsWith(byCurrency...), value: whole(c.LedgerMinor, c.Scale),
		})
		out = append(out, series{
			name: MetricMMInventory, tags: m.tagsWith(byCurrency...), value: whole(c.MMMinor, c.Scale),
		})
		if c.VaultOK {
			// The subtraction happens in minor units, where it is exact, and
			// only the answer becomes a float. Escrow adds in only when this
			// cycle's read succeeded; a failed or absent escrow reader
			// understates the margin rather than overstating it.
			reserves := c.VaultMinor
			if c.EscrowOK {
				reserves += c.EscrowMinor
			}
			out = append(out, series{
				name: MetricPorMargin, tags: m.tagsWith(byCurrency...), value: whole(reserves-c.LedgerMinor, c.Scale),
			})
		}
	}

	// Every state, always, zero included: a stacked graph needs the series to
	// exist before the first swap reaches that state.
	for _, st := range allStates {
		out = append(out, series{
			name: MetricSwaps, tags: m.tagsWith("state:" + string(st)), value: float64(s.States[st]),
		})
	}

	chains := make([]solada.Chain, 0, len(s.Ages))
	for chain := range s.Ages {
		chains = append(chains, chain)
	}
	sort.Slice(chains, func(i, j int) bool { return chains[i] < chains[j] })
	for _, chain := range chains {
		out = append(out, series{
			name: MetricWatcherAge, tags: m.tagsWith("chain:" + string(chain)), value: s.Ages[chain],
		})
	}

	if s.QuoteOK {
		out = append(out, series{name: MetricQuoteMid, tags: m.tagsWith(), value: s.Mid})
		out = append(out, series{name: MetricQuoteSpread, tags: m.tagsWith(), value: s.SpreadBps})
	}

	m.countMu.Lock()
	for key, v := range m.counts {
		out = append(out, series{
			name: key.name, kind: kindCounter, tags: strings.Split(key.tags, ","), value: float64(v),
		})
	}
	m.countMu.Unlock()

	// Sorted by name then tags: the text format groups its HELP lines by name,
	// and a stable order makes a payload diffable.
	sort.Slice(out, func(i, j int) bool {
		if out[i].name != out[j].name {
			return out[i].name < out[j].name
		}
		return strings.Join(out[i].tags, ",") < strings.Join(out[j].tags, ",")
	})
	return out
}

// allStates is the swap machine's full alphabet, in the plan's order.
var allStates = []swap.State{
	swap.StateQuoted, swap.StateAwaitingDeposit, swap.StateConfirming, swap.StateCredited,
	swap.StateFilling, swap.StateFilled, swap.StatePaying, swap.StateDone,
	swap.StateExpired, swap.StateFailed,
}

// whole converts minor units to whole units. This is the only float conversion
// in the corridor and it happens once, on the way out of the process.
func whole(minor int64, scale uint8) float64 {
	return float64(minor) / math.Pow10(int(scale))
}

// Handler serves the Prometheus text format. No auth: it listens on localhost
// behind the dashboard's proxy, exactly as the swap API does, and it carries no
// address, no key and no visitor's business.
func (m *Monitor) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		m.Render(r.Context(), w)
	})
}

// Render writes the exposition: the same series the Datadog push carries, plus
// the exporter's own status, which belongs on /metrics and nowhere else.
func (m *Monitor) Render(ctx context.Context, w io.Writer) {
	last := ""
	for _, s := range m.readings(ctx) {
		name := promName(s)
		if name != last {
			fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help[s.name], name, s.kind.promType())
			last = name
		}
		fmt.Fprintf(w, "%s%s %s\n", name, promLabels(s.tags), formatFloat(s.value))
	}
	if m.push == nil {
		return
	}
	lastPush, failures := m.push.status()
	fmt.Fprintf(w, "# HELP solada_newrelic_last_push_unix Unix time of the last push the intake accepted; 0 until the first one.\n")
	fmt.Fprintf(w, "# TYPE solada_newrelic_last_push_unix gauge\n")
	stamp := int64(0)
	if !lastPush.IsZero() {
		stamp = lastPush.Unix()
	}
	fmt.Fprintf(w, "solada_newrelic_last_push_unix %d\n", stamp)
	fmt.Fprintf(w, "# HELP solada_newrelic_push_failures Pushes the intake refused or that failed to reach it, lifetime.\n")
	fmt.Fprintf(w, "# TYPE solada_newrelic_push_failures gauge\n")
	fmt.Fprintf(w, "solada_newrelic_push_failures %d\n", failures)
}

func (k seriesKind) promType() string {
	if k == kindCounter {
		return "counter"
	}
	return "gauge"
}

// promName is the Prometheus name: solada_<name>, with the _total suffix the
// convention asks of a counter.
func promName(s series) string {
	if s.kind == kindCounter {
		return "solada_" + s.name + "_total"
	}
	return "solada_" + s.name
}

// ddName is the Datadog name: solada.<name>, with the .count suffix Datadog's
// count type asks of a counter, exactly as the cell's exporter does it.
func ddName(s series) string {
	if s.kind == kindCounter {
		return "solada." + s.name + ".count"
	}
	return "solada." + s.name
}

// promLabels turns the "k:v" tags into the exposition's label syntax.
func promLabels(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	written := 0
	for _, t := range tags {
		k, v, found := strings.Cut(t, ":")
		if !found {
			continue
		}
		if written > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%s=%q", k, v)
		written++
	}
	b.WriteByte('}')
	if written == 0 {
		return ""
	}
	return b.String()
}

// formatFloat renders a reading without an exponent where it can, because an
// operator reading /metrics by hand should see 10040 and not 1.004e+04.
func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// ddUnit infers the Datadog unit from the name's suffix, the same rule the
// cell's exporter uses, so a graph picks its axis format without a metadata
// call. Names that say nothing get nothing.
func ddUnit(name string) string {
	switch {
	case strings.HasSuffix(name, "_bytes"):
		return "byte"
	case strings.HasSuffix(name, "_seconds"):
		return "second"
	}
	return ""
}
