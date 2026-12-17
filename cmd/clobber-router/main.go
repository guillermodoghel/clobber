// Command clobber-router is the stateless REST proxy in front of the cells
// (docs/MILESTONES.md "M5.2 Routing layer"). It holds no per-request state: any instance can
// serve any tenant, using only the signed routing.Table it currently holds.
//
// Normally that table comes from a live router.Client (W6-C1): one plain GET for the current
// table at startup, then a long-poll loop against the control plane (P4) that keeps the table
// current for the life of the process, falling back to a short poll on any error. -static-table
// skips all of that and loads one signed table from a local file once, for tests and
// clobberd -all-in-one: the client is not started in that mode, so the table never refreshes.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/internal/ratelimit"
	"github.com/clobberhq/clobber/router"
)

// version, buildSHA, buildTime and artifactHash are set at link time, the same way and by the
// same scripts as cmd/clobberd's:
//
//	-ldflags "-X main.buildSHA=$(git rev-parse HEAD) -X main.buildTime=$(date -u +%FT%TZ)
//	          -X main.artifactHash=$(deploy/artifact-hash.sh ./cmd/clobber-router)"
//
// They stay "unknown" for a plain go build, because a binary nobody stamped should say so rather
// than name a commit it may not be. /healthz publishes all of them, which is the only way
// anything can prove what the public door is running: before CLO-100 the router published none
// of it, and the only answer available was the manifest the deployer itself had written.
var (
	version      = "dev"
	buildSHA     = "unknown"
	buildTime    = "unknown"
	artifactHash = "unknown"
)

// buildStamp is what /healthz publishes. Dirty is not an ldflag: Go stamps vcs.modified into
// every build made from a repository, so it is the one field that cannot be wrong by omission.
//
// BehaviourVersion is filled in for the same reason the cell fills it in, and it means something
// slightly different here, which is worth stating rather than leaving to be inferred: the router
// applies no commands, so this is not semantics it implements. It names the engine the tree it
// was built from carries, which is what makes a router built from a different behaviour version
// than the cells behind it a visible fact instead of a surprise.
// shortSHA keeps the startup line readable without hiding that the binary was never stamped.
func shortSHA(sha string) string {
	if len(sha) >= 12 {
		return sha[:12]
	}
	return sha
}

func buildStamp() gateway.Build {
	b := gateway.Build{
		SHA: buildSHA, BuiltAt: buildTime, ArtifactHash: artifactHash,
		BehaviourVersion: engine.BehaviourVersion,
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.modified" {
				b.Dirty = s.Value == "true"
			}
		}
	}
	return b
}

type config struct {
	listen                 string
	cpURL                  string
	cpToken                string
	cpPubkey               string
	clientCert             string
	clientKey              string
	ca                     string
	dedicatedHostSuffix    string
	staticTable            string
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
	fallbackCell           string
	metricsListen          string
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "clobber-router:", err)
		os.Exit(1)
	}
}

