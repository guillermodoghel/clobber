package store

// The projection's readings, published on the cell's Prometheus surface.
//
// This file is the seam between the query side and the operator. It registers scrape-time
// samplers on gateway.Metrics and owns nothing else: the readings themselves are computed in
// health.go, the projector and the sweeper merely record into them. Registration is explicit
// (composition calls RegisterMetrics) because the projector has to keep working with no cell in
// the process at all, and because a package that reached out and registered itself on a global
// would be a worse dependency than the one import this costs.
//
// Naming, deliberately: the cumulative counts are named without the _total suffix. The gauge
// registry renders every sampler as "# TYPE gauge", and a series called _total that declares
// itself a gauge is the kind of small lie that makes promtool and every reader of the scrape
// distrust the rest of the file. They are monotone counts published as gauges, and their help
// text says so.
//
// Cardinality: not one of these carries a tenant label. The projection's position, its age and
// its error counts are properties of a cell, not of a tenant, so there is nothing here for one
// tenant to learn about another, and nothing that grows with the tenant count either.

import (
	"github.com/clobberhq/clobber/gateway"
)

// RegisterMetrics publishes the projector's health on a cell's metrics registry. Call it at
// composition, before the admin listener serves.
//
// The pair to reach for first is clobber_projection_lag_seconds (how far behind real time the
// query side is running) and clobber_projection_healthy_age_seconds (how long since the
// projector last completed a pass). The first alerts, the second disambiguates an idle cell
// from a dead projector. See health.go for the full argument.
func (p *Projector) RegisterMetrics(m *gateway.Metrics) {
	if m == nil {
		return
	}

	m.AddGauge("clobber_projection_seq",
		"Highest journal sequence durably in the projection database. Subtract from clobber_journal_seq for the exact lag.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(p.Health().Seq)}}
		})

	// The direct delta, when composition wired a live journal position. Exact, and worth
	// having next to the time lag: the seconds say whether to care, the sequences say how much
	// there is to catch up on.
	if p.JournalSeq != nil {
		m.AddGauge("clobber_projection_lag_seq",
			"Commands the journal holds that the projection has not made durable yet.",
			func() []gateway.Sample {
				return []gateway.Sample{{Value: float64(p.Health().LagSeq(p.JournalSeq()))}}
			})
	}

	m.AddGauge("clobber_projection_lag_seconds",
		"Age of the last command the projection made durable, in seconds. The operator-facing lag: read it with clobber_projection_healthy_age_seconds, which separates an idle cell from a dead projector.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: p.Health().LagSeconds(p.now())}}
		})

	m.AddGauge("clobber_projection_healthy_age_seconds",
		"Seconds since the projector last completed a pass with no error. Near zero for a projector that is alive with nothing to do; this is the deadman.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: p.Health().HealthyAge(p.now())}}
		})

	m.AddGauge("clobber_projection_db_writable",
		"1 when the projector's last pass reached the database and its writes were accepted, 0 when it failed. Read clobber_projection_write_refusals to tell a structural refusal from a blip.",
		func() []gateway.Sample {
			v := 0.0
			if p.Health().DBWritable {
				v = 1
			}
			return []gateway.Sample{{Value: v}}
		})

	m.AddGauge("clobber_projection_errors",
		"Projector passes that ended in an error since the process started. A monotone count, published as a gauge.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(p.Health().Errors)}}
		})

	m.AddGauge("clobber_projection_write_refusals",
		"Projector passes the database refused for a reason retrying will not clear (read-only transaction, disk full, insufficient privilege, database gone). A monotone count, published as a gauge.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(p.Health().WriteRefusals)}}
		})
}

