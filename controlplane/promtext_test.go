package controlplane

import "testing"

// fixtureMetricsBody is a trimmed but representative slice of what gateway/metrics.go's Render
// writes: two tenants, a couple of command kinds and refusal codes, the engine time counter, and
// the two gauges usage.go reads, plus a cell-wide gauge (clobber_ws_connections) that carries no
// tenant label at all, exactly as it does in production.
const fixtureMetricsBody = `# HELP clobber_commands_total Commands journaled and applied, per tenant and kind, refusals included.
# TYPE clobber_commands_total counter
clobber_commands_total{tenant="acme",kind="place_order"} 120
clobber_commands_total{tenant="acme",kind="cancel_order"} 10
clobber_commands_total{tenant="beta",kind="place_order"} 5
# HELP clobber_ack_seconds Durable acknowledgement latency: journal fsync through engine apply.
# TYPE clobber_ack_seconds histogram
clobber_ack_seconds_bucket{le="0.0005"} 3
clobber_ack_seconds_bucket{le="+Inf"} 135
clobber_ack_seconds_sum 0.041
clobber_ack_seconds_count 135
# HELP clobber_refusals_total Commands the engine refused, per tenant and error catalog code; "other" covers anything outside the catalog.
# TYPE clobber_refusals_total counter
clobber_refusals_total{tenant="acme",code="insufficient_balance"} 2
# HELP clobber_engine_seconds_total Estimated engine time per tenant and command kind, sampled 1 in 8 and scaled. A placement signal and a slow-handler signal, never a meter.
# TYPE clobber_engine_seconds_total counter
clobber_engine_seconds_total{tenant="acme",kind="place_order"} 0.0025
clobber_engine_seconds_total{tenant="beta",kind="place_order"} 0.0001
# HELP clobber_price_levels Live price levels across the tenant's books.
# TYPE clobber_price_levels gauge
clobber_price_levels{tenant="acme"} 14
clobber_price_levels{tenant="beta"} 3
# HELP clobber_resting_orders Orders resting on the books, per tenant.
# TYPE clobber_resting_orders gauge
clobber_resting_orders{tenant="acme"} 22
clobber_resting_orders{tenant="beta"} 4
# HELP clobber_ws_connections Identified WebSocket connections the feed currently serves.
# TYPE clobber_ws_connections gauge
clobber_ws_connections 7
`

func TestParsePromTextFamiliesAndLabels(t *testing.T) {
	families, err := ParsePromText([]byte(fixtureMetricsBody))
	if err != nil {
		t.Fatalf("ParsePromText: %v", err)
	}

	cmds := families["clobber_commands_total"]
	if cmds == nil {
		t.Fatalf("no clobber_commands_total family")
	}
	if cmds.Type != "counter" {
		t.Fatalf("clobber_commands_total type: got %q, want counter", cmds.Type)
	}
	if len(cmds.Metrics) != 3 {
		t.Fatalf("clobber_commands_total metrics: got %d, want 3", len(cmds.Metrics))
	}
	found := false
	for _, m := range cmds.Metrics {
		if m.Labels["tenant"] == "acme" && m.Labels["kind"] == "place_order" {
			found = true
			if m.Value != 120 {
				t.Fatalf("acme place_order value: got %g, want 120", m.Value)
			}
		}
	}
	if !found {
		t.Fatalf("did not find acme/place_order sample")
	}

	gauge := families["clobber_price_levels"]
	if gauge == nil || len(gauge.Metrics) != 2 {
		t.Fatalf("clobber_price_levels: %+v", gauge)
	}

	// A cell-wide gauge (no labels at all) parses into a metric with an empty, non-nil label map.
	ws := families["clobber_ws_connections"]
	if ws == nil || len(ws.Metrics) != 1 {
		t.Fatalf("clobber_ws_connections: %+v", ws)
	}
	if ws.Metrics[0].Value != 7 {
		t.Fatalf("clobber_ws_connections value: got %g, want 7", ws.Metrics[0].Value)
	}
	if ws.Metrics[0].Labels == nil || len(ws.Metrics[0].Labels) != 0 {
		t.Fatalf("clobber_ws_connections labels: got %+v, want empty map", ws.Metrics[0].Labels)
	}

	// A family Render never writes (HELP/TYPE only, no samples) does not appear at all unless a
	// TYPE line declared it; clobber_ack_seconds_bucket/_sum/_count are their own family names,
	// distinct from the declared TYPE name clobber_ack_seconds, exactly like Render emits them.
	if _, ok := families["clobber_ack_seconds"]; ok {
		if len(families["clobber_ack_seconds"].Metrics) != 0 {
			t.Fatalf("clobber_ack_seconds (the bare TYPE name) has samples, want none: %+v", families["clobber_ack_seconds"])
		}
	}
	if families["clobber_ack_seconds_bucket"] == nil || len(families["clobber_ack_seconds_bucket"].Metrics) != 2 {
		t.Fatalf("clobber_ack_seconds_bucket: %+v", families["clobber_ack_seconds_bucket"])
	}
}

func TestParsePromTextMalformedLine(t *testing.T) {
	if _, err := ParsePromText([]byte("clobber_commands_total{tenant=\"acme\"\n")); err == nil {
		t.Fatalf("ParsePromText of an unterminated label set: want error, got nil")
	}
	if _, err := ParsePromText([]byte("clobber_commands_total not-a-number\n")); err == nil {
		t.Fatalf("ParsePromText of a non-numeric value: want error, got nil")
	}
}

func TestParsePromTextEmptyBody(t *testing.T) {
	families, err := ParsePromText([]byte(""))
	if err != nil {
		t.Fatalf("ParsePromText of an empty body: %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("ParsePromText of an empty body: got %d families, want 0", len(families))
	}
}

// The gateway's route label carries chi templates, braces included. Until the label set's end
// learned about quotes, the '}' of "{id}" closed it, and every scrape since 2026-09-04 failed on
// this one line, so usage_minutes went unwritten for every tenant.
func TestParsePromTextBraceInsideLabelValue(t *testing.T) {
	body := "clobber_http_requests_total{route=\"GET /v1/accounts/{id}/balances\"} 683719\n" +
		"clobber_commands_total{tenant=\"env_reservas\",kind=\"place_order\"} 42\n" +
		"odd_total{v=\"a \\\"}\\\" b\"} 1\n"
	families, err := ParsePromText([]byte(body))
	if err != nil {
		t.Fatalf("ParsePromText: %v", err)
	}
	routes := families["clobber_http_requests_total"]
	if routes == nil || len(routes.Metrics) != 1 ||
		routes.Metrics[0].Labels["route"] != "GET /v1/accounts/{id}/balances" ||
		routes.Metrics[0].Value != 683719 {
		t.Fatalf("clobber_http_requests_total: %+v", routes)
	}
	cmds := families["clobber_commands_total"]
	if cmds == nil || len(cmds.Metrics) != 1 || cmds.Metrics[0].Value != 42 {
		t.Fatalf("clobber_commands_total: %+v", cmds)
	}
	odd := families["odd_total"]
	if odd == nil || odd.Metrics[0].Labels["v"] != "a \"}\" b" {
		t.Fatalf("odd_total: %+v", odd)
	}
}