func parseFlags(args []string) config {
	fs := flag.NewFlagSet("clobber-router", flag.ExitOnError)
	var cfg config
	fs.StringVar(&cfg.listen, "listen", ":8443", "address to serve the routing proxy on")
	fs.StringVar(&cfg.cpURL, "cp-url", "", "control plane base URL, for GET /cp/v1/routing")
	fs.StringVar(&cfg.cpToken, "cp-token", "", "bearer token for the control plane's router audience")
	fs.StringVar(&cfg.cpPubkey, "cp-pubkey", "", "hex ed25519 public key the control plane signs routing tables with")
	fs.StringVar(&cfg.clientCert, "client-cert", "", "client certificate for mTLS to cells; empty means plain HTTP (tests, -all-in-one)")
	fs.StringVar(&cfg.clientKey, "client-key", "", "client key matching -client-cert")
	fs.StringVar(&cfg.ca, "ca", "", "CA that signed the cells' router-listener server certificates")
	fs.StringVar(&cfg.dedicatedHostSuffix, "dedicated-host-suffix", "",
		"hostname suffix for the Dedicated per-environment path, e.g. .clobberhq.com; the environment id is the first label")
	fs.StringVar(&cfg.staticTable, "static-table", "",
		"path to a signed routing table JSON (the GET /cp/v1/routing wire shape) for tests and -all-in-one; if set, -cp-url is not polled and the live client is not started")
	fs.IntVar(&cfg.rateLimit, "rate-limit", ratelimit.DefaultRatePerSecond,
		"edge rate limit per API key for the \"other\" request class (everything but the order path), sustained requests per second, on every plan; 0 removes the per-key bucket for this class (a tenant with a plan is still charged its plan's rate; every rate flag at 0 switches the edge limiter off entirely, plans included); same default as clobberd")
	fs.IntVar(&cfg.rateBurst, "rate-burst", ratelimit.DefaultRateBurst,
		"edge rate limit bucket depth (burst) per API key, \"other\" class; same default as clobberd")
	fs.IntVar(&cfg.rateLimitTenant, "rate-limit-tenant", ratelimit.Inherit,
		"FALLBACK edge rate limit per ENVIRONMENT for the \"other\" class, sustained requests per second, charged only to a tenant whose plan the routing table does not name; a tenant with a plan is charged the contract's table (sandbox 20, production 100, dedicated 1000) regardless of this flag; defaults to -rate-limit; same default as clobberd")
	fs.IntVar(&cfg.rateBurstTenant, "rate-burst-tenant", ratelimit.Inherit,
		"fallback edge rate limit bucket depth (burst) per environment, \"other\" class, for a tenant without a plan; defaults to -rate-burst; same default as clobberd")
	fs.IntVar(&cfg.rateLimitAccount, "rate-limit-account", 0,
		"edge rate limit per ACCOUNT for the \"other\" class, sustained requests per second; 0 (the default) leaves the account bucket off; same default as clobberd")
	fs.IntVar(&cfg.rateBurstAccount, "rate-burst-account", ratelimit.Inherit,
		"edge rate limit bucket depth (burst) per account, \"other\" class; ignored while -rate-limit-account is 0; same default as clobberd")
	fs.IntVar(&cfg.rateLimitOrders, "rate-limit-orders", ratelimit.DefaultOrdersRatePerSecond,
		"edge rate limit per API key for the ORDER path (place, cancel, batch, cancel_all), sustained requests per second, on every plan; 0 removes the per-key bucket for this class (a tenant with a plan is still charged its plan's rate; every rate flag at 0 switches the edge limiter off entirely, plans included); same default as clobberd")
	fs.IntVar(&cfg.rateBurstOrders, "rate-burst-orders", ratelimit.DefaultOrdersRateBurst,
		"edge rate limit bucket depth (burst) per API key, orders class; same default as clobberd")
	fs.IntVar(&cfg.rateLimitOrdersTenant, "rate-limit-orders-tenant", ratelimit.Inherit,
		"FALLBACK edge rate limit per ENVIRONMENT for the orders class, sustained requests per second, charged only to a tenant whose plan the routing table does not name; a tenant with a plan is charged the contract's table (sandbox 50, production 500, dedicated unmetered) regardless of this flag; defaults to -rate-limit-orders; same default as clobberd")
	fs.IntVar(&cfg.rateBurstOrdersTenant, "rate-burst-orders-tenant", ratelimit.Inherit,
		"fallback edge rate limit bucket depth (burst) per environment, orders class, for a tenant without a plan; defaults to -rate-burst-orders; same default as clobberd")
	fs.IntVar(&cfg.rateLimitOrdersAccount, "rate-limit-orders-account", 0,
		"edge rate limit per ACCOUNT for the orders class, sustained requests per second; 0 (the default) leaves the account bucket off; same default as clobberd")
	fs.IntVar(&cfg.rateBurstOrdersAccount, "rate-burst-orders-account", ratelimit.Inherit,
		"edge rate limit bucket depth (burst) per account, orders class; ignored while -rate-limit-orders-account is 0; same default as clobberd")
	fs.StringVar(&cfg.fallbackCell, "fallback-cell", "",
		"W9-C5: id of a cell (already present in the routing table) to send an unrecognized ck_/pk_ credential to, instead of refusing it, while its tenants and keys are still being backfilled into the control plane; empty disables the fallback")
	fs.StringVar(&cfg.metricsListen, "metrics-listen", "",
		"CLO-158: address for a second http.Server serving GET /metrics (per tenant hold gauges included); empty (the default) means metrics are off. Never the address the tunnel dials: the public mux never mounts /metrics")
	fs.Parse(args)
	return cfg
}

