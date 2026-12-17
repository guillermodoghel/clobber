package store

// Tracing for the query side. pgx has a QueryTracer hook, so one type here puts a client span on
// every statement this package runs, wherever it runs it, instead of the projector, the reads and
// retention each having to remember. The span is a child of whatever the context carries (the
// request's span, or the projector's pass), so it inherits that sampling decision: on an
// unsampled path the parent is nil, Child returns nil, and this costs a type assertion.
//
// The database lands on the map as a thing the cell talks to, which is what makes the projector's
// time explainable (DECISIONS 2026-08-31, "Datadog comes out").

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/clobberhq/clobber/internal/otlp"
)

// maxStatement caps the SQL that rides on a span. The statements here are parameterized, so the
// text carries no row data, but a long one is bytes on every span and the first line is what
// identifies it anyway.
const maxStatement = 200

type dbSpanKey struct{}

// dbTracer is pgx's QueryTracer. Its attributes are the connection's, resolved once at Open.
type dbTracer struct {
	attrs []otlp.Attr
}

func newDBTracer(cfg *pgx.ConnConfig) *dbTracer {
	attrs := []otlp.Attr{
		otlp.String("db.system", "postgresql"),
		otlp.String("peer.service", "projection-db"),
	}
	if cfg != nil {
		if cfg.Database != "" {
			attrs = append(attrs, otlp.String("db.name", cfg.Database))
		}
		if cfg.Host != "" {
			attrs = append(attrs, otlp.String("server.address", cfg.Host))
		}
		if cfg.Port != 0 {
			attrs = append(attrs, otlp.Int("server.port", int64(cfg.Port)))
		}
	}
	return &dbTracer{attrs: attrs}
}

func (t *dbTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	s := otlp.SpanFrom(ctx).Child("pg.query", otlp.KindClient)
	if s == nil {
		return ctx
	}
	op := operationOf(data.SQL)
	s.Set(t.attrs...)
	s.Set(otlp.String("db.operation", op),
		otlp.String("db.statement", truncateSQL(data.SQL)),
		otlp.String("resource.name", op))
	return context.WithValue(ctx, dbSpanKey{}, s)
}

func (t *dbTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	s, _ := ctx.Value(dbSpanKey{}).(*otlp.Span)
	if data.Err != nil {
		s.Error(data.Err.Error())
	}
	s.End()
}

// The batch half. pgx routes SendBatch through its own hooks, so a QueryTracer alone sees a
// projector pass as BEGIN, then nothing, then COMMIT: the envelope without the writes, which is
// exactly the time worth explaining. One span per batch carries how many statements it queued
// and what they were, which is enough to read a slow pass without one span per row.
func (t *dbTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	s := otlp.SpanFrom(ctx).Child("pg.batch", otlp.KindClient)
	if s == nil {
		return ctx
	}
	s.Set(t.attrs...)
	s.Set(otlp.String("db.operation", "BATCH"), otlp.String("resource.name", "BATCH"))
	if data.Batch != nil {
		s.Set(otlp.Int("db.batch.size", int64(data.Batch.Len())))
	}
	return context.WithValue(ctx, dbBatchKey{}, &batchSpan{span: s})
}

// TraceBatchQuery fires per statement in the batch. The statements repeat (the same insert with
// different rows), so rather than a span each, the first one names the batch and the rest only
// count: a hundred spans that differ by an argument are bytes, not information.
func (t *dbTracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	b, _ := ctx.Value(dbBatchKey{}).(*batchSpan)
	if b == nil {
		return
	}
	b.n++
	if b.n == 1 {
		b.span.Set(otlp.String("db.statement", truncateSQL(data.SQL)),
			otlp.String("resource.name", operationOf(data.SQL)))
	}
	if data.Err != nil {
		b.err = data.Err
	}
}

func (t *dbTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	b, _ := ctx.Value(dbBatchKey{}).(*batchSpan)
	if b == nil {
		return
	}
	b.span.Set(otlp.Int("db.batch.statements", int64(b.n)))
	err := data.Err
	if err == nil {
		err = b.err
	}
	if err != nil {
		b.span.Error(err.Error())
	}
	b.span.End()
}

type dbBatchKey struct{}

// batchSpan counts the statements of one batch as pgx walks them.
type batchSpan struct {
	span *otlp.Span
	n    int
	err  error
}

// operationOf is the statement's first word, upper cased: SELECT, INSERT, CREATE. It is what a
// trace view groups by, so a statement it does not recognise reports its first word rather than
// nothing.
func operationOf(sql string) string {
	for _, line := range strings.Split(sql, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "--") {
			continue // a leading comment line, not the statement
		}
		if f := strings.Fields(line); len(f) > 0 {
			return strings.ToUpper(f[0])
		}
	}
	return "QUERY"
}

// truncateSQL collapses the statement onto one line and caps it.
func truncateSQL(sql string) string {
	sql = strings.Join(strings.Fields(sql), " ")
	if len(sql) > maxStatement {
		return sql[:maxStatement] + "..."
	}
	return sql
}

// The pool checks for these at connect time; declaring them here makes a signature drift a
// compile error instead of a hook that silently stops firing.
var (
	_ pgx.QueryTracer = (*dbTracer)(nil)
	_ pgx.BatchTracer = (*dbTracer)(nil)
)