// RegisterMetrics publishes the retention sweeper's health. The sweep runs hourly, so its age
// gauge is coarse by construction: what it answers is whether the sweeper is running at all,
// which on 2026-08-18 it had stopped doing while the database filled.
func (r *Retention) RegisterMetrics(m *gateway.Metrics) {
	if m == nil {
		return
	}

	m.AddGauge("clobber_retention_sweep_age_seconds",
		"Seconds since the retention sweeper last completed a sweep with no error. Expect it to saw between zero and the sweep interval; a value climbing past a few intervals means the sweeper stopped.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: r.Health().SweepAge(r.now())}}
		})

	m.AddGauge("clobber_retention_rows",
		"Rows retention has trimmed since the process started. A monotone count, published as a gauge.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(r.Health().Rows)}}
		})

	m.AddGauge("clobber_projection_database_bytes",
		"Disk the projection's whole database occupies, measured after each retention sweep. This is the number a hosted tier caps: the 2026-08-18 incident was this figure reaching its ceiling and the database turning read-only mid-cleanup. No sample means no sweep has measured yet.",
		func() []gateway.Sample {
			h := r.Health()
			if h.SizedAt.IsZero() || h.DatabaseBytes <= 0 {
				return nil
			}
			return []gateway.Sample{{Value: float64(h.DatabaseBytes)}}
		})
	m.AddGauge("clobber_projection_schema_bytes",
		"Disk the projection's own schema occupies, tables, indexes and toast together. Against clobber_projection_database_bytes it says how much of the database is ours.",
		func() []gateway.Sample {
			h := r.Health()
			if h.SizedAt.IsZero() || h.SchemaBytes <= 0 {
				return nil
			}
			return []gateway.Sample{{Value: float64(h.SchemaBytes)}}
		})
	m.AddGauge("clobber_retention_errors",
		"Retention sweeps that ended in an error since the process started. A monotone count, published as a gauge.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(r.Health().Errors)}}
		})
}

// RegisterMetrics publishes the webhook dispatcher's readings. Call it at composition, before
// the admin listener serves.
//
// Two of them are per tenant, because a backlog and a failing endpoint belong to whoever
// registered the URL, and four are the cell's own. The cell-wide four are not a convenience:
// the per tenant pair is rendered from two maps that are EMPTY on a healthy quiet cell (no
// pending row, nothing ever abandoned), so they publish no samples at all and anything reading
// them can only say "no reading", which is what the public status page's webhook row said for
// as long as it existed. Absent is not zero, so the summary is published separately rather than
// by mixing an unlabeled total into a per tenant family, which would double count under sum().
//
// The pair to reach for first is clobber_webhook_pending (is the queue draining) and
// clobber_webhook_dispatch_age_seconds (is the dispatcher alive at all). The first alerts, the
// second separates a cell with nothing to deliver from a dispatcher that stopped.
func (d *Dispatcher) RegisterMetrics(m *gateway.Metrics) {
	if m == nil {
		return
	}

	m.AddGauge("clobber_webhook_dispatch_age_seconds",
		"Seconds since the dispatcher last completed a pass with no error: read the queue, deliver what was due, refresh the backlog. Near zero for a dispatcher that is alive with nothing to do; this is the deadman.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: d.Health().DispatchAge(d.now())}}
		})

	m.AddGauge("clobber_webhook_pending",
		"Deliveries waiting across every tenant on this cell, as of the last completed pass. No sample until a pass has read the queue, because an empty map before the first one means nobody has looked, not that nothing is waiting.",
		func() []gateway.Sample {
			h := d.Health()
			if !h.PendingKnown {
				return nil
			}
			return []gateway.Sample{{Value: float64(h.Pending)}}
		})

	m.AddGauge("clobber_webhook_delivered",
		"Deliveries that landed since the process started, across every tenant on this cell. A monotone count, published as a gauge.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(d.Health().Delivered)}}
		})

	m.AddGauge("clobber_webhook_gave_up",
		"Deliveries this process abandoned after the 24 hour retry window, across every tenant: each one is a customer who never heard about an event. A monotone count, published as a gauge, and the cell-wide companion to the per tenant clobber_webhook_giveups.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(d.Health().GaveUp)}}
		})

	m.AddGauge("clobber_webhook_suspended_endpoints",
		"Customer endpoints this cell has stopped queueing for, because they went a quarter of an hour without accepting anything. Zero is the healthy reading; anything above it is a customer losing events on purpose, and the registration says so through the API.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(d.store.Breaker().SuspendedCount())}}
		})

	m.AddGauge("clobber_webhook_dropped",
		"Events this process did not queue because their endpoint was suspended, across every tenant. A monotone count, published as a gauge, and the honest measure of what the breaker costs the customers it protects the cell from.",
		func() []gateway.Sample {
			return []gateway.Sample{{Value: float64(d.store.Breaker().Dropped())}}
		})

	m.AddGauge("clobber_webhook_queue_depth",
		"Webhook deliveries pending in this cell's queue, per tenant. Refreshed once per dispatcher tick from the database, so it is a snapshot, not a running total.",
		func() []gateway.Sample {
			return d.queueDepthSamples()
		})

	m.AddGauge("clobber_webhook_giveups",
		"Webhook deliveries this process has given up on after the 24 hour retry window, per tenant. A monotone count, published as a gauge.",
		func() []gateway.Sample {
			return d.giveUpSamples()
		})
}
