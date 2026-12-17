// -all-in-one (W8-B8, docs/MILESTONES.md "M5.2 Packaging"): the control plane, one cell and the
// router, in this one process, for local dev and the self-hosted demo. Same binaries the split
// topology uses; -all-in-one is a flag, not a fork.
//
// Startup order: control plane (memory store, a fresh ed25519 signing key), then the cell
// (loopback REST/admin, the router-fed mTLS listener behind certs generated into -certs-dir or a
// temp dir), then the cell registered in the control plane as shared cell "local" in region
// "local", then -bootstrap (if given) placed through the control plane so its printed admin key
// is indexed and routable, then the router on the public -listen with a live table client
// pointed at the in-process control plane. Shutdown drains in the reverse order: router, cell,
// control plane.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/clobberhq/clobber/internal/ratelimit"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/clobberhq/clobber/controlplane"
	"github.com/clobberhq/clobber/internal/clog"
	"github.com/clobberhq/clobber/router"
)

// allInOneCellID and allInOneRegion name the one cell -all-in-one runs and registers, per the
// card: shared cell "local" in region "local".
const (
	allInOneCellID = "local"
	allInOneRegion = "local"
)

// allInOneReadyTimeout bounds how long -all-in-one waits for the cell to bind its listeners and
// the router to receive its first routing table, before giving up rather than hanging forever on
// a misconfiguration.
const allInOneReadyTimeout = 20 * time.Second