func run(args []string, stdout, stderr io.Writer) error {
	cfg := parseFlags(args)

	if cfg.cpPubkey == "" {
		return fmt.Errorf("-cp-pubkey is required")
	}
	pub, err := parsePubkey(cfg.cpPubkey)
	if err != nil {
		return err
	}

	log := clog.New(stderr, clog.DefaultOptions()).Component("router")

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	routerCfg := router.Config{
		Build:               buildStamp(),
		CPURL:               cfg.cpURL,
		CPToken:             cfg.cpToken,
		Pubkey:              pub,
		ClientCert:          cfg.clientCert,
		ClientKey:           cfg.clientKey,
		CA:                  cfg.ca,
		DedicatedHostSuffix: cfg.dedicatedHostSuffix,
		FallbackCellID:      routing.CellID(cfg.fallbackCell),
		Limiter: ratelimit.New(ratelimit.RatesFromFlags(
			ratelimit.ScopeRatesFromFlags(cfg.rateLimitOrders, cfg.rateBurstOrders,
				cfg.rateLimitOrdersTenant, cfg.rateBurstOrdersTenant,
				cfg.rateLimitOrdersAccount, cfg.rateBurstOrdersAccount),
			ratelimit.ScopeRatesFromFlags(cfg.rateLimit, cfg.rateBurst,
				cfg.rateLimitTenant, cfg.rateBurstTenant, cfg.rateLimitAccount, cfg.rateBurstAccount))),
		Logger: log,
	}
	if cfg.staticTable != "" {
		signed, err := loadStaticTable(cfg.staticTable)
		if err != nil {
			return fmt.Errorf("loading -static-table: %w", err)
		}
		routerCfg.StaticTable = signed
	} else if cfg.cpURL == "" {
		return fmt.Errorf("one of -static-table or -cp-url is required")
	}

	asm, err := router.New(ctx, routerCfg)
	if err != nil {
		return fmt.Errorf("building the router: %w", err)
	}
	if asm.Client != nil {
		fmt.Fprintln(stdout, "clobber-router: waiting for the first routing table from the control plane")
		select {
		case <-asm.Client.Ready():
		case <-ctx.Done():
			return fmt.Errorf("shut down before a routing table was ever received")
		}
	}

	listeners, where, err := routerListeners(cfg.listen, os.Getenv, os.Getpid())
	if err != nil {
		return err
	}

	// The startup line names the build, so a log alone answers "what is this process" without a
	// round trip to /healthz. It is the same version string clobberd logs, from the same flag.
	// It also names where the listening socket(s) came from, because under socket activation the
	// -listen flag is no longer what decides the address: the unit's .socket file is.
	fmt.Fprintf(stdout, "clobber-router: %s (%s), listening on %s, table version %d, %d cells\n",
		version, shortSHA(buildSHA), where, asm.Holder.Version(), asm.Holder.CellCount())

	// The hold gauges (CLO-158, docs/deploy-safe-load-campaign.md "Prerequisites"): this
	// process's own registry, since the router has no cell behind it to share one with. Render
	// still emits the cell's own families as zeros, which is accepted: a scrape of the router is
	// read by name, not by absence.
	metrics := gateway.NewMetricsRegistry()
	// The four totals are counters by meaning (they only rise), but AddGauge is what the
	// registry offers, and a monotonically rising gauge reads the same way at the intake; there
	// is no separate counter API to register through.
	metrics.AddGauge("clobber_router_hold_held_total", "Requests the migration hold has ever held.",
		func() []gateway.Sample { return []gateway.Sample{{Value: float64(asm.Hold.Stats().Held)}} })
	metrics.AddGauge("clobber_router_hold_released_total", "Held requests a table publish released before their deadline.",
		func() []gateway.Sample { return []gateway.Sample{{Value: float64(asm.Hold.Stats().Released)}} })
	metrics.AddGauge("clobber_router_hold_expired_total", "Held requests that went through on the deadline instead of a release.",
		func() []gateway.Sample { return []gateway.Sample{{Value: float64(asm.Hold.Stats().Expired)}} })
	metrics.AddGauge("clobber_router_hold_overflowed_total", "Requests that skipped the hold queue because it was full.",
		func() []gateway.Sample { return []gateway.Sample{{Value: float64(asm.Hold.Stats().Overflowed)}} })
	metrics.AddGauge("clobber_router_hold_waiting", "Requests held right now, per tenant.",
		func() []gateway.Sample {
			byTenant := asm.Hold.WaitingByTenant()
			samples := make([]gateway.Sample, 0, len(byTenant))
			for tenant, n := range byTenant {
				samples = append(samples, gateway.Sample{Tenant: string(tenant), Value: float64(n)})
			}
			return samples
		})

	// The metrics listener is deliberately not the public door: the tunnel dials -listen, and
	// per-tenant gauges must not be served there (coordinator decision, CLO-158). -metrics-listen
	// off (the default) means no /metrics anywhere.
	var metricsSrv *http.Server
	if cfg.metricsListen != "" {
		metricsMux := http.NewServeMux()
		metricsMux.Handle("/metrics", metrics.Handler())
		metricsSrv = &http.Server{Addr: cfg.metricsListen, Handler: metricsMux}
		metricsLn, err := net.Listen("tcp", cfg.metricsListen)
		if err != nil {
			return fmt.Errorf("listening for -metrics-listen on %s: %w", cfg.metricsListen, err)
		}
		go metricsSrv.Serve(metricsLn)
		fmt.Fprintf(stdout, "clobber-router: metrics on %s\n", cfg.metricsListen)
	}

	// The metrics push, this process's own registry under its own process tag (copied from
	// cmd/clobberd/split.go's engine-side push). pushCtx/pushCancel/pushDone are always built,
	// even when the push never starts, so the cleanup below is one unconditional defer rather
	// than a cancel func that only some paths call (which is what go vet's lostcancel wants).
	pushCtx, pushCancel := context.WithCancel(context.Background())
	defer pushCancel()
	pushDone := make(chan struct{})
	close(pushDone)
	if key := os.Getenv("CLOBBER_NEWRELIC_LICENSE_KEY"); key != "" {
		cellID := os.Getenv("CLOBBER_CELL_ID")
		if cellID == "" {
			cellID = "unknown"
		}
		metricTags := []string{"cell:" + cellID, "process:router"}
		for _, t := range strings.Split(os.Getenv("CLOBBER_TAGS"), ",") {
			if t = strings.TrimSpace(t); t != "" {
				metricTags = append(metricTags, t)
			}
		}
		push := gateway.NewNewRelic(metrics, key, os.Getenv("CLOBBER_NEWRELIC_REGION"), metricTags)
		push.Log = log.Component("newrelic")
		pushDone = make(chan struct{})
		go func() {
			defer close(pushDone)
			push.Run(pushCtx)
		}()
		fmt.Fprintf(stdout, "clobber-router: newrelic export on, endpoint %s, tags %v\n", push.Endpoint, metricTags)
	}

	// SIGTERM stops the listeners and lets in-flight requests finish, briefly. Without this the
	// process served until systemd's stop timeout and got SIGKILLed 15 s later, which is what
	// every control plane restart did to the sandbox's router on 2026-09-02 while the unit still
	// tied the two together. A router is stateless, so there is nothing else to drain.
	//
	// Under socket activation Shutdown closes THIS process's copy of each descriptor; systemd
	// keeps the sockets it opened, so connections that arrive between this process closing and
	// the next one accepting queue in the kernel backlog instead of being refused (CLO-156).
	srv := &http.Server{Handler: asm.Handler}
	served := make(chan error, len(listeners))
	for _, ln := range listeners {
		ln := ln
		go func() { served <- srv.Serve(ln) }()
	}
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, stop := context.WithTimeout(context.Background(), routerShutdownGrace)
	defer stop()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		fmt.Fprintf(stderr, "clobber-router: shutdown: %v\n", err)
	}
	if metricsSrv != nil {
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			fmt.Fprintf(stderr, "clobber-router: metrics shutdown: %v\n", err)
		}
	}
	pushCancel()
	<-pushDone
	fmt.Fprintln(stdout, "clobber-router: stopped")
	return nil
}

