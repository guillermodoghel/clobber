// Command clobberd is the single Clobber binary: engine, journal, gateway and WS feed in one
// process, one process per cell.
//
// With -journal it serves the REST surface; without it, it reports its build identity, as it
// always has. The composition (journal, engine, submission path, key view) lives in
// gateway.Cell; main only wires flags to it.
//
// With -admin-listen it additionally serves the runtime admin surface (create tenants, mint and
// revoke keys) on a second listener, authenticated by an operator token from -admin-token or
// CLOBBER_ADMIN_TOKEN. No token, no start: an unauthenticated admin surface must be impossible.
//
// With CLOBBER_ATTEST_KEY (or CLOBBER_ATTEST_KEY_FILE) set, the admin surface also serves the
// Solada v2 cell attestation signer: it holds a cell ed25519 signing key and signs payout
// attestations it can confirm against the cell's own record of the fill. Unset, those routes are
// not served and behaviour is unchanged.
//
// SIGTERM is the polite shutdown systemd uses: stop accepting requests, let in-flight commands
// finish (bounded), close the journal cleanly, exit 0. SIGKILL safety is the journal's crash
// recovery, which needs no cooperation from here.
package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/engine"
	clberrors "github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/feed"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/otlp"
	"github.com/clobberhq/clobber/internal/ratelimit"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
	"github.com/clobberhq/clobber/journal/tape"
	"github.com/clobberhq/clobber/store"
)

// version is set at build time with -ldflags "-X main.version=...". It stays "dev" otherwise.
var version = "dev"

// buildSHA and buildTime are the commit this binary was linked from and when, set the same way:
// -ldflags "-X main.buildSHA=$(git rev-parse HEAD) -X main.buildTime=$(date -u +%FT%TZ)", which
// is what the Makefile and deploy/sandbox/README.md pass. They stay "unknown" for a plain
// go build, because a binary nobody stamped should say so rather than name a commit it may not
// be. /healthz publishes both, which is the only way anything can prove what a cell is running.
var (
	buildSHA  = "unknown"
	buildTime = "unknown"
	// artifactHash is deploy/artifact-hash.sh's answer for ./cmd/clobberd, stamped the same way.
	// It is what deploy/deploy-fleet.sh compares against to decide whether this unit needs
	// moving at all, and publishing it here is what makes that decision checkable from outside
	// the box rather than only from the manifest the deployer itself wrote.
	artifactHash = "unknown"
)

// buildStamp is what /healthz publishes. Dirty is not an ldflag: Go stamps vcs.modified into
// every build made from a repository, so it is the one field that cannot be wrong by omission.
func buildStamp() gateway.Build {
	b := gateway.Build{SHA: buildSHA, BuiltAt: buildTime, ArtifactHash: artifactHash}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.modified" {
				b.Dirty = s.Value == "true"
			}
		}
	}
	return b
}

// drainTimeout bounds how long SIGTERM waits for in-flight requests before giving up on the HTTP
// servers. The cell close after it waits for whatever was already journaled regardless: once a
// command is in the log it will be applied, drain or no drain.
const drainTimeout = 10 * time.Second

// handoffDrainTimeout bounds the listeners step of a drain that a writer handoff triggered,
// against drainTimeout's 10 s for a signal. The standby already accepts on the same sockets
// while this slot drains, so every millisecond this slot spends on its own connections is a
// write the standby is holding (CLO-186: 16.9 s held on sandbox-1, 118 5xx, a rollback). A
// request still in flight after this budget is one its client has most likely given up on
// (the load generator's timeout was 5 s and the router's is of that order), and its
// connection is closed outright, exactly what drainTimeout does at 10 s. It is not the bound
// on the whole release: what comes after (Gateway.Close's waits, the projector's stop) is
// timed and narrated, phase by phase, and a wait there is a wait on the engine's answer to a
// journaled command, which the release must not skip.
const handoffDrainTimeout = 2 * time.Second

// handoffWaitEvery is how often a standby still waiting for the journal says so, with how
// long it has waited and how many writes it is holding (CLO-186).
const handoffWaitEvery = time.Second

// closeTimeout, shipFlushTimeout and shipCloseGrace bound the two phases after the drain that
// KNOWN-ISSUES 16 found silent and unbounded: writing the shutdown snapshot and closing the
// journal (Cell.Close), and the shipper's final pass after it is told to stop. Split across the
// repo's real TimeoutStopSec (300s, deploy/sandbox/clobberd.service; DECISIONS 2026-08-26 raised
// it from 120s as the ops mitigation while this fix was pending) with margin, so even a phase
// that eats its whole budget still lets the process exit inside the unit timeout instead of
// getting SIGKILLed at it: drainTimeout(10) + closeTimeout(200) + shipCloseGrace(5) +
// shipFlushTimeout(60) = 275s, leaving 25s of headroom. shipCloseGrace is smaller: it only
// covers the rare case where the shipper's shutdown defer, not the drain path below, is the
// first to close the cell (an error before the server ever started serving); the drain path's
// own closeTimeout wait already covers the common case, and a second full wait there would
// double count the same budget.
const (
	closeTimeout     = 200 * time.Second
	shipFlushTimeout = 60 * time.Second
	shipCloseGrace   = 5 * time.Second
)

// stopCloser runs Cell.Close in the background at most once and lets callers wait for it with
// their own deadline. Close can block for as long as the shutdown snapshot needs (reading a
// swapped-out heap back through disk, KNOWN-ISSUES 16), and it is a sync.Once internally, so a
// second blocking call to it would just queue up behind the first and reintroduce exactly the
// hang this exists to avoid. wait never blocks past its timeout, even if the close it is
// watching is still running; that close keeps running in the background regardless, which costs
// nothing once the caller has moved on and the process is about to exit anyway.
type stopCloser struct {
	cell   *gateway.Gateway
	once   sync.Once
	doneCh chan struct{}
	err    error
}

func newStopCloser(cell *gateway.Gateway) *stopCloser {
	return &stopCloser{cell: cell, doneCh: make(chan struct{})}
}

// start kicks off Close in the background, at most once.
func (s *stopCloser) start() {
	s.once.Do(func() {
		go func() {
			s.err = s.cell.Close()
			close(s.doneCh)
		}()
	})
}

// wait starts Close if it has not started yet, then waits up to timeout for it to finish. ok is
// false if the deadline passed first.
func (s *stopCloser) wait(timeout time.Duration) (err error, ok bool) {
	s.start()
	select {
	case <-s.doneCh:
		return s.err, true
	case <-time.After(timeout):
		return nil, false
	}
}

// config is everything run needs, separated from flag parsing so tests can drive run directly.
type config struct {
	listen                 string
	adminListen            string
	feedListen             string
	routerListen           string
	genCellCA              bool
	genCellLeaf            bool
	leafOut                string
	certsDir               string
	certHosts              string
	journalDir             string
	bootstrap              string
	adminToken             string
	rateLimit              int
	rateBurst              int
	rateLimitTenant        int
	rateBurstTenant        int
	rateLimitAccount       int
	rateBurstAccount       int
	rateLimitOrders        int
	rateBurstOrders        int
	rateLimitOrdersTenant  int
	rateBurstOrdersTenant  int
	rateLimitOrdersAccount int
	rateBurstOrdersAccount int
	dsn                    string
	pgSchema               string
	projRetain             time.Duration
	projAccountRetain      time.Duration
	projMinutesRetain      time.Duration
	projHoursRetain        time.Duration
	cellID                 string
	shipBucket             string
	shipRegion             string
	shipPrefix             string
	restore                bool
	shadowDir              string
	shadowCadence          time.Duration
	dump                   bool
	dumpFrom               uint64
	meter                  bool
	meterMonth             string
	meterFrom              string
	meterTo                string
	meterTenant            string
	meterFormat            string
	meterRestore           bool
	logLevel               string
	traceSample            float64

	// mode selects what this process is: "cell" (default, everything above, both halves in
	// one process), "engine" or "gateway" (the two halves of a split cell, CLO-133, see
	// split.go), or "controlplane" (W5-B1), which ignores every cell flag and serves
	// controlplane.Server instead. See controlplane.go.
	mode string
	// engineSocket is the Unix socket the engine half listens on and the gateway half dials;
	// empty means engine.sock under -journal. engineListen is the engine half's loopback
	// healthz (and /metrics behind the operator token).
	engineSocket     string
	engineListen     string
	cpListen         string
	cpDSN            string
	cpTokenDashboard string
	cpTokenRouter    string
	cpSigningKey     string
	// cpRebalance selects the rebalancer's mode (W8-B7): "shadow" (default, propose only) or
	// "execute" (turn a proposal into a migration). Falls back to CLOBBER_CP_REBALANCE.
	cpRebalance string

	// allInOne selects the local dev / self-hosted demo packaging (W8-B8, docs/MILESTONES.md
	// "M5.2"): control plane, one cell and the router in a single process. See allinone.go.
	// -listen is the router's public address; -journal, -certs-dir and -bootstrap keep their
	// cell meanings, -cp-listen optionally exposes the in-process control plane.
	allInOne bool
	tlsCert  string
	tlsKey   string

	// onReady, when set, is called with the bound addresses once the listeners accept. Tests
	// bind :0 and learn their ports here; production leaves it nil. In -all-in-one, admin is
	// always nil: the address that matters there is the router's public listener, reported as
	// public.
	onReady func(public, admin net.Addr)
	// onFeedReady reports the feed listener's address, for the same reason.
	onFeedReady func(feed net.Addr)
	// onRouterReady reports the router-fed mTLS listener's address, for the same reason.
	onRouterReady func(router net.Addr)
	// onEngineReady reports the engine half's healthz address and socket path (-mode engine).
	onEngineReady func(health net.Addr, socket string)
	stdout        io.Writer
	stderr        io.Writer

	// shipStore, when set, is used as the shipping bucket instead of blob.NewS3(shipBucket,
	// shipRegion). Tests use it to inject an in-memory (or deliberately stuck) store without a
	// network.
	shipStore blob.Store
	// closeTimeout and shipFlushTimeout, when nonzero, override the package constants of the
	// same purpose. Tests shrink them so a deliberately wedged phase times out in milliseconds
	// instead of the production budget.
	closeTimeout     time.Duration
	shipFlushTimeout time.Duration

	// extStop, when set, replaces run's own SIGTERM/SIGINT handling: run drains when it is
	// closed instead of installing signal.Notify. -all-in-one uses this so it can drain its
	// three components in order from one signal handler at the top, instead of the cell racing
	// its own; cell mode leaves it nil and keeps its own signal handling exactly as before.
	extStop <-chan struct{}

	// gatewaySlot names this process's slot (clobber-gateway@a or @b, CLO-157) on its healthz
	// and in the handoff; gatewayHandoff is the handoff socket's path, gateway-handoff.sock
	// under -journal by default. handoffDeadline, when nonzero, bounds a standby's wait for
	// the journal instead of engineHold: tests shrink it.
	gatewaySlot     string
	gatewayHandoff  string
	handoffDeadline time.Duration

	// smokeListen, when set (mode gateway), is the address a standby serves its own read-only
	// listener on before it ever calls Accept on the shared sockets (CLO-167): it opens the
	// four shared listeners but does not serve them yet, serves the same public mux here
	// instead, and waits for smokeFile to appear before starting to accept on the shared
	// sockets and asking for the journal. Empty (the default) is the old behaviour: a standby
	// accepts on the shared sockets from its first millisecond, same as before this card.
	// smokeFile is the file it polls for; gateway-smoke.attach under -journal by default.
	// smokeSeconds, when nonzero, overrides CLOBBER_SMOKE_SECONDS (default 60s): tests shrink
	// it. onSmokeReady, when set, reports the smoke listener's address once it is up.
	smokeListen  string
	smokeFile    string
	smokeSeconds time.Duration
	onSmokeReady func(net.Addr)

	// listenFiles, when set, are the four listening sockets in gatewaySocketRoles' order,
	// handed in the way systemd hands them on fds 3 to 6 (listeners.go). Tests use it to run
	// two run()s on the same sockets one after the other, which is what a restart behind
	// clobber-gateway.socket is; production reads LISTEN_FDS instead.
	listenFiles []*os.File
}

