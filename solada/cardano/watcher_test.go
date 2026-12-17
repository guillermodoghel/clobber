package cardano

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/clobberhq/clobber/solada"
)

// newTestWatcher builds a watcher over the fake, with the poll interval guard
// off unless a test asks for it: most tests poll several times in a row.
func newTestWatcher(t *testing.T, f *fakeBlockfrost, opts ...WatcherOption) *Watcher {
	t.Helper()
	c, _ := f.client(t)
	base := []WatcherOption{WithMinPollInterval(0)}
	w, err := NewWatcher(c, append(base, opts...)...)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	return w
}

func dep(addr, txID string, out int, amount int64) solada.Deposit {
	return solada.Deposit{
		Chain:       solada.ChainCardano,
		Address:     addr,
		TxID:        txID,
		OutIndex:    out,
		AmountMinor: amount,
	}
}

func assertDeposits(t *testing.T, got, want []solada.Deposit) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("deposits mismatch\n got: %+v\nwant: %+v", got, want)
	}
}

// The depth policy is the whole product: a deposit is invisible until its
// block is DefaultDepth behind the tip, and it appears the moment the tip
// moves past it, with no help from the caller.
func TestPollDepthLineCrossedByTipAdvance(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f)
	ctx := context.Background()

	// Tip 1000, depth 15: blocks up to 985 are final. txC3D4 sits at 990.
	f.setTip(1000)
	got, cur, err := w.Poll(ctx, nil, []string{addrA})
	if err != nil {
		t.Fatalf("first poll: %v", err)
	}
	assertDeposits(t, got, []solada.Deposit{
		dep(addrA, txA1B2, 0, 5_000_000),
		dep(addrA, txB2C3, 0, 3_000_000),
		dep(addrA, txB2C3, 2, 2_500_000),
	})
	if pos := cursorPos(t, cur, addrA); pos.Height != 986 {
		t.Fatalf("cursor after first poll = %+v, want height 986", pos)
	}

	// Same tip, same cursor: nothing new, and nothing re-reported.
	got, cur, err = w.Poll(ctx, cur, []string{addrA})
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("second poll returned %d deposits, want 0", len(got))
	}

	// Five blocks later 990 is 20 blocks deep and crosses the line.
	f.setTip(1010)
	got, cur, err = w.Poll(ctx, cur, []string{addrA})
	if err != nil {
		t.Fatalf("third poll: %v", err)
	}
	assertDeposits(t, got, []solada.Deposit{dep(addrA, txC3D4, 0, 12_345_678)})
	if pos := cursorPos(t, cur, addrA); pos.Height != 996 {
		t.Fatalf("cursor after third poll = %+v, want height 996", pos)
	}

	// And it is not returned twice.
	got, _, err = w.Poll(ctx, cur, []string{addrA})
	if err != nil {
		t.Fatalf("fourth poll: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("fourth poll returned %d deposits, want 0", len(got))
	}
}

// Nothing shallower than the depth may surface even if the server ignores the
// range parameters. The guarantee is enforced locally, not asked for.
func TestPollNeverReportsShallowerThanDepth(t *testing.T) {
	f := newFakeBlockfrost(t)
	f.setHonorRange(false) // a server that returns the whole history regardless
	w := newTestWatcher(t, f)

	f.setTip(1000)
	got, _, err := w.Poll(context.Background(), nil, []string{addrA})
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	for _, d := range got {
		if d.TxID == txC3D4 {
			t.Fatalf("returned deposit from block 990 with tip 1000 and depth %d", DefaultDepth)
		}
	}
	assertDeposits(t, got, []solada.Deposit{
		dep(addrA, txA1B2, 0, 5_000_000),
		dep(addrA, txB2C3, 0, 3_000_000),
		dep(addrA, txB2C3, 2, 2_500_000),
	})
}

