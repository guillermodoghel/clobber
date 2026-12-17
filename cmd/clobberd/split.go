package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/boundary"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/journal"
)

// The split cell (CLO-133, docs/gateway-engine-split.md): one binary, two more modes.
//
//	clobberd -mode engine   the engine half: the state, the socket the gateway sends journaled
//	                        commands to, the snapshots, a loopback healthz. Deployed first.
//	clobberd -mode gateway  the writer half: the journal, the listeners, the projection, the
//	                        shipper, everything a customer touches. run() with no local engine:
//	                        it dials the socket instead of starting a Cell of its own.
//
// -mode cell (the default) is both halves in one process, linked by a socket pair speaking the
// same protocol, which is what tests, -all-in-one and a box not yet cut over run.

// engineSocketPath is where the engine listens: -engine-socket, or engine.sock under the
// journal directory, which both processes already share. One path per engine slot: the
// template units pass engine-a.sock and engine-b.sock (CLO-142).
func engineSocketPath(cfg config) string {
	return engineSocketPaths(cfg)[0]
}

// engineSocketPaths is what the gateway dials: -engine-socket as a comma separated list, the
// slots of the box in the order to try them; the default is the single engine.sock. The
// gateway holds one open and rotates to the next when it does not answer, so it finds the
// active slot after its own restart with nothing written down (gateway.Connect).
func engineSocketPaths(cfg config) []string {
	if cfg.engineSocket == "" {
		return []string{filepath.Join(cfg.journalDir, "engine.sock")}
	}
	var out []string
	for _, s := range strings.Split(cfg.engineSocket, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return []string{filepath.Join(cfg.journalDir, "engine.sock")}
	}
	return out
}

// engineBootSteps is the engine half coming up, in the order runEngine reaches them:
//
//	1 recover     the newest snapshot, then the journal's tail read without touching it, and
//	              from there the follower: this slot is warm until a gateway promotes it
//	2 snapshots   the snapshot cadence, armed: it starts at promotion
//	3 socket      the boundary server on the socket the gateway dials
//	4 runtime     the Go runtime family and the metrics push, no agent on the box
//	5 serving     the loopback healthz is up
const engineBootSteps = 5

// engineDrainSteps is the engine half going down:
//
//	1 socket    stop accepting, finish the record in hand on every connection
//	2 snapshot  the shutdown snapshot and the engine goroutine's exit
//	3 done      the process is stopping, with what the whole stop cost
const engineDrainSteps = 3

func engineBootRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:  "boot",
		Steps: engineBootSteps,
		Mark:  "🚀",
		Glyphs: map[string]string{
			"recover":   "🧭",
			"snapshots": "📸",
			"socket":    "🔌",
			"runtime":   "📈",
		},
		Log: lg,
	}
}

func engineDrainRoutine(lg clog.Logger) *clog.Routine {
	return &clog.Routine{
		Name:  "drain",
		Steps: engineDrainSteps,
		Mark:  "🛑",
		Glyphs: map[string]string{
			"socket":   "🔌",
			"snapshot": "💾",
		},
		Log: lg,
	}
}

