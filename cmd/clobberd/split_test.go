package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/internal/boundary"
)

// startEngine runs -mode engine in a goroutine and returns its healthz address, its stop
// channel and its exit channel.
func startEngine(t *testing.T, dir, sock string) (health net.Addr, stop chan struct{}, done chan error) {
	t.Helper()
	ready := make(chan net.Addr, 1)
	stop = make(chan struct{})
	done = make(chan error, 1)
	cfg := config{
		mode:          "engine",
		journalDir:    dir,
		engineSocket:  sock,
		engineListen:  "127.0.0.1:0",
		cellID:        "split-under-test",
		stderr:        &syncBuffer{},
		extStop:       stop,
		onEngineReady: func(a net.Addr, _ string) { ready <- a },
	}
	go func() { done <- runEngine(cfg) }()
	select {
	case health = <-ready:
		return health, stop, done
	case err := <-done:
		t.Fatalf("the engine exited before serving: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("the engine never became ready")
	}
	return nil, nil, nil
}

func getJSON(t *testing.T, url string, dst any) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if dst != nil {
		if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
			t.Fatalf("GET %s: decoding: %v", url, err)
		}
	}
	return resp.StatusCode
}

// TestSplitCellServesTheQuickstartAcrossTwoProcesses is CLO-133's landing test: the engine half
// and the gateway half as two runs of this binary (two goroutines here, one Unix socket between
// them, exactly the two-process shape), the docs quickstart driven against the gateway with the
// bootstrapped key, both healthz answering, and then the engine restarted UNDER the gateway: a
// request in flight during the restart is held and succeeds, the state comes back from the
// shutdown snapshot, the key view survives, and the gateway reports its engine again.
func TestSplitCellServesTheQuickstartAcrossTwoProcesses(t *testing.T) {
	// A short path: macOS caps Unix socket paths at 104 bytes and t.TempDir is longer.
	dir, err := os.MkdirTemp("/tmp", "split")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "engine.sock")

	engineHealth, engineStop, engineDone := startEngine(t, dir, sock)

	var stdout syncBuffer
	gwStop := make(chan struct{})
	cfg := config{
		mode:         "gateway",
		listen:       "127.0.0.1:0",
		journalDir:   dir,
		engineSocket: sock,
		bootstrap:    "ten_split",
		cellID:       "split-under-test",
		stdout:       &stdout,
		stderr:       &syncBuffer{},
		extStop:      gwStop,
	}
	public, _, gwDone := startRun(t, cfg)
	addr := public.String()
	key := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(key, "ck_") {
		t.Fatalf("bootstrap key on stdout: %q", key)
	}

	// The quickstart, the same six calls the all-in-one test makes, through the gateway.
	aioCall(t, addr, "POST", "/v1/currencies", key, "", "", `{ "code": "USDC", "scale": 2 }`, http.StatusCreated, nil)
	var market struct {
		Symbol string `json:"symbol"`
		Status string `json:"status"`
	}
	aioCall(t, addr, "POST", "/v1/markets", key, "", "", `{
    "symbol": "WILL-IT-RAIN-BA",
    "kind": "binary",
    "tick_size": "0.01",
    "settlement_currency": "USDC"
  }`, http.StatusCreated, &market)
	if market.Status != "open" {
		t.Fatalf("market: %+v", market)
	}
	var alice, bob struct {
		ID string `json:"id"`
	}
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_alice" }`, http.StatusCreated, &alice)
	aioCall(t, addr, "POST", "/v1/accounts/"+alice.ID+"/credits", key, "", "", `{ "currency": "USDC", "amount": "1000.00" }`, http.StatusCreated, nil)
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_bob" }`, http.StatusCreated, &bob)
	aioCall(t, addr, "POST", "/v1/accounts/"+bob.ID+"/credits", key, "", "", `{ "currency": "USDC", "amount": "1000.00" }`, http.StatusCreated, nil)
	var bid struct {
		Status       string `json:"status"`
		RemainingQty string `json:"remaining_qty"`
	}
	const bidBody = `{ "market": "WILL-IT-RAIN-BA", "side": "buy", "type": "limit", "price": "0.61", "qty": "250" }`
	aioCall(t, addr, "POST", "/v1/orders", key, alice.ID, "split-bid-1", bidBody, http.StatusCreated, &bid)
	if bid.Status != "open" || bid.RemainingQty != "250" {
		t.Fatalf("resting bid: %+v", bid)
	}
	// The idempotent replay crosses the boundary as the engine's own sentinel, with the stored
	// events: the same answer, the replay header on.
	aioCall(t, addr, "POST", "/v1/orders", key, alice.ID, "split-bid-1", bidBody, http.StatusCreated, &bid)
	if bid.Status != "open" || bid.RemainingQty != "250" {
		t.Fatalf("replayed bid: %+v", bid)
	}
	var cross struct {
		Status    string `json:"status"`
		FilledQty string `json:"filled_qty"`
	}
	aioCall(t, addr, "POST", "/v1/orders", key, bob.ID, "", `{ "market": "WILL-IT-RAIN-BA", "side": "sell", "type": "limit", "price": "0.61", "qty": "250" }`,
		http.StatusCreated, &cross)
	if cross.Status != "filled" || cross.FilledQty != "250" {
		t.Fatalf("cross: %+v", cross)
	}
	aioCall(t, addr, "POST", "/v1/markets/WILL-IT-RAIN-BA/resolve", key, "", "", `{ "outcome": "yes" }`, http.StatusOK, nil)
	balances := func() string {
		var got struct {
			Balances []struct {
				Available string `json:"available"`
			} `json:"balances"`
		}
		aioCall(t, addr, "GET", "/v1/accounts/"+alice.ID+"/balances", key, "", "", "", http.StatusOK, &got)
		if len(got.Balances) != 1 {
			t.Fatalf("balances: %+v", got)
		}
		return got.Balances[0].Available
	}
	if got := balances(); got != "1097.50" {
		t.Fatalf("alice's payout: %s", got)
	}

	// Two healthz: the engine's own, and the gateway's saying it has an engine.
	var eh struct {
		Status  string `json:"status"`
		Engine  bool   `json:"engine"`
		Applied uint64 `json:"applied"`
	}
	if code := getJSON(t, "http://"+engineHealth.String()+"/healthz", &eh); code != 200 || !eh.Engine || eh.Applied == 0 {
		t.Fatalf("engine healthz: %d %+v", code, eh)
	}
	var gh struct {
		Status          string `json:"status"`
		Engine          bool   `json:"engine"`
		EngineConnected bool   `json:"engine_connected"`
	}
	if code := getJSON(t, "http://"+addr+"/healthz", &gh); code != 200 || !gh.Engine || !gh.EngineConnected {
		t.Fatalf("gateway healthz: %d %+v", code, gh)
	}
	appliedBefore := eh.Applied

	// The engine restarts under the gateway: the deploy path. A request sent while it is down
	// is held, not refused, and succeeds once the new engine has restored the shutdown
	// snapshot and the gateway has reconnected.
	close(engineStop)
	if err := <-engineDone; err != nil {
		t.Fatalf("engine stop: %v", err)
	}
	if code := getJSON(t, "http://"+addr+"/healthz", &gh); gh.EngineConnected {
		t.Fatalf("the gateway still reports an engine after the engine stopped: %d %+v", code, gh)
	}
	held := make(chan struct{})
	go func() {
		defer close(held)
		var carol struct {
			ID string `json:"id"`
		}
		aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_carol" }`, http.StatusCreated, &carol)
	}()
	time.Sleep(200 * time.Millisecond) // the request is in the hold before the engine is back
	engineHealth, engineStop, engineDone = startEngine(t, dir, sock)
	select {
	case <-held:
	case <-time.After(15 * time.Second):
		t.Fatal("the held request never completed after the engine came back")
	}

	// State came back (the payout is still there), the key view survived the reconnect (the
	// request above authenticated), and the engine is at least where it was plus the held one.
	if got := balances(); got != "1097.50" {
		t.Fatalf("alice's payout after the engine restart: %s", got)
	}
	if code := getJSON(t, "http://"+engineHealth.String()+"/healthz", &eh); code != 200 || eh.Applied < appliedBefore+1 {
		t.Fatalf("engine healthz after restart: %d %+v (before %d)", code, eh, appliedBefore)
	}
	if code := getJSON(t, "http://"+addr+"/healthz", &gh); code != 200 || !gh.EngineConnected || !gh.Engine {
		t.Fatalf("gateway healthz after restart: %d %+v", code, gh)
	}

	// The gateway stops first (the door), then the engine.
	close(gwStop)
	if err := <-gwDone; err != nil {
		t.Fatalf("gateway stop: %v", err)
	}
	close(engineStop)
	if err := <-engineDone; err != nil {
		t.Fatalf("engine stop: %v", err)
	}
}