// The cursor is enforced locally too: a server that replays the whole history
// on every call still produces each deposit exactly once.
func TestPollCursorFiltersWhenServerIgnoresRange(t *testing.T) {
	f := newFakeBlockfrost(t)
	f.setHonorRange(false)
	w := newTestWatcher(t, f)
	ctx := context.Background()
	f.setTip(1000)

	first, cur, err := w.Poll(ctx, nil, []string{addrA})
	if err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if len(first) != 3 {
		t.Fatalf("first poll returned %d deposits, want 3", len(first))
	}

	// The tip advances, so the window reopens and the server hands back the
	// whole history again. Only the transaction past the cursor is new.
	f.setTip(1010)
	second, _, err := w.Poll(ctx, cur, []string{addrA})
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	assertDeposits(t, second, []solada.Deposit{dep(addrA, txC3D4, 0, 12_345_678)})
}

// The depth is a dial, not a constant: at depth 10 the same tip credits a
// block the default depth of 15 still holds back.
func TestPollDepthConfigurable(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f, WithDepth(10))
	f.setTip(1000) // 990 is exactly 10 deep

	got, _, err := w.Poll(context.Background(), nil, []string{addrA})
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(got) != 4 || got[3].TxID != txC3D4 {
		t.Fatalf("depth 10 should include block 990, got %+v", got)
	}
}

// A long address history arrives in pages; every page must be read before the
// cursor moves past the window.
func TestPollMultiPageHistory(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f, WithPageSize(2))
	f.setTip(1010)

	got, _, err := w.Poll(context.Background(), nil, []string{addrA})
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	assertDeposits(t, got, []solada.Deposit{
		dep(addrA, txA1B2, 0, 5_000_000),
		dep(addrA, txB2C3, 0, 3_000_000),
		dep(addrA, txB2C3, 2, 2_500_000),
		dep(addrA, txC3D4, 0, 12_345_678),
	})

	var pages []string
	for _, r := range f.requests() {
		if r.Path == "/addresses/"+addrA+"/transactions" {
			pages = append(pages, r.Query.Get("page"))
			if got, want := r.Query.Get("order"), "asc"; got != want {
				t.Fatalf("order = %q, want %q", got, want)
			}
			if got, want := r.Query.Get("to"), "995"; got != want {
				t.Fatalf("to = %q, want %q", got, want)
			}
			if got, want := r.Query.Get("count"), "2"; got != want {
				t.Fatalf("count = %q, want %q", got, want)
			}
			if r.ProjectID != testProjectID {
				t.Fatalf("project_id header = %q", r.ProjectID)
			}
		}
	}
	// Four transactions at two per page: the third page proves the end.
	if want := []string{"1", "2", "3"}; !reflect.DeepEqual(pages, want) {
		t.Fatalf("pages requested = %v, want %v", pages, want)
	}
}

// One transaction paying the watched address several times is several
// deposits, told apart by OutIndex. Native assets riding in an output do not
// change its ADA amount, and outputs to other addresses are not ours.
func TestPollSeveralOutputsToWatchedAddress(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f, WithStartHeight(940))
	f.setTip(970) // final through 955: txB2C3 only

	got, _, err := w.Poll(context.Background(), nil, []string{addrA})
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	assertDeposits(t, got, []solada.Deposit{
		dep(addrA, txB2C3, 0, 3_000_000),
		dep(addrA, txB2C3, 2, 2_500_000),
	})
}

// The collateral return of a failed script transaction is not a payment.
func TestPollIgnoresCollateralReturn(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f, WithStartHeight(960))
	f.setTip(980) // final through 965: txE5F6 only

	got, _, err := w.Poll(context.Background(), nil, []string{addrA})
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("collateral return credited: %+v", got)
	}
}

// One Poll covers every address, a transaction body is fetched once even when
// two watched addresses share it, and an output with no output_index field
// (the older Blockfrost shape) falls back to its array position.
func TestPollBatchesAddressesAndSharesTxBodies(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f)
	f.setTip(1010)

	got, cur, err := w.Poll(context.Background(), nil, []string{addrA, addrB, addrA})
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	assertDeposits(t, got, []solada.Deposit{
		dep(addrA, txA1B2, 0, 5_000_000),
		dep(addrA, txB2C3, 0, 3_000_000),
		dep(addrA, txB2C3, 2, 2_500_000),
		dep(addrA, txC3D4, 0, 12_345_678),
		dep(addrB, txF607, 1, 4_200_000),
		dep(addrB, txB2C3, 3, 7_000_000),
	})
	if n := f.countPath("/txs/" + txB2C3 + "/utxos"); n != 1 {
		t.Fatalf("shared transaction body fetched %d times, want 1", n)
	}
	if n := f.countPath("/blocks/latest"); n != 1 {
		t.Fatalf("tip read %d times in one poll, want 1", n)
	}
	// The repeated address is scanned once.
	if n := f.countPath("/addresses/" + addrA + "/transactions"); n != 1 {
		t.Fatalf("addrA history read %d times, want 1", n)
	}
	for _, a := range []string{addrA, addrB} {
		if pos := cursorPos(t, cur, a); pos.Height != 996 {
			t.Fatalf("cursor for %s = %+v, want height 996", a, pos)
		}
	}
}