// routerShutdownGrace is how long a stopping router lets in-flight requests finish. Well under
// the unit's TimeoutStopSec, so a stop is a stop and never a kill.
const routerShutdownGrace = 5 * time.Second

// listenFDStart is the first descriptor systemd passes to an activated service, fixed at 3 by
// sd_listen_fds(3): 0, 1 and 2 are the standard streams.
const listenFDStart = 3

// routerListeners answers with every socket to serve on and how the start line should describe
// them.
//
// Two ways in. Under systemd socket activation (CLO-156) systemd owns the listening sockets and
// hands them over already bound, which is what makes a restart of the unit cost latency instead
// of refusals: a socket never closes, so a connection arriving while no process holds it waits
// in the kernel backlog until the new one accepts. That is the whole mechanism, and it is why
// the router does not bind the address itself on the box any more. Otherwise (a laptop, a test,
// clobberd -all-in-one: nothing sets LISTEN_FDS) it binds -listen exactly as it always did, and
// answers with exactly one listener.
//
// Since CLO-158 a unit's .socket file may carry more than one ListenStream (the deploy-safe load
// campaign adds the box's private IP alongside the tunnel's loopback address), and the router
// takes every one of them, serving the same mux on each: fd 3 stays first, so sandbox-1's
// existing 127.0.0.1:8082 keeps its place in the startup line regardless of how many follow it.
func routerListeners(addr string, getenv func(string) string, pid int) ([]net.Listener, string, error) {
	n, err := listenFDs(getenv, pid)
	if err != nil {
		return nil, "", err
	}
	if n == 0 {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, "", fmt.Errorf("listening on %s: %w", addr, err)
		}
		return []net.Listener{ln}, addr, nil
	}
	files := make([]*os.File, n)
	for i := range files {
		files[i] = os.NewFile(uintptr(listenFDStart+i), fmt.Sprintf("clobber-router.socket.%d", i))
	}
	listeners, err := listenersFromFiles(files)
	if err != nil {
		return nil, "", err
	}
	addrs := make([]string, len(listeners))
	for i, ln := range listeners {
		addrs[i] = ln.Addr().String()
	}
	where := "systemd socket: " + addrs[0]
	if len(addrs) > 1 {
		where = "systemd sockets: " + strings.Join(addrs, ", ")
	}
	return listeners, where, nil
}

