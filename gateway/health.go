package gateway

import (
	"net/http"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// ackP99Ms is the p99 of clobber_ack_seconds, in milliseconds, over every tenant: the same
// bucket-boundary quantile journal.FsyncStats.Quantile gives on the fsync histogram, read here
// against the ack histogram's own bounds (ackBuckets, metrics.go). The card asked for
// p99_ack_ms_quiet, the p99 restricted to tenants currently under their scheduler rate; that
// split needs a per tenant ack histogram, and clobber_ack_seconds is cell-wide (ackCounts,
// ackSum, ackN carry no tenant key). Rather than fake the split, this reports the honest, wider
// number under its honest name, p99_ack_ms; the quiet split waits for a per tenant histogram.
//
// A p99 that lands in the overflow bucket (the ack was slower than every finite bound) reports
// the last finite bound rather than +Inf: encoding/json cannot marshal an infinite float, and
// "at least the last bound" is what the bucket boundary actually knows.
func (m *Metrics) ackP99Ms() float64 {
	m.mu.Lock()
	counts := m.ackCounts
	n := m.ackN
	m.mu.Unlock()
	if n == 0 {
		return 0
	}
	want := 0.99 * float64(n)
	var cum float64
	for i, b := range ackBuckets {
		cum += float64(counts[i])
		if cum >= want {
			return b * 1000
		}
	}
	return ackBuckets[len(ackBuckets)-1] * 1000
}

// Health is the /healthz answer, served identically on the public and the admin listener. The
// body is deliberately a small set of facts and an uptime: engine responsive, journal writable,
// sticky invariant halt (T20, KNOWN-ISSUES 4), seconds since start, and now capacity (W5-A4): the
// M5.5 trigger's own inputs, cell-wide, no tenant or market on any of them. The halt's own
// sequence and reason stay out of this body on purpose, same reasoning as the two booleans: an
// operator reads those from the HALTED marker file or the log line, not from a public endpoint.
type Health struct {
	cell      *Gateway
	start     time.Time
	build     Build
	slot      string
	smokeAddr string
}

// Build names the code this process is running. Nothing else on the cell can: uptime_s resetting
// is evidence that a deploy happened and no evidence at all of what it deployed, which is what
// left the board's readiness reading unable to answer for sandbox-1 while it could answer for
// the sites and the dashboard. The sha and the time are stamped at link time; dirty comes from
// Go's own vcs stamp, which is the one of the three a build cannot get wrong by forgetting a
// flag. Unstamped stays "unknown" rather than empty: a binary nobody stamped should say so.
type Build struct {
	SHA     string `json:"sha"`
	BuiltAt string `json:"built_at"`
	Dirty   bool   `json:"dirty"`

	// ArtifactHash is the hash of everything that went INTO this binary: go.mod, go.sum and
	// every non-test source file of every first-party package in its dependency closure
	// (deploy/artifact-hash.sh). It answers a question the sha cannot: two commits that did not
	// touch anything this binary imports produce two shas and one artifact hash, which is what
	// lets a deploy move only the units a commit actually rebuilt. Stamped at link time, so it
	// is "unknown" for a plain go build, the same bargain as SHA.
	ArtifactHash string `json:"artifact_hash"`

	// BehaviourVersion is the engine semantics this binary implements, and it is the number a
	// migration or a promotion actually has to check: two cells on different behaviour versions
	// cannot replay each other's log (journal.ErrBehaviourMismatch), so moving a tenant between
	// them crosses a version boundary that only a snapshot can cross. It is read from the engine
	// constant rather than stamped at link time, which makes it the second field after Dirty that
	// no forgotten flag can get wrong.
	BehaviourVersion uint32 `json:"behaviour_version"`
}

// capacityBody is the /healthz "capacity" object and the field set clobber_capacity_* on
// /metrics reads the same way (Cell.Capacity, cell.go): the corrected M5.5 trigger (ROADMAP
// Phase 4 "Correct the M5.5 trigger before building it"; DECISIONS.md P6, "Capacity is four
// readings"). Every pointer field is null, never a fabricated zero, when its reading is
// genuinely unknown on this platform or deployment: a memory reading that fell back to 0 would
// read as "no room left" instead of "not measured here".
type capacityBody struct {
	IngressQueueDepthTotal int     `json:"ingress_queue_depth_total"`
	FsyncBatchSaturation   float64 `json:"fsync_batch_saturation"`
	MemoryHeadroomBytes    *uint64 `json:"memory_headroom_bytes"`
	P99AckMs               float64 `json:"p99_ack_ms"`
	JournalSeq             uint64  `json:"journal_seq"`
	ShippedSeq             *uint64 `json:"shipped_seq"`
}

// capacityBodyOf renders a Cell.Capacity reading into the wire shape /healthz and /metrics agree
// on, so there is exactly one place that decides the field names.
func capacityBodyOf(c Capacity) capacityBody {
	return capacityBody{
		IngressQueueDepthTotal: c.IngressQueueDepthTotal,
		FsyncBatchSaturation:   c.FsyncBatchSaturation,
		MemoryHeadroomBytes:    c.MemoryHeadroomBytes,
		P99AckMs:               c.P99AckMs,
		JournalSeq:             c.JournalSeq,
		ShippedSeq:             c.ShippedSeq,
	}
}

// engineProbeTimeout bounds the read round-trip: a wedged engine turns the check false instead of
// hanging the health endpoint, which is the difference between a load balancer draining the box
// and a load balancer timing out on it.
const engineProbeTimeout = 2 * time.Second

// NewHealth builds the handler; uptime counts from here, so build it once at process start and
// hand the same instance to every listener.
func NewHealth(c *Gateway) *Health {
	return &Health{cell: c, start: time.Now(), build: Build{
		SHA: "unknown", BuiltAt: "unknown", BehaviourVersion: engine.BehaviourVersion,
	}}
}

// SetBuild stamps the handler with what the binary was built from. It is a setter and not a
// NewHealth argument because every test and every other caller wants the honest default, and
// only the one place that has the linker's variables (cmd/clobberd) can fill it in.
func (h *Health) SetBuild(b Build) *Health {
	if b.SHA == "" {
		b.SHA = "unknown"
	}
	if b.BuiltAt == "" {
		b.BuiltAt = "unknown"
	}
	// Never the caller's to set: it belongs to the engine this binary links, not to the linker.
	b.BehaviourVersion = engine.BehaviourVersion
	h.build = b
	return h
}

// SetSlot names the gateway slot this process is (CLO-157: clobber-gateway@a or @b), which
// the deploy reads next to writer to learn which slot holds the journal. Empty on a box with
// one gateway unit, and the field is then absent.
func (h *Health) SetSlot(slot string) *Health {
	h.slot = slot
	return h
}

// SetSmokeAddr names the standby's own read-only listener (CLO-167: -smoke-listen), served
// before this slot ever accepts on the shared sockets. Empty once the smoke has passed and the
// listener is closed, or on a process that never had one (the active slot, a cell with no
// -smoke-listen): the field is then absent, not a stale address nobody answers on any more.
func (h *Health) SetSmokeAddr(addr string) *Health {
	h.smokeAddr = addr
	return h
}

// Handler answers GET /healthz: 200 when everything holds, 503 with the same shape when anything
// fails, so a caller reads which subsystem failed from the booleans, never from prose.
func (h *Health) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		engineOK, journalOK := h.cell.Health(engineProbeTimeout)
		halted, _, _ := h.cell.Halted()
		body := struct {
			Status  string `json:"status"`
			Engine  bool   `json:"engine"`
			Journal bool   `json:"journal"`
			Halted  bool   `json:"halted"`
			// EngineConnected is whether this gateway holds a live connection to its engine
			// process right now, with no round trip: engine says the engine answered a ping
			// inside the probe timeout, this says the door has something behind it at all.
			// The two differ during an engine restart (false, false) and under a slow engine
			// (true, false).
			EngineConnected bool `json:"engine_connected"`
			// EngineSocket is the socket path the gateway's engine link dials right now: the
			// active slot (CLO-142). Absent when the engine runs in this process.
			EngineSocket string `json:"engine_socket,omitempty"`
			// GatewaySlot and Writer are the two slot gateway's (CLO-157): which slot this
			// process is, and whether it holds the journal (active), waits for it (standby)
			// or gave up waiting (stood_down). Writer is absent when the engine runs in this
			// process, where there is only ever one writer.
			GatewaySlot string `json:"gateway_slot,omitempty"`
			Writer      string `json:"writer,omitempty"`
			// SmokeAddr is this standby's own read-only listener (CLO-167), while it is up:
			// what the deploy script curls its smoke checks against, and how it knows this
			// slot is ready to be checked at all before it ever accepts on the shared sockets.
			SmokeAddr string       `json:"smoke_addr,omitempty"`
			UptimeS   int64        `json:"uptime_s"`
			Build     Build        `json:"build"`
			Capacity  capacityBody `json:"capacity"`
		}{
			Status:          "ok",
			Engine:          engineOK,
			Journal:         journalOK,
			Halted:          halted,
			EngineConnected: h.cell.Connected(),
			EngineSocket:    h.cell.EngineSocket(),
			GatewaySlot:     h.slot,
			SmokeAddr:       h.smokeAddr,
			UptimeS:         int64(time.Since(h.start).Seconds()),
			Build:           h.build,
			Capacity:        capacityBodyOf(h.cell.Capacity()),
		}
		if h.cell.LocalCell() == nil {
			body.Writer = h.cell.Writer()
		}
		status := http.StatusOK
		switch {
		case !engineOK || !journalOK:
			body.Status = "unavailable"
			status = http.StatusServiceUnavailable
		case halted:
			// Engine and journal are both fine, admin traffic and reads still work: this is not
			// "unavailable", it is the sticky invariant halt (T20, KNOWN-ISSUES 4) refusing
			// trading only. Still a 503, because the thing most callers of this endpoint care
			// about, can this cell take my order, is no.
			body.Status = "halted"
			status = http.StatusServiceUnavailable
		}
		WriteJSON(w, status, body)
	}
}
