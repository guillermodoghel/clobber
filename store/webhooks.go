package store

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/internal/useragent"
)

// Webhooks, the delivery half. Registrations are engine state; what the query side owns is the
// durable at-least-once queue the contract promises ("retried with exponential backoff for 24
// hours"), which has to survive a cell restart and therefore lives in the projection database.
// The projector enqueues rows exactly once (the event id is the primary key and the insert is
// ON CONFLICT DO NOTHING, the same idempotency every projected table uses), inside the same
// transaction as the rows it projects; the dispatcher drains them over HTTP with the signature
// and the backoff. A cell without a projection cannot promise the retry window, so its webhook
// surface answers the documented 501.

// deliveryRow is one pending delivery, built by the projector at enqueue time: payload fully
// rendered (symbols, decimal strings), url snapshotted from the registration.
type deliveryRow struct {
	tenant    engine.TenantID
	webhook   engine.WebhookID
	eventID   string
	url       string
	eventType string
	payload   string
	at        int64
}

// collectWebhooks walks one command's events and enqueues a delivery per registered listener.
// The registrations come from the projector's own replayed state, so a create_webhook earlier
// in the log is visible to the very next event, and a delete stops matching immediately.
func (p *Projector) collectWebhooks(events []engine.Event) {
	if len(events) == 0 {
		return
	}
	hooks := p.st.Webhooks(events[0].Tenant)
	if len(hooks) == 0 {
		return
	}
	for i := range events {
		ev := &events[i]
		eventType, data := p.webhookBody(ev)
		if eventType == "" {
			continue
		}
		scope := "env"
		if ev.Market != "" {
			scope = string(ev.Market)
		}
		eventID := fmt.Sprintf("evt_%s_%d", scope, ev.Seq)
		payload, err := json.Marshal(map[string]any{
			"id":         eventID,
			"type":       eventType,
			"created_at": time.Unix(0, ev.At).UTC().Format(time.RFC3339Nano),
			"data":       data,
		})
		if err != nil {
			continue // nothing in a payload can fail to marshal; defensive only
		}
		for _, h := range hooks {
			if !h.Wants(eventType) {
				continue
			}
			// The breaker's one question, asked here rather than at delivery time: an endpoint
			// that has not answered for a quarter of an hour is not queued for at all, except
			// for the hourly probe, because the row nobody will ever accept is the whole cost
			// (store/webhook_endpoints.go).
			if !p.store.Breaker().MayQueue(ev.Tenant, h.ID, ev.At) {
				if p.pend.dropped == nil {
					p.pend.dropped = map[endpointKey]int64{}
				}
				p.pend.dropped[endpointKey{ev.Tenant, h.ID}]++
				continue
			}
			p.pend.deliveries = append(p.pend.deliveries, deliveryRow{
				tenant: ev.Tenant, webhook: h.ID, eventID: eventID,
				url: h.URL, eventType: eventType, payload: string(payload), at: ev.At,
			})
		}
	}
}

// webhookBody maps one engine event to its published webhook type and payload, or "" for
// events outside the vocabulary. Rendering happens here, at enqueue time, from the projector's
// own state: symbols and scales are immutable market configuration.
func (p *Projector) webhookBody(ev *engine.Event) (string, map[string]any) {
	tenant := ev.Tenant
	symbolScales := func(id engine.MarketID) (string, uint8, uint8, bool) {
		m, ok := p.st.Market(tenant, id)
		if !ok {
			return "", 0, 0, false
		}
		scale := uint8(2)
		if sc, ok := p.st.CurrencyScale(tenant, m.SettlementCurrency); ok {
			scale = sc
		}
		return m.Symbol, scale, m.QtyScale, true
	}

	switch b := ev.Body.(type) {
	case engine.MarketCreated:
		if b.Status != engine.MarketStatusOpen {
			return "", nil
		}
		return "market.opened", map[string]any{"market": b.Symbol, "status": "open"}
	case engine.MarketUpdated:
		symbol, _, _, ok := symbolScales(b.Market)
		if !ok {
			return "", nil
		}
		switch b.Status {
		case engine.MarketStatusOpen:
			return "market.opened", map[string]any{"market": symbol, "status": "open"}
		case engine.MarketStatusHalted:
			data := map[string]any{"market": symbol, "status": "halted"}
			if b.HaltReason != "" {
				data["halt_reason"] = b.HaltReason
			}
			return "market.halted", data
		}
		return "", nil
	case engine.MarketResolved:
		symbol, scale, _, ok := symbolScales(b.Market)
		if !ok {
			return "", nil
		}
		outcome := b.Outcome.Kind.String()
		if b.Outcome.Kind == engine.OutcomeScalar {
			outcome = gateway.FormatPrice(b.Outcome.Value, scale)
		}
		return "market.resolved", map[string]any{
			"market": symbol, "status": "resolved", "outcome": outcome,
		}
	case engine.MarketSettled:
		symbol, scale, _, ok := symbolScales(b.Market)
		if !ok {
			return "", nil
		}
		return "market.settled", map[string]any{
			"market": symbol, "status": "settled",
			"paid_out": gateway.FormatAmount(b.PaidOut, scale), "positions": b.Positions,
		}
	case engine.Fill:
		symbol, scale, qtyScale, ok := symbolScales(ev.Market)
		if !ok {
			return "", nil
		}
		data := map[string]any{
			"market": symbol, "order": string(b.Order), "account": string(b.Account),
			"side": b.Side.String(), "price": gateway.FormatPrice(b.Price, scale),
			"qty":           gateway.FormatQty(b.Qty, qtyScale),
			"remaining_qty": gateway.FormatQty(b.RemainingQty, qtyScale),
			"liquidity":     b.Liquidity.String(),
			"fee":           gateway.FormatAmount(b.Fee, scale),
			"seq":           ev.Seq,
		}
		return "order.filled", data
	case engine.BalanceChanged:
		if !b.Asset.IsCurrency() {
			return "", nil
		}
		scale := uint8(2)
		if sc, ok := p.st.CurrencyScale(tenant, b.Asset.Currency); ok {
			scale = sc
		}
		data := map[string]any{
			"account": string(b.Account), "event": b.Reason.Wire(),
			"currency":  string(b.Asset.Currency),
			"total":     gateway.FormatAmount(b.Total, scale),
			"held":      gateway.FormatAmount(b.Held, scale),
			"available": gateway.FormatAmount(b.Total-b.Held, scale),
			"seq":       ev.Seq,
		}
		if ev.Market != "" {
			if symbol, _, _, ok := symbolScales(ev.Market); ok {
				data["market"] = symbol
			}
		}
		return "account.balance_changed", data
	}
	return "", nil
}