// listenersFromFiles turns descriptors that are already listening sockets into net.Listeners,
// fd order preserved, so fd 3 (sandbox-1's 127.0.0.1:8082) stays first regardless of how many
// follow it. Split out of routerListeners so a test can hand it real files without needing fd 3
// itself to be free.
func listenersFromFiles(files []*os.File) ([]net.Listener, error) {
	listeners := make([]net.Listener, 0, len(files))
	for i, f := range files {
		ln, err := listenerFromFile(f)
		if err != nil {
			for _, opened := range listeners {
				opened.Close()
			}
			return nil, fmt.Errorf("taking the socket systemd passed in (fd index %d): %w", i, err)
		}
		listeners = append(listeners, ln)
	}
	return listeners, nil
}

// listenerFromFile turns a descriptor that is already a listening socket into a net.Listener.
// net.FileListener duplicates the descriptor, so the file handed in is this function's to close:
// the listener it returns owns a copy of its own, and closing that copy (which is what
// srv.Shutdown does) leaves systemd's socket alone.
func listenerFromFile(f *os.File) (net.Listener, error) {
	defer f.Close()
	return net.FileListener(f)
}

// listenFDs is sd_listen_fds(3) reduced to what the router needs: how many sockets systemd
// passed to THIS process, 0 when it passed none.
//
// LISTEN_PID guards against inheriting the variables rather than the sockets: a child of an
// activated service sees LISTEN_FDS in its environment and no descriptors at all, and would
// otherwise take fd 3 for a listener, whatever fd 3 happened to be. Any count is accepted (CLO-158):
// the router now serves the same mux on every inherited socket, so a unit whose .socket file
// grows a second ListenStream (the deploy-safe load campaign's private IP, alongside the tunnel's
// loopback address) is served, not refused.
func listenFDs(getenv func(string) string, pid int) (int, error) {
	raw := getenv("LISTEN_FDS")
	if raw == "" {
		return 0, nil
	}
	if owner := getenv("LISTEN_PID"); owner != "" && owner != strconv.Itoa(pid) {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("LISTEN_FDS=%q is not a number: %w", raw, err)
	}
	return n, nil
}

func parsePubkey(s string) (ed25519.PublicKey, error) {
	raw, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("-cp-pubkey must be hex: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("-cp-pubkey decodes to %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// loadStaticTable reads a -static-table file: the same GET /cp/v1/routing wire shape, decoded
// with router.DecodeRoutingWire so the two paths agree byte for byte on what the shape means.
func loadStaticTable(path string) (routing.Signed, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return routing.Signed{}, err
	}
	return router.DecodeRoutingWire(b)
}