func main() {
	cfg := config{stdout: os.Stdout, stderr: os.Stderr}
	flag.StringVar(&cfg.listen, "listen", ":8080", "address to serve the REST surface on")
	flag.StringVar(&cfg.adminListen, "admin-listen", "",
		"address to serve the admin surface on; off unless set, and requires an operator token")
	flag.StringVar(&cfg.feedListen, "feed-listen", "",
		"address to serve the WebSocket feed on (the contract's own feed hostname); off unless set")
	flag.StringVar(&cfg.routerListen, "router-listen", "",
		"address to serve the router-fed mTLS listener on (REST and WS feed on one port); off unless set")
	flag.BoolVar(&cfg.genCellCA, "gen-cell-ca", false,
		"write a cell CA plus a cell server cert and a router client cert into -certs-dir, then exit")
	flag.StringVar(&cfg.certsDir, "certs-dir", "",
		"directory -gen-cell-ca writes ca.crt/ca.key, cell.crt/cell.key, router.crt/router.key into; also where -router-listen reads ca.crt and cell.crt/cell.key from")
	flag.BoolVar(&cfg.genCellLeaf, "gen-cell-leaf", false,
		"issue one more cell server cert from the CA already in -certs-dir, into -leaf-out, then exit; the CA is read, never rewritten")
	flag.StringVar(&cfg.leafOut, "leaf-out", "",
		"directory -gen-cell-leaf writes cell.crt/cell.key plus a copy of ca.crt into; must not be -certs-dir")
	flag.StringVar(&cfg.certHosts, "cert-hosts", "",
		"comma separated extra SANs for the cell server cert, alongside localhost and 127.0.0.1 (-gen-cell-ca and -gen-cell-leaf)")
	flag.StringVar(&cfg.journalDir, "journal", "", "journal directory; required to serve")
	flag.StringVar(&cfg.bootstrap, "bootstrap", "", "tenant to mint a first admin key for at startup")
	flag.StringVar(&cfg.adminToken, "admin-token", "",
		"operator token for the admin surface; falls back to CLOBBER_ADMIN_TOKEN")
	flag.IntVar(&cfg.rateLimit, "rate-limit", 100,
		"edge rate limit per API key for the \"other\" request class (everything but the order path), sustained requests per second; 0 disables (the Dedicated unmetered case)")
	flag.IntVar(&cfg.rateBurst, "rate-burst", 200, "edge rate limit bucket depth (burst) per API key, \"other\" class")
	flag.IntVar(&cfg.rateLimitTenant, "rate-limit-tenant", ratelimit.Inherit,
		"edge rate limit per ENVIRONMENT for the \"other\" class, sustained requests per second; this is the one the price list sells, and minting a second API key does not raise it; defaults to -rate-limit")
	flag.IntVar(&cfg.rateBurstTenant, "rate-burst-tenant", ratelimit.Inherit,
		"edge rate limit bucket depth (burst) per environment, \"other\" class; defaults to -rate-burst")
	flag.IntVar(&cfg.rateLimitAccount, "rate-limit-account", 0,
		"edge rate limit per ACCOUNT for the \"other\" class, sustained requests per second; 0 (the default) leaves the account bucket off, which is a product call, not an oversight")
	flag.IntVar(&cfg.rateBurstAccount, "rate-burst-account", ratelimit.Inherit,
		"edge rate limit bucket depth (burst) per account, \"other\" class; ignored while -rate-limit-account is 0")
	flag.IntVar(&cfg.rateLimitOrders, "rate-limit-orders", ratelimit.DefaultOrdersRatePerSecond,
		"edge rate limit per API key for the ORDER path (place, cancel, batch, cancel_all), sustained requests per second; 0 disables (the Dedicated unmetered case); the contract deliberately gives this class the most room")
	flag.IntVar(&cfg.rateBurstOrders, "rate-burst-orders", ratelimit.DefaultOrdersRateBurst,
		"edge rate limit bucket depth (burst) per API key, orders class")
	flag.IntVar(&cfg.rateLimitOrdersTenant, "rate-limit-orders-tenant", ratelimit.Inherit,
		"edge rate limit per ENVIRONMENT for the orders class, sustained requests per second; defaults to -rate-limit-orders")
	flag.IntVar(&cfg.rateBurstOrdersTenant, "rate-burst-orders-tenant", ratelimit.Inherit,
		"edge rate limit bucket depth (burst) per environment, orders class; defaults to -rate-burst-orders")
	flag.IntVar(&cfg.rateLimitOrdersAccount, "rate-limit-orders-account", 0,
		"edge rate limit per ACCOUNT for the orders class, sustained requests per second; 0 (the default) leaves the account bucket off")
	flag.IntVar(&cfg.rateBurstOrdersAccount, "rate-burst-orders-account", ratelimit.Inherit,
		"edge rate limit bucket depth (burst) per account, orders class; ignored while -rate-limit-orders-account is 0")
	flag.StringVar(&cfg.dsn, "dsn", "",
		"Postgres DSN of the regional projection database; falls back to CLOBBER_DSN, off unless set")
	flag.StringVar(&cfg.pgSchema, "pg-schema", "",
		"Postgres schema for the projection's tables; falls back to CLOBBER_PG_SCHEMA. Needs a direct or session-pooled DSN, never a transaction pooler")
	flag.DurationVar(&cfg.projRetain, "projection-retention", 0,
		"trim projected history (trades, fills, ledger, terminal orders) older than this; falls back to CLOBBER_PROJECTION_RETENTION; 0 keeps everything")
	flag.DurationVar(&cfg.projAccountRetain, "projection-account-retention", 0,
		"shorter window for the account-scoped history (fills, ledger, terminal orders); trades keep -projection-retention so volume_24h stays honest; falls back to CLOBBER_PROJECTION_ACCOUNT_RETENTION; 0 means same as -projection-retention")
	flag.DurationVar(&cfg.projMinutesRetain, "projection-minutes-retention", 30*24*time.Hour,
		"window for market_minutes, M5.4's raw per market minute rollups; falls back to CLOBBER_PROJECTION_MINUTES_RETENTION; a minute is only ever trimmed once its hour has been rolled into market_hours")
	flag.DurationVar(&cfg.projHoursRetain, "projection-hours-retention", 395*24*time.Hour,
		"window for market_hours, M5.4's hourly rollups (13 months, what billing needs); falls back to CLOBBER_PROJECTION_HOURS_RETENTION")
	flag.StringVar(&cfg.cellID, "cell-id", "cell0",
		"this cell's name in the projection's progress table; unique per cell within a region")
	flag.StringVar(&cfg.shipBucket, "ship-bucket", "",
		"S3 bucket to ship journal segments and snapshots to; off unless set")
	flag.StringVar(&cfg.shipRegion, "ship-region", "us-east-1", "region of -ship-bucket")
	flag.StringVar(&cfg.shipPrefix, "ship-prefix", "",
		"key prefix inside -ship-bucket; defaults to cells/<cell-id>")
	flag.BoolVar(&cfg.restore, "restore", false,
		"restore the journal directory from -shadow-dir when set, else from -ship-bucket, and exit; refuses a non-empty -journal dir")
	flag.StringVar(&cfg.shadowDir, "shadow-dir", "",
		"directory of the journal's shadow copy, on a volume of this box that outlives the instance; a second shipper keeps it one cadence behind (CLO-190); off unless set")
	flag.DurationVar(&cfg.shadowCadence, "shadow-cadence", ship.ShadowCadence,
		"how often the shadow ships the active segment's new bytes")
	flag.BoolVar(&cfg.dump, "dump", false,
		"print the journal as JSON lines to stdout and exit: the disk first, then -ship-bucket when set, never the engine")
	flag.Uint64Var(&cfg.dumpFrom, "dump-from", 0, "sequence -dump starts at; 0 means the oldest readable")
	flag.BoolVar(&cfg.meter, "meter", false,
		"count the window's trades per tenant by replaying the journal, print the result and exit: the number the invoice reads")
	flag.StringVar(&cfg.meterMonth, "meter-month", "", "the UTC month -meter counts, as 2006-01")
	flag.StringVar(&cfg.meterFrom, "meter-from", "", "RFC3339 start of an arbitrary -meter window, with -meter-to")
	flag.StringVar(&cfg.meterTo, "meter-to", "", "RFC3339 end of an arbitrary -meter window, exclusive")
	flag.StringVar(&cfg.meterTenant, "meter-tenant", "", "report only this tenant; the replay is still whole, because state is")
	flag.StringVar(&cfg.meterFormat, "meter-format", "text", "text or json")
	flag.BoolVar(&cfg.meterRestore, "meter-restore", false,
		"pull the window out of -ship-bucket into -journal before counting; refuses a non-empty directory")
	flag.Float64Var(&cfg.traceSample, "trace-sample", -1,
		"fraction of requests traced, 0 to 1; falls back to CLOBBER_TRACE_SAMPLE; off unless set and the New Relic licence key is present")
	flag.StringVar(&cfg.logLevel, "log-level", "",
		"log verbosity: debug, info (default), warn or error, optionally with ,console for the human readable encoder; falls back to CLOBBER_LOG_LEVEL")
	flag.StringVar(&cfg.mode, "mode", "cell",
		"process mode: cell (default, everything above in one process), engine or gateway (the two halves of a split cell, CLO-133: the engine holds the state and the snapshots, the gateway holds the journal and every listener), or controlplane (W5-B1: cells, tenants, keys and the signed routing table)")
	flag.StringVar(&cfg.engineSocket, "engine-socket", "",
		"Unix socket the engine half listens on (mode engine), or the comma separated sockets of the box's engine slots the gateway half dials, first answering wins (mode gateway, CLO-142); defaults to engine.sock under -journal")
	flag.StringVar(&cfg.gatewaySlot, "gateway-slot", "",
		"this gateway slot's name (a or b, CLO-157), said on /healthz as gateway_slot and to the other slot in a handoff (mode gateway)")
	flag.StringVar(&cfg.gatewayHandoff, "gateway-handoff", "",
		"Unix socket the active gateway slot listens on for a standby, and a starting slot dials to ask for the journal (mode gateway, CLO-157); defaults to gateway-handoff.sock under -journal")
	flag.StringVar(&cfg.smokeListen, "smoke-listen", "",
		"address a standby (mode gateway) serves its own read-only listener on before it calls Accept on the shared sockets or asks for the journal (CLO-167); off unless set, meaningless for the slot that is active from the start")
	flag.StringVar(&cfg.smokeFile, "smoke-file", "",
		"file the deploy script touches to end a standby's smoke and let it take the shared sockets and the journal (mode gateway, CLO-167); defaults to gateway-smoke.attach under -journal")
	flag.StringVar(&cfg.engineListen, "engine-listen", "127.0.0.1:9091",
		"address the engine half serves its loopback /healthz on, and /metrics behind CLOBBER_ADMIN_TOKEN (mode engine)")
	flag.StringVar(&cfg.cpListen, "cp-listen", ":8090",
		"address the control plane HTTP surface listens on (mode controlplane)")
	flag.StringVar(&cfg.cpDSN, "cp-dsn", "",
		"Postgres DSN for the control plane's own \"controlplane\" schema (mode controlplane); empty uses the in-memory store, falls back to CLOBBER_CP_DSN")
	flag.StringVar(&cfg.cpTokenDashboard, "cp-token-dashboard", "",
		"bearer token for the dashboard audience, everything under /cp/v1 (mode controlplane); falls back to CLOBBER_CP_TOKEN_DASHBOARD")
	flag.StringVar(&cfg.cpTokenRouter, "cp-token-router", "",
		"bearer token for the router audience, GET /cp/v1/routing and /cp/v1/routing/pubkey only (mode controlplane); falls back to CLOBBER_CP_TOKEN_ROUTER")
	flag.StringVar(&cfg.cpSigningKey, "cp-signing-key", "",
		"path to a file holding a hex ed25519 seed the control plane signs routing tables with (mode controlplane); falls back to CLOBBER_CP_SIGNING_KEY_FILE")
	flag.StringVar(&cfg.cpRebalance, "cp-rebalance", "",
		"rebalancer mode (mode controlplane, W8-B7): shadow (default, propose only) or execute (turn a proposal into a migration); falls back to CLOBBER_CP_REBALANCE")
	flag.BoolVar(&cfg.allInOne, "all-in-one", false,
		"run the control plane, one cell and the router in this one process, for local dev and the self-hosted demo (W8-B8, docs/MILESTONES.md M5.2); -listen is the router's public address, -journal/-certs-dir/-bootstrap keep their cell meanings, -cp-listen optionally exposes the in-process control plane")
	flag.StringVar(&cfg.tlsCert, "tls-cert", "",
		"TLS certificate for -all-in-one's public listener; empty serves plain HTTP (must be set with -tls-key, or not at all)")
	flag.StringVar(&cfg.tlsKey, "tls-key", "", "TLS key matching -tls-cert")
	flag.Parse()

	if cfg.genCellCA || cfg.genCellLeaf {
		if cfg.genCellCA && cfg.genCellLeaf {
			fmt.Fprintln(cfg.stderr, "clobberd: -gen-cell-ca and -gen-cell-leaf are different jobs; pick one")
			os.Exit(1)
		}
		var hosts []string
		for _, h := range strings.Split(cfg.certHosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hosts = append(hosts, h)
			}
		}
		var err error
		if cfg.genCellCA {
			err = genCellCA(cfg.certsDir, hosts, cfg.stdout)
		} else {
			err = genCellLeaf(cfg.certsDir, cfg.leafOut, hosts, cfg.stdout)
		}
		if err != nil {
			fmt.Fprintln(cfg.stderr, "clobberd:", err)
			os.Exit(1)
		}
		return
	}

	if cfg.mode == "engine" {
		if err := runEngine(cfg); err != nil {
			opts, _ := clog.ParseOptions(logSpecOf(cfg))
			clog.New(os.Stderr, opts).Str("cell_id", cfg.cellID).Str("version", version).
				Component("clobber-engine").Error().Err(err).Msg("clobberd (engine) exited with an error")
			os.Exit(1)
		}
		return
	}

	if cfg.mode == "controlplane" {
		if err := runControlPlane(cfg); err != nil {
			opts, _ := clog.ParseOptions(logSpecOf(cfg))
			clog.New(os.Stderr, opts).Str("version", version).
				Component("clobberd").Error().Err(err).Msg("clobberd (controlplane) exited with an error")
			os.Exit(1)
		}
		return
	}

	if cfg.allInOne {
		if err := runAllInOne(cfg); err != nil {
			opts, _ := clog.ParseOptions(logSpecOf(cfg))
			clog.New(os.Stderr, opts).Str("version", version).
				Component("clobberd").Error().Err(err).Msg("clobberd (all-in-one) exited with an error")
			os.Exit(1)
		}
		return
	}

	if cfg.journalDir == "" {
		revision := "unknown"
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				if s.Key == "vcs.revision" {
					revision = s.Value
				}
			}
		}
		fmt.Fprintf(os.Stdout, "clobberd %s (%s)\n", version, revision)
		return
	}

	if err := run(cfg); err != nil {
		// The one line run cannot write for itself, because it has already returned. Error
		// level, so no configured floor can hide a cell that refused to start or fell over.
		opts, _ := clog.ParseOptions(logSpecOf(cfg))
		clog.New(os.Stderr, opts).Str("cell_id", cfg.cellID).Str("version", version).
			Component("clobberd").Error().Err(err).Msg("clobberd exited with an error")
		os.Exit(1)
	}
}