// engineHealthz is the engine half's /healthz as the handover tests read it.
type engineHealthz struct {
	Status       string `json:"status"`
	Engine       bool   `json:"engine"`
	Applied      uint64 `json:"applied"`
	Slot         string `json:"slot"`
	Following    bool   `json:"following"`
	Snapshotting bool   `json:"snapshotting"`
	Socket       string `json:"socket"`
}

// gatewayHealthz is the gateway half's /healthz as the handover tests read it.
type gatewayHealthz struct {
	Status          string `json:"status"`
	Engine          bool   `json:"engine"`
	EngineConnected bool   `json:"engine_connected"`
	EngineSocket    string `json:"engine_socket"`
}

// postAdmin sends one operator call to the admin listener and returns the status and body.
func postAdmin(t *testing.T, admin net.Addr, token, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", "http://"+admin.String()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	var b strings.Builder
	io.Copy(&b, resp.Body)
	return resp.StatusCode, b.String()
}

// waitEngineApplied polls an engine's healthz until it reports at least seq, or fails.
func waitEngineApplied(t *testing.T, health net.Addr, seq uint64, within time.Duration) engineHealthz {
	t.Helper()
	deadline := time.Now().Add(within)
	var eh engineHealthz
	for {
		getJSON(t, "http://"+health.String()+"/healthz", &eh)
		if eh.Applied >= seq {
			return eh
		}
		if time.Now().After(deadline) {
			t.Fatalf("the engine at %s is at seq %d, wanted %d within %s", health, eh.Applied, seq, within)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// accountLoad posts accounts as fast as the gateway answers until stop closes, and reports
// how many calls it made and how many were not 201. It is what runs across a handover: the
// bar is zero non-2xx, latency being the only thing a client may see.
// loadResult is what a load loop saw, split into the two things that are not the same:
// a request that got a wrong ANSWER, and a request that lost its CONNECTION and got the right
// answer on a second try.
//
// The split is CLO-193's finding. This loop used to count a transport error and a non-201 as one
// number and keep neither, so a failing run said "1 not 201" and nobody could tell a 502 from
// the retiring slot, a 503 from a cell with no writer, and a socket closed under an idle
// connection. Instrumented, it says the same thing every time: EOF on a reused keep-alive
// connection, during the drain.
//
// That one is real and it is CLO-187, not a test artifact. http.Server.Shutdown closes idle
// keep-alive connections at once, so a client whose pooled connection went idle in the instant
// before the drain sends its next request into a socket that is already closing. The retiring
// slot narrows this (it turns keep-alives off before draining, so every response it still writes
// carries Connection: close) but it cannot close it: a connection that went idle BEFORE that
// point never gets another response, so it is never told. Only the client knows whether its
// request is safe to send again, which is why Go's own transport retries an idempotent request
// here and refuses to retry a POST.
//
// So the loop does what a correct client does: one retry on a fresh connection. Reconnects are
// counted and printed, never ignored, and a retry that fails again is a failure like any other.
// What the test asserts is the property the handoff really has, that every request gets its
// right answer, rather than a property it does not have and cannot have from this side. How
// MANY reconnects a handoff costs is CLO-187's question and is measured on the box under real
// load, not here.
type loadResult struct {
	Calls    int
	Failures int
	// Reconnects counts requests that lost a pooled connection and succeeded on a second try.
	Reconnects int
	// Why holds one line per failure, capped: enough to see the shape, bounded so a run where
	// everything fails does not print a screenful per line.
	Why []string
}

// note records a failure, keeping the first whyCap of them.
const whyCap = 8

func (l *loadResult) note(format string, args ...any) {
	l.Failures++
	if len(l.Why) < whyCap {
		l.Why = append(l.Why, fmt.Sprintf(format, args...))
	}
}

// String is what an assertion prints: the counts, then what went wrong.
func (l *loadResult) String() string {
	if l.Failures == 0 {
		return fmt.Sprintf("%d calls, all 201, %d reconnected", l.Calls, l.Reconnects)
	}
	return fmt.Sprintf("%d calls, %d wrong (%d reconnected): %s",
		l.Calls, l.Failures, l.Reconnects, strings.Join(l.Why, "; "))
}

func accountLoad(addr, key string, stop <-chan struct{}) (res *loadResult, done chan struct{}) {
	res = &loadResult{}
	done = make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			req, _ := http.NewRequest("POST", "http://"+addr+"/v1/accounts",
				strings.NewReader(`{ "reference": "load_`+strconv.Itoa(i)+`" }`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			res.Calls++
			if err != nil {
				// The pooled connection died before an answer. Retry once on a fresh one,
				// which is what the transport itself would do for a request it considered
				// safe, and what a client of an order API has to do deliberately.
				res.Reconnects++
				req2, _ := http.NewRequest("POST", "http://"+addr+"/v1/accounts",
					strings.NewReader(`{ "reference": "load_`+strconv.Itoa(i)+`_retry" }`))
				req2.Header.Set("Authorization", "Bearer "+key)
				req2.Header.Set("Content-Type", "application/json")
				req2.Close = true // a connection of its own, never one from the pool
				resp, err = http.DefaultClient.Do(req2)
				if err != nil {
					res.note("call %d: transport, and again on a fresh connection: %v", i, err)
					continue
				}
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
			resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				res.note("call %d: HTTP %d: %s", i, resp.StatusCode, strings.TrimSpace(string(body)))
			}
		}
	}()
	return res, done
}

// TestWarmHandoverMovesTheStreamWithoutAnError is CLO-142's landing test: two engines of this
// binary on two sockets, the gateway on the first; the second starts warm, follows the journal
// and catches up on its own; a handover under a load loop moves the stream with zero non-2xx;
// the gateway reports the new socket, the old slot stops advancing and can be stopped, and a
// later restart of the new slot is reconnected to at its own socket.
func TestWarmHandoverMovesTheStreamWithoutAnError(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "handover")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockA := filepath.Join(dir, "engine-a.sock")
	sockB := filepath.Join(dir, "engine-b.sock")

	healthA, stopA, doneA := startEngine(t, dir, sockA)

	var stdout syncBuffer
	gwStop := make(chan struct{})
	const token = "operator-token-under-test"
	// Both slots named, the empty one first: the gateway finds the slot that answers, which
	// is how it comes back after its own restart with nothing written down about which slot
	// is active.
	cfg := config{
		mode:         "gateway",
		listen:       "127.0.0.1:0",
		adminListen:  "127.0.0.1:0",
		adminToken:   token,
		journalDir:   dir,
		engineSocket: sockB + "," + sockA,
		bootstrap:    "ten_handover",
		cellID:       "handover-under-test",
		stdout:       &stdout,
		stderr:       &syncBuffer{},
		extStop:      gwStop,
	}
	public, admin, gwDone := startRun(t, cfg)
	addr := public.String()
	key := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(key, "ck_") {
		t.Fatalf("bootstrap key on stdout: %q", key)
	}

	// A little state: a market and a resting bid, so the slots carry a book and not nothing.
	aioCall(t, addr, "POST", "/v1/currencies", key, "", "", `{ "code": "USDC", "scale": 2 }`, http.StatusCreated, nil)
	aioCall(t, addr, "POST", "/v1/markets", key, "", "", `{ "symbol": "HANDOVER-BIN", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC" }`, http.StatusCreated, nil)
	var alice struct {
		ID string `json:"id"`
	}
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_alice" }`, http.StatusCreated, &alice)
	aioCall(t, addr, "POST", "/v1/accounts/"+alice.ID+"/credits", key, "", "", `{ "currency": "USDC", "amount": "1000.00" }`, http.StatusCreated, nil)
	aioCall(t, addr, "POST", "/v1/orders", key, alice.ID, "", `{ "market": "HANDOVER-BIN", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" }`, http.StatusCreated, nil)

	// The active slot says so; the gateway names its socket.
	var ehA engineHealthz
	getJSON(t, "http://"+healthA.String()+"/healthz", &ehA)
	if ehA.Slot != "active" || ehA.Following || ehA.Socket != sockA {
		t.Fatalf("slot a after the gateway connected: %+v", ehA)
	}
	var gh gatewayHealthz
	getJSON(t, "http://"+addr+"/healthz", &gh)
	if !gh.EngineConnected || gh.EngineSocket != sockA {
		t.Fatalf("gateway healthz: %+v", gh)
	}

	// The second slot starts warm: it recovers to where the journal is, then follows it. Ten
	// more commands through the gateway (to slot a) reach slot b through the journal alone,
	// which is the follower doing its job and what makes the handover cheap.
	healthB, stopB, doneB := startEngine(t, dir, sockB)
	var ehB engineHealthz
	getJSON(t, "http://"+healthB.String()+"/healthz", &ehB)
	if ehB.Slot != "warm" || !ehB.Following || ehB.Socket != sockB {
		t.Fatalf("slot b at start: %+v", ehB)
	}
	for i := 0; i < 10; i++ {
		aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "warm_`+strconv.Itoa(i)+`" }`, http.StatusCreated, nil)
	}
	getJSON(t, "http://"+healthA.String()+"/healthz", &ehA)
	ehB = waitEngineApplied(t, healthB, ehA.Applied, 5*time.Second)
	if ehB.Slot != "warm" || !ehB.Following {
		t.Fatalf("slot b after catching up on its own: %+v", ehB)
	}

	// The handover, under load. Nothing the load sees is anything but 201.
	loadStop := make(chan struct{})
	load, loadDone := accountLoad(addr, key, loadStop)
	time.Sleep(100 * time.Millisecond)
	code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+sockB+`"}`)
	if code != http.StatusOK {
		t.Fatalf("handover: %d %s", code, body)
	}
	var res struct {
		From         string  `json:"from"`
		To           string  `json:"to"`
		Applied      uint64  `json:"applied"`
		AppliedTo    uint64  `json:"applied_to"`
		WasFollowing bool    `json:"was_following"`
		Compared     int     `json:"compared"`
		HeldMs       float64 `json:"held_ms"`
		DrainMs      float64 `json:"drain_ms"`
		CatchUpMs    float64 `json:"catchup_ms"`
		ConnectMs    float64 `json:"connect_ms"`
		WaitMs       float64 `json:"wait_ms"`
		CompareMs    float64 `json:"compare_ms"`
		PromoteMs    float64 `json:"promote_ms"`
		RitualMs     float64 `json:"ritual_ms"`
		DemoteMs     float64 `json:"demote_ms"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("handover body %q: %v", body, err)
	}
	if res.From != sockA || res.To != sockB || !res.WasFollowing || res.AppliedTo < res.Applied || res.Applied == 0 {
		t.Fatalf("handover result: %+v", res)
	}
	// CLO-164: two real engines, so the differential check compared everything the active
	// slot's ring held ahead of the handover, at most recentResultsCompareK (256) of it.
	wantCompared := int(res.Applied)
	if wantCompared > 256 {
		wantCompared = 256
	}
	if res.Compared != wantCompared {
		t.Fatalf("handover compared %d seqs, wanted %d (applied %d): %+v", res.Compared, wantCompared, res.Applied, res)
	}
	// CLO-172: catchup_ms is connect + wait + compare + promote + ritual + demote, plus
	// whatever the old connection's planned close, joining its reader and installing the new
	// one cost (no RPC there, so it should be the smallest remainder, not named as a phase).
	// The named phases can never add up to more than catchup_ms; at this scale (low
	// milliseconds, one process, no real network) the individual phases are too small and
	// too close to Go's timer resolution and scheduler jitter to bound tightly from below,
	// so the floor here only catches a phase reading as flatly wrong (negative, or a
	// constant zero because the instrumentation point never ran).
	phaseSum := res.ConnectMs + res.WaitMs + res.CompareMs + res.PromoteMs + res.RitualMs + res.DemoteMs
	if phaseSum > res.CatchUpMs+0.5 {
		t.Fatalf("handover phases (%.2f) exceed catchup_ms (%.2f): %+v", phaseSum, res.CatchUpMs, res)
	}
	if res.ConnectMs <= 0 || res.CompareMs <= 0 || res.PromoteMs <= 0 || res.RitualMs <= 0 || res.DemoteMs <= 0 {
		t.Fatalf("handover phases: at least one phase never ran (all should be positive): %+v", res)
	}
	time.Sleep(100 * time.Millisecond)
	close(loadStop)
	<-loadDone
	if load.Calls < 3 || load.Failures != 0 {
		t.Fatalf("load across the handover: %s (held %.1f ms)", load, res.HeldMs)
	}
	t.Logf("handover held %.1f ms with %d calls across it, seq %d to slot b at %d (drain %.2f, connect %.2f, wait %.2f, compare %.2f, promote %.2f, ritual %.2f, demote %.2f, catchup %.2f)",
		res.HeldMs, load.Calls, res.Applied, res.AppliedTo, res.DrainMs, res.ConnectMs, res.WaitMs, res.CompareMs, res.PromoteMs, res.RitualMs, res.DemoteMs, res.CatchUpMs)

	// The gateway names the new socket; slot b is active, no longer following, and snapshots
	// again (a fresh cadence, the onPromote hook re-running). Slot a is demoted (CLO-163): it
	// follows the journal again, warm, on its old binary, and its cadence is off (only the
	// active slot snapshots, DECISIONS 2026-09-04 "Dos slots de engine y el handover caliente").
	getJSON(t, "http://"+addr+"/healthz", &gh)
	if !gh.EngineConnected || gh.EngineSocket != sockB {
		t.Fatalf("gateway healthz after the handover: %+v", gh)
	}
	getJSON(t, "http://"+healthB.String()+"/healthz", &ehB)
	if ehB.Slot != "active" || ehB.Following || !ehB.Snapshotting {
		t.Fatalf("slot b after the handover: %+v", ehB)
	}
	getJSON(t, "http://"+healthA.String()+"/healthz", &ehA)
	if ehA.Slot != "warm" || !ehA.Following || ehA.Snapshotting {
		t.Fatalf("slot a after the demote: %+v", ehA)
	}

	// New commands land on b, and the demoted slot a catches them up on its own, through the
	// journal, exactly as a slot that was never promoted would.
	for i := 0; i < 3; i++ {
		aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "after_`+strconv.Itoa(i)+`" }`, http.StatusCreated, nil)
	}
	getJSON(t, "http://"+healthB.String()+"/healthz", &ehB)
	if ehB.Applied < ehA.Applied+3 {
		t.Fatalf("slot b did not apply the commands after the handover: %d, slot a at %d", ehB.Applied, ehA.Applied)
	}
	ehA2 := waitEngineApplied(t, healthA, ehB.Applied, 5*time.Second)
	if ehA2.Slot != "warm" || !ehA2.Following || ehA2.Snapshotting {
		t.Fatalf("slot a while catching up on the demote: %+v", ehA2)
	}

	// A second handover to the same socket is refused for what it is, and changes nothing.
	if code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+sockB+`"}`); code != http.StatusBadRequest {
		t.Fatalf("handover to the active socket: %d %s", code, body)
	}

	// The rollback (CLO-163's landing check): a handover back to the demoted slot a is another
	// handover, not a cold start, because a is already caught up and warm. It reports
	// was_following true, a small held_ms (single digits on the box; bounded generously here
	// against CI noise), and demoted true for the retiring slot b.
	code, body = postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+sockA+`"}`)
	if code != http.StatusOK {
		t.Fatalf("rollback handover: %d %s", code, body)
	}
	var rollback struct {
		From         string  `json:"from"`
		To           string  `json:"to"`
		Applied      uint64  `json:"applied"`
		AppliedTo    uint64  `json:"applied_to"`
		WasFollowing bool    `json:"was_following"`
		HeldMs       float64 `json:"held_ms"`
		Demoted      bool    `json:"demoted"`
	}
	if err := json.Unmarshal([]byte(body), &rollback); err != nil {
		t.Fatalf("rollback handover body %q: %v", body, err)
	}
	if rollback.From != sockB || rollback.To != sockA || !rollback.WasFollowing || !rollback.Demoted || rollback.HeldMs <= 0 || rollback.HeldMs > 200 {
		t.Fatalf("rollback handover result: %+v", rollback)
	}
	t.Logf("rollback handover (b to a) held %.1f ms", rollback.HeldMs)
	getJSON(t, "http://"+healthA.String()+"/healthz", &ehA)
	if ehA.Slot != "active" || ehA.Following || !ehA.Snapshotting {
		t.Fatalf("slot a after the rollback: %+v", ehA)
	}
	getJSON(t, "http://"+healthB.String()+"/healthz", &ehB)
	if ehB.Slot != "warm" || !ehB.Following || ehB.Snapshotting {
		t.Fatalf("slot b demoted by the rollback: %+v", ehB)
	}

	// Roll forward again, back to slot b, so the rest of this test finds the gateway where it
	// expects (on sockB, slot a warm): this is the second real handover onto b, and it proves
	// the promote hook (the snapshot cadence) is re-runnable after a demote.
	code, body = postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+sockB+`"}`)
	if code != http.StatusOK {
		t.Fatalf("second handover to b: %d %s", code, body)
	}
	getJSON(t, "http://"+healthB.String()+"/healthz", &ehB)
	if ehB.Slot != "active" || ehB.Following || !ehB.Snapshotting {
		t.Fatalf("slot b after the second handover: %+v", ehB)
	}
	getJSON(t, "http://"+healthA.String()+"/healthz", &ehA)
	if ehA.Slot != "warm" || !ehA.Following || ehA.Snapshotting {
		t.Fatalf("slot a demoted again: %+v", ehA)
	}

	// The old slot stops (the deploy's last step) and the gateway does not notice.
	close(stopA)
	if err := <-doneA; err != nil {
		t.Fatalf("slot a stop: %v", err)
	}
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_after_a" }`, http.StatusCreated, nil)
	getJSON(t, "http://"+addr+"/healthz", &gh)
	if !gh.EngineConnected || gh.EngineSocket != sockB {
		t.Fatalf("gateway healthz after slot a stopped: %+v", gh)
	}

	// The link dials the new socket from now on: slot b restarts under the gateway, a request
	// is held through it, and the gateway is back on b.
	close(stopB)
	if err := <-doneB; err != nil {
		t.Fatalf("slot b stop: %v", err)
	}
	held := make(chan struct{})
	go func() {
		defer close(held)
		aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_held" }`, http.StatusCreated, nil)
	}()
	time.Sleep(200 * time.Millisecond)
	healthB, stopB, doneB = startEngine(t, dir, sockB)
	select {
	case <-held:
	case <-time.After(15 * time.Second):
		t.Fatal("the held request never completed after slot b came back")
	}
	getJSON(t, "http://"+addr+"/healthz", &gh)
	if !gh.EngineConnected || gh.EngineSocket != sockB {
		t.Fatalf("gateway healthz after slot b restarted: %+v", gh)
	}
	getJSON(t, "http://"+healthB.String()+"/healthz", &ehB)
	if ehB.Slot != "active" || ehB.Following {
		t.Fatalf("slot b after its restart under the gateway: %+v", ehB)
	}

	close(gwStop)
	if err := <-gwDone; err != nil {
		t.Fatalf("gateway stop: %v", err)
	}
	close(stopB)
	if err := <-doneB; err != nil {
		t.Fatalf("slot b stop: %v", err)
	}
}

