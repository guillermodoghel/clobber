package tape_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clobberhq/clobber/blob"
	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
	"github.com/clobberhq/clobber/journal"
	"github.com/clobberhq/clobber/journal/ship"
	"github.com/clobberhq/clobber/journal/tape"
)

const base = int64(1_700_000_000_000_000_000)

// writeTape appends n commands one second apart under tenant t_a: orders alternate between
// mkt_a and mkt_b, every tenth command is a credit, so the filters have something to bite.
func writeTape(t *testing.T, dir string, n int) uint64 {
	t.Helper()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer j.Close()
	var last uint64
	for i := 0; i < n; i++ {
		var body engine.CommandBody
		switch {
		case i%10 == 9:
			body = engine.Credit{Account: "acc_x", Currency: "USDC", Amount: engine.Amount(i)}
		case i%2 == 0:
			body = engine.PlaceOrder{Order: engine.OrderID("ord_" + strconv.Itoa(i)), Account: "acc_x",
				Market: "mkt_a", Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, Price: 61, Qty: 5, TIF: engine.TIFGTC}
		default:
			body = engine.PlaceOrder{Order: engine.OrderID("ord_" + strconv.Itoa(i)), Account: "acc_y",
				Market: "mkt_b", Side: engine.SideSell, OrderTp: engine.OrderTypeLimit, Price: 62, Qty: 5, TIF: engine.TIFGTC}
		}
		seq, err := j.Append(engine.Command{
			Tenant: "t_a", IssuedAt: base + int64(i)*int64(time.Second),
			ID: engine.CommandID("cmd_" + strconv.Itoa(i)), Body: body,
		})
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		last = seq
	}
	return last
}

func seqsOf(p *tape.Page) []uint64 {
	out := make([]uint64, 0, len(p.Data))
	for _, r := range p.Data {
		out = append(out, r.Seq)
	}
	return out
}

func contiguous(t *testing.T, seqs []uint64, from, to uint64) {
	t.Helper()
	if uint64(len(seqs)) != to-from+1 {
		t.Fatalf("got %d sequences, want %d..%d", len(seqs), from, to)
	}
	for i, s := range seqs {
		if s != from+uint64(i) {
			t.Fatalf("sequence %d at index %d, want %d", s, i, from+uint64(i))
		}
	}
}