// processStart is when this binary began, not when the cell finished recovering: the runtime
// counters are cumulative from here, and a replay of seventeen million commands is part of what a
// reader of those counters wants included.
var processStart = time.Now()

// runtimeEvery is the Go runtime family's cadence, the same 60s the metrics push uses. Thirteen
// points a minute is about 19k a day, which is nothing against the account's budget, and the
// budget entry of 2026-08-31 is clear that the lever here is cadence rather than sampling.
const runtimeEvery = 60 * time.Second

// runtimeMetrics posts the Go runtime family until the context ends, starting with one reading
// immediately: a restart should draw a point rather than a gap, and waiting a minute to find out
// whether the export works at all is a minute of not knowing.
func runtimeMetrics(ctx context.Context, ex *otlp.Exporter, every time.Duration,
	httpDurations func() []otlp.Metric, onErr func(error)) {

	post := func() {
		now := time.Now()
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		// Two posts, because one post carries one instrumentation scope: the runtime family
		// claims the OpenTelemetry library's scope so the runtime page recognises it, and the
		// request histogram is ours and says so.
		if err := ex.PostMetrics(cctx, otlp.RuntimeScope, processStart, now,
			otlp.GoRuntime(processStart, now)); err != nil {
			if ctx.Err() == nil {
				onErr(err)
			}
		}
		if httpDurations != nil {
			if err := ex.PostMetrics(cctx, "", processStart, now, httpDurations()); err != nil {
				if ctx.Err() == nil {
					onErr(err)
				}
			}
		}
	}
	post()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			post()
		}
	}
}

// logSpecOf resolves the log spec: -log-level wins, then CLOBBER_LOG_LEVEL, then the default
// (JSON at info). One place, so main and run cannot disagree about how loud this process is.
func logSpecOf(cfg config) string {
	if cfg.logLevel != "" {
		return cfg.logLevel
	}
	return os.Getenv("CLOBBER_LOG_LEVEL")
}

// traceSampleOf resolves the tracing sample rate: the flag when given, else the environment,
// else zero (off). A value that does not parse is zero and a warning at startup would be
// nicer, but a rate is either set on purpose or not at all.
func traceSampleOf(cfg config) float64 {
	if cfg.traceSample >= 0 {
		return cfg.traceSample
	}
	if v := os.Getenv("CLOBBER_TRACE_SAMPLE"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return 0
}

// loadAttestKey resolves the cell attestation signing key (Solada v2), hex encoded: a 32-byte seed
// (64 hex chars) or a 64-byte private key (128 hex chars). It comes from CLOBBER_ATTEST_KEY
// directly, or from a file named by CLOBBER_ATTEST_KEY_FILE (which should be mode 0600), never a
// flag: a private key on a command line lands in ps and shell history. Neither set returns nil,
// nil, which leaves v2 off and the attestation routes unserved. It is loaded like the operator
// token, at the edge, and never journaled: this is a gateway secret, not engine state.
func loadAttestKey() ([]byte, error) {
	raw := strings.TrimSpace(os.Getenv("CLOBBER_ATTEST_KEY"))
	if path := os.Getenv("CLOBBER_ATTEST_KEY_FILE"); path != "" {
		if raw != "" {
			return nil, fmt.Errorf("set CLOBBER_ATTEST_KEY or CLOBBER_ATTEST_KEY_FILE, not both")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading CLOBBER_ATTEST_KEY_FILE: %w", err)
		}
		raw = strings.TrimSpace(string(b))
	}
	if raw == "" {
		return nil, nil
	}
	key, err := hex.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("the cell attestation key must be hex: %w", err)
	}
	return key, nil
}

