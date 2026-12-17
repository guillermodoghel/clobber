package gateway

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHTTPCountersScrape covers T15: clobber_http_requests_total{route} and
// clobber_http_status_total{class} are two independent families (DECISIONS 2026-08-26,
// dimensions do not cross), fed from the request path regardless of whether tracing is on.
func TestHTTPCountersScrape(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })
	s := NewServer(cell, WithMetrics(cell.Metrics()))
	RegisterV1(s, cell)
	key := bootstrapTenant(t, cell, "env_a")

	// Two authenticated requests, resolved by chi all the way to the leaf route; one
	// unauthorized, which withAuth (a v1-level middleware) refuses before the inner router
	// descends past the mount, so it counts under the mount pattern rather than the leaf. Both
	// are legitimate "route" values; the assertions below don't assume which.
	call(s, "GET", "/v1/markets", key, "", "")
	call(s, "GET", "/v1/markets", key, "", "")
	call(s, "GET", "/v1/markets", "not-a-key", "", "")

	w := httptest.NewRecorder()
	cell.MetricsHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body := w.Body.String()

	if !strings.Contains(body, `clobber_http_requests_total{route="GET /v1/markets"} 2`) {
		t.Fatalf("clobber_http_requests_total{route=\"GET /v1/markets\"} missing or wrong count, got:\n%s", body)
	}
	if got := sumCounters(t, body, "clobber_http_requests_total{route="); got != 3 {
		t.Fatalf("clobber_http_requests_total counts summed to %d, want 3, body:\n%s", got, body)
	}
	if !strings.Contains(body, "# TYPE clobber_http_status_total counter") {
		t.Fatalf("clobber_http_status_total family missing, got:\n%s", body)
	}
	// Whatever the exact statuses (the two authed calls hit not_implemented, the third is
	// unauthorized), every clobber_http_status_total line's count must sum to the 3 requests
	// made, which is the property the test can assert without hardcoding a handler's status.
	if got := sumCounters(t, body, "clobber_http_status_total{class="); got != 3 {
		t.Fatalf("clobber_http_status_total counts summed to %d, want 3, body:\n%s", got, body)
	}
}

// sumCounters adds up the values of every exposition line beginning with prefix.
func sumCounters(t *testing.T, body, prefix string) int {
	t.Helper()
	total := 0
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		// The label value can itself contain spaces (e.g. "GET /v1/markets"), so the counter
		// value is whatever follows the line's last space, not the second field.
		i := strings.LastIndex(line, " ")
		if i < 0 {
			t.Fatalf("malformed counter line %q", line)
		}
		var n int
		if _, err := fmt.Sscanf(line[i+1:], "%d", &n); err != nil {
			t.Fatalf("counter value %q: %v", line[i+1:], err)
		}
		total += n
	}
	return total
}
