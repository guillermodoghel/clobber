package gateway

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal/tape"
)

// tapeFixture is the admin fixture with the journal read side mounted, the way clobberd
// serves it: the tape reads the same directory the cell writes.
type tapeFixture struct {
	*adminFixture
	dir string
}

func newTapeFixture(t *testing.T) *tapeFixture {
	t.Helper()
	dir := t.TempDir()
	cell, err := Open(dir)
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	health := NewHealth(cell)
	tp := tape.New(dir, nil, "")
	tp.LastSeq = func() uint64 { v, _ := cell.Applied(); return v }
	token := "op_" + NewKeyString(false)
	a, err := NewAdminServer(cell, token, health.Handler(), WithTape(tp))
	if err != nil {
		t.Fatalf("new admin server: %v", err)
	}
	f := &adminFixture{cell: cell, admin: httptest.NewServer(a), token: token}
	t.Cleanup(f.admin.Close)
	return &tapeFixture{adminFixture: f, dir: dir}
}

func (f *tapeFixture) submit(t *testing.T, tenant engine.TenantID, id string, body engine.CommandBody) {
	t.Helper()
	if _, err := f.cell.Submit(context.Background(), engine.Command{Tenant: tenant, ID: engine.CommandID(id), Body: body}); err != nil {
		t.Fatalf("%s: %v", id, err)
	}
}

type tapePage struct {
	Data []struct {
		Seq    uint64          `json:"seq"`
		Tenant string          `json:"tenant"`
		ID     string          `json:"id"`
		Kind   string          `json:"kind"`
		Body   json.RawMessage `json:"body"`
	} `json:"data"`
	Source       string `json:"source"`
	NextCursor   string `json:"next_cursor"`
	NextFrom     uint64 `json:"next_from"`
	ResumeBefore uint64 `json:"resume_before"`
	Exhausted    bool   `json:"exhausted"`
}

func (f *tapeFixture) page(t *testing.T, query string) (int, tapePage) {
	t.Helper()
	status, _, raw := httpDo(t, "GET", f.admin.URL+"/admin/v1/journal/commands"+query, f.token, "")
	var p tapePage
	if status == 200 {
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("page %s: %v: %s", query, err, raw)
		}
	}
	return status, p
}

func TestJournalRoutesAreOperatorOnly(t *testing.T) {
	f := newTapeFixture(t)
	for _, path := range []string{"/admin/v1/journal", "/admin/v1/journal/commands"} {
		if status, _, _ := httpDo(t, "GET", f.admin.URL+path, "", ""); status != 401 {
			t.Fatalf("%s without a token = %d, want 401", path, status)
		}
	}
	// Without a tape the routes exist and say so, per the M3 rule for unbuilt surface.
	bare := newAdminFixture(t)
	if status, _, raw := httpDo(t, "GET", bare.admin.URL+"/admin/v1/journal", bare.token, ""); status != 501 {
		t.Fatalf("no tape = %d %s, want 501", status, raw)
	}
}