func TestEncodeCoversEveryKind(t *testing.T) {
	samples := map[engine.CommandKind]engine.CommandBody{
		engine.CmdCreateMarket:      engine.CreateMarket{Market: "mkt_1", Symbol: "A-B", Metadata: map[string]string{"z": "1", "a": "2"}},
		engine.CmdUpdateMarket:      engine.UpdateMarket{Market: "mkt_1", HaltReason: "x"},
		engine.CmdCreateAccount:     engine.CreateAccount{Account: "acc_1"},
		engine.CmdCredit:            engine.Credit{Account: "acc_1", Currency: "USDC", Amount: 5},
		engine.CmdPlaceOrder:        engine.PlaceOrder{Order: "ord_1", Account: "acc_1", Market: "mkt_1", Side: engine.SideBuy, OrderTp: engine.OrderTypeLimit, Price: 1, Qty: 1, TIF: engine.TIFGTC},
		engine.CmdCancelOrder:       engine.CancelOrder{Order: "ord_1", Account: "acc_1"},
		engine.CmdCancelAll:         engine.CancelAll{Account: "acc_1"},
		engine.CmdResolveMarket:     engine.ResolveMarket{Market: "mkt_1", Outcome: engine.Outcome{Kind: engine.OutcomeYes}},
		engine.CmdTick:              engine.Tick{},
		engine.CmdSetLimits:         engine.SetLimits{},
		engine.CmdCreateAPIKey:      engine.CreateAPIKey{Key: "ck_1", Role: engine.KeyRoleAdmin},
		engine.CmdRevokeAPIKey:      engine.RevokeAPIKey{Key: "ck_1"},
		engine.CmdConfigureCurrency: engine.ConfigureCurrency{Code: "USDC", Scale: 6},
		engine.CmdCreateWebhook:     engine.CreateWebhook{Webhook: "wh_1", URL: "https://x"},
		engine.CmdDeleteWebhook:     engine.DeleteWebhook{Webhook: "wh_1"},
		engine.CmdMergeTenant:       engine.MergeTenant{Snapshot: []byte("the whole tenant, never inlined")},
		engine.CmdEvictTenant:       engine.EvictTenant{Tenant: "t_x"},
	}
	var h [32]byte
	h[0] = 0xab
	for k := engine.CommandKind(1); k.String() != "invalid"; k++ {
		body, ok := samples[k]
		if !ok {
			t.Fatalf("no sample for kind %v: the tape must render every kind", k)
		}
		rec := tape.Encode(engine.Command{Seq: 7, Tenant: "t_x", IssuedAt: base, ID: "cmd_7",
			IdemKey: "idem", RequestHash: h, Body: body})
		if rec.Kind != k.String() || rec.Body == nil {
			t.Fatalf("kind %v rendered as %q with body %v", k, rec.Kind, rec.Body)
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("kind %v: %v", k, err)
		}
		s := string(raw)
		if !strings.Contains(s, `"request_hash":"ab00`) || !strings.Contains(s, `"issued_at":"2023-11-14T22:13:20Z"`) {
			t.Fatalf("kind %v header rendered wrong: %s", k, s)
		}
		if k == engine.CmdMergeTenant && strings.Contains(s, "never inlined") {
			t.Fatalf("merge_tenant inlined its snapshot: %s", s)
		}
		if k == engine.CmdCreateMarket && strings.Index(s, `"a":"2"`) > strings.Index(s, `"z":"1"`) {
			t.Fatalf("metadata keys not sorted: %s", s)
		}
	}
	if tape.KindOf("place_order") != engine.CmdPlaceOrder || tape.KindOf("nope") != engine.CmdInvalid {
		t.Fatal("KindOf does not read what the tape prints")
	}
}

func TestLocalPagingBothWays(t *testing.T) {
	defer journal.SetMaxSegmentForTests(4 << 10)()
	dir := t.TempDir()
	last := writeTape(t, dir, 400)
	segs, _ := journal.Segments(dir)
	if len(segs) < 5 {
		t.Fatalf("want several segments, got %d", len(segs))
	}
	ctx := context.Background()
	tp := tape.New(dir, nil, "")

	// Forward from the top, in pages, through every segment boundary, to the live end.
	var got []uint64
	page, err := tp.Forward(ctx, 1, 50, tape.Filter{})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	for {
		got = append(got, seqsOf(page)...)
		if page.Source != "local" {
			t.Fatalf("source %q, want local", page.Source)
		}
		if page.Exhausted {
			break
		}
		c, err := tape.ParseCursor(page.NextCursor)
		if err != nil {
			t.Fatalf("cursor %q: %v", page.NextCursor, err)
		}
		if page, err = tp.Continue(ctx, c, 50, tape.Filter{}); err != nil {
			t.Fatalf("continue: %v", err)
		}
	}
	contiguous(t, got, 1, last)

	// The cursor at the live end follows what gets appended afterwards.
	more := writeTape(t, dir, 0) // reopen and close: no records
	_ = more
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if _, err := j.Append(engine.Command{Tenant: "t_a", IssuedAt: base, ID: "cmd_late", Body: engine.Tick{}}); err != nil {
			t.Fatal(err)
		}
	}
	j.Close()
	c, _ := tape.ParseCursor(page.NextCursor)
	page, err = tp.Continue(ctx, c, 50, tape.Filter{})
	if err != nil {
		t.Fatalf("follow: %v", err)
	}
	contiguous(t, seqsOf(page), last+1, last+10)
	if !page.Exhausted || page.NextFrom != last+11 {
		t.Fatalf("follow page: exhausted=%v next_from=%d", page.Exhausted, page.NextFrom)
	}

	// Backward from past the end, newest first, down to the floor.
	got = got[:0]
	before := last + 11
	for {
		page, err := tp.Backward(ctx, before, 37, tape.Filter{})
		if err != nil {
			t.Fatalf("backward %d: %v", before, err)
		}
		got = append(got, seqsOf(page)...)
		if page.Exhausted {
			break
		}
		if page.ResumeBefore == 0 || page.ResumeBefore >= before {
			t.Fatalf("resume_before %d after before %d", page.ResumeBefore, before)
		}
		before = page.ResumeBefore
	}
	for i, s := range got {
		if s != last+10-uint64(i) {
			t.Fatalf("backward sequence %d at index %d, want %d", s, i, last+10-uint64(i))
		}
	}
	if uint64(len(got)) != last+10 {
		t.Fatalf("backward walked %d records, want %d", len(got), last+10)
	}

	// Filters: market mkt_b sees only the odd orders that are not credits.
	f := tape.Filter{Tenant: "t_a", Market: "mkt_b"}
	page, err = tp.Forward(ctx, 1, 1000, f)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range page.Data {
		if r.Kind != "place_order" {
			t.Fatalf("market filter let a %s through", r.Kind)
		}
	}
	n := 0
	for i := 0; i < 400; i++ {
		if i%10 != 9 && i%2 == 1 {
			n++
		}
	}
	if len(page.Data) != n {
		t.Fatalf("market filter matched %d, want %d", len(page.Data), n)
	}
	back, err := tp.Backward(ctx, last+11, 1000, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Data) != n || back.Data[0].Seq < back.Data[1].Seq {
		t.Fatalf("backward market filter: %d records, first %d then %d", len(back.Data), back.Data[0].Seq, back.Data[1].Seq)
	}
	if p, _ := tp.Forward(ctx, 1, 10, tape.Filter{Tenant: "t_other"}); len(p.Data) != 0 {
		t.Fatal("a tenant filter leaked another tenant's commands")
	}
	if p, _ := tp.Forward(ctx, 1, 10, tape.Filter{Kind: engine.CmdCredit}); len(p.Data) != 10 || p.Data[0].Kind != "credit" {
		t.Fatalf("kind filter: %+v", p.Data)
	}
}