// stubEngine is an engine that never catches up: it answers its position as a constant and
// refuses everything else. It stands in for a slot that is behind, so the forced-failure test
// can kill it mid catch-up at a moment of its choosing.
type stubEngine struct{ applied uint64 }

func (s *stubEngine) Submit(context.Context, engine.Command) ([]engine.Event, error) {
	return nil, fmt.Errorf("stub: no commands")
}

func (s *stubEngine) Query(_ context.Context, kind boundary.QueryKind, _ []byte) ([]byte, error) {
	if kind == boundary.QueryEngineStatus {
		return gateway.EncodeEngineStatusResp(nil, gateway.EngineStatusResp{Applied: s.applied, Behaviour: engine.BehaviourVersion}), nil
	}
	return nil, &boundary.UnknownQueryError{Kind: kind}
}

// TestHandoverRefusesAnEngineThatDoesNotArrive is the forced-failure half of CLO-142: a slot
// that dies mid catch-up, and a slot that never reaches the active one's position inside the
// deadline, both leave the gateway on the slot it had, answering as before.
func TestHandoverRefusesAnEngineThatDoesNotArrive(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "handfail")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockA := filepath.Join(dir, "engine-a.sock")
	sockC := filepath.Join(dir, "engine-c.sock")
	sockD := filepath.Join(dir, "engine-d.sock")

	healthA, stopA, doneA := startEngine(t, dir, sockA)
	var stdout syncBuffer
	gwStop := make(chan struct{})
	const token = "operator-token-under-test"
	public, admin, gwDone := startRun(t, config{
		mode:         "gateway",
		listen:       "127.0.0.1:0",
		adminListen:  "127.0.0.1:0",
		adminToken:   token,
		journalDir:   dir,
		engineSocket: sockA,
		bootstrap:    "ten_handfail",
		cellID:       "handfail-under-test",
		stdout:       &stdout,
		stderr:       &syncBuffer{},
		extStop:      gwStop,
	})
	addr := public.String()
	key := strings.TrimSpace(stdout.String())
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_one" }`, http.StatusCreated, nil)

	// Slot c: behind, and killed while the gateway waits for it.
	lnC, err := boundary.ListenUnix(sockC)
	if err != nil {
		t.Fatal(err)
	}
	srvC := boundary.NewServer(&stubEngine{})
	go func() { _ = srvC.Serve(lnC) }()
	type answer struct {
		code int
		body string
	}
	answered := make(chan answer, 1)
	go func() {
		code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+sockC+`", "deadline_ms": 5000}`)
		answered <- answer{code, body}
	}()
	select {
	case a := <-answered:
		t.Fatalf("the handover answered before slot c was killed: %d %s", a.code, a.body)
	case <-time.After(300 * time.Millisecond):
	}
	srvC.Shutdown(time.Second)
	lnC.Close()
	select {
	case a := <-answered:
		if a.code != http.StatusServiceUnavailable || !strings.Contains(a.body, sockC) || !strings.Contains(a.body, "stays on "+sockA) {
			t.Fatalf("handover to a slot that died mid catch-up: %d %s", a.code, a.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handover did not answer after slot c died")
	}

	// Slot d: alive, behind, and never arriving inside the deadline.
	lnD, err := boundary.ListenUnix(sockD)
	if err != nil {
		t.Fatal(err)
	}
	srvD := boundary.NewServer(&stubEngine{})
	go func() { _ = srvD.Serve(lnD) }()
	t.Cleanup(func() { srvD.Shutdown(time.Second); lnD.Close() })
	start := time.Now()
	code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+sockD+`", "deadline_ms": 400}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "is at seq 0") || !strings.Contains(body, "stays on "+sockA) {
		t.Fatalf("handover to a slot that never arrives: %d %s", code, body)
	}
	if took := time.Since(start); took < 400*time.Millisecond || took > 3*time.Second {
		t.Fatalf("the deadline was not the deadline: %s", took)
	}

	// A socket nobody listens on, and a body that is not a handover.
	if code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+filepath.Join(dir, "nobody.sock")+`"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("handover to a socket nobody listens on: %d %s", code, body)
	}
	if code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{}`); code != http.StatusBadRequest {
		t.Fatalf("handover with no socket: %d %s", code, body)
	}

	// Through all of it the gateway stayed on slot a, which never noticed.
	var gh gatewayHealthz
	getJSON(t, "http://"+addr+"/healthz", &gh)
	if !gh.EngineConnected || gh.EngineSocket != sockA {
		t.Fatalf("gateway healthz after the refused handovers: %+v", gh)
	}
	var ehA engineHealthz
	getJSON(t, "http://"+healthA.String()+"/healthz", &ehA)
	if ehA.Slot != "active" {
		t.Fatalf("slot a: %+v", ehA)
	}
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_two" }`, http.StatusCreated, nil)

	close(gwStop)
	if err := <-gwDone; err != nil {
		t.Fatalf("gateway stop: %v", err)
	}
	close(stopA)
	if err := <-doneA; err != nil {
		t.Fatalf("slot a stop: %v", err)
	}
}

