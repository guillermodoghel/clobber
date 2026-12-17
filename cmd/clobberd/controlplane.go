package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/clobberhq/clobber/controlplane"
	"github.com/clobberhq/clobber/internal/clog"
)

// cpDrainTimeout bounds how long -mode controlplane waits for in-flight requests on SIGTERM
// before giving up, same discipline as drainTimeout for the cell listener, sized down: the
// control plane's own handlers do no journaled write in this card, so there is nothing slow to
// wait for.
const cpDrainTimeout = 10 * time.Second

// cpMigrationSchedulerInterval is how often StartMigrationScheduler rechecks scheduled ("when:
// window") migrations for an open maintenance window (W8-B7): frequent enough that a window's
// open is noticed within a minute, cheap enough not to matter against a store read.
const cpMigrationSchedulerInterval = 30 * time.Second

// runControlPlane assembles and serves controlplane.Server until SIGTERM or SIGINT. Everything
// cell-shaped in config (journal, listen, admin, feed, ship, dsn/pg-schema for the projection)
// is ignored in this mode; only the cp-* flags and their CLOBBER_CP_* environment fallbacks
// matter (W5-B1).
func runControlPlane(cfg config) error {
	logOpts, err := clog.ParseOptions(logSpecOf(cfg))
	if err != nil {
		return err
	}
	lg := clog.New(cfg.stderr, logOpts).Str("version", version)
	controlplane.SetLogger(lg)
	lg = lg.Component("clobberd-controlplane")

	dsn := cfg.cpDSN
	if dsn == "" {
		dsn = os.Getenv("CLOBBER_CP_DSN")
	}
	dashboardToken := cfg.cpTokenDashboard
	if dashboardToken == "" {
		dashboardToken = os.Getenv("CLOBBER_CP_TOKEN_DASHBOARD")
	}
	routerToken := cfg.cpTokenRouter
	if routerToken == "" {
		routerToken = os.Getenv("CLOBBER_CP_TOKEN_ROUTER")
	}
	signingKeyPath := cfg.cpSigningKey
	if signingKeyPath == "" {
		signingKeyPath = os.Getenv("CLOBBER_CP_SIGNING_KEY_FILE")
	}

	if dashboardToken == "" {
		return fmt.Errorf("-mode controlplane requires -cp-token-dashboard or CLOBBER_CP_TOKEN_DASHBOARD: " +
			"an unauthenticated control plane must be impossible")
	}
	if routerToken == "" {
		return fmt.Errorf("-mode controlplane requires -cp-token-router or CLOBBER_CP_TOKEN_ROUTER: " +
			"an unauthenticated control plane must be impossible")
	}
	if signingKeyPath == "" {
		return fmt.Errorf("-mode controlplane requires -cp-signing-key or CLOBBER_CP_SIGNING_KEY_FILE: " +
			"a path to a file holding a hex ed25519 seed")
	}
	signingKey, err := loadCPSigningKey(signingKeyPath)
	if err != nil {
		return err
	}

	rebalanceMode := cfg.cpRebalance
	if rebalanceMode == "" {
		rebalanceMode = os.Getenv("CLOBBER_CP_REBALANCE")
	}
	if rebalanceMode == "" {
		rebalanceMode = string(controlplane.RebalanceShadow)
	}
	if rebalanceMode != string(controlplane.RebalanceShadow) && rebalanceMode != string(controlplane.RebalanceExecute) {
		return fmt.Errorf("-cp-rebalance/CLOBBER_CP_REBALANCE must be %q or %q, got %q",
			controlplane.RebalanceShadow, controlplane.RebalanceExecute, rebalanceMode)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bootAt := time.Now()
	up := cpBootRoutine(lg).Start("start")
	up.Announce("the control plane alone, %d steps to serving", cpBootSteps)
	var down *clog.Run
	stopAt := time.Now()
	defer func() {
		down.Send(down.Done().Float64("duration_ms", clog.MS(time.Since(stopAt))), "control plane stopped")
	}()

	var store controlplane.Store
	up.Next("store")
	if dsn == "" {
		up.Send(up.Info(), "no -cp-dsn/CLOBBER_CP_DSN set, using the in-memory control plane store")
		store = controlplane.NewMemStore()
	} else {
		pg, err := controlplane.OpenPG(ctx, dsn)
		if err != nil {
			return fmt.Errorf("opening the control plane store: %w", err)
		}
		up.Send(up.Info(), "control plane store on Postgres, schema \"controlplane\"")
		store = pg
	}
	defer store.Close()

	stamp := buildStamp()
	srv, err := controlplane.NewServer(store, dashboardToken, routerToken, signingKey,
		controlplane.WithRebalanceMode(controlplane.RebalanceMode(rebalanceMode)),
		controlplane.WithBuild(controlplane.Build{SHA: stamp.SHA, BuiltAt: stamp.BuiltAt, Dirty: stamp.Dirty}))
	if err != nil {
		return fmt.Errorf("building the control plane server: %w", err)
	}
	srv.StartScraper(ctx)
	// The migration scheduler (W7-B6) runs scheduled ("when: window") migrations once their
	// tenant's maintenance window opens; the rebalancer (W8-B7) is what actually creates those
	// in execute mode, so both start together, next to the scraper.
	srv.StartMigrationScheduler(ctx, cpMigrationSchedulerInterval)
	srv.StartRebalancer(ctx)
	up.Next("loops")
	up.Send(up.Info().Str("mode", rebalanceMode).
		Float64("migrations_ms", clog.MS(cpMigrationSchedulerInterval)), "rebalancer started")

	ln, err := net.Listen("tcp", cfg.cpListen)
	if err != nil {
		return fmt.Errorf("listening on -cp-listen %s: %w", cfg.cpListen, err)
	}
	httpSrv := &http.Server{Handler: srv}

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()
	up.Send(up.Done().Str("addr", ln.Addr().String()), "control plane on")

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)

	select {
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("control plane server: %w", err)
		}
		return nil
	case sig := <-stop:
		stopAt = time.Now()
		trigger := signalTrigger(sig)
		down = cpDrainRoutine(lg).Start(trigger, clog.F("uptime_ms", clog.MS(time.Since(bootAt))))
		down.Announce("%s, %s budget, draining the control plane", strings.ToUpper(trigger), cpDrainTimeout)
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), cpDrainTimeout)
		defer shutdownCancel()
		down.Next("listeners")
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			down.Fail(err, "draining the control plane")
			return fmt.Errorf("draining the control plane: %w", err)
		}
		down.Send(down.Info(), "control plane listeners drained")
		return nil
	}
}

// loadCPSigningKey reads a hex ed25519 seed (32 bytes, 64 hex characters) from path and returns
// the derived private key. A private key never rides a flag, only a file, same discipline as
// loadAttestKey.
func loadCPSigningKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the control plane signing key: %w", err)
	}
	raw := strings.TrimSpace(string(b))
	seed, err := hex.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("the control plane signing key must be hex: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("the control plane signing key is %d bytes, want %d (an ed25519 seed)", len(seed), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