func TestSeekTime(t *testing.T) {
	defer journal.SetMaxSegmentForTests(4 << 10)()
	dir := t.TempDir()
	last := writeTape(t, dir, 300)
	ctx := context.Background()
	tp := tape.New(dir, nil, "")
	at := time.Unix(0, base+150*int64(time.Second)+int64(500*time.Millisecond))
	seq, ok, err := tp.SeekTime(ctx, at)
	if err != nil || !ok || seq != 152 {
		t.Fatalf("seek mid = %d %v %v, want 152", seq, ok, err)
	}
	if seq, ok, _ := tp.SeekTime(ctx, time.Unix(0, base-1)); !ok || seq != 1 {
		t.Fatalf("seek before the floor = %d %v, want 1", seq, ok)
	}
	if seq, ok, _ := tp.SeekTime(ctx, time.Unix(0, base+int64(time.Hour))); !ok || seq != last+1 {
		t.Fatalf("seek past the end = %d %v, want %d", seq, ok, last+1)
	}
	if _, ok, _ := tape.New(t.TempDir(), nil, "").SeekTime(ctx, at); ok {
		t.Fatal("an empty tape found a time")
	}
}

// seed drives a real cell, so the journal has the shape production writes.
func seed(t *testing.T, c *gateway.Gateway, tag string, n int) {
	t.Helper()
	ctx := context.Background()
	submit := func(id string, body engine.CommandBody) {
		t.Helper()
		if _, err := c.Submit(ctx, engine.Command{Tenant: "t_drill", ID: engine.CommandID(id), Body: body}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	submit("cmd_"+tag+"_a", engine.CreateAccount{Account: engine.AccountID("acc_" + tag), Reference: tag})
	submit("cmd_"+tag+"_c", engine.Credit{Account: engine.AccountID("acc_" + tag), Currency: "USDC", Amount: 10_000_000})
	for i := 0; i < n; i++ {
		submit("cmd_"+tag+"_"+strconv.Itoa(i), engine.Credit{Account: engine.AccountID("acc_" + tag), Currency: "USDC", Amount: 1})
	}
}

func walkForward(t *testing.T, tp *tape.Tape, from uint64) (seqs []uint64, ids []string, sources map[string]int) {
	t.Helper()
	ctx := context.Background()
	sources = map[string]int{}
	page, err := tp.Forward(ctx, from, 64, tape.Filter{})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	for i := 0; ; i++ {
		for _, r := range page.Data {
			seqs = append(seqs, r.Seq)
			ids = append(ids, r.ID)
		}
		sources[page.Source] += len(page.Data)
		if page.Exhausted {
			return
		}
		c, err := tape.ParseCursor(page.NextCursor)
		if err != nil {
			t.Fatal(err)
		}
		if page, err = tp.Continue(ctx, c, 64, tape.Filter{}); err != nil {
			t.Fatalf("continue: %v", err)
		}
		if i > 10000 {
			t.Fatal("the walk does not end")
		}
	}
}

func TestBucketServesWhatLocalRetentionRemoved(t *testing.T) {
	defer journal.SetMaxSegmentForTests(4 << 10)()
	ctx := context.Background()
	store := blob.NewMem()
	dir := t.TempDir()
	c, err := gateway.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := ship.New(ctx, store, "cells/x", dir, "holder")
	if err != nil {
		t.Fatal(err)
	}
	seed(t, c, "one", 120)
	s.Tick(ctx)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatal(err)
	}
	seed(t, c, "two", 80)
	s.Tick(ctx)
	if _, err := c.LocalCell().Snapshot(); err != nil {
		t.Fatal(err)
	}
	s.Tick(ctx) // prunes the segments the bucket alone can restore

	tp := tape.New(dir, store, "cells/x")
	head, err := tp.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if head.LocalFloorSeq <= 1 || head.Bucket == nil || head.Bucket.Epoch != 1 {
		t.Fatalf("head = %+v: the local floor should have moved and the bucket be on epoch 1", head)
	}
	if _, err := tape.New(dir, nil, "").Forward(ctx, 1, 10, tape.Filter{}); err != tape.ErrBelowFloor {
		t.Fatalf("local-only read below the floor = %v, want ErrBelowFloor", err)
	}

	seqs, _, sources := walkForward(t, tp, 1)
	contiguous(t, seqs, 1, seqs[len(seqs)-1])
	if seqs[len(seqs)-1] != 2+120+2+80 {
		t.Fatalf("walk ended at %d, want %d", seqs[len(seqs)-1], 2+120+2+80)
	}
	if sources["bucket"] == 0 || sources["local"] == 0 {
		t.Fatalf("sources %v: the walk should start in the bucket and end on the disk", sources)
	}

	// Backward all the way down reaches sequence 1 through the bucket.
	var back []uint64
	before := seqs[len(seqs)-1] + 1
	for {
		page, err := tp.Backward(ctx, before, 50, tape.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		back = append(back, seqsOf(page)...)
		if page.Exhausted {
			break
		}
		before = page.ResumeBefore
	}
	if len(back) != len(seqs) || back[len(back)-1] != 1 || back[0] != seqs[len(seqs)-1] {
		t.Fatalf("backward walked %d records from %d to %d", len(back), back[0], back[len(back)-1])
	}

	// A time inside the pruned history resolves through the bucket too.
	if seq, ok, err := tp.SeekTime(ctx, time.Unix(0, 1)); err != nil || !ok || seq != 1 {
		t.Fatalf("seek to the dawn = %d %v %v", seq, ok, err)
	}
}

func TestNewestEpochWinsOverADeadClaimant(t *testing.T) {
	defer journal.SetMaxSegmentForTests(4 << 10)()
	ctx := context.Background()
	store := blob.NewMem()

	dirA := t.TempDir()
	a, err := gateway.Open(dirA)
	if err != nil {
		t.Fatal(err)
	}
	sa, err := ship.New(ctx, store, "cells/f", dirA, "a")
	if err != nil {
		t.Fatal(err)
	}
	seed(t, a, "live", 60)
	if _, err := a.LocalCell().Snapshot(); err != nil {
		t.Fatal(err)
	}
	sa.Tick(ctx)

	// The successor restores from the bucket and continues with its own commands.
	dirB := t.TempDir()
	_, restoredTo, err := ship.Restore(ctx, store, "cells/f", dirB)
	if err != nil {
		t.Fatal(err)
	}
	b, err := gateway.Open(dirB)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	sb, err := ship.New(ctx, store, "cells/f", dirB, "b")
	if err != nil {
		t.Fatal(err)
	}
	if sb.Epoch() != 2 {
		t.Fatalf("successor claimed epoch %d, want 2", sb.Epoch())
	}
	seed(t, b, "succ", 20)
	sb.Tick(ctx)

	// The dead claimant keeps writing and uploading into its dead epoch.
	seed(t, a, "dead", 30)
	sa.Tick(ctx)
	a.Close()

	// Read the bucket alone: an operator on a scratch machine sees the live history.
	tp := tape.New(t.TempDir(), store, "cells/f")
	seqs, ids, _ := walkForward(t, tp, 1)
	contiguous(t, seqs, 1, restoredTo+22)
	for i, id := range ids {
		if seqs[i] > restoredTo && !strings.HasPrefix(id, "cmd_succ_") {
			t.Fatalf("sequence %d shows %s: a dead claimant's late upload leaked", seqs[i], id)
		}
		if strings.HasPrefix(id, "cmd_dead_") {
			t.Fatalf("sequence %d shows %s", seqs[i], id)
		}
	}
}

// countingStore counts listings, so a test can say how much of the bucket a read touched.
type countingStore struct {
	blob.Store
	lists int
}

func (c *countingStore) List(ctx context.Context, prefix string) ([]blob.Object, error) {
	c.lists++
	return c.Store.List(ctx, prefix)
}

// A time seek lists epochs newest first and stops at the one that holds the moment: a recent
// time never lists the whole bucket, and the second seek near it lists nothing at all.
func TestSeekTimeListsOnlyTheEpochsItNeeds(t *testing.T) {
	defer journal.SetMaxSegmentForTests(4 << 10)()
	ctx := context.Background()
	mem := blob.NewMem()
	var epochs []time.Time
	dir := t.TempDir()
	// Four epochs, each a restart of the same directory, one second of stamps apart per record.
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var seq uint64
	for e := 0; e < 4; e++ {
		s, err := ship.New(ctx, mem, "cells/lazy", dir, "holder")
		if err != nil {
			t.Fatal(err)
		}
		epochs = append(epochs, time.Unix(0, base+int64(seq)*int64(time.Second)))
		for i := 0; i < 60; i++ {
			seq, err = j.Append(engine.Command{Tenant: "t_a", IssuedAt: base + int64(seq)*int64(time.Second),
				ID: engine.CommandID("cmd_" + strconv.FormatUint(seq+1, 10)), Body: engine.Tick{}})
			if err != nil {
				t.Fatal(err)
			}
		}
		s.Tick(ctx)
	}
	j.Close()

	// Read the bucket alone, from an empty directory.
	store := &countingStore{Store: mem}
	tp := tape.New(t.TempDir(), store, "cells/lazy")
	got, ok, err := tp.SeekTime(ctx, epochs[3].Add(5*time.Second))
	if err != nil || !ok {
		t.Fatalf("seek = %d %v %v", got, ok, err)
	}
	if got != 180+6 {
		t.Fatalf("seek into the newest epoch = %d, want %d", got, 186)
	}
	if store.lists > 3 {
		t.Fatalf("a seek into the newest epoch listed %d prefixes, want at most 3 (one epoch)", store.lists)
	}
	store.lists = 0
	if got, _, _ := tp.SeekTime(ctx, epochs[3].Add(7*time.Second)); got != 188 {
		t.Fatalf("second seek = %d, want 188", got)
	}
	if store.lists != 0 {
		t.Fatalf("the second seek listed %d prefixes, want 0", store.lists)
	}
	// A seek into the oldest epoch walks down to it, and finds it.
	if got, ok, _ := tp.SeekTime(ctx, epochs[0].Add(2*time.Second)); !ok || got != 3 {
		t.Fatalf("seek into the oldest epoch = %d %v, want 3", got, ok)
	}
}

// concurrentGets wraps a blob.Store to record how many GetRange calls overlap in time, holding
// the slot open long enough for siblings to pile up on it.
type concurrentGets struct {
	blob.Store
	mu       sync.Mutex
	inFlight int
	maxSeen  int
	calls    int
}

func (c *concurrentGets) GetRange(ctx context.Context, key string, off, n int64) ([]byte, error) {
	c.mu.Lock()
	c.inFlight++
	c.calls++
	if c.inFlight > c.maxSeen {
		c.maxSeen = c.inFlight
	}
	c.mu.Unlock()
	time.Sleep(15 * time.Millisecond)
	data, err := c.Store.GetRange(ctx, key, off, n)
	c.mu.Lock()
	c.inFlight--
	c.mu.Unlock()
	return data, err
}

// TestColdSeekFetchesChunksConcurrently covers KNOWN-ISSUES 17: a cold epoch's tail chunks used
// to come back one ranged GET at a time. The chain reader now keeps up to 4 in flight, and this
// checks both that the concurrency is real (the store sees 4 calls overlap) and that the bytes
// handed back are the same, in the same order, that a one-at-a-time read would have produced.
func TestColdSeekFetchesChunksConcurrently(t *testing.T) {
	ctx := context.Background()
	mem := blob.NewMem()
	dir := t.TempDir()
	c, err := gateway.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := ship.New(ctx, mem, "cells/cold", dir, "holder")
	if err != nil {
		t.Fatal(err)
	}

	submit := func(id string, body engine.CommandBody) {
		t.Helper()
		if _, err := c.Submit(ctx, engine.Command{Tenant: "t_a", ID: engine.CommandID(id), Body: body}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	submit("cmd_a", engine.CreateAccount{Account: "acc_a", Reference: "a"})
	submit("cmd_c", engine.Credit{Account: "acc_a", Currency: "USDC", Amount: 10_000_000})
	s.Tick(ctx) // ships the header plus these two commands as the first tail chunk

	// Ten more ticks, one command apiece: ten more tail chunks of the same active segment.
	const more = 10
	for i := 0; i < more; i++ {
		submit("cmd_credit_"+strconv.Itoa(i), engine.Credit{Account: "acc_a", Currency: "USDC", Amount: engine.Amount(i + 1)})
		s.Tick(ctx)
	}

	chunks, err := mem.List(ctx, ship.EpochPrefix("cells/cold", 1)+"/chunks/")
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) < 4 {
		t.Fatalf("only %d chunks shipped, need at least 4 to prove concurrency", len(chunks))
	}

	probe := &concurrentGets{Store: mem}
	// A fresh, empty local directory: every record has to come from the bucket's chunks.
	tp := tape.New(t.TempDir(), probe, "cells/cold")

	page, err := tp.Forward(ctx, 1, 64, tape.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Exhausted || len(page.Data) != 2+more {
		t.Fatalf("page = %+v, want %d records exhausted", page, 2+more)
	}
	contiguous(t, seqsOf(page), 1, uint64(2+more))
	if page.Data[0].ID != "cmd_a" || page.Data[1].ID != "cmd_c" {
		t.Fatalf("first two records = %s, %s, want cmd_a, cmd_c", page.Data[0].ID, page.Data[1].ID)
	}
	for i := 0; i < more; i++ {
		want := "cmd_credit_" + strconv.Itoa(i)
		if got := page.Data[2+i].ID; got != want {
			t.Fatalf("record %d = %s, want %s", 2+i, got, want)
		}
	}

	if probe.calls < 4 {
		t.Fatalf("only %d GetRange calls, expected roughly one per chunk", probe.calls)
	}
	const wantConcurrency = 4
	if probe.maxSeen != wantConcurrency {
		t.Fatalf("max concurrent GetRange calls = %d, want exactly %d", probe.maxSeen, wantConcurrency)
	}
}