// HandOverDeliveries moves one tenant's pending deliveries from one cell to another, which is
// what a migration owes them. A queue row carries the cell that owns it (Dispatcher.tick selects
// WHERE cell = $1) and the owning dispatcher rechecks the registration against its own engine
// state before every send, so the moment a migration's evict step drops the tenant, the source
// cancels every row still in backoff and the contract's "retried for 24 hours" quietly stops
// being true. The target can honour them instead: the merge carries the registrations, and the
// url and the payload were rendered at enqueue time, so a row is complete on its own and needs
// nothing from the log it came out of.
//
// Only pending rows move. Delivered, cancelled and failed ones are history and stay where they
// happened. The backoff schedule rides along untouched: next_at and attempts are the row's, not
// the cell's.
//
// The alternative, blocking the evict until the queue drains, would make a halt window depend on
// a customer endpoint's health, which is the wrong thing to couple.
func (s *Store) HandOverDeliveries(ctx context.Context, tenant engine.TenantID, from, to string) (int64, error) {
	if from == to {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE webhook_deliveries SET cell = $3
		WHERE tenant_id = $1 AND cell = $2 AND status = 'pending'`, tenant, from, to)
	if err != nil {
		return 0, fmt.Errorf("store: handing over %s's deliveries from %s to %s: %w", tenant, from, to, err)
	}
	return tag.RowsAffected(), nil
}

// RetryWebhookDelivery puts one delivery back at the front of the queue, due immediately, and
// answers with the row as it now stands. It is what POST /v1/webhooks/{id}/deliveries/{event}/retry
// calls, and it has two cases. One is an endpoint that was down longer than the retry window: the
// row reads failed, the ladder is over, and until this method the only way back was to ask us. The
// other is the row still climbing that ladder, whose next attempt is an hour away.
//
// The calls the row makes and this method keeps (CLO-267):
//
//   - attempts is not reset. It is the real count of times we knocked on that endpoint, and an
//     endpoint that failed forty times must not read as healthy because somebody pressed a button.
//   - retried_at opens a fresh 24 hour window (the dispatcher's give-up test reads
//     COALESCE(retried_at, created_at)), because a row requeued after three days would otherwise
//     be abandoned on its first failure, which is a retry in name only.
//   - delivered_at is cleared, because the row is pending again and a pending delivery with a
//     delivery time reads as two different states at once. A delivered row IS retryable: the
//     customer gets the event twice, which the contract already tells them to expect ("make your
//     handler idempotent on event.id").
//   - the last response (status, duration, error, body) is NOT cleared. It is what the endpoint
//     last said, and it stays true until the requeued attempt replaces it, which is precisely
//     what somebody pressing the button is looking at while they wait.
//
// A pending row is retryable too, and the backoff is exactly what it moves (2026-09-14, against
// this method's own first decision). The argument for refusing it was that requeuing would only
// reset a ladder the endpoint is already climbing; that is the point. The ladder caps at an hour,
// and the person pressing this has just restarted the server the ladder is waiting on, so an hour
// of waiting is the bug and not the protection. The cell is not what this spends: the dispatcher
// still holds a failing endpoint to two attempts in flight, and the breaker still suspends one
// that has been dead for a quarter of an hour.
//
// The cell column is not touched. A delivery is drained by the cell that queued it, and a
// tenant's own cell is the one serving this request, so for every row that is not older than a
// cross-cell migration the two are the same; a retry of a pre-migration row lands on the old
// cell, whose dispatcher no longer has the registration and cancels it, which is visible in the
// listing rather than silent.
func (s *Store) RetryWebhookDelivery(ctx context.Context, tenant engine.TenantID,
	webhook engine.WebhookID, event string, now int64) (gateway.WebhookRetry, error) {
	var out gateway.WebhookRetry
	// Every state is updatable, so no rows updated means no such delivery for this tenant, and
	// the read back that used to tell "already pending" from "never existed" is gone with it.
	err := scanDelivery(s.pool.QueryRow(ctx, `
		UPDATE webhook_deliveries
		SET status = 'pending', next_at = $4, retried_at = $4, delivered_at = NULL
		WHERE tenant_id = $1 AND webhook_id = $2 AND event_id = $3
		RETURNING `+webhookDeliveryCols,
		tenant, webhook, event, now), &out.Delivery)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return gateway.WebhookRetry{}, nil
	}
	if err != nil {
		return gateway.WebhookRetry{}, fmt.Errorf("store: retrying a webhook delivery: %w", err)
	}
	out.Found = true
	return out, nil
}

// Dispatcher drains the delivery queue over HTTP: the signature header, the exponential
// backoff, the 24 hour giving-up point. One dispatcher per cell, scoped to the rows its own
// projector enqueued, because only its cell can answer whether a registration still exists.
type Dispatcher struct {
	store *Store
	cell  string

	// Sign renders the Clobber-Signature header for one delivery. Injected by clobberd, which
	// holds the region's webhook root; the store never sees secret material.
	Sign func(tenant engine.TenantID, webhook engine.WebhookID, ts int64, body []byte) string
	// StillRegistered rechecks the registration before every send, which is what makes DELETE
	// stop deliveries immediately rather than after the queue drains.
	StillRegistered func(tenant engine.TenantID, webhook engine.WebhookID) bool

	// Interval is the poll cadence; Client is the HTTP client the default Deliverer posts with.
	Interval time.Duration
	Client   *http.Client
	// BatchPerEndpoint and MaxEndpointsPerTick shape how one pass picks its work: at most this
	// many rows from any one registration, from at most this many registrations. Zero means the
	// package defaults. They exist as fields so a test can make a batch small enough to prove
	// that a busy registration cannot own it.
	BatchPerEndpoint    int
	MaxEndpointsPerTick int
	// Deliverer makes the attempt. Nil means the HTTP one built from Client, which is what
	// NewDispatcher wires; a test or a future runtime substitutes its own.
	Deliverer Deliverer
	// Log is where the dispatcher reports itself. The zero value is a working no-op.
	Log clog.Logger

	// fails collapses a run of failed ticks. Run's goroutine only.
	fails clog.Streak

	// Tracer roots one span per delivery that reaches the wire (webhook.deliver, service
	// clobber-webhooks), carrying the endpoint, the attempt number and the status the endpoint
	// answered, with a give-up as an error span: that is a customer who never heard about a
	// fill, and it is worth finding by trace rather than by log line. A nil Tracer is a working
	// no-op (internal/otlp), so a Dispatcher built by struct literal (tests do) traces nothing.
	Tracer *otlp.Tracer

	// Clock is where Run reads the time, and where the readings below are compared against.
	// Nil means time.Now, so a Dispatcher built by struct literal (tests do) still works. Same
	// shape as Projector.Clock and Retention.Clock.
	Clock func() time.Time

	// readingsMu guards everything RegisterMetrics publishes. Two of those readings are per
	// tenant, the same cardinality rule every reading in this cell follows, and the rest are
	// the cell's own.
	readingsMu sync.Mutex
	// depth is the pending queue per tenant, replaced wholesale at the start of every Tick so
	// a tenant that drains to zero drops out of the map (and the scrape) instead of sticking
	// at a stale count.
	depth map[engine.TenantID]int64
	// giveUps counts deliveries this process has given up on, per tenant, since it started. A
	// monotone count, published as a gauge like the rest of this package's cumulative readings.
	giveUps map[engine.TenantID]uint64
	// started, lastOK, ticks and delivered are the cell's own reading of this dispatcher, and
	// they exist because the two maps above cannot speak for a healthy cell: both are empty
	// when nothing is queued and nothing has been abandoned, so they render no samples at all
	// and a page reading them can only ever say "no reading". started floors the deadman the
	// way ProjectionHealth.Started floors HealthyAge.
	started   time.Time
	lastOK    time.Time
	ticks     uint64
	delivered uint64
}

// Attempt is one delivery leaving the cell: the endpoint, the body, and the signature header
// that proves the body is ours. Everything secret has already been used by the time an Attempt
// exists, so an implementation of Deliverer never sees the webhook root.
type Attempt struct {
	Tenant    engine.TenantID
	Webhook   engine.WebhookID
	URL       string
	Body      []byte
	Signature string
}

// Result is what one attempt learned, and it is the whole reason the queue can answer "what did
// my endpoint say" (CLO-266). Status zero means nothing answered at all: a bad URL, a refused
// connection, a timeout, with Err carrying that failure. Body is a prefix of what the endpoint
// wrote back, already sanitized by the deliverer that read it.
//
// Duration is filled by post, not by the implementation: how long an attempt took is a fact
// about the call and not about the transport somebody plugs in, and an implementation that
// forgot to set it would publish a zero that reads like a fast endpoint.
type Result struct {
	OK       bool
	Status   int
	Body     string
	Err      string
	Duration time.Duration
}

// Deliverer makes one attempt and reports what came back.
//
// It is an interface because delivery is the part of this package that will not stay here.
// Posting from the cell is best effort by design: the queue is durable, the attempt is not, and
// a customer's dead endpoint must never be the cell's problem. The day the attempts move behind
// a queue in somebody else's runtime, this is the only thing that changes: the durable rows, the
// signing, the backoff ladder and the 24 hour give-up all stay exactly where they are.
type Deliverer interface {
	Deliver(ctx context.Context, at Attempt) Result
}

// webhookBodyKeep is how much of the endpoint's response the row keeps. It is a debugging aid,
// not a log of somebody else's server: enough for a status line, a JSON error object or the
// first lines of a stack trace, and small enough that a page of a hundred deliveries carries at
// most a few tens of KB. The cut is on a rune boundary, so the stored prefix is always valid
// UTF-8, and the contract states the cap rather than leaving it to be discovered.
const webhookBodyKeep = 512

// httpDeliverer is the implementation that ships today: one POST, one timeout, no retries of its
// own (the queue owns retries).
type httpDeliverer struct{ client *http.Client }

func (h httpDeliverer) Deliver(ctx context.Context, at Attempt) Result {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, at.URL, bytes.NewReader(at.Body))
	if err != nil {
		return Result{Err: errText(err)}
	}
	req.Header.Set("Content-Type", "application/json")
	// Who is knocking. Without this the customer's log says Go-http-client,
	// which names a language and not a product (CLO-264).
	useragent.Set(req)
	if at.Signature != "" {
		req.Header.Set("Clobber-Signature", at.Signature)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return Result{Err: errText(err)}
	}
	defer resp.Body.Close()
	// Read the prefix we keep and drain a little past it: a body left unread is a connection
	// that cannot be reused, and this client talks to the same endpoints all day. Anything
	// beyond the drain is dropped by the Close, which is the right trade against a customer
	// streaming megabytes at us.
	buf, _ := io.ReadAll(io.LimitReader(resp.Body, webhookBodyKeep))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return Result{
		OK:     resp.StatusCode >= 200 && resp.StatusCode < 300,
		Status: resp.StatusCode,
		Body:   sanitizeBody(buf),
	}
}

// sanitizeBody makes somebody else's bytes safe to store and to render: valid UTF-8 (Postgres
// text refuses anything else, and a NUL byte it refuses outright), no control characters beyond
// the three that are part of text, and cut back to the last whole rune.
func sanitizeBody(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	// The LimitReader can stop mid rune. ToValidUTF8 would turn that tail into a replacement
	// character, so drop the partial rune first.
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	s := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r == '\r' {
			return r
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, string(b))
	return strings.TrimSpace(s)
}

// errText is the transport failure as a customer can act on it, with the URL stripped back out:
// http.Client errors quote the whole request URL, which can carry a customer's own query string,
// and the row already names the endpoint.
func errText(err error) string {
	var uerr *url.Error
	if stderrors.As(err, &uerr) && uerr.Err != nil {
		return uerr.Err.Error()
	}
	return err.Error()
}

// The three caps on how many attempts are in flight at once, smallest first.
//
// perEndpointInFlight is what an endpoint gets before it has proved anything: two, which is
// exactly what every endpoint had until now. perEndpointDelivering is what one gets once it has
// accepted a delivery and is not currently failing, because the reason to hold a healthy
// endpoint to two was never fairness, it was that we could not tell the two apart. That
// distinction is the breaker's (store/webhook_endpoints.go), so this is the same evidence read
// for a second purpose.
//
// It is the difference between a queue that drains and one that does not: two in flight against
// an endpoint answering in 175 ms is 11 deliveries a second, and a sandbox tenant producing 15 a
// second outran it on 2026-09-14 with the endpoint perfectly healthy. Sixteen makes that 91.
//
// perTenantInFlight bounds one tenant across its registrations, and deliverWorkers bounds the
// cell. What CLO-34 bought survives: an endpoint that is refusing, or that has never delivered
// anything, holds two slots of sixty four while every other tenant is delivered past it. The one
// case that is not instant is an endpoint that was healthy and starts hanging: it holds sixteen
// for one round of timeouts, ten seconds at most, and the failures that round records demote it
// to two. A quarter of the cell for ten seconds is the price of not making every healthy
// endpoint pay for it.
const (
	deliverWorkers        = 64
	perTenantInFlight     = 32
	perEndpointInFlight   = 2
	perEndpointDelivering = 16
)

// How the batch is chosen: at most batchPerEndpoint rows from any one registration, from at most
// maxEndpointsPerTick registrations. The old batch was the 64 oldest due rows on the cell, which
// means a tenant with a backlog of 47,000 owns every batch until it drains: on 2026-09-14 a quiet
// tenant's 14 deliveries waited sixteen minutes behind somebody else's firehose, and would have
// waited hours if that firehose had been healthy. Per registration selection is the same fairness
// the in flight caps give, one layer earlier.
const (
	defaultBatchPerEndpoint    = 64
	defaultMaxEndpointsPerTick = 16
)

// NewDispatcher builds a dispatcher for one cell's rows.
func NewDispatcher(st *Store, cell string) *Dispatcher {
	// Deliverer is deliberately left nil: the default is built from Client at delivery time, not
	// captured here, so setting Client after construction (which every caller does, and every
	// test) keeps deciding how the attempt is made.
	return &Dispatcher{
		store:    st,
		cell:     cell,
		Interval: 2 * time.Second,
		Client:   &http.Client{Timeout: 10 * time.Second},
		giveUps:  make(map[engine.TenantID]uint64),
		started:  time.Now(),
	}
}

// Backoff ladder: 30s, 60s, 2m, 4m, ... capped at an hour; a delivery gives up 24 hours after
// it was enqueued, per the contract.
const (
	webhookBackoffBase = 30 * time.Second
	webhookBackoffCap  = time.Hour
	webhookGiveUpAfter = 24 * time.Hour
)

func webhookBackoff(attempts int) time.Duration {
	d := webhookBackoffBase
	for i := 0; i < attempts && d < webhookBackoffCap; i++ {
		d *= 2
	}
	if d > webhookBackoffCap {
		d = webhookBackoffCap
	}
	return d
}

// webhookTickSteps is what one pass of the dispatcher is made of.
//
//	1 due      what the queue owes right now, at most a batch of 64
//	2 deliver  one attempt per row: delivered, cancelled, retried or given up on
//	3 done     what landed
//
// The bracket is at debug and so are the two steps of an empty pass, because this loop runs
// every two seconds: 43,200 passes a day is exactly the volume the heartbeat was demoted for
// (DECISIONS 2026-08-26). What reaches info is what changed: a delivery that landed, a give-up,
// and the two ends of a failure.
const webhookTickSteps = 3

func webhookRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:   "webhooks",
		Steps:  webhookTickSteps,
		Mark:   "🪝",
		Glyphs: map[string]string{"due": "📋", "deliver": "📮"},
		Log:    lg,
	}
}

// Run polls until ctx ends.
func (d *Dispatcher) Run(ctx context.Context) {
	t := time.NewTicker(d.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run := webhookRoutine(d.Log).Start("cadence", clog.F("interval_ms", clog.MS(d.Interval)))
			run.AnnounceAt(clog.LevelDebug, "every %s, whatever the queue owes by now", d.Interval)
			n, err := d.tick(ctx, d.now(), run)
			if err != nil {
				// One failed tick every two seconds used to be one error line every two
				// seconds: 1,800 an hour, all identical, with the news (it started, it
				// ended) nowhere in them.
				if rep := d.fails.Fail(err.Error()); rep.Say {
					run.FailAt(rep.Level, err, "webhooks: tick failed",
						clog.F("failures", rep.N), clog.F("failing_for_ms", clog.MS(rep.Since)))
				}
				continue
			}
			if fn, since, ok := d.fails.Recovered(); ok {
				run.Send(run.Info().Int("failed_ticks", fn).Float64("failing_for_ms", clog.MS(since)),
					"webhooks: ticks are landing again")
			}
			lv := clog.LevelDebug
			if n > 0 {
				lv = clog.LevelInfo
			}
			run.Send(run.DoneAt(lv).Int("delivered", n), "webhooks: tick done")
		}
	}
}

// Tick delivers everything due as of now and reports how many landed. Exported so a drill or a
// test can drain synchronously; it reports itself under the "direct" trigger, the way a snapshot
// taken by hand does (journal.SnapshotRun).
func (d *Dispatcher) Tick(ctx context.Context, now time.Time) (int, error) {
	run := webhookRoutine(d.Log).Start("direct")
	n, err := d.tick(ctx, now, run)
	if err == nil {
		run.Send(run.DoneAt(clog.LevelDebug).Int("delivered", n), "webhooks: tick done")
	}
	return n, err
}

// tick is Tick under a run the caller owns, so that the failure policy (a streak, not a line per
// pass) lives in one place: the loop that has the streak.
func (d *Dispatcher) tick(ctx context.Context, now time.Time, run *clog.Run) (int, error) {
	batch, endpoints, err := d.due(ctx, now)
	if err != nil {
		return 0, err
	}
	run.Next("due")
	run.Send(run.Debug().Int("due", len(batch)).Int("endpoints", endpoints),
		"webhooks: read what the queue owes")

	run.Next("deliver")
	delivered, err := d.deliverBatch(ctx, batch, now, run)
	if err != nil {
		return delivered, err
	}

	// Refreshed last, once per tick, so the queue depth gauge reflects this tick's own
	// deliveries, cancellations and give-ups rather than the backlog as it stood before them.
	if err := d.refreshQueueDepth(ctx); err != nil {
		return delivered, fmt.Errorf("store: reading queue depth: %w", err)
	}
	// Only a pass that got all the way here counts as clean: the deadman has to mean "the
	// queue was read and drained", not "the goroutine is still looping".
	d.readingsMu.Lock()
	d.lastOK = now
	d.ticks++
	d.delivered += uint64(delivered)
	d.readingsMu.Unlock()
	return delivered, nil
}

// due reads this tick's batch, fairly: the registrations that owe something right now, then a
// bounded slice of each one's queue. Two statements instead of one, and the second runs once per
// registration with work, which is a number bounded by the registrations on the cell and in
// practice is one or two.
//
// The single ORDER BY next_at LIMIT 64 it replaces was cheaper and wrong: rows come out in the
// order the events happened, so one tenant's backlog is every batch until it drains. That is a
// queue, not a fair queue, and the tenant who waits is never the tenant who caused it.
//
// It reports how many registrations the batch came from, which is the number worth having in the
// log line: 900 rows from one registration and 900 from thirty are different afternoons.
func (d *Dispatcher) due(ctx context.Context, now time.Time) ([]dueRow, int, error) {
	perEndpoint, maxEndpoints := d.BatchPerEndpoint, d.MaxEndpointsPerTick
	if perEndpoint <= 0 {
		perEndpoint = defaultBatchPerEndpoint
	}
	if maxEndpoints <= 0 {
		maxEndpoints = defaultMaxEndpointsPerTick
	}

	type target struct {
		tenant  engine.TenantID
		webhook engine.WebhookID
	}
	// Which registrations owe something, oldest debt first, so a cell with more registrations
	// than one tick can serve still serves them in the order they became due rather than in
	// whatever order the index happens to hold.
	var targets []target
	rows, err := d.store.pool.Query(ctx, `
		SELECT tenant_id, webhook_id
		FROM webhook_deliveries
		WHERE cell = $1 AND status = 'pending' AND next_at <= $2
		GROUP BY tenant_id, webhook_id
		ORDER BY min(next_at)
		LIMIT $3`, d.cell, now.UnixNano(), maxEndpoints)
	if err != nil {
		return nil, 0, fmt.Errorf("store: reading which endpoints are due: %w", err)
	}
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.tenant, &t.webhook); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("store: scanning a due endpoint: %w", err)
		}
		targets = append(targets, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	var batch []dueRow
	for _, t := range targets {
		rows, err := d.store.pool.Query(ctx, `
			SELECT tenant_id, webhook_id, event_id, url, event_type, payload, attempts,
			       COALESCE(retried_at, created_at)
			FROM webhook_deliveries
			WHERE cell = $1 AND tenant_id = $2 AND webhook_id = $3
			  AND status = 'pending' AND next_at <= $4
			ORDER BY next_at LIMIT $5`,
			d.cell, t.tenant, t.webhook, now.UnixNano(), perEndpoint)
		if err != nil {
			return nil, 0, fmt.Errorf("store: reading due deliveries: %w", err)
		}
		for rows.Next() {
			var r dueRow
			if err := rows.Scan(&r.tenant, &r.webhook, &r.eventID, &r.url, &r.eventType,
				&r.payload, &r.attempts, &r.windowFrom); err != nil {
				rows.Close()
				return nil, 0, err
			}
			batch = append(batch, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
	}
	return batch, len(targets), nil
}

// now reads the dispatcher's clock, tolerating a zero field the way the projector's does.
func (d *Dispatcher) now() time.Time {
	if d.Clock == nil {
		return time.Now()
	}
	return d.Clock()
}

// Health is one reading of the dispatcher's state, taken under its lock and returned by value.
// Everything in it is derived: losing it costs nothing, and the durable queue it describes is
// in Postgres, not here.
func (d *Dispatcher) Health() WebhookHealth {
	d.readingsMu.Lock()
	defer d.readingsMu.Unlock()
	h := WebhookHealth{
		Cell:      d.cell,
		Started:   d.started,
		LastOK:    d.lastOK,
		Ticks:     d.ticks,
		Delivered: d.delivered,
	}
	// The backlog is known only once a pass has read it. Before that the map is empty because
	// nothing has looked, not because nothing is waiting, and publishing that as a zero is the
	// one thing a status page must never do.
	if !d.lastOK.IsZero() {
		h.PendingKnown = true
		for _, n := range d.depth {
			h.Pending += n
		}
	}
	for _, n := range d.giveUps {
		h.GaveUp += n
	}
	return h
}

// dueRow is one row the queue owes right now. windowFrom is when this row's 24 hour retry
// window opened: created_at normally, retried_at once somebody has put it back in the queue by
// hand, which is what makes a hand retry a real second chance rather than one attempt.
type dueRow struct {
	tenant             engine.TenantID
	webhook            engine.WebhookID
	eventID, url       string
	eventType, payload string
	attempts           int
	windowFrom         int64
}

// deliverBatch makes this tick's attempts concurrently, bounded three times: per registration,
// per tenant, and across the cell.
//
// Serially, one dead endpoint held the whole cell: 64 rows behind a ten second timeout is over
// ten minutes in which nobody else on the box is delivered, and the tenant who noticed was never
// the tenant who caused it. Bounded, a dead endpoint costs its own slots and the tick moves on.
//
// The per registration bound is earned, not fixed. An endpoint that has accepted a delivery and
// is not currently failing gets perEndpointDelivering attempts at once; one that has proved
// nothing, is failing, or is suspended gets the two it always had. That is the difference
// between a queue that keeps up with a busy tenant and one that falls behind at eleven
// deliveries a second while sixty two workers watch (2026-09-14), and it costs nothing in
// isolation, because the endpoint that would abuse the slots is exactly the one that never earns
// them.
//
// Ordering between deliveries was never promised and is not promised now: the contract is
// at-least-once with a signature and a retry ladder, and a consumer that needs order reads the
// event's seq. Row leasing (SELECT ... FOR UPDATE SKIP LOCKED) is deliberately not here either:
// one dispatcher per cell owns these rows, and leasing is the change a second one would need.
func (d *Dispatcher) deliverBatch(ctx context.Context, batch []dueRow, now time.Time, run *clog.Run) (int, error) {
	if len(batch) == 0 {
		return 0, nil
	}
	// The semaphores, built here rather than in the workers so nothing writes these maps
	// concurrently.
	perTenant := make(map[engine.TenantID]chan struct{}, len(batch))
	perEndpoint := make(map[endpointKey]chan struct{}, len(batch))
	for _, r := range batch {
		if perTenant[r.tenant] == nil {
			perTenant[r.tenant] = make(chan struct{}, perTenantInFlight)
		}
		k := endpointKey{r.tenant, r.webhook}
		if perEndpoint[k] == nil {
			perEndpoint[k] = make(chan struct{}, d.endpointSlots(r.tenant, r.webhook))
		}
	}
	cell := make(chan struct{}, deliverWorkers)

	var (
		mu        sync.Mutex // guards delivered, firstErr and the run, which is not concurrent
		delivered int
		firstErr  error
		wg        sync.WaitGroup
	)
	for _, r := range batch {
		r := r
		tenant := perTenant[r.tenant]
		endpoint := perEndpoint[endpointKey{r.tenant, r.webhook}]
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Narrowest first, widest last: a goroutine holding a wider slot never waits for a
			// narrower one, so the three caps cannot deadlock against each other.
			endpoint <- struct{}{}
			defer func() { <-endpoint }()
			tenant <- struct{}{}
			defer func() { <-tenant }()
			cell <- struct{}{}
			defer func() { <-cell }()

			ok, err := d.deliverOne(ctx, r, now, run, &mu)
			mu.Lock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if ok {
				delivered++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return delivered, firstErr
}

// endpointSlots is how many attempts this registration may have in flight at once. The evidence
// is the breaker's, which already knows whether the endpoint is accepting deliveries, so nothing
// new is measured for this: it is the same reading asked a second question.
func (d *Dispatcher) endpointSlots(tenant engine.TenantID, webhook engine.WebhookID) int {
	if d.store.Breaker().Delivering(tenant, webhook) {
		return perEndpointDelivering
	}
	return perEndpointInFlight
}

// deliverOne is one row's attempt: recheck the registration, post, and record what happened.
// logMu guards the run, which is a single goroutine's object everywhere else in this package.
func (d *Dispatcher) deliverOne(ctx context.Context, r dueRow, now time.Time, run *clog.Run, logMu *sync.Mutex) (bool, error) {
	// finish ends a row that never reached the wire: the registration is gone, or the breaker
	// suspended the endpoint. Neither one is an attempt, so the attempt count and the last
	// response are left exactly as they are.
	finish := func(status string, deliveredAt int64) error {
		_, err := d.store.pool.Exec(ctx, `
			UPDATE webhook_deliveries SET status = $4, delivered_at = $5
			WHERE tenant_id = $1 AND webhook_id = $2 AND event_id = $3`,
			r.tenant, r.webhook, r.eventID, status, deliveredAt)
		return err
	}
	// record ends a row that did reach the wire. It counts the attempt and keeps what came back,
	// which is what a customer opens the delivery to read (CLO-266). The attempt count moves on
	// every path that posted, the successful one included: until CLO-266 it moved only on the
	// retry path, so a delivery that landed first time read "0 attempts", and the column meant
	// failures while every comment around it said knocks.
	record := func(status string, deliveredAt int64, res Result) error {
		_, err := d.store.pool.Exec(ctx, `
			UPDATE webhook_deliveries
			SET status = $4, delivered_at = $5, attempts = attempts + 1,
			    last_status = $6, last_duration_ms = $7, last_error = $8, last_body = $9
			WHERE tenant_id = $1 AND webhook_id = $2 AND event_id = $3`,
			r.tenant, r.webhook, r.eventID, status, deliveredAt,
			res.Status, res.Duration.Milliseconds(), res.Err, res.Body)
		return err
	}
	if d.StillRegistered != nil && !d.StillRegistered(r.tenant, r.webhook) {
		return false, finish("cancelled", 0)
	}
	// One span per attempt that actually leaves the process. The cancellation above never
	// reaches the wire, and a span for a row that was only marked cancelled would say nothing
	// the row does not already say.
	// Always sampled: a delivery is rare and each one is a customer's callback, so one in
	// twenty is a record of almost nothing (see otlp.Tracer.StartAlways).
	span := d.Tracer.StartAlways("webhook.deliver", otlp.KindClient).SetService("clobber-webhooks")
	span.Set(otlp.String("resource.name", r.eventType), otlp.String("tenant", string(r.tenant)),
		otlp.String("endpoint_id", string(r.webhook)), otlp.Int("attempt", int64(r.attempts+1)),
		otlp.String("http.request.method", "POST"))
	// The endpoint's host, never the whole URL: a customer's path or query can carry anything,
	// and the host is what makes this read as a call leaving the cell.
	if u, uerr := url.Parse(r.url); uerr == nil && u.Host != "" {
		span.Set(otlp.String("server.address", u.Host), otlp.String("peer.service", u.Host))
	}
	res := d.post(ctx, r.tenant, r.webhook, r.url, []byte(r.payload), now)
	span.Set(otlp.Int("http.status_code", int64(res.Status)),
		otlp.Int("duration_ms", res.Duration.Milliseconds()))
	if res.OK {
		span.Set(otlp.String("outcome", "delivered"))
		span.End()
		if err := record("delivered", now.UnixNano(), res); err != nil {
			return false, err
		}
		// Any 2xx clears the breaker, and resumes the endpoint if it was suspended: the probe
		// is not special, a delivery that was already in flight proves the same thing.
		d.store.Breaker().Delivered(ctx, r.tenant, r.webhook, now)
		return true, nil
	}
	if now.UnixNano()-r.windowFrom > int64(webhookGiveUpAfter) {
		span.Set(otlp.String("outcome", "gave_up"))
		span.Error("gave up after the 24 hour retry window")
		span.End()
		if err := record("failed", 0, res); err != nil {
			return false, err
		}
		d.recordGiveUp(r.tenant)
		logMu.Lock()
		run.Send(run.Event(clog.LevelError).Str("endpoint_id", string(r.webhook)).
			Int("attempts", r.attempts+1).Int("last_status", res.Status),
			"webhooks: gave up on a delivery")
		logMu.Unlock()
		return false, nil
	}
	// The breaker sees every failure, and answers whether this endpoint is suspended now. If it
	// is, this row is cancelled rather than rescheduled: a suspended endpoint is worth one
	// attempt per probe interval, not one ladder per queued row (store/webhook_endpoints.go).
	if d.store.Breaker().Failed(ctx, r.tenant, r.webhook, now) {
		span.Set(otlp.String("outcome", "suspended"))
		span.End()
		logMu.Lock()
		run.Send(run.Event(clog.LevelDebug).Str("endpoint_id", string(r.webhook)),
			"webhooks: the endpoint is suspended, this delivery is cancelled")
		logMu.Unlock()
		// This row was posted and refused before the breaker ended it, so it is cancelled with
		// the refusal on it: a cancelled delivery whose last_status reads 502 explains itself,
		// one that reads nothing looks like we never tried.
		return false, record("cancelled", 0, res)
	}
	span.Set(otlp.String("outcome", "retry"))
	span.End()
	nextAt := now.Add(webhookBackoff(r.attempts)).UnixNano()
	_, err := d.store.pool.Exec(ctx, `
		UPDATE webhook_deliveries
		SET attempts = attempts + 1, next_at = $4,
		    last_status = $5, last_duration_ms = $6, last_error = $7, last_body = $8
		WHERE tenant_id = $1 AND webhook_id = $2 AND event_id = $3`,
		r.tenant, r.webhook, r.eventID, nextAt,
		res.Status, res.Duration.Milliseconds(), res.Err, res.Body)
	return false, err
}

// post sends one delivery and reports what came back: whether it was a 2xx, the status observed
// (0 when the request never got a response: a bad URL or a transport failure), the failure
// behind that 0, a prefix of the response body, and how long the whole attempt took.
//
// The duration is measured here rather than inside the Deliverer, so it is the same number for
// every implementation and cannot be forgotten by one of them.
func (d *Dispatcher) post(ctx context.Context, tenant engine.TenantID, webhook engine.WebhookID,
	url string, body []byte, now time.Time) Result {
	at := Attempt{Tenant: tenant, Webhook: webhook, URL: url, Body: body}
	// The signature is computed here, on our side of the seam, because it is the one part of a
	// delivery that needs the region's webhook root.
	if d.Sign != nil {
		at.Signature = d.Sign(tenant, webhook, now.Unix(), body)
	}
	deliverer := d.Deliverer
	if deliverer == nil {
		client := d.Client
		if client == nil {
			client = &http.Client{Timeout: 10 * time.Second}
		}
		deliverer = httpDeliverer{client: client}
	}
	start := time.Now()
	res := deliverer.Deliver(ctx, at)
	res.Duration = time.Since(start)
	return res
}

// refreshQueueDepth reads the pending backlog per tenant for this cell and replaces the cached
// map wholesale, so a tenant that drains to zero disappears from the reading instead of
// sticking at a stale count. Called once per Tick: the queue depth gauge is a snapshot of the
// database, not a running total the dispatcher itself could drift from.
func (d *Dispatcher) refreshQueueDepth(ctx context.Context) error {
	rows, err := d.store.pool.Query(ctx, `
		SELECT tenant_id, count(*) FROM webhook_deliveries
		WHERE cell = $1 AND status = 'pending' GROUP BY tenant_id`, d.cell)
	if err != nil {
		return err
	}
	depth := make(map[engine.TenantID]int64)
	for rows.Next() {
		var tenant engine.TenantID
		var n int64
		if err := rows.Scan(&tenant, &n); err != nil {
			rows.Close()
			return err
		}
		depth[tenant] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	d.readingsMu.Lock()
	d.depth = depth
	d.readingsMu.Unlock()
	return nil
}

// recordGiveUp bumps one tenant's cumulative give-up count.
func (d *Dispatcher) recordGiveUp(tenant engine.TenantID) {
	d.readingsMu.Lock()
	if d.giveUps == nil {
		d.giveUps = make(map[engine.TenantID]uint64)
	}
	d.giveUps[tenant]++
	d.readingsMu.Unlock()
}

// queueDepthSamples renders the cached depth map as gauge samples, tenant sorted so two scrapes
// of the same state produce byte-identical text.
func (d *Dispatcher) queueDepthSamples() []gateway.Sample {
	d.readingsMu.Lock()
	defer d.readingsMu.Unlock()
	tenants := make([]engine.TenantID, 0, len(d.depth))
	for t := range d.depth {
		tenants = append(tenants, t)
	}
	sort.Slice(tenants, func(i, j int) bool { return tenants[i] < tenants[j] })
	samples := make([]gateway.Sample, 0, len(tenants))
	for _, t := range tenants {
		samples = append(samples, gateway.Sample{Tenant: string(t), Value: float64(d.depth[t])})
	}
	return samples
}

// giveUpSamples renders the cumulative give-up counts as gauge samples, tenant sorted.
func (d *Dispatcher) giveUpSamples() []gateway.Sample {
	d.readingsMu.Lock()
	defer d.readingsMu.Unlock()
	tenants := make([]engine.TenantID, 0, len(d.giveUps))
	for t := range d.giveUps {
		tenants = append(tenants, t)
	}
	sort.Slice(tenants, func(i, j int) bool { return tenants[i] < tenants[j] })
	samples := make([]gateway.Sample, 0, len(tenants))
	for _, t := range tenants {
		samples = append(samples, gateway.Sample{Tenant: string(t), Value: float64(d.giveUps[t])})
	}
	return samples
}