// A tip that moves backwards (a rollback, or a lagging node behind a load
// balancer) is not a reason to re-report anything. The cursor holds its
// ground and the poll simply finds nothing new.
func TestPollTipGoesBackwards(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f)
	ctx := context.Background()

	f.setTip(1010)
	first, cur, err := w.Poll(ctx, nil, []string{addrA})
	if err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if len(first) != 4 {
		t.Fatalf("first poll returned %d deposits, want 4", len(first))
	}

	f.setTip(970) // twenty blocks of rollback, far more than the fixtures need
	got, after, err := w.Poll(ctx, cur, []string{addrA})
	if err != nil {
		t.Fatalf("poll after rollback: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("rollback re-reported %d deposits: %+v", len(got), got)
	}
	if pos := cursorPos(t, after, addrA); pos.Height != 996 {
		t.Fatalf("rollback moved the cursor to %+v, want height 996", pos)
	}
}

// An address the indexer has never seen is an empty history, not a failure:
// that is what a freshly minted deposit address looks like.
func TestPollUnknownAddressIsEmptyHistory(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f)
	f.setTip(1000)

	got, cur, err := w.Poll(context.Background(), nil, []string{addrCold})
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %d deposits for an unseen address", len(got))
	}
	if pos := cursorPos(t, cur, addrCold); pos.Height != 986 {
		t.Fatalf("cursor = %+v, want height 986", pos)
	}
}

// Progress is all or nothing: a failed poll returns the caller's cursor
// untouched, so storing it and dropping the error can rescan but never skip.
func TestPollErrorReturnsOriginalCursor(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, _ := f.client(t, WithRetryPolicy(0, time.Millisecond, time.Second))
	w, err := NewWatcher(c, WithMinPollInterval(0))
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	ctx := context.Background()
	f.setTip(1000)

	_, cur, err := w.Poll(ctx, nil, []string{addrA})
	if err != nil {
		t.Fatalf("first poll: %v", err)
	}

	f.injectFailures(injected{status: 500, body: `{"status_code":500,"error":"Internal Server Error","message":"boom"}`})
	got, after, err := w.Poll(ctx, cur, []string{addrA})
	if err == nil {
		t.Fatal("want an error from the failed poll")
	}
	if len(got) != 0 {
		t.Fatalf("failed poll returned %d deposits", len(got))
	}
	if string(after) != string(cur) {
		t.Fatalf("failed poll changed the cursor:\n got %s\nwant %s", after, cur)
	}
}

// A failure partway through a scan takes the whole poll with it. Half a poll
// returned next to an error is the shape a caller mishandles: it either
// credits deposits it was told to distrust or, storing the cursor and dropping
// the rest, skips the ones it never saw.
func TestPollFailureMidScanReturnsNothing(t *testing.T) {
	f := newFakeBlockfrost(t)
	c, _ := f.client(t, WithRetryPolicy(0, time.Millisecond, time.Second))
	w, err := NewWatcher(c, WithMinPollInterval(0))
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	f.setTip(1000)
	// Tip, history, the first transaction body, then a failure: by then one
	// deposit has already been found.
	f.injectFailures(pass(), pass(), pass(),
		injected{status: 500, body: `{"status_code":500,"error":"Internal Server Error","message":"boom"}`})

	got, after, err := w.Poll(context.Background(), nil, []string{addrA})
	if err == nil {
		t.Fatal("want an error from the failed poll")
	}
	if len(got) != 0 {
		t.Fatalf("failed poll leaked %d deposits: %+v", len(got), got)
	}
	if len(after) != 0 {
		t.Fatalf("failed poll invented a cursor: %s", after)
	}
}