// runEngine assembles the engine half and serves it until SIGTERM or SIGINT, then stops the
// boundary server between records, writes the shutdown snapshot and returns. A nil return is
// the polite exit 0 systemd expects.
func runEngine(cfg config) error {
	if cfg.stderr == nil {
		cfg.stderr = os.Stderr
	}
	if cfg.journalDir == "" {
		return fmt.Errorf("-mode engine requires -journal")
	}
	logOpts, err := clog.ParseOptions(logSpecOf(cfg))
	if err != nil {
		return err
	}
	lg := clog.New(cfg.stderr, logOpts).Str("cell_id", cfg.cellID).Str("version", version).Str("process", "engine")
	journal.SetLogger(lg)
	lg = lg.Component("clobber-engine")

	var drain *clog.Run
	stopStart := time.Now()
	defer func() {
		drain.Send(drain.Done().Float64("duration_ms", clog.MS(time.Since(stopStart))), "clobber-engine stopped")
	}()

	closeTO := closeTimeout
	if cfg.closeTimeout > 0 {
		closeTO = cfg.closeTimeout
	}

	bootAt := time.Now()
	bootRun := engineBootRoutine(lg).Start("start", clog.F("dir", cfg.journalDir))
	bootRun.Announce("clobber-engine %s, journal %s, %d steps before it serves", version, cfg.journalDir, engineBootSteps)
	if err := os.MkdirAll(cfg.journalDir, 0o755); err != nil {
		return err
	}
	boot, err := journal.Inspect(cfg.journalDir)
	if err != nil {
		return err
	}
	boot.Log()
	// Orphan snapshot temps are this process's to clean: it is the one that writes snapshots,
	// and a gateway sweeping them could delete the one this engine is mid-write on.
	if _, err := journal.SweepTemps(cfg.journalDir); err != nil {
		return err
	}

	recoverStart := time.Now()
	cell, err := gateway.NewCell(cfg.journalDir)
	if err != nil {
		return err
	}
	gateway.RegisterProcessGauges(cell.Metrics())
	closer := newCellCloser(cell)
	defer closer.start()
	applied, _ := cell.Applied()
	bootRun.Next("recover")
	bootRun.Send(bootRun.Info().Str("dir", cfg.journalDir).
		Uint64("seq", applied).
		Uint64("journal_seq", boot.JournalSeq).
		Uint64("snapshot_seq", boot.Snapshot.Seq).
		Bool("unclean", boot.Unclean()).
		Float64("duration_ms", clog.MS(time.Since(recoverStart))),
		"engine recovered")
	cell.Metrics().AddGauge("clobber_snapshot_age_seconds",
		"Age in seconds of the newest snapshot on disk. No sample means this cell has never written one.",
		func() []gateway.Sample {
			info, ok, err := journal.LatestSnapshotInfo(cfg.journalDir)
			if err != nil || !ok {
				return nil
			}
			return []gateway.Sample{{Value: time.Since(info.ModTime).Seconds()}}
		})
	cell.Metrics().AddGauge("clobber_snapshot_seq",
		"Sequence the newest snapshot on disk reflects. Against clobber_journal_seq it is how much replay a restart costs.",
		func() []gateway.Sample {
			info, ok, err := journal.LatestSnapshotInfo(cfg.journalDir)
			if err != nil || !ok {
				return nil
			}
			return []gateway.Sample{{Value: float64(info.Seq)}}
		})

	// Tracing and the runtime family: the same exporter shape as run(), under its own service
	// name, so the vendor's runtime page shows this process's heap, which is the one that
	// holds the state.
	var tracer *otlp.Tracer
	var trCancel context.CancelFunc
	var trDone chan struct{}
	rate := traceSampleOf(cfg)
	if rate > 0 && os.Getenv("CLOBBER_NEWRELIC_LICENSE_KEY") == "" {
		return fmt.Errorf("tracing needs CLOBBER_NEWRELIC_LICENSE_KEY: a sample rate with nowhere to send spans is a misconfiguration, not a quiet default")
	}
	if key := os.Getenv("CLOBBER_NEWRELIC_LICENSE_KEY"); key != "" {
		host, _ := os.Hostname()
		resource := []otlp.Attr{
			otlp.String("service.name", "clobber-engine"),
			otlp.String("service.instance.id", cfg.cellID),
			otlp.String("service.version", version),
			otlp.String("host.name", host),
			otlp.String("cell", cfg.cellID),
			otlp.String("process", "engine"),
			otlp.String("telemetry.sdk.language", "go"),
			otlp.String("telemetry.sdk.name", "opentelemetry"),
		}
		for _, t := range strings.Split(tagsEnv(), ",") {
			if k, v, ok := strings.Cut(strings.TrimSpace(t), ":"); ok && k == "env" {
				resource = append(resource, otlp.String("deployment.environment", v),
					otlp.String("deployment.environment.name", v))
			}
		}
		exporter := otlp.NewRelicExporter(key, os.Getenv("CLOBBER_NEWRELIC_REGION"), resource)
		if u := os.Getenv("CLOBBER_OTLP_TRACES_URL"); u != "" {
			exporter.Endpoint = u
		}
		if u := os.Getenv("CLOBBER_OTLP_METRICS_URL"); u != "" {
			exporter.MetricsEndpoint = u
		}
		exporter.Logf = lg.Component("traces").Logf(clog.LevelWarn)
		var trCtx context.Context
		trCtx, trCancel = context.WithCancel(context.Background())
		defer trCancel()
		trDone = make(chan struct{})
		go func() {
			defer close(trDone)
			exporter.Run(trCtx)
		}()
		if rate > 0 {
			tracer = otlp.New(rate, exporter)
		}
		runtimeFailures := new(atomic.Uint64)
		cell.Metrics().AddGauge("clobber_runtime_export_failures",
			"Go runtime metric posts the intake refused or that failed to reach it, lifetime.",
			func() []gateway.Sample {
				return []gateway.Sample{{Value: float64(runtimeFailures.Load())}}
			})
		warn := lg.Component("runtime").Logf(clog.LevelWarn)
		go runtimeMetrics(trCtx, exporter, runtimeEvery, nil, func(err error) {
			if n := runtimeFailures.Add(1); n == 1 || n%20 == 0 {
				warn("runtime metric export failed (%d in a row or every 20th): %v", n, err)
			}
		})
	}

	// The snapshot cadence, armed here and started at promotion: only the active slot
	// snapshots and prunes (CLO-142), and a slot is active once a gateway has promoted it
	// through the connect ritual (or, for a gateway older than the read, fed it a command).
	// Local retention only when nobody ships: a bucket means a shipper, in the gateway
	// process, and the shipper is the only thing that knows what the bucket already holds, so
	// it owns the deleting (Cell.SetLocalSnapshotRetention).
	localSnapshots := 0
	if cfg.shipBucket == "" {
		localSnapshots = journal.KeepSnapshots
		cell.SetLocalSnapshotRetention(localSnapshots)
	}
	snapLog := lg.Component("snapshot")
	cell.SetOnPromote(func() {
		cell.StartSnapshotter(tracer, func(err error) {
			lg.Error().Err(err).Msg("snapshot: the cadence could not write one")
		})
		if localSnapshots > 0 {
			snapLog.Info().Int("keep_snapshots", localSnapshots).
				Msg("promoted: this slot is the active engine; snapshot cadence on, no ship bucket, so it prunes its own and keeps the newest")
		} else {
			snapLog.Info().Msg("promoted: this slot is the active engine; snapshot cadence on, the gateway's shipper owns the pruning")
		}
	})
	// Warm until promoted: the follower keeps the state at the journal's tail while another
	// slot serves the gateway, so a handover costs the last few commands and not the restore.
	if err := cell.Follow(func(err error) {
		lg.Error().Err(err).Msg("follower: the journal could not be read further; this slot cannot catch up and a handover to it will fail")
	}); err != nil {
		return err
	}
	bootRun.Next("snapshots")
	bootRun.Send(bootRun.Info().Uint64("seq", applied).Bool("ship_bucket", cfg.shipBucket != ""),
		"warm: following the journal from seq %d until a gateway promotes this slot, which is when the snapshot cadence starts", applied)

	// The boundary server: the socket the gateway dials. Installed before the signal handler
	// only in the sense that nothing arrives on it until a gateway connects.
	var stop chan os.Signal
	if cfg.extStop == nil {
		stop = make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(stop)
	}
	sockPath := engineSocketPath(cfg)
	ln, err := boundary.ListenUnix(sockPath)
	if err != nil {
		return fmt.Errorf("engine socket: %w", err)
	}
	defer ln.Close()
	srv := boundary.NewServer(cell)
	serveErr := make(chan error, 2)
	go func() { serveErr <- srv.Serve(ln) }()
	bootRun.Next("socket")
	bootRun.Send(bootRun.Info().Str("socket", sockPath), "boundary server on, the gateway dials here")

	// The metrics push, this process's own registry under its own process tag.
	if key := os.Getenv("CLOBBER_NEWRELIC_LICENSE_KEY"); key != "" {
		metricTags := []string{"cell:" + cfg.cellID, "process:engine"}
		for _, t := range strings.Split(tagsEnv(), ",") {
			if t = strings.TrimSpace(t); t != "" {
				metricTags = append(metricTags, t)
			}
		}
		push := gateway.NewNewRelic(cell.Metrics(), key, os.Getenv("CLOBBER_NEWRELIC_REGION"), metricTags)
		push.Log = lg.Component("newrelic")
		pushCtx, pushCancel := context.WithCancel(context.Background())
		pushDone := make(chan struct{})
		go func() {
			defer close(pushDone)
			push.Run(pushCtx)
		}()
		defer func() {
			pushCancel()
			<-pushDone
		}()
		bootRun.Next("runtime")
		bootRun.Send(bootRun.Info().Str("endpoint", push.Endpoint).Strs("tags", metricTags), "newrelic export on")
	} else {
		bootRun.Skip("runtime")
	}

	// The loopback healthz, and /metrics behind the operator token when one is configured.
	health := engineHealth(cell, sockPath, bootAt)
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", health)
	if token := os.Getenv("CLOBBER_ADMIN_TOKEN"); token != "" {
		mux.Handle("/metrics", withBearer(token, cell.MetricsHandler()))
	}
	healthLn, err := net.Listen("tcp", cfg.engineListen)
	if err != nil {
		return err
	}
	defer healthLn.Close()
	healthHTTP := &http.Server{Handler: mux}
	go func() { serveErr <- healthHTTP.Serve(healthLn) }()
	bootRun.Send(bootRun.Done().Str("addr", healthLn.Addr().String()).Str("socket", sockPath), "serving")
	if cfg.onEngineReady != nil {
		cfg.onEngineReady(healthLn.Addr(), sockPath)
	}

	dr := engineDrainRoutine(lg)
	select {
	case sig := <-stop:
		stopStart = time.Now()
		trigger := signalTrigger(sig)
		drain = dr.Start(trigger, clog.F("uptime_ms", clog.MS(time.Since(bootAt))))
		drain.Announce("%s, draining: the record in hand finishes, then the shutdown snapshot", strings.ToUpper(trigger))
	case <-cfg.extStop:
		stopStart = time.Now()
		drain = dr.Start("external", clog.F("uptime_ms", clog.MS(time.Since(bootAt))))
		drain.Announce("the parent process asked for it, draining (external stop)")
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		stopStart = time.Now()
		drain = dr.Start("listener_closed", clog.F("uptime_ms", clog.MS(time.Since(bootAt))))
		drain.Announce("a listener stopped serving on its own, draining")
	}

	closeStart := time.Now()
	drain.Next("socket")
	// Between records: every connection's loop finishes the command it read (events and ack
	// out) and returns; what the gateway had written and this side never read is the
	// gateway's to resend on the next connection.
	srv.Shutdown(drainTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	_ = healthHTTP.Shutdown(ctx)
	atDrain, _ := cell.Applied()
	drain.Send(drain.Info().Uint64("seq", atDrain).Float64("duration_ms", clog.MS(time.Since(closeStart))),
		"socket drained, writing the shutdown snapshot")
	drain.Next("snapshot")
	if _, ok := closer.wait(closeTO); !ok {
		drain.Send(drain.Warn().Str("phase", "snapshot").Uint64("seq", atDrain).
			Float64("timeout_ms", clog.MS(closeTO)),
			"stop: phase deadline exceeded, exiting without waiting further")
		return fmt.Errorf("stop: phase %q exceeded its %s deadline", "snapshot", closeTO)
	}
	drain.Send(drain.Info().Uint64("seq", atDrain).Float64("duration_ms", clog.MS(time.Since(closeStart))),
		"drained, snapshot written, engine stopped")
	if trCancel != nil {
		trCancel()
		<-trDone
	}
	return nil
}

// cellCloser is stopCloser for the engine half: Cell.Close in the background at most once,
// waited on with a deadline. Same reasoning as stopCloser (KNOWN-ISSUES 16).
type cellCloser struct {
	cell   *gateway.Cell
	once   chan struct{}
	doneCh chan struct{}
	err    error
}

func newCellCloser(cell *gateway.Cell) *cellCloser {
	return &cellCloser{cell: cell, once: make(chan struct{}, 1), doneCh: make(chan struct{})}
}

func (s *cellCloser) start() {
	select {
	case s.once <- struct{}{}:
		go func() {
			s.err = s.cell.Close()
			close(s.doneCh)
		}()
	default:
	}
}

func (s *cellCloser) wait(timeout time.Duration) (err error, ok bool) {
	s.start()
	select {
	case <-s.doneCh:
		return s.err, true
	case <-time.After(timeout):
		return nil, false
	}
}

// engineHealth answers the engine half's GET /healthz: whether the engine goroutine answers,
// the sticky halt, the applied position, the slot's role and the build. 503 when the engine
// does not answer or is halted, so a probe reads the verdict from the status code and the
// reason from the body. slot is "warm" (following the journal, no gateway has promoted it)
// or "active"; a warm slot whose follower stopped on a broken log says so in follow_error,
// and a handover to it will not arrive.
func engineHealth(cell *gateway.Cell, socket string, start time.Time) http.HandlerFunc {
	build := buildStamp()
	build.BehaviourVersion = engine.BehaviourVersion
	return func(w http.ResponseWriter, r *http.Request) {
		engineOK := cell.Health(2 * time.Second)
		halted, _, _ := cell.Halted()
		var applied uint64
		if engineOK {
			applied, _ = cell.Applied()
		}
		following, followErr := cell.Following()
		slot := "warm"
		if cell.Promoted() {
			slot = "active"
		}
		body := struct {
			Status       string        `json:"status"`
			Engine       bool          `json:"engine"`
			Halted       bool          `json:"halted"`
			Applied      uint64        `json:"applied"`
			Slot         string        `json:"slot"`
			Following    bool          `json:"following"`
			FollowError  string        `json:"follow_error,omitempty"`
			Snapshotting bool          `json:"snapshotting"`
			Socket       string        `json:"socket"`
			UptimeS      int64         `json:"uptime_s"`
			Build        gateway.Build `json:"build"`
		}{Status: "ok", Engine: engineOK, Halted: halted, Applied: applied,
			Slot: slot, Following: following, Snapshotting: cell.Snapshotting(), Socket: socket,
			UptimeS: int64(time.Since(start).Seconds()), Build: build}
		if followErr != nil {
			body.FollowError = followErr.Error()
		}
		status := http.StatusOK
		switch {
		case !engineOK:
			body.Status, status = "unavailable", http.StatusServiceUnavailable
		case halted:
			body.Status, status = "halted", http.StatusServiceUnavailable
		}
		gateway.WriteJSON(w, status, body)
	}
}

// withBearer gates a loopback handler behind the operator token, the same digest comparison
// the admin surface makes: hash the presented token, compare digests in constant time.
func withBearer(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		got := sha256.Sum256([]byte(strings.TrimPrefix(auth, "Bearer ")))
		if !strings.HasPrefix(auth, "Bearer ") || subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