// divergentStub answers EngineStatus as caught up and RecentResults with a hash that never
// matches a real engine's, on every seq it is asked about: the differential check's forced
// failure, standing in for a new binary that behaves differently on a command it already
// applied. It does not implement Promote: the check must refuse before Promote is ever called.
type divergentStub struct{ applied uint64 }

func (s *divergentStub) Submit(context.Context, engine.Command) ([]engine.Event, error) {
	return nil, fmt.Errorf("stub: no commands")
}

func (s *divergentStub) Query(_ context.Context, kind boundary.QueryKind, payload []byte) ([]byte, error) {
	switch kind {
	case boundary.QueryEngineStatus:
		return gateway.EncodeEngineStatusResp(nil, gateway.EngineStatusResp{Applied: s.applied, Behaviour: engine.BehaviourVersion}), nil
	case boundary.QueryRecentResults:
		req, err := gateway.DecodeRecentResultsReq(payload)
		if err != nil {
			return nil, err
		}
		var resp gateway.RecentResultsResp
		for seq := req.From; seq <= req.To; seq++ {
			resp.Entries = append(resp.Entries, gateway.RecentResult{Seq: seq, Refusal: "", EventsHash: 1})
		}
		return gateway.EncodeRecentResultsResp(nil, resp), nil
	}
	return nil, &boundary.UnknownQueryError{Kind: kind}
}