// run assembles the cell and its listeners, serves until SIGTERM or SIGINT, drains, and returns.
// A nil return is the polite exit 0 systemd expects.
func run(cfg config) error {
	if cfg.stderr == nil {
		cfg.stderr = os.Stderr
	}
	// The log, before anything that could have something to say. One spec, from -log-level or
	// CLOBBER_LOG_LEVEL, and a typo in it is a startup error rather than a box that quietly
	// logs at a level nobody chose. cell_id and version ride every line, so a query never has
	// to guess which box or which build wrote one.
	logOpts, err := clog.ParseOptions(logSpecOf(cfg))
	if err != nil {
		return err
	}
	lg := clog.New(cfg.stderr, logOpts).Str("cell_id", cfg.cellID).Str("version", version)
	if cfg.mode == "gateway" {
		lg = lg.Str("process", "gateway")
	}
	journal.SetLogger(lg)
	ship.SetLogger(lg)
	lg = lg.Component("clobberd")

	// The stop, declared here and opened much further down, because three of the lines it is
	// made of are written by defers: a nil *clog.Run is a working no-op, so an early error
	// return narrates nothing rather than crashing. Registered FIRST, which makes it run LAST:
	// the shipper's final pass and the trace flush are defers too, and a closing line that
	// other defers still write after is not a closing line.
	var drain *clog.Run
	stopStart := time.Now()
	defer func() {
		drain.Send(drain.Done().Float64("duration_ms", clog.MS(time.Since(stopStart))),
			"clobberd stopped")
	}()

	if cfg.adminListen != "" && cfg.adminToken == "" {
		cfg.adminToken = os.Getenv("CLOBBER_ADMIN_TOKEN")
	}
	if cfg.adminListen != "" && cfg.adminToken == "" {
		return fmt.Errorf("-admin-listen requires an operator token via -admin-token or CLOBBER_ADMIN_TOKEN: " +
			"an unauthenticated admin surface must be impossible")
	}
	if cfg.shipPrefix == "" {
		cfg.shipPrefix = "cells/" + cfg.cellID
	}

	// Restore mode: pull the newest epoch out of the bucket into -journal and exit. Starting
	// is a separate decision, so a drill can inspect what came back before serving it.
	if cfg.restore {
		if cfg.shipBucket == "" && cfg.shadowDir == "" {
			return fmt.Errorf("-restore needs -ship-bucket or -shadow-dir")
		}
		if entries, err := os.ReadDir(cfg.journalDir); err == nil && len(entries) > 0 {
			return fmt.Errorf("-restore refuses the non-empty directory %s: restoring over a "+
				"cell's data is how a live journal gets clobbered", cfg.journalDir)
		}
		// The shadow wins when both are given: it is the nearer and the fresher copy (one
		// cadence of a second behind against five), and it is what a spare that attached the
		// dead box's volume restores from (CLO-191).
		var store blob.Store
		source := "bucket " + cfg.shipBucket
		if cfg.shadowDir != "" {
			fsStore, err := blob.NewFS(cfg.shadowDir)
			if err != nil {
				return err
			}
			store = blob.Traced(fsStore)
			source = "shadow " + fsStore.Root()
		} else {
			store = blob.Traced(blob.NewS3(cfg.shipBucket, cfg.shipRegion))
		}
		snapSeq, lastSeq, err := ship.Restore(context.Background(), store, cfg.shipPrefix, cfg.journalDir)
		if err != nil {
			return err
		}
		// The runbook's restore drill reads the two positions off this line; they are fields
		// now, which is also what lets a drill be checked by a script instead of by eye.
		lg.Info().Str("dir", cfg.journalDir).Str("source", source).
			Str("prefix", cfg.shipPrefix).Uint64("snapshot_seq", snapSeq).Uint64("seq", lastSeq).
			Msgf("restored the journal directory from the %s", source)
		return nil
	}

	// The bucket is one client for two readers: the shipper writes epochs, the tape reads them.
	var bucket blob.Store
	if cfg.shipStore != nil {
		bucket = blob.Traced(cfg.shipStore)
	} else if cfg.shipBucket != "" {
		bucket = blob.Traced(blob.NewS3(cfg.shipBucket, cfg.shipRegion))
	}

	// closeTO and shipFlushTO are the effective phase budgets: the package constants, unless a
	// test shrank them to exercise a deadline without waiting minutes for it.
	closeTO := closeTimeout
	if cfg.closeTimeout > 0 {
		closeTO = cfg.closeTimeout
	}
	shipFlushTO := shipFlushTimeout
	if cfg.shipFlushTimeout > 0 {
		shipFlushTO = cfg.shipFlushTimeout
	}

	// Dump mode: the tape to stdout, one JSON record per line, from the oldest readable
	// sequence (or -dump-from) to the live end. It opens no journal for writing and starts no
	// engine, so it is safe to run next to a serving cell, and it is how a restored directory
	// or an archived one gets read without a running clobberd.
	if cfg.dump {
		return dumpTape(cfg, bucket)
	}

	// Meter mode: replay the window and print what it counted, then exit. Same discipline as
	// dump (nothing opened for writing, no engine started, safe beside a serving cell), and the
	// exit status carries whether the directory could cover the window at all.
	if cfg.meter {
		return runMeter(cfg, bucket)
	}

	// Where this cell is coming from, said by the cell rather than inferred from systemd.
	// Inspect reads the directory without opening it, so an unclean start (a torn tail, or a
	// newest snapshot that does not cover the log) is named before recovery begins, with the
	// sequence the log held and the one recovery will stand on. KNOWN-ISSUES 16: three of four
	// stops one night were killed at the systemd timeout and only systemd said so.
	bootAt := time.Now()
	bootRun := bootRoutine(lg).Start("start", clog.F("dir", cfg.journalDir))
	bootRun.Announce("clobberd %s, journal %s, %d steps before it serves", version, cfg.journalDir, bootSteps)
	boot, err := journal.Inspect(cfg.journalDir)
	if err != nil {
		return err
	}
	// The gateway half owns the log and not the snapshots (the engine takes those on its
	// cadence), so a log past the newest snapshot is its every boot and only a torn tail is
	// an unclean one; without this every gateway deploy logged an unclean start at error.
	boot.WriterOnly = cfg.mode == "gateway"
	boot.Log()
	// Orphan .tmp files are the other half of a kill: a snapshot that was mid-write becomes
	// dead weight nothing will ever clean up. One deploy left a 413 MB orphan on a 25 GiB
	// volume and it was found by looking at the disk. Exactly one process owns this directory
	// at this point, which is what makes removing them safe; in -mode gateway the engine owns
	// the snapshots and sweeps them at its own start, and a gateway sweeping under a live
	// engine could delete the snapshot it is mid-write on.
	if cfg.mode != "gateway" {
		if _, err := journal.SweepTemps(cfg.journalDir); err != nil {
			return err
		}
	}

	recoverStart := time.Now()
	var cell *gateway.Gateway
	// standby is this process's attachment to the active gateway slot when there is one
	// (CLO-157): it dialed the handoff socket and somebody answered, so this process boots
	// as the standby and asks for the journal once its listeners accept. Nil means nobody
	// holds the journal: this process is the active slot from the start.
	var standby *gateway.HandoffClient
	handoffPath := gateway.HandoffSocketPath(cfg.gatewayHandoff, cfg.journalDir)
	if cfg.mode == "gateway" {
		standby, err = gateway.DialHandoff(handoffPath, cfg.gatewaySlot)
		if err != nil {
			return err
		}
		linkLog := lg.Component("engine-link").Logf(clog.LevelWarn)
		if standby != nil {
			// The active slot answered on the handoff socket: this process is the standby.
			// Everything but the journal, and every write held until the journal is handed
			// over (gateway/gateway_handoff.go).
			cell, err = gateway.Standby(cfg.journalDir, engineSocketPaths(cfg), linkLog)
		} else {
			// The engine is another process, deployed first: dial its socket, and refuse to
			// start without one (the door is never newer than what is behind it).
			cell, err = gateway.Connect(cfg.journalDir, engineSocketPaths(cfg), linkLog)
		}
	} else {
		cell, err = gateway.Open(cfg.journalDir)
	}
	if err != nil {
		return err
	}
	if standby != nil {
		defer standby.Close()
	}
	// smokeMode gates the two phases of CLO-167: with -smoke-listen set, a standby serves its
	// own read-only listener and does not call Accept on the shared sockets (nor ask for the
	// journal) until the deploy script touches the attach file. The slot that is active from
	// the start (standby == nil) is untouched: there is nothing for a smoke to protect it
	// from, it already holds the journal and every client the shared sockets can reach.
	smokeMode := cfg.mode == "gateway" && standby != nil && cfg.smokeListen != ""
	local := cell.LocalCell()
	// closer bounds every later call to cell.Close (the drain path below, and the shipping
	// defer's flush-before-cancel step) behind one shared attempt, so a stuck close cannot pile
	// up more than one blocking caller. This defer is only the safety net for a return before
	// either of those runs (an early setup error): it never blocks, so it cannot itself become
	// the hang.
	closer := newStopCloser(cell)
	defer closer.start()
	applied, _ := cell.Applied()
	bootRun.Next("recover")
	bootRun.Send(bootRun.Info().Str("dir", cfg.journalDir).
		Uint64("seq", applied).
		Uint64("journal_seq", boot.JournalSeq).
		Uint64("snapshot_seq", boot.Snapshot.Seq).
		Bool("unclean", boot.Unclean()).
		Str("writer", cell.Writer()).
		Float64("duration_ms", clog.MS(time.Since(recoverStart))),
		"cell recovered")
	// Recovery time is a function of how old the newest snapshot is: everything after it has
	// to be replayed. That makes its age a series, not a number somebody stats off the disk
	// during an incident.
	// What the disk holds, by kind of file, and what is left of the volume. Registered next to
	// the sequence gauges because they answer the other half of the same question: the log's
	// position, and the disk it sits on.
	registerStorageGauges(cell.Metrics(), cfg.journalDir)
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
	// Tracing: spans on the request path and, since T49, one root span per pass of every
	// background loop after the ack (shipping, the snapshotter, the projector, retention,
	// webhooks), each declaring its own APM service. Sampled at the edge, posted as OTLP/JSON
	// to New Relic's OTLP intake from inside the process, same shape as the metrics
	// push: no agent, no SDK, off unless the sample rate and the API key are both set.
	//
	// Built here, above every background loop that reads tracer, rather than at its old spot
	// near the bottom (T49): those loops start moments below and need tracer's final value,
	// nil or not, before they do. A nil tracer is a working no-op (see internal/otlp), so a
	// cell with tracing off pays one nil check per pass and nothing else. The flush defer
	// stays where the tracer used to be built, after the cell's Close in the shutdown drain
	// below, so the last acknowledged requests' and passes' spans still get flushed before the
	// exporter's goroutine stops.
	//
	// The same exporter carries the Go runtime family (internal/otlp/runtime.go), which is why
	// the block below is keyed on the licence key rather than on the sample rate: runtime
	// metrics have no sample rate to be zero, and a cell that turns tracing off should not
	// silently stop saying how its heap is doing. A rate with no key stays a startup error.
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
			otlp.String("service.name", "clobberd"),
			// service.instance.id is what the vendor's runtime page needs to tell two cells of
			// one service apart, and the cell id is exactly that identity here.
			otlp.String("service.instance.id", cfg.cellID),
			otlp.String("service.version", version),
			otlp.String("host.name", host),
			otlp.String("cell", cfg.cellID),
			otlp.String("process", processTag(cfg)),
			// What language this is, in the resource attribute the conventions define for it.
			// Not decoration: the vendor picks WHICH runtime page to render from
			// telemetry.sdk.language, so without it there is no Go runtime page to fill, however
			// much Go runtime data arrives.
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
		cell.Metrics().AddGauge("clobber_trace_spans_exported",
			"Spans the trace intake accepted, lifetime.",
			func() []gateway.Sample {
				n, _, _, _ := exporter.Stats()
				return []gateway.Sample{{Value: float64(n)}}
			})
		cell.Metrics().AddGauge("clobber_trace_spans_dropped",
			"Spans dropped at the exporter's queue because the intake was behind, lifetime.",
			func() []gateway.Sample {
				_, n, _, _ := exporter.Stats()
				return []gateway.Sample{{Value: float64(n)}}
			})
		cell.Metrics().AddGauge("clobber_trace_export_failures",
			"Trace posts the intake refused or that failed to reach it, lifetime.",
			func() []gateway.Sample {
				_, _, n, _ := exporter.Stats()
				return []gateway.Sample{{Value: float64(n)}}
			})
		var trCtx context.Context
		trCtx, trCancel = context.WithCancel(context.Background())
		// The shutdown path cancels this through the flush defer below, after the cell's
		// Close; this one is the early-return net (a listener that fails to bind between here
		// and there), and cancelling twice is a no-op.
		defer trCancel()
		trDone = make(chan struct{})
		go func() {
			defer close(trDone)
			exporter.Run(trCtx)
		}()
		if rate > 0 {
			tracer = otlp.New(rate, exporter)
			bootRun.Next("traces")
			bootRun.Send(bootRun.Info().Str("endpoint", exporter.Endpoint).Float64("sample", rate),
				"traces on")
		} else {
			bootRun.Skip("traces")
		}

		// The Go runtime family: goroutines, heap, GC, on the export cadence. It is what the
		// vendor's Go runtime page reads, and it is the only account of this process's memory
		// that does not come from the host underneath it.
		runtimeFailures := new(atomic.Uint64)
		cell.Metrics().AddGauge("clobber_runtime_export_failures",
			"Go runtime metric posts the intake refused or that failed to reach it, lifetime.",
			func() []gateway.Sample {
				return []gateway.Sample{{Value: float64(runtimeFailures.Load())}}
			})
		warn := lg.Component("runtime").Logf(clog.LevelWarn)
		go runtimeMetrics(trCtx, exporter, runtimeEvery, cell.Metrics().HTTPServerDurations, func(err error) {
			if n := runtimeFailures.Add(1); n == 1 || n%20 == 0 {
				warn("runtime metric export failed (%d in a row or every 20th): %v", n, err)
			}
		})
		bootRun.Next("runtime")
		bootRun.Send(bootRun.Info().Str("endpoint", exporter.MetricsEndpoint).
			Float64("interval_ms", clog.MS(runtimeEvery)), "go runtime metrics on")
	} else {
		bootRun.Skip("traces")
		bootRun.Skip("runtime")
	}

	// The snapshot cadence (10M commands or an hour, whichever first) runs for the cell's whole
	// life; the shutdown snapshot rides Close. A failing snapshot is an operator problem long
	// before it is a recovery problem, so it goes to the log the moment it happens.
	//
	// A cell with no bucket has no shipper, and the shipper is the only thing that deletes an old
	// snapshot: without the retention below, nothing ever does, and the volume fills silently
	// until the snapshotter itself starts failing (CLO-125, measured on the CLO-66 box: 21
	// snapshots, 28.6 GB, on a 30 GB disk). Snapshots are derived state and the log rebuilds
	// them, which is what makes keeping the newest two safe with no bucket at all. Segments are
	// the log itself and are never pruned without one.
	localSnapshots := 0
	if local == nil {
		// -mode gateway: the snapshots are the engine process's (split.go), not this one's.
		bootRun.Skip("snapshots")
	} else {
		if cfg.shipBucket == "" {
			localSnapshots = journal.KeepSnapshots
			local.SetLocalSnapshotRetention(localSnapshots)
		}
		local.StartSnapshotter(tracer, func(err error) {
			lg.Error().Err(err).Msg("snapshot: the cadence could not write one")
		})
		bootRun.Next("snapshots")
		if localSnapshots > 0 {
			bootRun.Send(bootRun.Info().Int("keep_snapshots", localSnapshots),
				"snapshot cadence on, a minute ticker decides when one is due; no ship bucket, so this cell prunes its own and keeps the newest %d",
				localSnapshots)
		} else {
			bootRun.Send(bootRun.Info(), "snapshot cadence on, a minute ticker decides when one is due")
		}
	}
	// The engine's clock: a Tick per tenant with a due deadline, once a second. Time enters as
	// a journaled command, never as a timer inside the engine. A standby starts it once it
	// holds the journal: a tick it cannot journal is a held write for nothing.
	startClock := func() {
		cell.StartTicker(time.Second, func(err error) {
			lg.Error().Err(err).Msg("tick: the engine clock could not journal a tick")
		})
	}
	if standby == nil {
		startClock()
		bootRun.Next("clock")
		bootRun.Send(bootRun.Info().Float64("interval_ms", clog.MS(time.Second)),
			"engine clock on, one journaled tick per tenant per interval")
	} else {
		bootRun.Skip("clock")
	}

	// The bootstrap is a journaled command, so on a standby it runs once the journal is
	// handed over (below); the unit files never pass it, this is for a laptop.
	bootstrap := func() error {
		key, err := cell.Bootstrap(engine.TenantID(cfg.bootstrap))
		switch {
		case err == nil:
			// The one and only line stdout ever carries: the plaintext key, shown once.
			// Everything else this process says goes to stderr, so scripts can capture the
			// key cleanly.
			fmt.Fprintln(cfg.stdout, key)
			bootRun.Send(bootRun.Info().Str("tenant", cfg.bootstrap),
				"bootstrap: the tenant was created and its first key printed to stdout")
		case clberrors.CodeOf(err) == clberrors.CodeAlreadyExists:
			// A restart with the same flag is not a fault: the tenant is there, its keys are
			// in the journal, and minting another "first" key on every boot would litter the
			// tenant with credentials nobody holds.
			bootRun.Send(bootRun.Warn().Str("tenant", cfg.bootstrap),
				"bootstrap: the tenant already exists, no key minted")
		default:
			return fmt.Errorf("bootstrap: %w", err)
		}
		return nil
	}
	if cfg.bootstrap == "" || standby != nil {
		bootRun.Skip("bootstrap")
	} else {
		bootRun.Next("bootstrap")
		if err := bootstrap(); err != nil {
			return err
		}
	}

	// The signal handler is installed before the listeners exist: from the first moment a
	// request can arrive, SIGTERM already means drain, never die mid-write. -all-in-one supplies
	// extStop instead, so its own single top-level handler controls the drain order across all
	// three components; stop then stays nil and is simply never selected.
	var stop chan os.Signal
	if cfg.extStop == nil {
		stop = make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(stop)
	}

	health := gateway.NewHealth(cell).SetBuild(buildStamp()).SetSlot(cfg.gatewaySlot)

	// The projection is strictly optional and strictly downstream: with a DSN the cell gains
	// the history reads and a projector goroutine following its own journal; without one it
	// serves exactly the surface it always has. Nothing here can block trading, by
	// construction: store.Open does not dial, the projector owns every retry, and the reads
	// degrade per endpoint.
	if cfg.dsn == "" {
		cfg.dsn = os.Getenv("CLOBBER_DSN")
	}
	if cfg.pgSchema == "" {
		cfg.pgSchema = os.Getenv("CLOBBER_PG_SCHEMA")
	}
	if cfg.projRetain == 0 {
		if v := os.Getenv("CLOBBER_PROJECTION_RETENTION"); v != "" {
			d, derr := time.ParseDuration(v)
			if derr != nil {
				return fmt.Errorf("CLOBBER_PROJECTION_RETENTION: %w", derr)
			}
			cfg.projRetain = d
		}
	}
	if cfg.projAccountRetain == 0 {
		if v := os.Getenv("CLOBBER_PROJECTION_ACCOUNT_RETENTION"); v != "" {
			d, derr := time.ParseDuration(v)
			if derr != nil {
				return fmt.Errorf("CLOBBER_PROJECTION_ACCOUNT_RETENTION: %w", derr)
			}
			cfg.projAccountRetain = d
		}
	}
	if cfg.projMinutesRetain == 0 {
		if v := os.Getenv("CLOBBER_PROJECTION_MINUTES_RETENTION"); v != "" {
			d, derr := time.ParseDuration(v)
			if derr != nil {
				return fmt.Errorf("CLOBBER_PROJECTION_MINUTES_RETENTION: %w", derr)
			}
			cfg.projMinutesRetain = d
		}
	}
	if cfg.projHoursRetain == 0 {
		if v := os.Getenv("CLOBBER_PROJECTION_HOURS_RETENTION"); v != "" {
			d, derr := time.ParseDuration(v)
			if derr != nil {
				return fmt.Errorf("CLOBBER_PROJECTION_HOURS_RETENTION: %w", derr)
			}
			cfg.projHoursRetain = d
		}
	}
	var v1opts []gateway.V1Option
	var hist gateway.History
	// The projector, retention and the webhook dispatcher are built here, where the options
	// they hand the request path are assembled, and RUN after the listeners accept (below):
	// all three follow the journal or the projection, nothing at boot waits on them, and every
	// millisecond before the door opens is a millisecond every client waits through (CLO-157).
	var projector *store.Projector
	var projSkipped []string
	var retention *store.Retention
	var dispatcher *store.Dispatcher
	// projHealth feeds the admin server's WithProjectionHealth hook (gateway/admin.go), which
	// answers the quiesce route's lag fields; nil, so quiesce keeps answering null lag, unless a
	// projection is configured below.
	var projHealth func() gateway.ProjectionLag
	// hookHandover feeds the admin server's WithWebhookHandover hook, the migration step that
	// moves a tenant's pending deliveries to the cell about to own it. Nil without a
	// projection, and the route then answers zero rows, which is the truth: no projection, no
	// delivery queue on this cell.
	var hookHandover func(context.Context, engine.TenantID, string) (int64, error)
	if cfg.dsn != "" {
		var stOpts []store.Option
		if cfg.pgSchema != "" {
			stOpts = append(stOpts, store.WithSchema(cfg.pgSchema))
		}
		st, err := store.Open(context.Background(), cfg.dsn, stOpts...)
		if err != nil {
			return fmt.Errorf("projection: %w", err)
		}
		defer st.Close()
		hist = st
		v1opts = append(v1opts, gateway.WithHistory(st), gateway.WithReplayReader(st))
		hookHandover = func(ctx context.Context, t engine.TenantID, to string) (int64, error) {
			return st.HandOverDeliveries(ctx, t, cfg.cellID, to)
		}

		proj := store.NewProjector(st, cfg.journalDir, cfg.cellID)
		proj.Log = lg.Component("projection")
		proj.Tracer = tracer
		// The projection lags the journal on purpose, so the readings are what tell a
		// designed lag apart from a stalled one. The cell's applied sequence is the other
		// end of the subtraction, and without it the lag gauge is simply not registered
		// rather than published meaning something else.
		proj.JournalSeq = func() uint64 { seq, _ := cell.Applied(); return seq }
		// Sampled engine time per market rides the projection, not /metrics (W6-E2): drained
		// once per flush and folded into market_minutes.engine_nanos.
		proj.EngineNanosSource = engineNanosSource(cell)
		// Load tenants stay out of the projection: their commands still feed the projector's
		// state, their rows never reach the database. Comma separated tenant ids.
		var skipped []string
		for _, t := range strings.Split(os.Getenv("CLOBBER_PROJECTION_SKIP_TENANTS"), ",") {
			if t = strings.TrimSpace(t); t != "" {
				if proj.SkipTenants == nil {
					proj.SkipTenants = map[engine.TenantID]bool{}
				}
				proj.SkipTenants[engine.TenantID(t)] = true
				skipped = append(skipped, t)
			}
		}
		proj.RegisterMetrics(cell.Metrics())
		projHealth = func() gateway.ProjectionLag {
			h := proj.Health()
			var seq uint64
			if proj.JournalSeq != nil {
				seq = h.LagSeq(proj.JournalSeq())
			}
			return gateway.ProjectionLag{Seq: seq, Seconds: h.LagSeconds(time.Now())}
		}
		projector, projSkipped = proj, skipped

		// Retention bounds the projection's history where the cell is configured to: the
		// sandbox trims at a day because its demo resets daily and its database is a shared
		// free tier; a cell that promised full history configures nothing and keeps it.
		// The loop runs whatever the retention setting is, because it owns two jobs and only
		// one of them is deletion: it also builds market_hours, the 13 month series billing
		// reads. Gating the whole loop on projRetain meant a cell told to keep everything built
		// no rollup at all, silently (CLO-214). With projRetain zero it deletes nothing and
		// rolls up all the same.
		{
			ret := store.NewRetention(st, cfg.projRetain)
			ret.AccountHistoryAge = cfg.projAccountRetain
			ret.MinutesAge = cfg.projMinutesRetain
			ret.HoursAge = cfg.projHoursRetain
			ret.Log = lg.Component("retention")
			ret.Tracer = tracer
			// A fresh cell's projector migrates the schema on its own first pass; retention
			// waits for that before its first sweep instead of racing it (see store/retention.go).
			ret.Ready = proj.Ready
			ret.RegisterMetrics(cell.Metrics())
			retention = ret
		}
	}

	// Webhooks need both halves: the region root the secrets derive from, and the projection
	// that holds the durable retry queue. With either missing the surface stays the documented
	// 501; with both, the registration endpoints mount and the dispatcher drains deliveries.
	if root := os.Getenv("CLOBBER_WEBHOOK_SECRET"); root != "" && hist != nil {
		v1opts = append(v1opts, gateway.WithWebhooks([]byte(root)))
		disp := store.NewDispatcher(hist.(*store.Store), cfg.cellID)
		disp.Sign = func(t engine.TenantID, wh engine.WebhookID, ts int64, body []byte) string {
			return gateway.SignWebhookPayload(gateway.DeriveWebhookSecret([]byte(root), t, wh), ts, body)
		}
		var webhookReads gateway.WebhookReads = cell
		disp.StillRegistered = func(t engine.TenantID, wh engine.WebhookID) bool {
			got, err := webhookReads.WebhookByID(gateway.WebhookByIDReq{Tenant: t, Webhook: wh})
			if err != nil {
				return true // a closing cell must not cancel deliveries it cannot judge
			}
			return got.Found
		}
		disp.Log = lg.Component("webhooks")
		disp.Tracer = tracer
		// The breaker is shared by the dispatcher (which sees every attempt) and the projector
		// (which decides whether to queue at all), so it is configured once, here, and its
		// suspensions are read back before either of them runs: a cell that restarts in the
		// middle of a customer outage must not spend a fresh window re-queueing a firehose it
		// had already stopped (store/webhook_endpoints.go).
		breaker := hist.(*store.Store).Breaker()
		breaker.Log = lg.Component("webhooks")
		loadCtx, cancelLoad := context.WithTimeout(context.Background(), 10*time.Second)
		err := breaker.Load(loadCtx)
		cancelLoad()
		if err != nil {
			// Not fatal: an unread suspension costs one window of re-queueing, and refusing to
			// start a cell over it would be the wrong trade.
			lg.Component("webhooks").Warn().Err(err).
				Msg("webhooks: the endpoint suspensions could not be read back, every endpoint starts live")
		}
		// The two readings the dispatcher keeps (queue depth per tenant, give-ups per tenant)
		// are defined in store/metrics.go and were never registered, so a cell that was piling
		// up undelivered webhooks scraped as a cell with none. Registered here, beside the
		// projector's and retention's, which is where every other reading of this cell is wired.
		disp.RegisterMetrics(cell.Metrics())
		dispatcher = disp
	}

	// The shipper starts after the listeners (below), so its gauges are registered here,
	// before anything serves, reading through a pointer the shipper fills when it exists: a
	// gauge with no shipper yet samples nothing, which is the truth.
	var shipperRef atomic.Pointer[ship.Shipper]
	if cfg.shipBucket != "" {
		// The bucket's watermark next to the journal's is the recovery point objective, live:
		// the promise used to be "at most the shipping cadence" and this is the same statement
		// as a number that can be alerted on.
		cell.Metrics().AddGauge("clobber_shipped_seq",
			"Last journal sequence the shipping bucket is known to hold. Against clobber_journal_seq it is the recovery point objective.",
			func() []gateway.Sample {
				s := shipperRef.Load()
				if s == nil {
					return nil
				}
				return []gateway.Sample{{Value: float64(s.ShippedSeq())}}
			})
		// The same reading, on /healthz's capacity object (W5-A4): shipped_seq next to
		// journal_seq, so an operator sees the recovery point objective without a second scrape.
		cell.SetShippedSeq(func() (uint64, bool) {
			s := shipperRef.Load()
			if s == nil {
				return 0, false
			}
			return s.ShippedSeq(), true
		})
		// How much went up, how long it spent going, and when it last worked. The watermark
		// above says where the bucket stands; these say whether it is still moving.
		registerShippingGauges(cell.Metrics(), shipperRef.Load)
	}
	// The shadow's watermark, its own gauge: against clobber_journal_seq it is the recovery
	// point on instance death, the number the Pro tier states (CLO-190). Nil until the shadow
	// shipper exists, like the bucket's.
	var shadowRef atomic.Pointer[ship.Shipper]
	if cfg.shadowDir != "" {
		cell.Metrics().AddGauge("clobber_shadow_shipped_seq",
			"Last journal sequence the shadow volume is known to hold. Against clobber_journal_seq it is the recovery point on instance death.",
			func() []gateway.Sample {
				s := shadowRef.Load()
				if s == nil {
					return nil
				}
				return []gateway.Sample{{Value: float64(s.ShippedSeq())}}
			})
	}

	// The same secret that verifies feed tokens on the feed also mints them on the REST
	// surface; without one, POST /v1/feed_tokens stays the documented 501.
	if secret := os.Getenv("CLOBBER_FEED_TOKEN_SECRET"); secret != "" {
		v1opts = append(v1opts, gateway.WithFeedTokens(
			func(t engine.TenantID, m engine.MarketID, kh [32]byte, exp time.Time) string {
				return feed.MintFeedToken([]byte(secret), t, m, kh, exp)
			}))
		bootRun.Next("tokens")
		bootRun.Send(bootRun.Info(), "feed tokens on, POST /v1/feed_tokens mints and the feed verifies")
	} else {
		bootRun.Skip("tokens")
	}

	// The tracer itself was built above, before the background loops that needed it; what is
	// left here is the request path's own option and the flush defer, positioned after the
	// cell's Close in the shutdown drain below so the last acknowledged requests' spans (and
	// the last background passes' spans) are flushed before the exporter's goroutine stops.
	srvOpts := []gateway.ServerOption{
		gateway.WithRateLimits(ratelimit.RatesFromFlags(
			ratelimit.ScopeRatesFromFlags(cfg.rateLimitOrders, cfg.rateBurstOrders,
				cfg.rateLimitOrdersTenant, cfg.rateBurstOrdersTenant,
				cfg.rateLimitOrdersAccount, cfg.rateBurstOrdersAccount),
			ratelimit.ScopeRatesFromFlags(cfg.rateLimit, cfg.rateBurst,
				cfg.rateLimitTenant, cfg.rateBurstTenant, cfg.rateLimitAccount, cfg.rateBurstAccount))),
		gateway.WithMetrics(cell.Metrics()),
		gateway.WithTracer(tracer),
	}
	if tracer != nil {
		defer func() {
			// After the cell's Close, so the last acknowledged requests' spans are flushed.
			trCancel()
			<-trDone
		}()
	}
	srv := gateway.NewServer(cell, srvOpts...)
	gateway.RegisterV1(srv, cell, v1opts...)
	srv.HandleHealth(health.Handler())

	// The smoke listener (CLO-167): up and serving reads from this moment, before the shared
	// sockets are ever touched. It is plain TCP, not systemd's, so it needs no unit change to
	// exist, and it serves the exact same mux (srv) the shared sockets will once the smoke
	// passes: a read that works here is the same handler that would have answered it there.
	// -smoke-file's default (gateway-smoke.attach under -journal) and the trigger the wait
	// below reads are computed now, so /healthz can say smoke_addr the instant this listener
	// is up rather than after the four shared listeners are opened below.
	var smokeLn net.Listener
	var smokeSrv *http.Server
	if smokeMode {
		smokeLn, err = net.Listen("tcp", cfg.smokeListen)
		if err != nil {
			return fmt.Errorf("-smoke-listen: %w", err)
		}
		defer smokeLn.Close()
		health.SetSmokeAddr(smokeLn.Addr().String())
		smokeSrv = &http.Server{Handler: srv}
		go func() {
			if err := smokeSrv.Serve(smokeLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				lg.Error().Err(err).Msg("smoke: the smoke listener stopped serving")
			}
		}()
		bootRun.Next("smoke")
		bootRun.Send(bootRun.Info().Str("addr", smokeLn.Addr().String()).Str("slot", cfg.gatewaySlot),
			"smoke listener on: this standby serves reads here and does not accept on the shared sockets yet")
		if cfg.onSmokeReady != nil {
			cfg.onSmokeReady(smokeLn.Addr())
		}
	} else {
		bootRun.Skip("smoke")
	}

	// The four listeners: systemd's sockets when clobber-gateway.socket holds them (CLO-157,
	// listeners.go), bound from the flags otherwise. Under activation every one of the four
	// must be configured, because each socket systemd passes needs the surface that accepts
	// on it, and the check is here so the refusal names the flag rather than the fd.
	ls := gatewayListeners{files: cfg.listenFiles}
	if ls.files == nil {
		ls.files, err = inheritedListenFDs(os.Getenv, os.Getpid(), listenFDStart)
		if err != nil {
			return err
		}
	}
	if ls.inherited() {
		for role, addr := range []string{cfg.listen, cfg.adminListen, cfg.feedListen, cfg.routerListen} {
			if addr == "" {
				return fmt.Errorf("clobber-gateway.socket passes a %s socket but -%s-listen is off: every socket the unit holds needs its flag",
					gatewaySocketRoles[role], gatewaySocketRoles[role])
			}
		}
	}
	publicLn, publicWhere, err := ls.listen(rolePublic, cfg.listen)
	if err != nil {
		return err
	}
	defer publicLn.Close()
	public := &http.Server{Handler: srv}

	servers := []*http.Server{public}
	serveErr := make(chan error, 3)
	// startServers collects the four listeners' own "go func(){ serveErr <- X.Serve(Yln) }()"
	// launches instead of firing them immediately, in smoke mode only (CLO-167): calling Serve
	// is calling Accept, so not calling it yet is exactly what "does not accept on the shared
	// sockets" means. Outside smoke mode this stays nil and every listener starts exactly as
	// it always did, at its own setup below.
	var startServers []func()
	var adminAddr net.Addr
	if cfg.adminListen != "" {
		// The tape reads the cell's directory and, with shipping on, the bucket's epochs;
		// its only tie to the engine is the last applied sequence for the head route.
		tp := tape.New(cfg.journalDir, bucket, cfg.shipPrefix)
		tp.LastSeq = func() uint64 { v, _ := cell.Applied(); return v }
		adminOpts := []gateway.AdminOption{gateway.WithTape(tp)}
		if projHealth != nil {
			adminOpts = append(adminOpts, gateway.WithProjectionHealth(projHealth))
		}
		if hookHandover != nil {
			adminOpts = append(adminOpts, gateway.WithWebhookHandover(hookHandover))
		}
		// Solada v2: the cell attestation signer, on only when a cell signing key is configured.
		// Unset means the attestation routes are simply not served (v2 off, zero behaviour change).
		attestKey, err := loadAttestKey()
		if err != nil {
			return err
		}
		if attestKey != nil {
			signer, err := gateway.NewAttestSigner(cfg.cellID, attestKey, hist)
			if err != nil {
				return err
			}
			adminOpts = append(adminOpts, gateway.WithAttestation(signer))
			bootRun.Send(bootRun.Info(), "cell attestation signer on (Solada v2)")
		}
		adminSrv, err := gateway.NewAdminServer(cell, cfg.adminToken, health.Handler(), adminOpts...)
		if err != nil {
			return err
		}
		adminLn, adminWhere, err := ls.listen(roleAdmin, cfg.adminListen)
		if err != nil {
			return err
		}
		defer adminLn.Close()
		admin := &http.Server{Handler: adminSrv}
		servers = append(servers, admin)
		adminAddr = adminLn.Addr()
		startAdmin := func() { go func() { serveErr <- admin.Serve(adminLn) }() }
		if smokeMode {
			startServers = append(startServers, startAdmin)
		} else {
			startAdmin()
		}
		bootRun.Next("admin")
		bootRun.Send(bootRun.Info().Str("addr", adminWhere), "admin surface on")
	} else {
		bootRun.Skip("admin")
	}
	// The feed server itself is shared by -feed-listen and -router-listen (the router-fed
	// listener serves REST and WS on one port, feed/server.go's ServeHTTP treats every request
	// as an upgrade attempt): built once, at most, so its clobber_ws_connections gauge is
	// registered at most once regardless of which listeners are on.
	// Per tenant WebSocket connection caps, `tenant=N,other=M`. The feed's default defends the
	// box the engine shares with it; this raises it for tenants we run ourselves and have
	// measured, the public demo being the one that needs it. Parsed here rather than where the
	// server is built so a spec nobody can read fails at boot, in front of a person.
	feedConnCaps, err := feed.ParseConnCaps(os.Getenv("CLOBBER_FEED_CONN_CAP_OVERRIDES"))
	if err != nil {
		return fmt.Errorf("CLOBBER_FEED_CONN_CAP_OVERRIDES: %w", err)
	}

	var feedSrv *feed.Server
	feedServerOf := func() *feed.Server {
		if feedSrv != nil {
			return feedSrv
		}
		// Feed token verification turns on only with a secret; minting (POST /v1/feed_tokens)
		// is M3.
		var feedOpts []feed.Option
		if secret := os.Getenv("CLOBBER_FEED_TOKEN_SECRET"); secret != "" {
			feedOpts = append(feedOpts, feed.WithFeedTokenSecret([]byte(secret)))
		}
		if hist != nil {
			// The projection is what puts volume_24h on the ticker and serves the candle
			// channels; without it the feed still serves everything the engine alone can.
			feedOpts = append(feedOpts, feed.WithHistory(hist))
		}
		if len(feedConnCaps) > 0 {
			feedOpts = append(feedOpts, feed.WithConnCapFor(feedConnCaps))
		}
		feedSrv = feed.NewServer(cell, cell, feedOpts...)
		cell.Metrics().AddGauge("clobber_ws_connections",
			"Identified WebSocket connections the feed currently serves.",
			func() []gateway.Sample {
				return []gateway.Sample{{Value: float64(feedSrv.Connections())}}
			})
		return feedSrv
	}
	if cfg.feedListen != "" {
		// The feed is its own listener, matching the contract's separate hostname.
		feedLn, feedWhere, err := ls.listen(roleFeed, cfg.feedListen)
		if err != nil {
			return err
		}
		defer feedLn.Close()
		feedHTTP := &http.Server{Handler: feedServerOf()}
		servers = append(servers, feedHTTP)
		startFeed := func() { go func() { serveErr <- feedHTTP.Serve(feedLn) }() }
		if smokeMode {
			startServers = append(startServers, startFeed)
		} else {
			startFeed()
		}
		bootRun.Next("feed")
		bootRun.Send(bootRun.Info().Str("addr", feedWhere), "feed on")
		if cfg.onFeedReady != nil {
			cfg.onFeedReady(feedLn.Addr())
		}
	} else {
		bootRun.Skip("feed")
	}
	if cfg.routerListen != "" {
		// The router-fed mTLS listener (P5, docs/DECISIONS.md "The cell has two front doors"):
		// REST and the WS feed on one port, behind client certificate auth, for router traffic
		// only. The public -listen keeps its full edge stack (minting, limiting) for the
		// Dedicated direct hostname path; this listener trusts the router instead.
		tlsConf, err := routerListenerTLS(cfg.certsDir)
		if err != nil {
			return fmt.Errorf("-router-listen: %w", err)
		}
		routerSrvOpts := append([]gateway.ServerOption{gateway.WithRouterFed()}, srvOpts...)
		routerSrv := gateway.NewServer(cell, routerSrvOpts...)
		gateway.RegisterV1(routerSrv, cell, v1opts...)
		routerSrv.HandleHealth(health.Handler())

		mux := http.NewServeMux()
		mux.Handle("/v1/feed", feedServerOf())
		mux.Handle("/", routerSrv)

		// The inherited socket is a plain TCP listener like the bound one: TLS wraps it the
		// same way, and the handshake happens on accept in this process either way.
		routerLn, routerWhere, err := ls.listen(roleRouter, cfg.routerListen)
		if err != nil {
			return err
		}
		defer routerLn.Close()
		routerTLSLn := tls.NewListener(routerLn, tlsConf)
		routerHTTP := &http.Server{Handler: mux, TLSConfig: tlsConf}
		servers = append(servers, routerHTTP)
		startRouter := func() { go func() { serveErr <- routerHTTP.Serve(routerTLSLn) }() }
		if smokeMode {
			startServers = append(startServers, startRouter)
		} else {
			startRouter()
		}
		bootRun.Next("router")
		bootRun.Send(bootRun.Info().Str("addr", routerWhere), "router-fed mTLS listener on")
		if cfg.onRouterReady != nil {
			cfg.onRouterReady(routerLn.Addr())
		}
	} else {
		bootRun.Skip("router")
	}
	// Metrics export: the cell's own /metrics pushed to New Relic from inside the process, no
	// agent on the box. Registered after every gauge exists (the feed's is the last one) and
	// before anything serves, so the status gauges are part of the same exposition.
	if key := os.Getenv("CLOBBER_NEWRELIC_LICENSE_KEY"); key != "" {
		metricTags := []string{"cell:" + cfg.cellID, "process:" + processTag(cfg)}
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
		bootRun.Next("export")
		bootRun.Send(bootRun.Info().Str("endpoint", push.Endpoint).
			Float64("interval_ms", clog.MS(push.Interval)).Strs("tags", metricTags),
			"newrelic export on")
	} else {
		bootRun.Skip("export")
	}

	startPublic := func() { go func() { serveErr <- public.Serve(publicLn) }() }
	if smokeMode {
		startServers = append(startServers, startPublic)
	} else {
		startPublic()
	}

	// The smoke gate (CLO-167): a standby with -smoke-listen set waits here, accepting nothing
	// on the shared sockets, until the attach file appears or its budget runs out. The trigger
	// is a file the deploy script touches rather than a POST on the smoke listener's own admin
	// route: both slots already share one admin port during a handoff (gateway_handoff.go), so
	// a POST there could land on either, and the deploy script already runs a shell on the box
	// next to the unit, where touching a file needs no token and no extra client. Stopped by a
	// signal before the file appears is a clean exit 0 (systemd or an operator asked for it,
	// not a failure); the budget running out with nobody stopping it is exit 1, because that
	// is a standby the deploy script forgot to release, not a legitimate reason to give up.
	if smokeMode {
		smokeFilePath := smokeFileFor(cfg)
		smokeBudget := smokeSecondsFor(cfg)
		smokeAt := time.Now()
		bootRun.Next("gate")
		bootRun.Send(bootRun.Info().Str("file", smokeFilePath).Float64("budget_ms", clog.MS(smokeBudget)),
			"smoke: waiting for the attach file before this standby takes the shared sockets and the journal")
		poll := time.NewTicker(50 * time.Millisecond)
		timeout := time.NewTimer(smokeBudget)
		attached, stopped := false, false
	smokeWait:
		for {
			select {
			case <-poll.C:
				if _, statErr := os.Stat(smokeFilePath); statErr == nil {
					attached = true
					break smokeWait
				}
			case <-timeout.C:
				break smokeWait
			case <-stop:
				stopped = true
				break smokeWait
			case <-cfg.extStop:
				stopped = true
				break smokeWait
			}
		}
		poll.Stop()
		timeout.Stop()
		_ = smokeSrv.Close()
		waitedMs := clog.MS(time.Since(smokeAt))
		switch {
		case stopped:
			cell.StandDown()
			lg.Info().Float64("waited_ms", waitedMs).
				Msg("smoke: stopped before the attach file appeared; this standby never accepted on the shared sockets, the active slot keeps them")
			return nil
		case !attached:
			cell.StandDown()
			lg.Error().Str("file", smokeFilePath).Float64("waited_ms", waitedMs).
				Msg("smoke: no attach file inside the budget; this standby never accepted a single request on the shared sockets, the active slot keeps them")
			return fmt.Errorf("smoke: the attach file %s never appeared inside %s; standing down without ever accepting on the shared sockets", smokeFilePath, smokeBudget)
		}
		for _, start := range startServers {
			start()
		}
		// The smoke listener is gone now (closed above) and this slot is about to accept on
		// the shared sockets like any other: smoke_addr belongs to the smoke, not to a slot
		// that has one, and naming a closed listener would be a stale answer nobody can reach.
		health.SetSmokeAddr("")
		bootRun.Send(bootRun.Info().Float64("waited_ms", waitedMs),
			"smoke: attach file seen, taking the shared sockets")
	}

	bootRun.Next("listeners")
	bootRun.Send(bootRun.Info().Str("addr", publicWhere).Bool("inherited", ls.inherited()).
		Float64("boot_ms", clog.MS(time.Since(bootAt))),
		"every listener accepts; the cell is a cell from here, and the followers start behind an open door")

	if cfg.onReady != nil {
		cfg.onReady(publicLn.Addr(), adminAddr)
	}

	// The writer handoff, the standby's side (CLO-157, gateway/gateway_handoff.go): this slot
	// accepts already, every write it takes is held, and now it asks the active slot for the
	// journal. Released, it opens the log where the old slot left it and the held writes go
	// through: what a client saw was the wait. Not released inside the deadline, it stands
	// down: the held writes answer cell_unavailable, the listeners close, and the process
	// exits 0 with the old slot still the writer, so systemd does not start it again.
	if standby != nil {
		deadline := engineHoldFor(cfg)
		heldStart := time.Now()
		// While the request is out, say so: a standby that waited 17 s on sandbox-1 logged
		// nothing between asking and taking, and the held writes were a number inferred
		// afterwards (CLO-186). Every handoffWaitEvery, how long and how many.
		waiting := make(chan struct{})
		go func() {
			t := time.NewTicker(handoffWaitEvery)
			defer t.Stop()
			for {
				select {
				case <-waiting:
					return
				case <-t.C:
					lg.Warn().Str("slot", cfg.gatewaySlot).Float64("waited_ms", clog.MS(time.Since(heldStart))).
						Int64("held_writes", cell.HeldWrites()).
						Msg("handoff: still waiting for the active slot to release the journal; every write this slot accepted is held")
				}
			}
		}()
		pos, engineSocket, err := standby.Request(deadline)
		close(waiting)
		if err != nil {
			cell.StandDown()
			lg.Error().Err(err).Str("slot", cfg.gatewaySlot).Float64("waited_ms", clog.MS(time.Since(heldStart))).
				Msg("handoff: this slot did not get the journal; standing down, the active slot keeps it")
			ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
			defer cancel()
			for _, s := range servers {
				_ = s.Shutdown(ctx)
			}
			return nil
		}
		// CLO-176: switch this slot's engine link to match the slot that just released the
		// journal, inside the window every write is still held (Activate, right below, is what
		// lets held writes through). A fresh gateway slot's -engine-socket list is an ordered
		// guess (engine-a, engine-b, engine.sock) and always prefers engine-a; when the engine
		// step of a deploy has already moved to engine-b before this slot boots, that guess is
		// wrong, and it was wrong silently for 4m23s and 1,200 5xx on 2026-09-03. The releasing
		// slot's own live link (its EngineSocket, not its config) is authoritative here.
		//
		// An empty engineSocket means the releasing slot runs a build from before this field
		// existed: keep today's behaviour (trust this slot's own configured socket order) so
		// the deploy that first ships this change can still land, and say so, loudly, so it
		// does not read as silence.
		if engineSocket == "" {
			lg.Warn().Str("slot", cfg.gatewaySlot).
				Msg("handoff: the active slot did not name its engine socket (an older build); trusting this slot's configured socket order instead")
		} else if current := cell.EngineSocket(); engineSocket != current {
			// Safety over latency: if this switch fails, this slot must not take over and
			// serve against the wrong engine, which is precisely the outage this card is
			// about. Refuse loudly and leave the old slot holding the journal, rather than
			// making the switch best effort and hoping nobody notices the divergence. Do NOT
			// soften this to a logged warning: a handover here costs about 4ms and a client
			// never sees it, but serving writes against the wrong engine costs an outage.
			if _, herr := cell.Handover(context.Background(), engineSocket, deadline); herr != nil {
				cell.StandDown()
				return fmt.Errorf("handoff: released the journal at seq %d but could not switch this slot's engine link from %s to %s: %w; refusing to take over rather than serve against the wrong engine",
					pos.Seq, current, engineSocket, herr)
			}
			lg.Info().Str("slot", cfg.gatewaySlot).Str("from", current).Str("to", engineSocket).
				Msg("handoff: switched this slot's engine link to match the releasing slot before taking the journal")
		}
		if err := cell.Activate(pos); err != nil {
			cell.StandDown()
			return fmt.Errorf("handoff: released at seq %d but this slot could not take the journal: %w", pos.Seq, err)
		}
		heldMs := clog.MS(time.Since(heldStart))
		cell.SetHandoffHeld(time.Since(heldStart))
		startClock()
		if cfg.bootstrap != "" {
			if err := bootstrap(); err != nil {
				return err
			}
		}
		lg.Info().Str("slot", cfg.gatewaySlot).Uint64("seq", pos.Seq).Str("segment", pos.Segment).
			Int64("offset", pos.Offset).Float64("held_ms", heldMs).
			Msg("handoff: this slot holds the journal; the held writes are going through")
	}
	// The active slot's side: listen for the next deploy's standby. Both the slot that was
	// active from the start and the one that just took over listen here, after their
	// listeners, so a standby never attaches to a slot that is not yet serving.
	var handoff *gateway.HandoffServer
	if cfg.mode == "gateway" {
		handoff, err = gateway.ListenHandoff(handoffPath, lg.Component("handoff").Logf(clog.LevelInfo))
		if err != nil {
			return err
		}
		defer handoff.Close()
	}
	handoffRequests := func() <-chan gateway.HandoffRequest {
		if handoff == nil {
			return nil
		}
		return handoff.Requests()
	}()

	// From here down nothing a client waits on: the shipper, the projector, retention and the
	// webhook dispatcher all follow the journal or the projection, and they used to run before
	// the listeners for no reason a client could name. On the box the shipper's claim of its
	// epoch alone is a few round trips to the bucket, and the projector's first pass dials
	// Postgres: behind an open door they cost the deploy nothing (CLO-157).

	// Shipping: journal segments, tail chunks and snapshots to the bucket, on the cadence that
	// makes the RPO a number. Claiming the epoch is a startup-fatal step on purpose: a cell
	// told to ship that cannot reach its bucket is a cell whose durability story is silently
	// off, and that must fail loudly rather than trade without it. Fatal here means the process
	// exits with the door open for the moment it took to find out, which is the deploy's
	// failure to notice and not a client's.
	var shipCancel context.CancelFunc
	if cfg.shipBucket != "" {
		host, _ := os.Hostname()
		shipper, err := ship.New(context.Background(), bucket, cfg.shipPrefix, cfg.journalDir,
			fmt.Sprintf("%s/%s pid %d", host, cfg.cellID, os.Getpid()))
		if err != nil {
			return fmt.Errorf("shipping: %w", err)
		}
		shipper.Tracer = tracer
		shipperRef.Store(shipper)
		var shipCtx context.Context
		shipCtx, shipCancel = context.WithCancel(context.Background())
		shipDone := make(chan struct{})
		go func() {
			defer close(shipDone)
			shipper.Run(shipCtx)
		}()
		defer func() {
			// The shutdown snapshot has to exist before the last shipping pass cuts, so the
			// bucket's epoch ends on it. closer is shared with the drain path below: in the
			// normal stop, that path already ran (or gave up on) Close, so this wait returns
			// immediately; shipCloseGrace only matters for an early error return that never
			// reached the drain path, and is kept short so it cannot double the drain path's
			// own closeTO budget.
			closeStart := time.Now()
			drain.Next("flush")
			if _, ok := closer.wait(shipCloseGrace); !ok {
				drain.Send(drain.Warn().Str("phase", "snapshot").
					Float64("elapsed_ms", clog.MS(time.Since(closeStart))).
					Float64("timeout_ms", clog.MS(shipCloseGrace)),
					"stop: shipper flush proceeding without waiting further for the shutdown snapshot")
			}
			shipCancel()
			shipStart := time.Now()
			select {
			case <-shipDone:
				drain.Send(drain.Info().Float64("duration_ms", clog.MS(time.Since(shipStart))),
					"shipper flush: final pass done, shipper stopped")
			case <-time.After(shipFlushTO):
				drain.Send(drain.Warn().Str("phase", "shipper_flush").
					Float64("elapsed_ms", clog.MS(time.Since(shipStart))).
					Float64("timeout_ms", clog.MS(shipFlushTO)),
					"stop: phase deadline exceeded, exiting without waiting further")
			}
		}()
		bootRun.Next("ship")
		bootRun.Send(bootRun.Info().Str("dir", cfg.journalDir).Str("bucket", cfg.shipBucket).
			Str("prefix", cfg.shipPrefix).Uint64("epoch", shipper.Epoch()).
			Float64("cadence_ms", clog.MS(ship.DefaultCadence)), "shipping on")
	} else {
		bootRun.Skip("ship")
	}

	// The shadow (CLO-190): the same shipper against a directory on a volume of this box that
	// outlives the instance, cutting every second, never pruning the disk. What it buys is the
	// NVMe cell's answer to instance death: the local disk dies with the machine, the shadow
	// volume does not, and a spare that attaches it restores from there. Claiming its epoch is
	// startup-fatal for the same reason the bucket's is.
	if cfg.shadowDir != "" {
		fsStore, err := blob.NewFS(cfg.shadowDir)
		if err != nil {
			return fmt.Errorf("shadow: %w", err)
		}
		host, _ := os.Hostname()
		shadow, err := ship.New(context.Background(), blob.Traced(fsStore), cfg.shipPrefix, cfg.journalDir,
			fmt.Sprintf("%s/%s pid %d shadow", host, cfg.cellID, os.Getpid()))
		if err != nil {
			return fmt.Errorf("shadow: %w", err)
		}
		shadow.KeepLocal()
		shadow.SetCadence(cfg.shadowCadence)
		shadow.Tracer = tracer
		shadowRef.Store(shadow)
		shadowCtx, shadowCancel := context.WithCancel(context.Background())
		shadowDone := make(chan struct{})
		go func() {
			defer close(shadowDone)
			shadow.Run(shadowCtx)
		}()
		defer func() {
			// Same shape as the bucket's flush: the shutdown snapshot first, so the shadow's
			// epoch ends on it, then the last cut. closer.wait returns at once when the drain
			// path already ran Close.
			closer.wait(shipCloseGrace)
			shadowCancel()
			start := time.Now()
			select {
			case <-shadowDone:
				drain.Send(drain.Info().Float64("duration_ms", clog.MS(time.Since(start))),
					"shadow flush: final pass done, shadow shipper stopped")
			case <-time.After(shipFlushTO):
				drain.Send(drain.Warn().Str("phase", "shadow_flush").
					Float64("elapsed_ms", clog.MS(time.Since(start))).
					Float64("timeout_ms", clog.MS(shipFlushTO)),
					"stop: shadow flush deadline exceeded, exiting without waiting further")
			}
		}()
		lg.Info().Str("dir", cfg.journalDir).Str("shadow", fsStore.Root()).
			Str("prefix", cfg.shipPrefix).Uint64("epoch", shadow.Epoch()).
			Float64("cadence_ms", clog.MS(shadow.Cadence())).Msg("shadow on")
	}

	// The projection's followers, built above where their reads were wired in. The
	// projector's stop is a function rather than only a defer because a handoff stops it
	// BEFORE releasing the journal (two projectors of one cell must not overlap on the
	// progress row); retention and the dispatcher stop after, an overlap there is idempotent
	// deletes and at-least-once deliveries.
	stopProjector := func() {}
	if projector != nil {
		projCtx, projCancel := context.WithCancel(context.Background())
		projDone := make(chan struct{})
		go func() {
			defer close(projDone)
			projector.Run(projCtx)
		}()
		var once sync.Once
		stopProjector = func() {
			once.Do(func() {
				projCancel()
				<-projDone
			})
		}
		defer stopProjector()
		bootRun.Next("projection")
		bootRun.Send(bootRun.Info().Str("dir", cfg.journalDir).Strs("skip_tenants", projSkipped),
			"projection on")
	} else {
		bootRun.Skip("projection")
	}
	if retention != nil {
		retCtx, retCancel := context.WithCancel(context.Background())
		retDone := make(chan struct{})
		go func() {
			defer close(retDone)
			retention.Run(retCtx)
		}()
		defer func() {
			retCancel()
			<-retDone
		}()
		bootRun.Next("retention")
		e := bootRun.Info().Str("retention", cfg.projRetain.String())
		if cfg.projAccountRetain > 0 {
			e = e.Str("account_retention", cfg.projAccountRetain.String())
		}
		bootRun.Send(e, "projection retention on")
	} else {
		bootRun.Skip("retention")
	}
	if dispatcher != nil {
		dispCtx, dispCancel := context.WithCancel(context.Background())
		dispDone := make(chan struct{})
		go func() {
			defer close(dispDone)
			dispatcher.Run(dispCtx)
		}()
		defer func() {
			dispCancel()
			<-dispDone
		}()
		bootRun.Next("webhooks")
		bootRun.Send(bootRun.Info(), "webhook dispatcher on")
	} else {
		bootRun.Skip("webhooks")
	}
	bootRun.Send(bootRun.Done().Str("addr", publicWhere).Str("dir", cfg.journalDir),
		"serving")

	dr := drainRoutine(lg)
	// released is the standby's request when a handoff, not a signal, is what stops this
	// process: the drain runs the same, and between closing the journal and stopping the
	// shipper it answers the standby (CLO-157).
	var released *gateway.HandoffRequest
	select {
	case req := <-handoffRequests:
		released = &req
		stopStart = time.Now()
		drain = dr.Start("handoff", clog.F("uptime_ms", clog.MS(time.Since(bootAt))), clog.F("to_slot", req.Slot))
		drain.Announce("slot %s asked for the journal, %s listeners budget, draining and handing it over", req.Slot, handoffDrainTimeout)
	case sig := <-stop:
		stopStart = time.Now()
		trigger := signalTrigger(sig)
		drain = dr.Start(trigger, clog.F("uptime_ms", clog.MS(time.Since(bootAt))))
		drain.Announce("%s, %s budget, draining", strings.ToUpper(trigger), drainTimeout)
	case <-cfg.extStop:
		stopStart = time.Now()
		drain = dr.Start("external", clog.F("uptime_ms", clog.MS(time.Since(bootAt))))
		drain.Announce("the parent process asked for it, %s budget, draining (external stop)", drainTimeout)
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		// A listener that closed on its own, which is not a signal and not a fault: the stop
		// still gets a bracket, because a process that exits with no line saying why is the
		// thing this whole shape exists to remove.
		stopStart = time.Now()
		drain = dr.Start("listener_closed", clog.F("uptime_ms", clog.MS(time.Since(bootAt))))
		drain.Announce("a listener stopped serving on its own, %s budget, draining", drainTimeout)
	}

	// Tell every client on a keep-alive connection that this process is going, BEFORE the
	// shutdown below closes those connections (CLO-193, and the test half of CLO-187).
	//
	// http.Server.Shutdown closes idle keep-alive connections at once and waits only for the
	// active ones. That leaves a race no amount of budget fixes: a client whose pooled
	// connection was idle for the instant Shutdown reached it sends its next request into a
	// socket that is already closing and reads EOF. Go's transport retries an idempotent
	// request in that case and does NOT retry a POST, so the client sees a failed write it
	// never got an answer to, which for an order endpoint is the worst answer available.
	//
	// SetKeepAlivesEnabled(false) makes every response from here on carry Connection: close, so the
	// client retires that connection after its current request instead of returning it to the
	// pool, and opens a fresh one. During a handoff the fresh one lands on the standby, which
	// is already accepting on the same sockets. What is left is only the connections that were
	// already idle at this instant, a much smaller set than every connection the client holds.
	//
	// It runs for a signal too, not just a handoff: a SIGTERM drain closes the same connections
	// the same way, and a rolling restart behind a load balancer hits exactly this.
	for _, s := range servers {
		s.SetKeepAlivesEnabled(false)
	}

	// Drain: refuse new connections, let in-flight requests finish, bounded. Then close the
	// cell, which waits for whatever was journaled to be applied and closes the journal with a
	// final fsync. Order matters: the servers first, so no request arrives at a closing cell.
	closeStart := time.Now()
	listenersBudget := drainTimeout
	if released != nil {
		listenersBudget = handoffDrainTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), listenersBudget)
	defer cancel()
	drain.Next("listeners")
	// Every wait from here to the release is timed on its own (CLO-186): on sandbox-1 a
	// retiring slot released the journal after 16.9 s and the record of where the time went
	// was two lines with one number between them. listeners_ms is the four servers' Shutdown,
	// listeners_timed_out how many hit the budget and were closed outright, feed_close_ms the
	// migrating close of the feed's subscribers, and Gateway.Close reports its own phases on
	// the "journal closed" line below.
	var timedOut int
	for _, s := range servers {
		if err := shutdownWithin(ctx, s); err != nil {
			timedOut++
			drain.Send(drain.Warn().Err(err), "drain: a listener did not shut down inside the timeout")
		}
	}
	listenersMs := clog.MS(time.Since(closeStart))
	var feedMs float64
	if released != nil && feedSrv != nil {
		// The feed's subscribers are hijacked connections Shutdown does not touch: they get
		// the migrating close code, which is what they get when the router moves their
		// tenant, and they resync against the slot that is taking over.
		// Printed at zero too: the pass that found CLO-186 had three handoffs that closed no
		// subscriber and one that closed 504, and the absence of a line was the only way to
		// tell them apart.
		feedStart := time.Now()
		n := feedSrv.CloseMigrating("migrating, reconnect")
		feedMs = clog.MS(time.Since(feedStart))
		drain.Send(drain.Info().Int("connections", n).Float64("duration_ms", feedMs), "drain: feed subscribers closed with the migrating code")
	}
	// Everything from here to the exit used to be silent, which is the whole of KNOWN-ISSUES
	// 16: between "draining" and the kill at TimeoutStopSec the process said nothing, so a
	// stop that took 119 seconds and one that was never going to finish read the same to an
	// operator and to systemd. The phases speak for themselves now (the journal's "snapshot
	// started", "snapshot written" and "journal closed"), and these two bracket them.
	drained := time.Now()
	// The last position the engine reached, read while the cell is still open. The journal's
	// own "journal closed" line carries the exact sequence it ended on.
	atDrain, _ := cell.Applied()
	// CLO-176: the engine socket this slot is actually linked to right now, the same source
	// /healthz's engine_socket reads, captured before the drain below tears anything down. A
	// standby taking over from this slot uses it instead of its own configured socket order,
	// which is what stranded a fresh gateway on a retired engine slot on 2026-09-03: the
	// gateway step of that deploy started its standby after the engine step had already handed
	// engine-a off to engine-b, and the standby's -engine-socket list dialed engine-a first.
	releasingEngineSocket := cell.EngineSocket()
	drain.Send(drain.Info().Uint64("seq", atDrain).Float64("duration_ms", clog.MS(drained.Sub(closeStart))).
		Float64("listeners_ms", listenersMs).Int("listeners_timed_out", timedOut).Float64("feed_close_ms", feedMs).
		Int64("inflight_submits", cell.InflightSubmits()),
		"listeners drained, closing the journal")
	// The shutdown snapshot and the journal close are the phase a swapped box can spend minutes
	// in (KNOWN-ISSUES 16): reading a swapped-out heap back through disk to serialize it. closeTO
	// bounds the wait so a wedged close is diagnosable and this process still exits inside its
	// unit timeout instead of riding it out to a SIGKILL; the close itself keeps running in the
	// background either way, so a snapshot that does finish late is not wasted.
	drain.Next("journal")
	closeErr, ok := closer.wait(closeTO)
	if !ok {
		drain.Send(drain.Warn().Str("phase", "snapshot").Uint64("seq", atDrain).
			Float64("elapsed_ms", clog.MS(time.Since(drained))).
			Float64("timeout_ms", clog.MS(closeTO)).
			Int64("inflight_submits", cell.InflightSubmits()),
			"stop: phase deadline exceeded, exiting without waiting further")
		return fmt.Errorf("stop: phase %q exceeded its %s deadline", "snapshot", closeTO)
	}
	if closeErr != nil {
		drain.Fail(closeErr, "closing the journal failed, this cell stopped without a clean journal")
		return fmt.Errorf("closing the journal: %w", closeErr)
	}
	rep := cell.CloseReport()
	drain.Send(drain.Info().Uint64("seq", atDrain).
		Float64("duration_ms", clog.MS(time.Since(closeStart))).
		Float64("close_ms", clog.MS(time.Since(drained))).
		Int64("inflight_submits", rep.InflightSubmits).
		Float64("submissions_ms", rep.SubmissionsMs).Float64("pump_ms", rep.PumpMs).
		Float64("appenders_ms", rep.AppendersMs).Float64("sender_ms", rep.SenderMs).
		Float64("link_ms", rep.LinkMs).Float64("journal_ms", rep.JournalMs),
		"drained, journal closed")
	if released != nil {
		// The projector first (it must not overlap the new slot's), then the answer: where
		// the log ended, read from the hint the close just wrote. Everything after this line
		// (the shipper's last pass, the trace flush, retention and the dispatcher stopping)
		// happens with the new slot already writing.
		projStart := time.Now()
		stopProjector()
		projectorMs := clog.MS(time.Since(projStart))
		pos, ok := journal.ReadPosition(cfg.journalDir)
		if !ok {
			err := fmt.Errorf("the journal closed but left no position hint at %s", cfg.journalDir)
			released.Refuse(err)
			drain.Fail(err, "handoff: could not tell the standby where the log ended; it stands down and this slot has stopped")
			return err
		}
		if err := released.Release(pos, releasingEngineSocket); err != nil {
			drain.Fail(err, "handoff: the standby went away before it could be told; this slot has stopped")
			return err
		}
		drain.Send(drain.Info().Str("to_slot", released.Slot).Uint64("seq", pos.Seq).Str("segment", pos.Segment).
			Int64("offset", pos.Offset).Float64("duration_ms", clog.MS(time.Since(stopStart))).
			Float64("listeners_ms", listenersMs).Float64("feed_close_ms", feedMs).
			Float64("close_ms", rep.TotalMs).Float64("projector_ms", projectorMs).
			Int64("inflight_submits", rep.InflightSubmits).Float64("submissions_ms", rep.SubmissionsMs),
			"handoff: the journal was released to slot %s at seq %d", released.Slot, pos.Seq)
	}
	return nil
}

