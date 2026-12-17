package store

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/internal/otlp"
)

type traceSink struct {
	mu    sync.Mutex
	spans []*otlp.Span
}

func (s *traceSink) Enqueue(sp *otlp.Span) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = append(s.spans, sp)
}

func TestOperationOfReadsTheFirstWord(t *testing.T) {
	cases := map[string]string{
		"SELECT 1":                     "SELECT",
		"\n  insert into fills ...":    "INSERT",
		"-- a comment\nUPDATE x SET y": "UPDATE",
		"":                             "QUERY",
	}
	for sql, want := range cases {
		if got := operationOf(sql); got != want {
			t.Errorf("operationOf(%q) = %q, want %q", sql, got, want)
		}
	}
}

func TestTruncateSQLCollapsesAndCaps(t *testing.T) {
	if got := truncateSQL("SELECT\n  a,\n  b\nFROM t"); got != "SELECT a, b FROM t" {
		t.Errorf("the statement should read as one line, got %q", got)
	}
	long := "SELECT " + string(make([]byte, 400))
	if got := truncateSQL(long); len(got) > maxStatement+3 {
		t.Errorf("a long statement is bytes on every span: %d chars", len(got))
	}
}

func TestQueryTracerHangsTheStatementOffTheCallersSpan(t *testing.T) {
	sk := &traceSink{}
	tr := otlp.New(1, sk)
	parent := tr.Start("projector.batch", otlp.KindInternal)
	ctx := otlp.WithSpan(context.Background(), parent)

	cfg, err := pgx.ParseConfig("postgres://u:p@db.internal:5433/clobber")
	if err != nil {
		t.Fatalf("parsing a dsn: %v", err)
	}
	dt := newDBTracer(cfg)
	ctx = dt.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "INSERT INTO fills VALUES ($1)"})
	dt.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})
	parent.End()

	var q *otlp.Span
	for _, sp := range sk.spans {
		if sp.Name() == "pg.query" {
			q = sp
		}
	}
	if q == nil {
		t.Fatal("the statement left no span, so the projector's time stays unexplained")
	}
	if q.ParentID() != parent.SpanID() {
		t.Error("the statement must hang off the pass that ran it")
	}
	got := map[string]string{}
	for _, a := range q.Attrs() {
		got[a.Key] = a.Str
	}
	if got["db.system"] != "postgresql" || got["db.name"] != "clobber" {
		t.Errorf("the database must name itself: %v", got)
	}
	if got["server.address"] != "db.internal" {
		t.Errorf("server.address = %q, and it is what puts the database on the map", got["server.address"])
	}
	if got["db.operation"] != "INSERT" {
		t.Errorf("db.operation = %q", got["db.operation"])
	}
	// The dsn's password must never reach a span.
	for _, a := range q.Attrs() {
		if a.Str == "p" || a.Key == "db.connection_string" {
			t.Fatalf("a credential reached a span attribute: %s", a.Key)
		}
	}
}

func TestQueryTracerIsSilentWithoutACallersSpan(t *testing.T) {
	sk := &traceSink{}
	dt := newDBTracer(nil)
	ctx := dt.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	dt.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: errors.New("boom")})
	if len(sk.spans) != 0 {
		t.Errorf("an unsampled path emitted %d spans", len(sk.spans))
	}
}

// A projector pass writes with SendBatch, which pgx routes through its own hooks. Without them a
// trace reads BEGIN, nothing, COMMIT: the envelope without the writes, which is the time worth
// explaining in the first place.
func TestBatchTracerExplainsTheTimeBetweenBeginAndCommit(t *testing.T) {
	sk := &traceSink{}
	tr := otlp.New(1, sk)
	parent := tr.Start("projector.batch", otlp.KindInternal)
	ctx := otlp.WithSpan(context.Background(), parent)

	dt := newDBTracer(nil)
	b := &pgx.Batch{}
	b.Queue("INSERT INTO fills (id) VALUES ($1)", 1)
	b.Queue("INSERT INTO fills (id) VALUES ($1)", 2)

	ctx = dt.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{Batch: b})
	dt.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{SQL: "INSERT INTO fills (id) VALUES ($1)"})
	dt.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{SQL: "INSERT INTO fills (id) VALUES ($1)"})
	dt.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{})
	parent.End()

	var got *otlp.Span
	for _, sp := range sk.spans {
		if sp.Name() == "pg.batch" {
			got = sp
		}
	}
	if got == nil {
		t.Fatal("the batch left no span, so a pass is BEGIN, silence, COMMIT")
	}
	if got.ParentID() != parent.SpanID() {
		t.Error("the batch must hang off the pass that ran it")
	}
	attrs := map[string]any{}
	for _, a := range got.Attrs() {
		if a.Type == 'i' {
			attrs[a.Key] = a.Int
		} else {
			attrs[a.Key] = a.Str
		}
	}
	if attrs["db.batch.size"] != int64(2) || attrs["db.batch.statements"] != int64(2) {
		t.Errorf("the batch must say how much it carried: %v", attrs)
	}
	if attrs["resource.name"] != "INSERT" {
		t.Errorf("the batch is named for what it does, got %v", attrs["resource.name"])
	}
	// One span for the batch, not one per statement: a hundred spans that differ by an argument
	// are bytes, not information.
	n := 0
	for _, sp := range sk.spans {
		if sp.Name() == "pg.batch" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("expected one span for the batch, got %d", n)
	}
}
