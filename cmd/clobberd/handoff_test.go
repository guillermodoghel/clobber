package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal"
)

// The writer handoff (CLO-157, slice B): two gateway slots on the same four sockets, the new
// one boots as a standby, asks the active one for the journal, and takes it; a load loop
// across the handoff sees latency and nothing else. Then the forced failure: a standby that is
// never released stands down and the journal stays where it was.

// gatewayHealthzSlot is the gateway's /healthz as the handoff tests read it.
type gatewayHealthzSlot struct {
	Status          string `json:"status"`
	Engine          bool   `json:"engine"`
	Journal         bool   `json:"journal"`
	EngineConnected bool   `json:"engine_connected"`
	GatewaySlot     string `json:"gateway_slot"`
	Writer          string `json:"writer"`
	SmokeAddr       string `json:"smoke_addr"`
}

// waitFor polls the shared public socket until want holds of the answer, or fails naming what
// it was waiting for and the last thing it saw. Both slots accept on the socket during a
// handoff, so a poll may land on either; the answer names which.
//
// Every wait in this file goes through here, because the flake that made CLO-193 was a wait that
// stopped one step short of what the test then asserted. A predicate keeps the two together: the
// condition a test waits for is the condition it checks.
func waitFor(t *testing.T, addr, what string, within time.Duration,
	want func(gatewayHealthzSlot) bool) gatewayHealthzSlot {
	t.Helper()
	deadline := time.Now().Add(within)
	var last gatewayHealthzSlot
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			var h gatewayHealthzSlot
			decodeBody(t, resp, &h)
			last = h
			if want(h) {
				return h
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never happened on %s within %s; last answer %+v", what, addr, within, last)
	return last
}

// waitWriter waits for slot to report the writer state wanted, and nothing more. It is the right
// wait when the writer role IS the question: a standby standing by, a slot that has not taken
// over yet.
func waitWriter(t *testing.T, addr, slot, writer string, within time.Duration) gatewayHealthzSlot {
	t.Helper()
	return waitFor(t, addr, fmt.Sprintf("slot %s reporting writer %q", slot, writer), within,
		func(h gatewayHealthzSlot) bool { return h.GatewaySlot == slot && h.Writer == writer })
}

// waitWriterServing waits for slot to be the writer AND to be serving: status ok, journal open,
// engine connected.
//
// The distinction is the whole of CLO-193's handoff flake. Taking the writer role and finishing
// the journal open are two steps, and /healthz reports them honestly, so there is a real instant
// where a slot answers {Writer: active, Journal: false, Status: unavailable}. waitWriter returns
// on the first of those steps, so a test that waited with it and then asserted on the second was
// sampling a transition, not observing an outcome, and under -race the window is wide enough to
// lose. It was not a handoff bug: the same run's other assertions held.
//
// So a test that asserts serving waits for serving. The fix is not a longer sleep anywhere.
func waitWriterServing(t *testing.T, addr, slot string, within time.Duration) gatewayHealthzSlot {
	t.Helper()
	return waitFor(t, addr, fmt.Sprintf("slot %s serving as the writer", slot), within,
		func(h gatewayHealthzSlot) bool {
			return h.GatewaySlot == slot && h.Writer == "active" &&
				h.Status == "ok" && h.Journal && h.EngineConnected
		})
}

func decodeBody(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatalf("decoding %q: %v", b, err)
	}
}

// handoffCell is the fixture: one engine, four held sockets, a journal directory under /tmp
// (macOS caps Unix socket paths at 104 bytes and t.TempDir is longer), certs for the router
// socket, and boot, which runs a gateway slot on all of it.
type handoffCell struct {
	t          *testing.T
	dir        string
	held       *heldSockets
	certsDir   string
	engineSock string
	// engineSocket is the comma separated -engine-socket list boot() hands each slot: the box's
	// candidate order (deploy/sandbox/clobber-gateway@.service is engine-a.sock,engine-b.sock,
	// engine.sock). Defaults to engineSock alone; a test that needs two real engine slots (the
	// CLO-176 regression, and its safety-property counterpart) overrides it per slot.
	engineSocket string
	handoff      string
	token        string
	stdout       syncBuffer
}

func newHandoffCell(t *testing.T, name string) *handoffCell {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	c := &handoffCell{
		t:          t,
		dir:        dir,
		held:       holdSockets(t),
		certsDir:   t.TempDir(),
		engineSock: filepath.Join(dir, "engine-a.sock"),
		handoff:    filepath.Join(dir, "gateway-handoff.sock"),
		token:      "operator-token-under-test",
	}
	c.engineSocket = c.engineSock
	if err := genCellCA(c.certsDir, nil, io.Discard); err != nil {
		t.Fatalf("genCellCA: %v", err)
	}
	return c
}