// skipStub answers EngineStatus and Promote like a real slot, but does not know
// QueryRecentResults: an engine built before CLO-164. The differential check must skip it, log
// the skip, and let the handover proceed exactly as it did before this card.
type skipStub struct{ applied uint64 }

func (s *skipStub) Submit(context.Context, engine.Command) ([]engine.Event, error) {
	return nil, fmt.Errorf("stub: no commands")
}

func (s *skipStub) Query(_ context.Context, kind boundary.QueryKind, _ []byte) ([]byte, error) {
	switch kind {
	case boundary.QueryEngineStatus:
		return gateway.EncodeEngineStatusResp(nil, gateway.EngineStatusResp{Applied: s.applied, Behaviour: engine.BehaviourVersion}), nil
	case boundary.QueryPromote:
		return gateway.EncodePromoteResp(nil, gateway.PromoteResp{Applied: s.applied, WasFollowing: true, Promoted: true}), nil
	case boundary.QueryKeyView:
		return gateway.EncodeKeyViewResp(nil, gateway.KeyViewResp{}), nil
	case boundary.QueryListTenants:
		return gateway.EncodeListTenantsResp(nil, gateway.ListTenantsResp{}), nil
	}
	return nil, &boundary.UnknownQueryError{Kind: kind}
}

// TestHandoverRefusesADivergentEngine is CLO-164's forced-failure case: a new slot that claims
// to be caught up but answers the differential check with events that hash differently is
// refused before Promote is ever called, and the gateway stays exactly where it was.
func TestHandoverRefusesADivergentEngine(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "handdiverge")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockA := filepath.Join(dir, "engine-a.sock")
	sockE := filepath.Join(dir, "engine-e.sock")

	healthA, stopA, doneA := startEngine(t, dir, sockA)
	var stdout syncBuffer
	gwStop := make(chan struct{})
	const token = "operator-token-under-test"
	public, admin, gwDone := startRun(t, config{
		mode:         "gateway",
		listen:       "127.0.0.1:0",
		adminListen:  "127.0.0.1:0",
		adminToken:   token,
		journalDir:   dir,
		engineSocket: sockA,
		bootstrap:    "ten_handdiverge",
		cellID:       "handdiverge-under-test",
		stdout:       &stdout,
		stderr:       &syncBuffer{},
		extStop:      gwStop,
	})
	addr := public.String()
	key := strings.TrimSpace(stdout.String())
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_one" }`, http.StatusCreated, nil)
	var ehA engineHealthz
	getJSON(t, "http://"+healthA.String()+"/healthz", &ehA)

	lnE, err := boundary.ListenUnix(sockE)
	if err != nil {
		t.Fatal(err)
	}
	srvE := boundary.NewServer(&divergentStub{applied: ehA.Applied})
	go func() { _ = srvE.Serve(lnE) }()
	t.Cleanup(func() { srvE.Shutdown(time.Second); lnE.Close() })

	code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+sockE+`", "deadline_ms": 5000}`)
	if code != http.StatusServiceUnavailable ||
		!strings.Contains(body, "diverged from the active one at seq 1") ||
		!strings.Contains(body, "stays on "+sockA) {
		t.Fatalf("handover to a divergent engine: %d %s", code, body)
	}

	// The gateway never moved.
	var gh gatewayHealthz
	getJSON(t, "http://"+addr+"/healthz", &gh)
	if !gh.EngineConnected || gh.EngineSocket != sockA {
		t.Fatalf("gateway healthz after the refused handover: %+v", gh)
	}
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_two" }`, http.StatusCreated, nil)

	close(gwStop)
	if err := <-gwDone; err != nil {
		t.Fatalf("gateway stop: %v", err)
	}
	close(stopA)
	if err := <-doneA; err != nil {
		t.Fatalf("slot a stop: %v", err)
	}
}