// shutdownWithin is http.Server.Shutdown bounded by ctx for real. Shutdown honours the
// context only in its idle-connection loop; before that it waits for every Serve loop to
// return, unbounded, and a Serve loop parked in a blocking accept(2) (a socket another process
// switched to blocking mode under this one: sandbox-1, 2026-09-04 16:22, 51 s) does not return
// until a connection arrives. Past the deadline the server is closed outright, the goroutine
// that is still inside Shutdown is left to end with the process, and the drain goes on.
func shutdownWithin(ctx context.Context, s *http.Server) error {
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(ctx) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = s.Close()
		return fmt.Errorf("%w (the server was closed outright)", ctx.Err())
	}
}

// engineHoldFor is how long a standby waits for the journal: the same patience as a submit
// waiting for an engine, unless a test shrank it.
func engineHoldFor(cfg config) time.Duration {
	if cfg.handoffDeadline > 0 {
		return cfg.handoffDeadline
	}
	return gateway.EngineHold
}

// smokeFileFor is the file a standby's smoke waits for: the flag when set, else
// gateway-smoke.attach under -journal, the same default shape as -gateway-handoff's.
func smokeFileFor(cfg config) string {
	if cfg.smokeFile != "" {
		return cfg.smokeFile
	}
	return filepath.Join(cfg.journalDir, "gateway-smoke.attach")
}