// runAllInOne assembles and serves the control plane, one cell and the router in this process
// until SIGTERM or SIGINT, then drains router, cell, control plane in that order.
func runAllInOne(cfg config) error {
	if cfg.journalDir == "" {
		return fmt.Errorf("-all-in-one requires -journal")
	}
	if (cfg.tlsCert == "") != (cfg.tlsKey == "") {
		return fmt.Errorf("-tls-cert and -tls-key must both be set, or both empty")
	}

	logOpts, err := clog.ParseOptions(logSpecOf(cfg))
	if err != nil {
		return err
	}
	lg := clog.New(cfg.stderr, logOpts).Str("version", version)
	controlplane.SetLogger(lg)
	lg = lg.Component("clobberd-all-in-one")

	// One process holding three, so its boot and its stop are brackets around three more: the
	// cell's own boot and drain nest inside these, under their own component and routine.
	bootAt := time.Now()
	up := allInOneBootRoutine(lg).Start("start")
	up.Announce("the control plane, a cell and a router in one process, %d steps to serving", allInOneBootSteps)
	var down *clog.Run
	stopAt := time.Now()
	defer func() {
		down.Send(down.Done().Float64("duration_ms", clog.MS(time.Since(stopAt))), "all-in-one stopped")
	}()

	certsDir := cfg.certsDir
	if certsDir == "" {
		certsDir, err = os.MkdirTemp("", "clobber-all-in-one-certs-")
		if err != nil {
			return fmt.Errorf("all-in-one: creating a temp certs dir: %w", err)
		}
	} else if err := os.MkdirAll(certsDir, 0o700); err != nil {
		return fmt.Errorf("all-in-one: -certs-dir: %w", err)
	}
	certsDir, err = filepath.Abs(certsDir)
	if err != nil {
		return fmt.Errorf("all-in-one: resolving -certs-dir: %w", err)
	}
	if _, statErr := os.Stat(filepath.Join(certsDir, "ca.crt")); os.IsNotExist(statErr) {
		if err := genCellCA(certsDir, nil, io.Discard); err != nil {
			return fmt.Errorf("all-in-one: generating the cell CA: %w", err)
		}
	} else if statErr != nil {
		return fmt.Errorf("all-in-one: checking %s: %w", certsDir, statErr)
	}
	up.Next("certs")
	up.Send(up.Info().Str("dir", certsDir), "cell CA and leaves ready")

	// The control plane: memory store, a fresh signing key and fresh dashboard/router bearer
	// tokens, generated once per process. Printed once, like the bootstrap key, so a local
	// dashboard or a script can use them.
	cpPub, cpPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("all-in-one: generating the control plane signing key: %w", err)
	}
	// -cp-token-dashboard and -cp-token-router are honoured when given, so a dashboard or a
	// script started as a separate process can share them; otherwise both are minted here.
	dashboardToken := cfg.cpTokenDashboard
	if dashboardToken == "" {
		if dashboardToken, err = randomToken(); err != nil {
			return err
		}
	}
	routerToken := cfg.cpTokenRouter
	if routerToken == "" {
		if routerToken, err = randomToken(); err != nil {
			return err
		}
	}

	cpStore := controlplane.NewMemStore()
	defer cpStore.Close()
	cpSrv, err := controlplane.NewServer(cpStore, dashboardToken, routerToken, cpPriv)
	if err != nil {
		return fmt.Errorf("all-in-one: building the control plane: %w", err)
	}
	cpCtx, cpCancel := context.WithCancel(context.Background())
	defer cpCancel()
	// The scraper, the migration scheduler and the rebalancer all start once the cell is
	// registered below, not here: Scraper.Run scrapes once immediately on start, and chooseCell
	// (placement.go) refuses a shared cell with no scrape result yet, so starting the scraper
	// before the cell exists in the store would waste that one free scrape and leave the
	// bootstrap placement racing the next tick.

	cpListenAddr := cfg.cpListen
	if cpListenAddr == "" {
		cpListenAddr = "127.0.0.1:0"
	}
	cpLn, err := net.Listen("tcp", cpListenAddr)
	if err != nil {
		return fmt.Errorf("all-in-one: -cp-listen: %w", err)
	}
	defer cpLn.Close()
	cpHTTP := &http.Server{Handler: cpSrv}
	cpServeErr := make(chan error, 1)
	go func() { cpServeErr <- cpHTTP.Serve(cpLn) }()
	cpBaseURL := "http://" + cpLn.Addr().String()
	// Printed once, like the bootstrap key: a separate dashboard process needs CP_URL and
	// CP_TOKEN, and a router outside this process needs the router token.
	fmt.Fprintf(cfg.stdout, "all-in-one: control plane %s\n", cpBaseURL)
	fmt.Fprintf(cfg.stdout, "all-in-one: cp-token-dashboard %s\n", dashboardToken)
	fmt.Fprintf(cfg.stdout, "all-in-one: cp-token-router %s\n", routerToken)
	up.Next("controlplane")
	up.Send(up.Info().Str("addr", cpLn.Addr().String()), "control plane on (in-process, memory store)")

	// The cell: loopback REST and admin listeners, the router-fed mTLS listener behind the certs
	// above. Everything else (journal, snapshots, projection, shipping) rides cfg unchanged, per
	// the card: "everything else about the cell works as in cell mode".
	adminToken, err := randomToken()
	if err != nil {
		return err
	}
	adminTokenFile := filepath.Join(certsDir, "cell-admin.token")
	if err := os.WriteFile(adminTokenFile, []byte(adminToken), 0o600); err != nil {
		return fmt.Errorf("all-in-one: writing the cell admin token: %w", err)
	}

	cellCfg := cfg
	cellCfg.allInOne = false
	cellCfg.listen = "127.0.0.1:0"
	cellCfg.adminListen = "127.0.0.1:0"
	cellCfg.adminToken = adminToken
	cellCfg.feedListen = ""
	cellCfg.routerListen = "127.0.0.1:0"
	cellCfg.certsDir = certsDir
	cellCfg.cellID = allInOneCellID
	// The bootstrap tenant is placed through the control plane below, once the cell is
	// registered, so its key is indexed and the router can resolve it. Minting it here too,
	// straight on the cell, would leave a second unindexed admin key nobody prints.
	cellCfg.bootstrap = ""
	cellExtStop := make(chan struct{})
	cellCfg.extStop = cellExtStop

	var cellPublicAddr, cellAdminAddr, cellRouterAddr net.Addr
	var readyWG sync.WaitGroup
	readyWG.Add(2)
	cellCfg.onReady = func(public, admin net.Addr) {
		cellPublicAddr, cellAdminAddr = public, admin
		readyWG.Done()
	}
	cellCfg.onRouterReady = func(addr net.Addr) {
		cellRouterAddr = addr
		readyWG.Done()
	}
	cellReady := make(chan struct{})
	go func() { readyWG.Wait(); close(cellReady) }()

	cellErr := make(chan error, 1)
	go func() { cellErr <- run(cellCfg) }()

	select {
	case <-cellReady:
	case err := <-cellErr:
		cpCancel()
		if err != nil {
			return fmt.Errorf("all-in-one: cell failed to start: %w", err)
		}
		return fmt.Errorf("all-in-one: cell exited before it was ready")
	case <-time.After(allInOneReadyTimeout):
		return fmt.Errorf("all-in-one: cell did not become ready within %s", allInOneReadyTimeout)
	}
	up.Next("cell")
	up.Send(up.Info().Str("admin_addr", cellAdminAddr.String()).Str("router_addr", cellRouterAddr.String()),
		"cell on")

	// Register the cell, through the control plane's own HTTP API, the same way an operator
	// would: shared, region "local", REST and the feed both live on the mTLS router listener
	// (gateway's own composition), so router_url and feed_url share that address and differ only
	// by feed_url's exact path; the admin listener is api_url's loopback sibling and admin_url;
	// the admin token travels by file reference.
	cellDTO := map[string]string{
		"id":         allInOneCellID,
		"region":     allInOneRegion,
		"kind":       "shared",
		"api_url":    "http://" + cellPublicAddr.String(),
		"admin_url":  "http://" + cellAdminAddr.String(),
		"router_url": "https://" + cellRouterAddr.String(),
		// router/ws.go's WSHandler dials FeedURL directly (not through Proxies, whose Director
		// only rewrites scheme and host), so it needs the cell's exact feed path, not just its
		// origin, and the wss scheme the mTLS dialer expects.
		"feed_url":        "wss://" + cellRouterAddr.String() + "/v1/feed",
		"admin_token_ref": adminTokenFile,
	}
	if err := cpCall(cpBaseURL, dashboardToken, http.MethodPost, "/cp/v1/cells", cellDTO, nil); err != nil {
		return fmt.Errorf("all-in-one: registering the cell: %w", err)
	}
	up.Next("register")
	up.Send(up.Info().Str("cell_id", allInOneCellID).Str("region", allInOneRegion),
		"cell registered with the control plane")

	// Now that the cell has a row, start the scraper, the migration scheduler and the
	// rebalancer: placement's chooseCell needs a successful scrape of this cell before it will
	// place anything on it, which is why the bootstrap placement below retries briefly rather
	// than assuming the scraper's first background pass has already landed.
	cpSrv.StartScraper(cpCtx)
	cpSrv.StartMigrationScheduler(cpCtx, cpMigrationSchedulerInterval)
	cpSrv.StartRebalancer(cpCtx)
	up.Next("loops")
	up.Send(up.Info().Float64("migrations_ms", clog.MS(cpMigrationSchedulerInterval)),
		"control plane loops on: the scraper, the migration scheduler and the rebalancer")

	if cfg.bootstrap == "" {
		up.Skip("bootstrap")
	} else {
		envReq := map[string]string{
			"env_id": cfg.bootstrap,
			"kind":   "sandbox",
			"region": allInOneRegion,
		}
		var envResp struct {
			Key struct {
				Secret string `json:"secret"`
			} `json:"key"`
		}
		if err := cpCallRetry(cpBaseURL, dashboardToken, "/cp/v1/environments", envReq, &envResp); err != nil {
			return fmt.Errorf("all-in-one: placing the bootstrap tenant: %w", err)
		}
		// postEnvironment's own key is never indexed into the routing table (only
		// POST .../keys does that, controlplane/keys.go postKey): mint a second admin key
		// through the control plane and print that one, so the key this process shows is the
		// one the router can actually resolve. The first key still works directly against the
		// cell's admin-fed listeners; it is simply not the one handed to the operator.
		keyReq := map[string]string{"role": "admin", "kind": "test"}
		var keyResp struct {
			Key struct {
				Secret string `json:"secret"`
			} `json:"key"`
		}
		if err := cpCall(cpBaseURL, dashboardToken, http.MethodPost,
			"/cp/v1/environments/"+cfg.bootstrap+"/keys", keyReq, &keyResp); err != nil {
			return fmt.Errorf("all-in-one: minting the bootstrap key: %w", err)
		}
		fmt.Fprintln(cfg.stdout, keyResp.Key.Secret)
		up.Next("bootstrap")
		up.Send(up.Info().Str("env_id", cfg.bootstrap).Str("kind", "sandbox"),
			"bootstrap environment placed, its admin key printed to stdout")
	}

	// The router: a live table client against the in-process control plane, mTLS to the cell
	// with the router client leaf -gen-cell-ca wrote.
	routerCtx, routerCancel := context.WithCancel(context.Background())
	defer routerCancel()
	asm, err := router.New(routerCtx, router.Config{
		CPURL:      cpBaseURL,
		CPToken:    routerToken,
		Pubkey:     cpPub,
		ClientCert: filepath.Join(certsDir, "router.crt"),
		ClientKey:  filepath.Join(certsDir, "router.key"),
		CA:         filepath.Join(certsDir, "ca.crt"),
		Limiter: ratelimit.New(ratelimit.RatesFromFlags(
			ratelimit.ScopeRatesFromFlags(ratelimit.DefaultOrdersRatePerSecond, ratelimit.DefaultOrdersRateBurst,
				ratelimit.Inherit, ratelimit.Inherit, 0, ratelimit.Inherit),
			ratelimit.ScopeRatesFromFlags(ratelimit.DefaultRatePerSecond, ratelimit.DefaultRateBurst,
				ratelimit.Inherit, ratelimit.Inherit, 0, ratelimit.Inherit))),
		Logger: lg.Component("router"),
	})
	if err != nil {
		return fmt.Errorf("all-in-one: building the router: %w", err)
	}
	select {
	case <-asm.Ready():
	case <-time.After(allInOneReadyTimeout):
		return fmt.Errorf("all-in-one: router did not receive a routing table within %s", allInOneReadyTimeout)
	}

	publicAddr := cfg.listen
	if publicAddr == "" {
		publicAddr = ":8080"
	}
	publicLn, err := net.Listen("tcp", publicAddr)
	if err != nil {
		return err
	}
	defer publicLn.Close()
	var tlsConf *tls.Config
	if cfg.tlsCert != "" {
		cert, err := tls.LoadX509KeyPair(cfg.tlsCert, cfg.tlsKey)
		if err != nil {
			return fmt.Errorf("all-in-one: loading -tls-cert/-tls-key: %w", err)
		}
		tlsConf = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	publicHTTP := &http.Server{Handler: asm.Handler, TLSConfig: tlsConf}
	publicServeErr := make(chan error, 1)
	go func() {
		if tlsConf != nil {
			publicServeErr <- publicHTTP.ServeTLS(publicLn, "", "")
		} else {
			publicServeErr <- publicHTTP.Serve(publicLn)
		}
	}()
	up.Send(up.Done().Str("addr", publicLn.Addr().String()).Bool("tls", tlsConf != nil),
		"router on (all-in-one public listener)")
	if cfg.onReady != nil {
		cfg.onReady(publicLn.Addr(), nil)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(stop)

	dr := allInOneDrainRoutine(lg)
	select {
	case sig := <-stop:
		stopAt = time.Now()
		trigger := signalTrigger(sig)
		down = dr.Start(trigger, clog.F("uptime_ms", clog.MS(time.Since(bootAt))))
		down.Announce("%s, in reverse order (router, cell, control plane), all-in-one: draining",
			strings.ToUpper(trigger))
	case err := <-publicServeErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("all-in-one: router: %w", err)
		}
	case err := <-cellErr:
		return fmt.Errorf("all-in-one: cell exited: %w", err)
	case err := <-cpServeErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("all-in-one: control plane exited: %w", err)
		}
	}

	// Drain in reverse order: router (stop accepting new proxied requests), then the cell
	// (finish and journal whatever the router already sent it), then the control plane (nothing
	// left that needs it once the cell is closed).
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), drainTimeout)
	defer shutdownCancel()
	down.Next("router")
	if err := publicHTTP.Shutdown(shutdownCtx); err != nil {
		down.Send(down.Warn().Err(err), "all-in-one: router did not shut down inside the timeout")
	} else {
		down.Send(down.Info(), "all-in-one: router stopped accepting")
	}
	routerCancel()

	down.Next("cell")
	close(cellExtStop)
	select {
	case err := <-cellErr:
		if err != nil {
			down.Send(down.Warn().Err(err), "all-in-one: cell exited with an error")
		} else {
			down.Send(down.Info(), "all-in-one: cell stopped, its journal closed")
		}
	case <-time.After(closeTimeout + shipFlushTimeout):
		down.Send(down.Warn().Float64("budget_ms", clog.MS(closeTimeout+shipFlushTimeout)),
			"all-in-one: cell did not stop inside its own drain budget")
	}

	down.Next("controlplane")
	cpCancel()
	cpShutdownCtx, cpShutdownCancel := context.WithTimeout(context.Background(), cpDrainTimeout)
	defer cpShutdownCancel()
	if err := cpHTTP.Shutdown(cpShutdownCtx); err != nil {
		down.Send(down.Warn().Err(err), "all-in-one: control plane did not shut down inside the timeout")
	} else {
		down.Send(down.Info(), "all-in-one: control plane stopped")
	}

	return nil
}