// TestHandoverSkipsTheDifferentialCheckOnAnOldEngine is CLO-164's compatibility case: a slot
// that does not know QueryRecentResults is handed over exactly as it would have been before this
// card, with compared 0 and the skip logged rather than refused.
func TestHandoverSkipsTheDifferentialCheckOnAnOldEngine(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "handskip")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockA := filepath.Join(dir, "engine-a.sock")
	sockF := filepath.Join(dir, "engine-f.sock")

	healthA, stopA, doneA := startEngine(t, dir, sockA)
	var stdout, stderr syncBuffer
	gwStop := make(chan struct{})
	const token = "operator-token-under-test"
	public, admin, gwDone := startRun(t, config{
		mode:         "gateway",
		listen:       "127.0.0.1:0",
		adminListen:  "127.0.0.1:0",
		adminToken:   token,
		journalDir:   dir,
		engineSocket: sockA,
		bootstrap:    "ten_handskip",
		cellID:       "handskip-under-test",
		stdout:       &stdout,
		stderr:       &stderr,
		extStop:      gwStop,
	})
	addr := public.String()
	key := strings.TrimSpace(stdout.String())
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_one" }`, http.StatusCreated, nil)
	var ehA engineHealthz
	getJSON(t, "http://"+healthA.String()+"/healthz", &ehA)

	lnF, err := boundary.ListenUnix(sockF)
	if err != nil {
		t.Fatal(err)
	}
	srvF := boundary.NewServer(&skipStub{applied: ehA.Applied})
	go func() { _ = srvF.Serve(lnF) }()
	t.Cleanup(func() { srvF.Shutdown(time.Second); lnF.Close() })

	code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "`+sockF+`", "deadline_ms": 5000}`)
	if code != http.StatusOK {
		t.Fatalf("handover to an engine with no differential check: %d %s", code, body)
	}
	var res struct {
		Compared int `json:"compared"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatalf("handover body %q: %v", body, err)
	}
	if res.Compared != 0 {
		t.Fatalf("compared %d seqs against an engine that does not know the read: %+v", res.Compared, res)
	}
	if !strings.Contains(stderr.String(), "differential check is skipped") {
		t.Fatalf("the skip was not logged: %s", stderr.String())
	}

	close(gwStop)
	if err := <-gwDone; err != nil {
		t.Fatalf("gateway stop: %v", err)
	}
	close(stopA)
	if err := <-doneA; err != nil {
		t.Fatalf("slot a stop: %v", err)
	}
}

// TestHandoverIsRefusedWhenTheEngineRunsInProcess: -mode cell has one engine and no socket to
// move to, and says so rather than pretending.
func TestHandoverIsRefusedWhenTheEngineRunsInProcess(t *testing.T) {
	var stdout syncBuffer
	gwStop := make(chan struct{})
	const token = "operator-token-under-test"
	_, admin, done := startRun(t, config{
		listen:      "127.0.0.1:0",
		adminListen: "127.0.0.1:0",
		adminToken:  token,
		journalDir:  t.TempDir(),
		bootstrap:   "ten_inproc",
		stdout:      &stdout,
		stderr:      &syncBuffer{},
		extStop:     gwStop,
	})
	code, body := postAdmin(t, admin, token, "/admin/v1/engine/handover", `{"socket": "/nowhere/engine-b.sock"}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "in process") {
		t.Fatalf("handover on -mode cell: %d %s", code, body)
	}
	close(gwStop)
	if err := <-done; err != nil {
		t.Fatalf("stop: %v", err)
	}
}