// A tip read that fails mid-poll must not advance anything either.
func TestPollRejectsCorruptCursorWithoutTouchingTheNetwork(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f)

	bad := solada.Cursor("not json")
	got, after, err := w.Poll(context.Background(), bad, []string{addrA})
	if err == nil {
		t.Fatal("want an error for a corrupt cursor")
	}
	if len(got) != 0 || string(after) != string(bad) {
		t.Fatalf("corrupt cursor poll returned %d deposits and cursor %q", len(got), after)
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("made %d requests on a corrupt cursor, want 0", n)
	}
}

// The cursor tracks the active swap set and nothing else, so it cannot grow
// without bound as deposit addresses retire.
func TestPollPrunesUnwatchedAddresses(t *testing.T) {
	f := newFakeBlockfrost(t)
	w := newTestWatcher(t, f)
	ctx := context.Background()
	f.setTip(1010)

	_, cur, err := w.Poll(ctx, nil, []string{addrA, addrB})
	if err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if got := len(decodeState(t, cur).Addrs); got != 2 {
		t.Fatalf("cursor holds %d addresses, want 2", got)
	}

	_, cur, err = w.Poll(ctx, cur, []string{addrA})
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	state := decodeState(t, cur)
	if len(state.Addrs) != 1 {
		t.Fatalf("cursor holds %d addresses, want 1", len(state.Addrs))
	}
	if _, ok := state.Addrs[addrA]; !ok {
		t.Fatalf("cursor lost the watched address: %+v", state.Addrs)
	}

	// An empty address set empties the cursor rather than failing.
	_, cur, err = w.Poll(ctx, cur, nil)
	if err != nil {
		t.Fatalf("empty poll: %v", err)
	}
	if got := len(decodeState(t, cur).Addrs); got != 0 {
		t.Fatalf("cursor holds %d addresses after an empty poll, want 0", got)
	}
}

// The free tier is a shared budget: the watcher refuses to poll faster than
// its interval, and says so by returning nothing rather than by failing.
func TestPollHonorsMinInterval(t *testing.T) {
	f := newFakeBlockfrost(t)
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	c, _ := f.client(t)
	w, err := NewWatcher(c,
		WithMinPollInterval(DefaultMinPollInterval),
		withClock(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	ctx := context.Background()
	f.setTip(1000)

	if _, _, err := w.Poll(ctx, nil, []string{addrA}); err != nil {
		t.Fatalf("first poll: %v", err)
	}
	first := len(f.requests())
	if first == 0 {
		t.Fatal("first poll made no requests")
	}

	now = now.Add(DefaultMinPollInterval - time.Millisecond)
	cur := solada.Cursor(`{"v":1,"chain":"cardano","addrs":{}}`)
	got, after, err := w.Poll(ctx, cur, []string{addrA})
	if err != nil {
		t.Fatalf("throttled poll: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("throttled poll returned %d deposits", len(got))
	}
	if string(after) != string(cur) {
		t.Fatalf("throttled poll changed the cursor: %s", after)
	}
	if n := len(f.requests()); n != first {
		t.Fatalf("throttled poll made %d extra requests", n-first)
	}

	now = now.Add(time.Millisecond)
	if _, _, err := w.Poll(ctx, cur, []string{addrA}); err != nil {
		t.Fatalf("poll after the interval: %v", err)
	}
	if n := len(f.requests()); n <= first {
		t.Fatal("poll after the interval made no requests")
	}
}

// Lovelace is ADA minor units at scale 6, exactly. The conversion is the
// identity and the test is here so a scale change breaks loudly.
func TestLovelaceToMinorIsIdentityAtScale6(t *testing.T) {
	if solada.ScaleADA != 6 {
		t.Fatalf("ScaleADA = %d, the lovelace conversion assumes 6", solada.ScaleADA)
	}
	for _, v := range []int64{0, 1, 1_000_000, 9_223_372_036_854_775_807} {
		if got := lovelaceToMinor(v); got != v {
			t.Fatalf("lovelaceToMinor(%d) = %d", v, got)
		}
	}
}

func TestNewWatcherRejectsNilClient(t *testing.T) {
	if _, err := NewWatcher(nil); err == nil {
		t.Fatal("want an error for a nil client")
	}
}