func TestJournalCommandsPagesTheCellsOwnLog(t *testing.T) {
	f := newTapeFixture(t)
	f.submit(t, "t_a", "cmd_cur", engine.ConfigureCurrency{Code: "USDC", Scale: 6})
	f.submit(t, "t_a", "cmd_mkt", engine.CreateMarket{
		Market: "mkt_pair", Symbol: "GEMS-PLAY", MarketKd: engine.MarketKindPair,
		Status: engine.MarketStatusOpen, SettlementCurrency: "USDC", BaseCurrency: "GEMS",
		TickSize: 1, LotSize: 1, MinPrice: 1, MaxPrice: 10000,
	})
	f.submit(t, "t_a", "cmd_acc", engine.CreateAccount{Account: "acc_a", Reference: "a"})
	f.submit(t, "t_b", "cmd_other", engine.CreateAccount{Account: "acc_b", Reference: "b"})
	for i := 0; i < 30; i++ {
		f.submit(t, "t_a", "cmd_credit_"+strconv.Itoa(i), engine.Credit{Account: "acc_a", Currency: "USDC", Amount: 1})
	}
	last, _ := f.cell.Applied()
	if last != 34 {
		t.Fatalf("applied = %d, want 34", last)
	}

	// Head knows the last sequence without scanning.
	status, _, raw := httpDo(t, "GET", f.admin.URL+"/admin/v1/journal", f.token, "")
	var head struct {
		LastSeq       uint64 `json:"last_seq"`
		LocalFloorSeq uint64 `json:"local_floor_seq"`
		Behaviour     uint32 `json:"behaviour_version"`
	}
	if status != 200 || json.Unmarshal(raw, &head) != nil || head.LastSeq != 34 || head.Behaviour != engine.BehaviourVersion {
		t.Fatalf("head = %d %s", status, raw)
	}

	// The default page is the newest commands first.
	status, p := f.page(t, "?limit=5")
	if status != 200 || len(p.Data) != 5 || p.Data[0].Seq != 34 || p.Data[4].Seq != 30 || p.ResumeBefore != 30 {
		t.Fatalf("default page = %d %+v", status, p)
	}
	// ...and continues older with resume_before.
	_, p = f.page(t, "?limit=5&before="+strconv.FormatUint(p.ResumeBefore, 10))
	if len(p.Data) != 5 || p.Data[0].Seq != 29 {
		t.Fatalf("second page = %+v", p)
	}

	// Forward from the top with a cursor, to the live end.
	_, p = f.page(t, "?from=1&limit=20")
	if len(p.Data) != 20 || p.Data[0].Seq != 1 || p.Exhausted || p.NextFrom != 21 {
		t.Fatalf("forward page = %+v", p)
	}
	_, p = f.page(t, "?limit=20&cursor="+p.NextCursor)
	if len(p.Data) != 14 || p.Data[13].Seq != 34 || !p.Exhausted || p.NextFrom != 35 {
		t.Fatalf("forward continuation = %+v", p)
	}
	// The live end follows new work through the same cursor.
	f.submit(t, "t_a", "cmd_more", engine.Credit{Account: "acc_a", Currency: "USDC", Amount: 1})
	_, p = f.page(t, "?limit=20&cursor="+p.NextCursor)
	if len(p.Data) != 1 || p.Data[0].ID != "cmd_more" {
		t.Fatalf("follow = %+v", p)
	}

	// A symbol resolves through the live state, pinned to its tenant.
	_, p = f.page(t, "?tenant=t_a&symbol=GEMS-PLAY&order=asc")
	if len(p.Data) != 1 || p.Data[0].Kind != "create_market" {
		t.Fatalf("symbol filter = %+v", p)
	}
	if status, _ := f.page(t, "?tenant=t_b&symbol=GEMS-PLAY"); status != 404 {
		t.Fatalf("another tenant's symbol = %d, want 404", status)
	}
	if status, _ := f.page(t, "?symbol=GEMS-PLAY"); status != 400 {
		t.Fatalf("symbol without tenant = %d, want 400", status)
	}
	// A tenant filter never shows another tenant's commands.
	_, p = f.page(t, "?tenant=t_b&order=asc")
	if len(p.Data) != 1 || p.Data[0].ID != "cmd_other" {
		t.Fatalf("tenant filter = %+v", p)
	}
	// Kind and account filters, and the parameter validation.
	_, p = f.page(t, "?kind=credit&account=acc_a&limit=1000")
	if len(p.Data) != 31 {
		t.Fatalf("kind+account filter = %d records", len(p.Data))
	}
	for _, bad := range []string{"?kind=bogus", "?limit=0", "?limit=1001", "?from=0", "?order=sideways", "?from=1&before=2", "?cursor=nope", "?at=yesterday"} {
		if status, _ := f.page(t, bad); status != 400 {
			t.Fatalf("%s = %d, want 400", bad, status)
		}
	}
	// A time past everything reads as the newest page; a time before everything, ascending,
	// reads from the floor.
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	_, p = f.page(t, "?at="+future+"&limit=3")
	if len(p.Data) != 3 || p.Data[0].Seq != 35 {
		t.Fatalf("at future = %+v", p)
	}
	_, p = f.page(t, "?at=2000-01-01T00:00:00Z&order=asc&limit=3")
	if len(p.Data) != 3 || p.Data[0].Seq != 1 {
		t.Fatalf("at dawn = %+v", p)
	}
}
