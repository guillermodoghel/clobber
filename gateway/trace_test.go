package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/otlp"
)

// tracedServer is cellServer with every request sampled into a memory sink.
func tracedServer(t *testing.T) (*Gateway, *Server, *otlp.Memory) {
	t.Helper()
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	mem := &otlp.Memory{}
	s := NewServer(cell, WithTracer(otlp.New(1, mem)))
	RegisterV1(s, cell)
	return cell, s, mem
}

func attr(spans []*otlp.Span, name, key string) (string, bool) {
	for _, s := range spans {
		if s.Name() != name {
			continue
		}
		for _, a := range s.Attrs() {
			if a.Key == key {
				switch a.Type {
				case 'i':
					return itoa(a.Int), true
				default:
					return a.Str, true
				}
			}
		}
	}
	return "", false
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func byName(spans []*otlp.Span, name string) *otlp.Span {
	for _, s := range spans {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

func TestATracedRequestHangsTheCellSpansUnderTheRoot(t *testing.T) {
	cell, s, mem := tracedServer(t)
	key := bootstrapTenant(t, cell, "env_a")
	mem.Take() // the bootstrap's own submits, not under test

	w := call(s, "POST", "/v1/accounts", key, "", `{"reference":"alice"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create account: %d %s", w.Code, w.Body.String())
	}
	spans := mem.Take()
	root := byName(spans, "http.request")
	submit := byName(spans, "cell.submit")
	appended := byName(spans, "journal.append")
	applied := byName(spans, "engine.apply")
	if root == nil || submit == nil || appended == nil || applied == nil {
		t.Fatalf("expected the four spans of one request, got %d: %v", len(spans), names(spans))
	}
	// One trace, and a chain: root <- submit <- append, root <- submit <- apply.
	for _, sp := range spans {
		if sp.TraceID() != root.TraceID() {
			t.Fatalf("%s is in trace %s, root is %s", sp.Name(), sp.TraceID(), root.TraceID())
		}
	}
	if submit.ParentID() != root.SpanID() || appended.ParentID() != submit.SpanID() || applied.ParentID() != submit.SpanID() {
		t.Fatal("the parent chain is wrong")
	}
	// The root knows the route, the status, the request id and the tenant.
	if v, _ := attr(spans, "http.request", "http.route"); v != "/v1/accounts" {
		t.Fatalf("http.route = %q", v)
	}
	if v, _ := attr(spans, "http.request", "http.status_code"); v != "201" {
		t.Fatalf("http.status_code = %q", v)
	}
	if v, _ := attr(spans, "http.request", "resource.name"); v != "POST /v1/accounts" {
		t.Fatalf("resource.name = %q", v)
	}
	if v, _ := attr(spans, "http.request", "tenant"); v != "env_a" {
		t.Fatalf("tenant on the root = %q", v)
	}
	if v, _ := attr(spans, "http.request", "request_id"); !strings.HasPrefix(v, "req_") {
		t.Fatalf("request_id = %q", v)
	}
	// The submit knows the command, the append knows the sequence it landed on.
	if v, _ := attr(spans, "cell.submit", "kind"); v != "create_account" {
		t.Fatalf("kind = %q", v)
	}
	// Datadog groups by resource.name: the route on the root, the command kind below it.
	for _, name := range []string{"cell.submit", "journal.append", "engine.apply"} {
		if v, _ := attr(spans, name, "resource.name"); v != "create_account" {
			t.Fatalf("resource.name on %s = %q", name, v)
		}
	}
	if v, _ := attr(spans, "journal.append", "seq"); v == "" || v == "0" {
		t.Fatalf("seq = %q", v)
	}
	if v, _ := attr(spans, "engine.apply", "events"); v == "" || v == "0" {
		t.Fatalf("events = %q", v)
	}
	if root.Failed() || submit.Failed() || applied.Failed() {
		t.Fatal("a 201 must not be an error span")
	}
	// Timing nests: the apply and the append fit inside the submit, which fits inside the root.
	if submit.Duration() > root.Duration() || applied.Duration() > submit.Duration() || appended.Duration() > submit.Duration() {
		t.Fatalf("durations do not nest: root %v submit %v append %v apply %v",
			root.Duration(), submit.Duration(), appended.Duration(), applied.Duration())
	}
}

func TestARefusedCommandIsAnErrorSpanWithItsCode(t *testing.T) {
	cell, _, mem := tracedServer(t)
	bootstrapTenant(t, cell, "env_a")
	mem.Take()

	// Cancelling an order that does not exist is refused by the engine, not by the edge: the
	// command is journaled, applied as a refusal, and the refusal comes back as the error.
	root := otlp.New(1, mem).Start("http.request", otlp.KindServer)
	ctx := otlp.WithSpan(context.Background(), root)
	_, err := cell.Submit(ctx, engine.Command{
		Tenant: "env_a",
		Body:   engine.CancelOrder{Order: "ord_nope", Account: "acc_nope"},
	})
	if err == nil {
		t.Fatal("expected the engine to refuse the cancel")
	}
	root.End()
	spans := mem.Take()
	submit := byName(spans, "cell.submit")
	applied := byName(spans, "engine.apply")
	appended := byName(spans, "journal.append")
	if submit == nil || applied == nil || appended == nil {
		t.Fatalf("expected submit, append and apply spans, got %v", names(spans))
	}
	if !applied.Failed() {
		t.Fatal("the engine's refusal must mark the apply span as an error")
	}
	if appended.Failed() {
		t.Fatal("the append succeeded: a refused command is still journaled")
	}
	if v, ok := attr(spans, "cell.submit", "refusal"); !ok || v != string(errors.CodeOf(err)) {
		t.Fatalf("the submit span carries the refusal code %q, got %q", errors.CodeOf(err), v)
	}
	if submit.Failed() {
		t.Fatal("a refusal is the caller's problem: the submit span itself is not an error")
	}
}

func TestAnUnsampledServerTracesNothingAndServes(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cell.Close() })
	mem := &otlp.Memory{}
	s := NewServer(cell, WithTracer(otlp.New(0, mem))) // rate 0 yields the nil tracer
	RegisterV1(s, cell)
	key := bootstrapTenant(t, cell, "env_a")
	mustCreateAccount(t, s, key, "alice")
	if got := mem.Take(); len(got) != 0 {
		t.Fatalf("rate 0 traced %d spans", len(got))
	}
	if w := call(s, "GET", "/v1/nowhere", key, "", ""); w.Code != http.StatusNotImplemented && w.Code != http.StatusNotFound {
		t.Fatalf("unexpected status without tracing: %d", w.Code)
	}
}

func TestAnUnauthenticatedRequestStillGetsARootSpan(t *testing.T) {
	_, s, mem := tracedServer(t)
	w := call(s, "POST", "/v1/accounts", "ck_test_nope000000000000000000000000000000", "", `{}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
	spans := mem.Take()
	if len(spans) != 1 || spans[0].Name() != "http.request" {
		t.Fatalf("expected exactly the root span, got %v", names(spans))
	}
	if v, _ := attr(spans, "http.request", "http.status_code"); v != "401" {
		t.Fatalf("status on the root = %q", v)
	}
	if _, ok := attr(spans, "http.request", "tenant"); ok {
		t.Fatal("no tenant on an unauthenticated root")
	}
}

func names(spans []*otlp.Span) []string {
	out := make([]string, 0, len(spans))
	for _, s := range spans {
		out = append(out, s.Name())
	}
	return out
}