// smokeSecondsFor is the smoke's budget: cfg.smokeSeconds when a test shrank it, else
// CLOBBER_SMOKE_SECONDS, else 60s, the card's own default. Nothing inside this budget makes the
// standby accept a single request on the shared sockets; a standby that never sees the attach
// file inside it exits 1, and the active slot it never touched keeps serving.
func smokeSecondsFor(cfg config) time.Duration {
	if cfg.smokeSeconds > 0 {
		return cfg.smokeSeconds
	}
	if v := os.Getenv("CLOBBER_SMOKE_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 60 * time.Second
}

// engineNanosSource adapts the gateway's EngineNanos read (a drain of the engine's sampled time
// per market, over the boundary) to the projector's polling shape. A read that fails (no engine
// right now) drains nothing this flush, and the engine keeps accumulating for the next.
func engineNanosSource(g *gateway.Gateway) func() map[gateway.EngineMarketKey]int64 {
	return func() map[gateway.EngineMarketKey]int64 {
		got, err := g.EngineNanos(gateway.EngineNanosReq{})
		if err != nil {
			return nil
		}
		out := make(map[gateway.EngineMarketKey]int64, len(got.Entries))
		for _, e := range got.Entries {
			out[gateway.EngineMarketKey{Tenant: e.Tenant, Market: e.Market}] = e.Nanos
		}
		return out
	}
}

// dumpTape streams the tape to stdout. The pages are the same the admin surface serves, so what
// an operator sees on a scratch machine is byte for byte what the endpoint shows on the cell.
func dumpTape(cfg config, bucket blob.Store) error {
	tp := tape.New(cfg.journalDir, bucket, cfg.shipPrefix)
	ctx := context.Background()
	enc := json.NewEncoder(cfg.stdout)
	from := cfg.dumpFrom
	if from == 0 {
		from = 1
	}
	page, err := tp.Forward(ctx, from, 1000, tape.Filter{})
	if errors.Is(err, tape.ErrBelowFloor) && cfg.dumpFrom == 0 {
		// The oldest readable is above 1: ask the tape where that is by seeking the dawn.
		seq, ok, serr := tp.SeekTime(ctx, time.Unix(0, 0))
		if serr != nil {
			return serr
		}
		if !ok {
			return nil
		}
		page, err = tp.Forward(ctx, seq, 1000, tape.Filter{})
	}
	for {
		if err != nil {
			return err
		}
		for _, rec := range page.Data {
			if err := enc.Encode(rec); err != nil {
				return err
			}
		}
		if page.Exhausted {
			return nil
		}
		c, cerr := tape.ParseCursor(page.NextCursor)
		if cerr != nil {
			return cerr
		}
		page, err = tp.Continue(ctx, c, 1000, tape.Filter{})
	}
}

// processTag names which half of the cell this process is, on every series and span, so two
// processes of one cell never write the same series: cell for both halves in one process,
// gateway for the writer half alone (the engine half tags itself in split.go).
func processTag(cfg config) string {
	if cfg.mode == "gateway" {
		return "gateway"
	}
	return "cell"
}

// tagsEnv is the shared tag list for metrics and for the trace resource. CLOBBER_TAGS is the
// name; CLOBBER_DATADOG_TAGS is still read behind it so a box that predates the move keeps
// working until its env file is edited.
func tagsEnv() string {
	if v := os.Getenv("CLOBBER_TAGS"); v != "" {
		return v
	}
	return os.Getenv("CLOBBER_DATADOG_TAGS")
}