// randomToken mints a 32-byte random token, hex encoded: bearer tokens and the cell admin token
// -all-in-one generates for itself, never persisted, never accepted as a flag.
func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("all-in-one: generating a token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// cpCallRetryBudget and cpCallRetryInterval bound cpCallRetry: the scraper's first background
// pass over the freshly registered cell (server.go's StartScraper) can still be in flight when
// the bootstrap placement below fires, and placement.go's chooseCell refuses a shared cell with
// no scrape result yet. A loopback /healthz call takes microseconds, so this budget is generous.
const (
	cpCallRetryBudget   = 5 * time.Second
	cpCallRetryInterval = 50 * time.Millisecond
)

// cpCallRetry is cpCall(POST), retried on failure until cpCallRetryBudget elapses: the one call
// on this path (placing the bootstrap tenant) that can race the scraper's first pass rather than
// a genuine misconfiguration.
func cpCallRetry(baseURL, token, path string, body, out any) error {
	deadline := time.Now().Add(cpCallRetryBudget)
	var err error
	for {
		if err = cpCall(baseURL, token, http.MethodPost, path, body, out); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(cpCallRetryInterval)
	}
}

// cpCall sends one bearer-authenticated JSON request to the in-process control plane and decodes
// its body into out (nil to discard it), refusing anything but a 2xx status. Registering the
// cell and placing the bootstrap tenant both go through this, the same HTTP API a dashboard or
// an operator would use, per the card.
func cpCall(baseURL, token, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request: %w", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, baseURL+path, reader)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("calling %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response from %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: status %d: %s", method, path, resp.StatusCode, string(respBody))
	}
	if out != nil {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("decoding response from %s %s: %w", method, path, err)
		}
	}
	return nil
}