// boot runs one gateway slot: active when nobody listens on the handoff socket, standby
// otherwise. startRun returns once the listeners accept, which for a standby is BEFORE it
// asks for the journal.
func (c *handoffCell) boot(slot, bootstrap string, deadline time.Duration, stop chan struct{}, stderr *syncBuffer) (public, admin net.Addr, done chan error) {
	c.t.Helper()
	return startRun(c.t, config{
		mode:            "gateway",
		listen:          ":8080",
		adminListen:     "127.0.0.1:9090",
		feedListen:      "127.0.0.1:8081",
		routerListen:    "127.0.0.1:8443",
		certsDir:        c.certsDir,
		adminToken:      c.token,
		journalDir:      c.dir,
		engineSocket:    c.engineSocket,
		gatewaySlot:     slot,
		gatewayHandoff:  c.handoff,
		handoffDeadline: deadline,
		bootstrap:       bootstrap,
		cellID:          "handoff-under-test",
		stdout:          &c.stdout,
		stderr:          stderr,
		extStop:         stop,
		listenFiles:     c.held.files(c.t),
	})
}

// TestWriterHandoffMovesTheJournalWithoutAnError is slice B's landing test: slot a active with
// a little state, a load loop, slot b boots as a standby on the same sockets and takes the
// journal, slot a exits on its own; zero non-2xx across it, the state on the other side, and
// the next handoff (a back as b's standby) works the same, which is what makes it a deploy
// path and not a one-way trip.
func TestWriterHandoffMovesTheJournalWithoutAnError(t *testing.T) {
	c := newHandoffCell(t, "whandoff")
	_, engineStop, engineDone := startEngine(t, c.dir, c.engineSock)
	defer func() {
		close(engineStop)
		<-engineDone
	}()

	// Slot a, active from the start: nobody on the handoff socket.
	stopA := make(chan struct{})
	var stderrA syncBuffer
	public, _, doneA := c.boot("a", "ten_handoff", 5*time.Second, stopA, &stderrA)
	addr := public.String()
	key := strings.TrimSpace(c.stdout.String())
	if !strings.HasPrefix(key, "ck_") {
		t.Fatalf("bootstrap key on stdout: %q", key)
	}
	h := waitWriter(t, addr, "a", "active", 5*time.Second)
	if h.Status != "ok" || !h.Journal {
		t.Fatalf("slot a healthz: %+v", h)
	}
	aioCall(t, addr, "POST", "/v1/currencies", key, "", "", `{ "code": "USDC", "scale": 2 }`, http.StatusCreated, nil)
	aioCall(t, addr, "POST", "/v1/markets", key, "", "", `{ "symbol": "HANDOFF-BIN", "kind": "binary", "tick_size": "0.01", "settlement_currency": "USDC" }`, http.StatusCreated, nil)
	var alice struct {
		ID string `json:"id"`
	}
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_alice" }`, http.StatusCreated, &alice)
	aioCall(t, addr, "POST", "/v1/accounts/"+alice.ID+"/credits", key, "", "", `{ "currency": "USDC", "amount": "1000.00" }`, http.StatusCreated, nil)
	aioCall(t, addr, "POST", "/v1/orders", key, alice.ID, "", `{ "market": "HANDOFF-BIN", "side": "buy", "type": "limit", "price": "0.40", "qty": "10" }`, http.StatusCreated, nil)
	available := func() string {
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
	if got := available(); got != "996.00" {
		t.Fatalf("alice's available before the handoff: %s", got)
	}

	// The handoff, under load: slot b boots as the standby on the same sockets, asks, and
	// slot a releases and exits. Nothing the load sees is anything but 201.
	loadStop := make(chan struct{})
	load, loadDone := accountLoad(addr, key, loadStop)
	time.Sleep(100 * time.Millisecond)
	stopB := make(chan struct{})
	var stderrB syncBuffer
	handoffStart := time.Now()
	_, adminB, doneB := c.boot("b", "", 5*time.Second, stopB, &stderrB)
	select {
	case err := <-doneA:
		if err != nil {
			t.Fatalf("slot a's exit after the handoff: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("slot a did not exit after releasing the journal")
	}
	waitWriterServing(t, addr, "b", 5*time.Second)
	handoffTook := time.Since(handoffStart)
	time.Sleep(100 * time.Millisecond)
	close(loadStop)
	<-loadDone
	if load.Calls < 3 || load.Failures != 0 {
		t.Fatalf("load across the handoff: %s", load)
	}
	t.Logf("handoff a to b: %s, %s from slot b's start to slot b active", load, handoffTook)

	// Both sides said what happened, with the position.
	if !strings.Contains(stderrA.String(), "the journal was released to slot b") {
		t.Fatalf("slot a did not log the release:\n%s", stderrA.String())
	}
	if !strings.Contains(stderrB.String(), "this slot holds the journal") || !strings.Contains(stderrB.String(), `"held_ms"`) {
		t.Fatalf("slot b did not log taking the journal:\n%s", stderrB.String())
	}
	if !strings.Contains(stderrB.String(), `"tail":"hint"`) {
		t.Fatalf("slot b did not open the journal from slot a's position hint:\n%s", stderrB.String())
	}
	// CLO-186: the handoff's cost is a number on both sides. Slot b publishes what it held,
	// and slot a's drain lines carry every phase, so a slow release says which wait made it
	// slow instead of leaving that to be inferred from two lines.
	if held, ok := scrapeGauge(t, adminB, c.token, "clobber_gateway_handoff_held_seconds"); !ok || held <= 0 {
		t.Fatalf("slot b's clobber_gateway_handoff_held_seconds after the handoff: %v (present: %v)", held, ok)
	}
	for _, field := range []string{`"listeners_ms"`, `"feed_close_ms"`, `"close_ms"`, `"projector_ms"`, `"inflight_submits"`, `"submissions_ms"`, `"journal_ms"`} {
		if !strings.Contains(stderrA.String(), field) {
			t.Fatalf("slot a's drain lines lack %s:\n%s", field, stderrA.String())
		}
	}
	// The state crossed, the key still authenticates, and the journal continues on b.
	if got := available(); got != "996.00" {
		t.Fatalf("alice's available after the handoff: %s", got)
	}
	aioCall(t, addr, "POST", "/v1/orders", key, alice.ID, "", `{ "market": "HANDOFF-BIN", "side": "buy", "type": "limit", "price": "0.30", "qty": "10" }`, http.StatusCreated, nil)
	if got := available(); got != "993.00" {
		t.Fatalf("alice's available after an order on slot b: %s", got)
	}

	// The next deploy: slot a comes back as b's standby and takes the journal again. The
	// handoff socket is b's now, and a's exit must have left it there: Go unlinks a Unix
	// socket's path on Close by default, and the first handoff on sandbox-1 (2026-09-04) had
	// a's exit delete b's socket file, so the next standby found nobody and crash looped on
	// the writer lock.
	if _, err := os.Stat(c.handoff); err != nil {
		t.Fatalf("the handoff socket is gone after slot a exited: %v", err)
	}
	stopA2 := make(chan struct{})
	var stderrA2 syncBuffer
	_, _, doneA2 := c.boot("a", "", 5*time.Second, stopA2, &stderrA2)
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("slot b's exit after the second handoff: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("slot b did not exit after releasing the journal")
	}
	waitWriter(t, addr, "a", "active", 5*time.Second)
	if got := available(); got != "993.00" {
		t.Fatalf("alice's available after the second handoff: %s", got)
	}
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_after" }`, http.StatusCreated, nil)

	close(stopA2)
	if err := <-doneA2; err != nil {
		t.Fatalf("slot a's stop: %v", err)
	}
}

// TestAStandbyThatIsNotReleasedStandsDown is the forced failure: something answers on the
// handoff socket and never releases, the standby's held write gets cell_unavailable at the
// deadline, the standby exits 0 having opened no journal, and the journal is exactly where
// the last writer left it.
func TestAStandbyThatIsNotReleasedStandsDown(t *testing.T) {
	c := newHandoffCell(t, "whandfail")
	_, engineStop, engineDone := startEngine(t, c.dir, c.engineSock)
	defer func() {
		close(engineStop)
		<-engineDone
	}()

	// A first writer, for the tenant and the key; it stops cleanly (the hint is written).
	stopA := make(chan struct{})
	public, _, doneA := c.boot("a", "ten_handfail", 5*time.Second, stopA, &syncBuffer{})
	addr := public.String()
	key := strings.TrimSpace(c.stdout.String())
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_one" }`, http.StatusCreated, nil)
	close(stopA)
	if err := <-doneA; err != nil {
		t.Fatal(err)
	}

	// Something that listens on the handoff socket, takes the hello and the request, and
	// never answers: a wedged active slot. The first writer's socket file is still at the
	// path (a slot never unlinks it on the way out, see ListenHandoff), so this removes it
	// the way ListenHandoff does.
	os.Remove(c.handoff)
	ln, err := net.Listen("unix", c.handoff)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var wedged sync.WaitGroup
	wedged.Add(1)
	go func() {
		defer wedged.Done()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(io.Discard, conn) // read everything, answer nothing, until the standby gives up
	}()

	// Slot b boots as the standby with a short patience; a write during the wait is held and
	// then refused; the process exits 0 by itself.
	stopB := make(chan struct{})
	var stderrB syncBuffer
	_, _, doneB := c.boot("b", "", 700*time.Millisecond, stopB, &stderrB)
	h := waitWriter(t, addr, "b", "standby", 2*time.Second)
	if h.Status != "unavailable" || h.Journal || !h.EngineConnected {
		t.Fatalf("a standby's healthz: %+v", h)
	}
	start := time.Now()
	req, _ := http.NewRequest("POST", "http://"+addr+"/v1/accounts", strings.NewReader(`{ "reference": "user_held" }`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("the held write: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "cell_unavailable") {
		t.Fatalf("the held write answered %d %s, want 503 cell_unavailable", resp.StatusCode, body)
	}
	if took := time.Since(start); took < 300*time.Millisecond || took > 5*time.Second {
		t.Fatalf("the held write was answered after %s, want about the deadline", took)
	}
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("a standby that stood down exited with %v, want 0", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the standby did not exit after standing down")
	}
	if !strings.Contains(stderrB.String(), "standing down") {
		t.Fatalf("the standby did not say it stood down:\n%s", stderrB.String())
	}
	ln.Close()
	wedged.Wait()

	// The journal is where the last writer left it: the hint is still there, the lock is
	// free, and a fresh active slot opens it from the hint with the account that was held
	// nowhere in it.
	if _, ok := journal.ReadPosition(c.dir); !ok {
		t.Fatal("the position hint is gone: something opened the journal")
	}
	stopA2 := make(chan struct{})
	var stderrA2 syncBuffer
	_, _, doneA2 := c.boot("a", "", 5*time.Second, stopA2, &stderrA2)
	waitWriter(t, addr, "a", "active", 5*time.Second)
	if !strings.Contains(stderrA2.String(), `"tail":"hint"`) {
		t.Fatalf("the next writer did not open from the hint:\n%s", stderrA2.String())
	}
	var accounts struct {
		Data []struct {
			Reference string `json:"reference"`
		} `json:"data"`
	}
	aioCall(t, addr, "GET", "/v1/accounts", key, "", "", "", http.StatusOK, &accounts)
	for _, a := range accounts.Data {
		if a.Reference == "user_held" {
			t.Fatal("the held write was journaled by a slot that never got the journal")
		}
	}
	close(stopA2)
	if err := <-doneA2; err != nil {
		t.Fatal(err)
	}
}

// TestHandoffSwitchesToTheReleasingSlotsLiveEngineSocket is CLO-176's regression: a fresh
// gateway slot's own -engine-socket order (the box's list, deploy/sandbox/clobber-gateway@.
// service: engine-a.sock,engine-b.sock,engine.sock) always tries engine-a first, and on
// 2026-09-03 the engine step of a deploy had already moved the active engine to engine-b before
// the gateway step started its standby: the standby dialed engine-a (still alive, just retired)
// and journaled writes nobody ever applied, 1,200 5xx over 4m23s until a human fixed it.
//
// This reproduces exactly that shape: slot a is active on engine-a, a live handover
// (admin /v1/engine/handover, the same call a deploy's engine step makes) moves it to engine-b,
// and slot b then boots as the standby with its own configured list starting at engine-a, same
// as the box's real unit file. Without the fix in gateway/gateway_handoff.go and
// cmd/clobberd/main.go, slot b ends up linked to engine-a; with it, the active slot's release
// tells slot b which engine it is actually on, and slot b switches before it ever takes the
// journal.
func TestHandoffSwitchesToTheReleasingSlotsLiveEngineSocket(t *testing.T) {
	c := newHandoffCell(t, "engineswitch")
	sockB := filepath.Join(c.dir, "engine-b.sock")
	_, engineAStop, engineADone := startEngine(t, c.dir, c.engineSock)
	defer func() {
		close(engineAStop)
		<-engineADone
	}()
	_, engineBStop, engineBDone := startEngine(t, c.dir, sockB)
	defer func() {
		close(engineBStop)
		<-engineBDone
	}()

	// The box's real order: engine-a first, then engine-b. Both slots use it, exactly as the
	// unit file gives the same -engine-socket list to both.
	c.engineSocket = c.engineSock + "," + sockB

	stopA := make(chan struct{})
	var stderrA syncBuffer
	public, admin, doneA := c.boot("a", "ten_engineswitch", 5*time.Second, stopA, &stderrA)
	addr := public.String()
	key := strings.TrimSpace(c.stdout.String())
	if !strings.HasPrefix(key, "ck_") {
		t.Fatalf("bootstrap key on stdout: %q", key)
	}
	waitWriter(t, addr, "a", "active", 5*time.Second)

	var gh gatewayHealthz
	getJSON(t, "http://"+addr+"/healthz", &gh)
	if !gh.EngineConnected || gh.EngineSocket != c.engineSock {
		t.Fatalf("slot a before any handover: %+v, want engine_socket %s", gh, c.engineSock)
	}

	// The engine step of a deploy: a live handover moves the ACTIVE slot from engine-a to
	// engine-b. Slot a is still the gateway's active slot; only its engine link moved.
	code, body := postAdmin(t, admin, c.token, "/admin/v1/engine/handover", `{"socket": "`+sockB+`"}`)
	if code != http.StatusOK {
		t.Fatalf("handover from engine-a to engine-b: %d %s", code, body)
	}
	getJSON(t, "http://"+addr+"/healthz", &gh)
	if !gh.EngineConnected || gh.EngineSocket != sockB {
		t.Fatalf("slot a after moving to engine-b: %+v, want engine_socket %s", gh, sockB)
	}

	// The gateway step of the deploy: slot b boots as the standby. Its own -engine-socket list
	// still starts at engine-a (unchanged: the unit file names slots of the box, not the
	// currently active one), which is exactly the wrong guess after the handover above.
	stopB := make(chan struct{})
	var stderrB syncBuffer
	_, _, doneB := c.boot("b", "", 5*time.Second, stopB, &stderrB)
	select {
	case err := <-doneA:
		if err != nil {
			t.Fatalf("slot a's exit after the handoff: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("slot a did not exit after releasing the journal")
	}
	waitWriterServing(t, addr, "b", 5*time.Second)

	// The regression: slot b must be linked to engine-b, the slot the active gateway had
	// actually handed off to, not engine-a, its own configured first guess.
	var ghB gatewayHealthz
	getJSON(t, "http://"+addr+"/healthz", &ghB)
	if ghB.EngineSocket != sockB {
		t.Fatalf("slot b ended up linked to %s, want %s (the live engine the active slot released from, CLO-176)", ghB.EngineSocket, sockB)
	}
	if !strings.Contains(stderrB.String(), "switched this slot's engine link") || !strings.Contains(stderrB.String(), sockB) {
		t.Fatalf("slot b did not log switching its engine link to %s:\n%s", sockB, stderrB.String())
	}

	// A write actually reaches engine-b: the switch is not just a healthz label.
	aioCall(t, addr, "POST", "/v1/currencies", key, "", "", `{ "code": "USDC", "scale": 2 }`, http.StatusCreated, nil)

	close(stopB)
	if err := <-doneB; err != nil {
		t.Fatalf("slot b's stop: %v", err)
	}
}

// TestHandoffRefusesToTakeOverWhenTheEngineSwitchFails is the safety property CLO-176 cares
// about more than the latency it costs: if the standby cannot reach the engine socket the
// releasing slot named, it must refuse the takeover rather than serve writes against whatever
// engine it happened to already be linked to. Serving on the wrong engine is precisely the
// 2026-09-03 outage; refusing is always better, even though the practical result (nobody holds
// the journal until an operator intervenes) looks like TestAStandbyThatIsNotReleasedStandsDown.
func TestHandoffRefusesToTakeOverWhenTheEngineSwitchFails(t *testing.T) {
	c := newHandoffCell(t, "engineswitchfail")
	sockC := filepath.Join(c.dir, "engine-c.sock")
	_, engineCStop, engineCDone := startEngine(t, c.dir, sockC)
	defer func() {
		close(engineCStop)
		<-engineCDone
	}()
	_, engineAStop0, engineADone0 := startEngine(t, c.dir, c.engineSock)

	// Slot a's own engine list names only engine-a, so it never auto-fails-over anywhere else
	// once engine-a is gone: its reported engine socket stays engine-a even after the process
	// behind it is dead, exactly as a live link that has not been told about anything else
	// would (gateway/link.go's Socket() is where the link would dial next, not a liveness
	// check).
	stopA := make(chan struct{})
	var stderrA syncBuffer
	public, _, doneA := c.boot("a", "ten_engineswitchfail", 5*time.Second, stopA, &stderrA)
	addr := public.String()
	key := strings.TrimSpace(c.stdout.String())
	waitWriter(t, addr, "a", "active", 5*time.Second)
	aioCall(t, addr, "POST", "/v1/accounts", key, "", "", `{ "reference": "user_one" }`, http.StatusCreated, nil)

	// Engine-a is gone by the time the handoff happens: the active slot still names it (a
	// static fact about its own link, not a health check), and nothing answers there any more.
	close(engineAStop0)
	<-engineADone0

	// Slot b's own list reaches a real engine (engine-c) first, so it boots as a standby fine
	// and gets as far as asking for the journal; the switch to engine-a, which the release
	// names, is what has to fail.
	c.engineSocket = sockC + "," + c.engineSock
	stopB := make(chan struct{})
	var stderrB syncBuffer
	_, _, doneB := c.boot("b", "", 5*time.Second, stopB, &stderrB)

	select {
	case err := <-doneA:
		if err != nil {
			t.Fatalf("slot a's exit: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("slot a did not exit after releasing the journal")
	}
	var switchErr error
	select {
	case switchErr = <-doneB:
		if switchErr == nil || !strings.Contains(switchErr.Error(), "refusing to take over") {
			t.Fatalf("slot b's exit after a failed engine switch: %v, want an error refusing to take over rather than serve against the wrong engine", switchErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("slot b did not exit after its engine switch failed")
	}
	if !strings.Contains(switchErr.Error(), c.engineSock) {
		t.Fatalf("slot b's error did not name the engine socket it could not reach: %v", switchErr)
	}

	// Nobody holds the journal: the position hint is still there, same as a standby that was
	// never released.
	if _, ok := journal.ReadPosition(c.dir); !ok {
		t.Fatal("the position hint is gone: something opened the journal")
	}

	// A fresh active slot, on a fresh engine-a, still opens the journal from the hint: this
	// failure left the journal exactly where the last writer left it, not corrupted or stuck.
	_, engineA2Stop, engineA2Done := startEngine(t, c.dir, c.engineSock)
	defer func() {
		close(engineA2Stop)
		<-engineA2Done
	}()
	c.engineSocket = c.engineSock
	stopA2 := make(chan struct{})
	var stderrA2 syncBuffer
	_, _, doneA2 := c.boot("a", "", 5*time.Second, stopA2, &stderrA2)
	waitWriter(t, addr, "a", "active", 5*time.Second)
	if !strings.Contains(stderrA2.String(), `"tail":"hint"`) {
		t.Fatalf("the next writer did not open from the hint:\n%s", stderrA2.String())
	}
	var accounts struct {
		Data []struct {
			Reference string `json:"reference"`
		} `json:"data"`
	}
	aioCall(t, addr, "GET", "/v1/accounts", key, "", "", "", http.StatusOK, &accounts)
	if len(accounts.Data) != 1 || accounts.Data[0].Reference != "user_one" {
		t.Fatalf("the pre-failure state did not survive: %+v", accounts)
	}

	close(stopA2)
	if err := <-doneA2; err != nil {
		t.Fatal(err)
	}
}

// The standby's smoke (CLO-167): a standby with -smoke-listen set serves its own read-only
// listener from the moment it is up, and does not call Accept on the shared sockets or ask for
// the journal until the deploy script touches -smoke-file. A build that answers wrong on a
// route the smoke covers is caught here, before the standby has taken a single client
// connection on the shared sockets the active slot is still serving.

// bootStandbySmoke launches run(cfg) and waits for the smoke listener, not for the shared
// listeners: with -smoke-listen set those do not accept until the attach file appears, so
// startRun's wait (cfg.onReady) would not return until the very thing under test happens. A
// run that exits before the smoke listener ever came up fails the test; a run that exits after
// (the timeout case) is for the caller to read off done.
func bootStandbySmoke(t *testing.T, cfg config) (smoke net.Addr, done chan error) {
	t.Helper()
	smokeReady := make(chan net.Addr, 1)
	cfg.onSmokeReady = func(a net.Addr) { smokeReady <- a }
	done = make(chan error, 1)
	go func() { done <- run(cfg) }()
	select {
	case a := <-smokeReady:
		return a, done
	case err := <-done:
		t.Fatalf("run exited before the smoke listener came up: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the smoke listener never came up")
	}
	return nil, nil
}

// smokeConfig is the config a standby smoke test boots with, sharing the fixture's sockets,
// engine and handoff socket the way handoffCell.boot does, plus the smoke flags under test.
func (c *handoffCell) smokeConfig(slot, smokeFile string, smokeSeconds time.Duration, stop chan struct{}, stderr *syncBuffer) config {
	return config{
		mode:            "gateway",
		listen:          ":8080",
		adminListen:     "127.0.0.1:9090",
		feedListen:      "127.0.0.1:8081",
		routerListen:    "127.0.0.1:8443",
		certsDir:        c.certsDir,
		adminToken:      c.token,
		journalDir:      c.dir,
		engineSocket:    c.engineSocket,
		gatewaySlot:     slot,
		gatewayHandoff:  c.handoff,
		handoffDeadline: 5 * time.Second,
		cellID:          "handoff-under-test",
		stdout:          &c.stdout,
		stderr:          stderr,
		extStop:         stop,
		listenFiles:     c.held.files(c.t),
		smokeListen:     "127.0.0.1:0",
		smokeFile:       smokeFile,
		smokeSeconds:    smokeSeconds,
	}
}

// TestStandbySmokeDoesNotAcceptOnTheSharedSocketsUntilAttached: slot a is active and already
// the only thing accepting on the shared sockets; slot b boots as a standby with a smoke
// listener, and while its attach file is absent every answer on the shared socket still names
// slot a (b never called Accept there to answer any of them). b's own smoke listener answers
// reads directly. Touching the attach file releases it exactly like an ordinary handoff.
func TestStandbySmokeDoesNotAcceptOnTheSharedSocketsUntilAttached(t *testing.T) {
	c := newHandoffCell(t, "smokeattach")
	_, engineStop, engineDone := startEngine(t, c.dir, c.engineSock)
	defer func() {
		close(engineStop)
		<-engineDone
	}()

	stopA := make(chan struct{})
	var stderrA syncBuffer
	public, _, doneA := c.boot("a", "ten_smokeattach", 5*time.Second, stopA, &stderrA)
	addr := public.String()
	key := strings.TrimSpace(c.stdout.String())
	waitWriter(t, addr, "a", "active", 5*time.Second)
	time.Sleep(100 * time.Millisecond) // let slot a's handoff listener come up, matching the live handoff test's own pause

	smokeFile := filepath.Join(c.dir, "gateway-smoke.attach")
	os.Remove(smokeFile)
	stopB := make(chan struct{})
	var stderrB syncBuffer
	smokeAddr, doneB := bootStandbySmoke(t, c.smokeConfig("b", smokeFile, 5*time.Second, stopB, &stderrB))

	// The attach file is absent: every answer on the shared socket still names slot a, active.
	// Five polls over 100ms is not a proof for all time, but it is the property under test: b
	// never took a connection there while its smoke was pending.
	for i := 0; i < 5; i++ {
		h := waitWriter(t, addr, "a", "active", 2*time.Second)
		if h.Status != "ok" {
			t.Fatalf("slot a while b's smoke is pending: %+v", h)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// b's own smoke listener answers reads directly: gateway_slot b, writer standby (it holds
	// no journal yet), smoke_addr naming itself.
	resp, err := http.Get("http://" + smokeAddr.String() + "/healthz")
	if err != nil {
		t.Fatalf("GET slot b's smoke healthz: %v", err)
	}
	var hb gatewayHealthzSlot
	decodeBody(t, resp, &hb)
	if hb.GatewaySlot != "b" || hb.Writer != "standby" || hb.SmokeAddr != smokeAddr.String() {
		t.Fatalf("slot b's smoke healthz: %+v, want gateway_slot b, writer standby, smoke_addr %s", hb, smokeAddr)
	}

	// Attach: touch the file, and b takes the shared sockets and the journal exactly like an
	// ordinary handoff (TestWriterHandoffMovesTheJournalWithoutAnError). a exits on its own.
	if err := os.WriteFile(smokeFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-doneA:
		if err != nil {
			t.Fatalf("slot a's exit after the handoff: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("slot a did not exit after releasing the journal")
	}
	hbAfter := waitWriterServing(t, addr, "b", 5*time.Second)
	if hbAfter.SmokeAddr != "" {
		t.Fatalf("slot b still names a smoke_addr after taking the shared sockets: %+v", hbAfter)
	}
	aioCall(t, addr, "GET", "/v1/accounts", key, "", "", "", http.StatusOK, nil)
	if !strings.Contains(stderrB.String(), "attach file seen, taking the shared sockets") {
		t.Fatalf("slot b did not log passing its smoke:\n%s", stderrB.String())
	}

	close(stopB)
	if err := <-doneB; err != nil {
		t.Fatalf("slot b's stop: %v", err)
	}
}

// TestStandbySmokeExitsWithoutEverAcceptingWhenNoAttachFileComes is the forced failure this
// card exists for: nothing touches the attach file inside the smoke's budget, so the standby
// exits 1 having called Accept on the shared sockets not once, and the active slot never
// noticed anything happened.
func TestStandbySmokeExitsWithoutEverAcceptingWhenNoAttachFileComes(t *testing.T) {
	c := newHandoffCell(t, "smoketimeout")
	_, engineStop, engineDone := startEngine(t, c.dir, c.engineSock)
	defer func() {
		close(engineStop)
		<-engineDone
	}()

	stopA := make(chan struct{})
	var stderrA syncBuffer
	public, _, doneA := c.boot("a", "ten_smoketimeout", 5*time.Second, stopA, &stderrA)
	addr := public.String()
	waitWriter(t, addr, "a", "active", 5*time.Second)
	time.Sleep(100 * time.Millisecond) // let slot a's handoff listener come up, matching the live handoff test's own pause

	smokeFile := filepath.Join(c.dir, "gateway-smoke-never.attach")
	os.Remove(smokeFile)
	stopB := make(chan struct{})
	var stderrB syncBuffer
	_, doneB := bootStandbySmoke(t, c.smokeConfig("b", smokeFile, 200*time.Millisecond, stopB, &stderrB))

	select {
	case err := <-doneB:
		if err == nil || !strings.Contains(err.Error(), "never appeared") {
			t.Fatalf("slot b's exit after a smoke nothing attached: %v, want an error naming the attach file", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slot b did not exit once its smoke budget ran out")
	}
	if !strings.Contains(stderrB.String(), "no attach file inside the budget") {
		t.Fatalf("slot b did not say why it stopped:\n%s", stderrB.String())
	}

	// The active slot never noticed: still active, still healthy, and it never became b's.
	h := waitWriter(t, addr, "a", "active", 2*time.Second)
	if h.Status != "ok" || !h.Journal {
		t.Fatalf("slot a after b's failed smoke: %+v", h)
	}

	close(stopA)
	if err := <-doneA; err != nil {
		t.Fatal(err)
	}
}

// TestStandbySmokeStoppedBeforeAttachExitsCleanly: a signal during the smoke wait (the deploy
// script disabling the unit, or an operator's Ctrl-C) is not a failed smoke, it is being asked
// to stop, and the standby exits 0 having still never accepted on the shared sockets.
func TestStandbySmokeStoppedBeforeAttachExitsCleanly(t *testing.T) {
	c := newHandoffCell(t, "smokestop")
	_, engineStop, engineDone := startEngine(t, c.dir, c.engineSock)
	defer func() {
		close(engineStop)
		<-engineDone
	}()

	stopA := make(chan struct{})
	var stderrA syncBuffer
	public, _, doneA := c.boot("a", "ten_smokestop", 5*time.Second, stopA, &stderrA)
	addr := public.String()
	waitWriter(t, addr, "a", "active", 5*time.Second)
	time.Sleep(100 * time.Millisecond) // let slot a's handoff listener come up, matching the live handoff test's own pause

	smokeFile := filepath.Join(c.dir, "gateway-smoke-stopped.attach")
	os.Remove(smokeFile)
	stopB := make(chan struct{})
	var stderrB syncBuffer
	smokeAddr, doneB := bootStandbySmoke(t, c.smokeConfig("b", smokeFile, 10*time.Second, stopB, &stderrB))
	if _, err := http.Get("http://" + smokeAddr.String() + "/healthz"); err != nil {
		t.Fatalf("GET slot b's smoke healthz before stopping it: %v", err)
	}

	close(stopB)
	select {
	case err := <-doneB:
		if err != nil {
			t.Fatalf("slot b's exit after being stopped mid-smoke: %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slot b did not exit after being stopped")
	}
	if !strings.Contains(stderrB.String(), "stopped before the attach file appeared") {
		t.Fatalf("slot b did not say it was stopped mid-smoke:\n%s", stderrB.String())
	}

	h := waitWriter(t, addr, "a", "active", 2*time.Second)
	if h.Status != "ok" || !h.Journal {
		t.Fatalf("slot a after b was stopped mid-smoke: %+v", h)
	}

	close(stopA)
	if err := <-doneA; err != nil {
		t.Fatal(err)
	}
}

// TestTheWriterLockRefusesASecondWriter: two connected gateways on one journal directory is
// the one thing the handoff protocol exists to prevent, and the lock refuses it whatever the
// protocol says.
func TestTheWriterLockRefusesASecondWriter(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "wlock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "engine-a.sock")
	_, engineStop, engineDone := startEngine(t, dir, sock)
	defer func() {
		close(engineStop)
		<-engineDone
	}()
	first, err := gateway.Connect(dir, []string{sock}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.Connect(dir, []string{sock}, nil); err == nil || !strings.Contains(err.Error(), "writer lock") {
		t.Fatalf("a second writer on one journal: %v, want the writer lock's refusal", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := gateway.Connect(dir, []string{sock}, nil)
	if err != nil {
		t.Fatalf("a writer after the first closed: %v", err)
	}
	second.Close()
}

// scrapeGauge reads one gauge off a slot's admin /metrics, behind the operator token: the
// value on the line that starts with name, and whether such a line exists at all.
func scrapeGauge(t *testing.T, admin net.Addr, token, name string) (float64, bool) {
	t.Helper()
	req, err := http.NewRequest("GET", "http://"+admin.String()+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("scraping %s: %v", admin, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, name+" ") {
			v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, name)), 64)
			if err != nil {
				t.Fatalf("parsing %q: %v", line, err)
			}
			return v, true
		}
	}
	return 0, false
}
