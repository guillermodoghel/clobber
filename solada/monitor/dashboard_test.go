package monitor

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// The dashboard lives in deploy/newrelic/solada-dashboard.json and is applied by
// deploy/newrelic/apply.py, never edited in the New Relic UI by hand. A widget
// that names a metric this exporter does not emit is the classic silent
// failure: the graph is simply empty forever, and nobody notices until the day
// it was supposed to show something. So the two are checked against each other
// here, in both directions, on every run of the suite.
const dashboardPath = "../../deploy/newrelic/solada-dashboard.json"

// clobberMetricsAllowed are the cell's own series the corridor dashboard is
// allowed to borrow for box context. They are emitted by gateway/datadog.go
// (clobber.process_rss_bytes is a gauge off the exposition,
// clobber.host_swap_used_bytes is derived there from total minus free), which
// lives in the other Go module, so this list is the seam between them: if it
// grows, check the name against gateway/datadog.go by hand.
var clobberMetricsAllowed = map[string]bool{
	"clobber.process_rss_bytes":    true,
	"clobber.host_swap_used_bytes": true,
}

var metricRef = regexp.MustCompile(`(?:solada|clobber)\.[a-zA-Z0-9_.]+`)

// emittedMetrics is every metric name the exporter can put on the wire: the
// gauges from the first push, the counters from the second (a counter has no
// delta until there is a previous reading to diff against).
func emittedMetrics(t *testing.T) map[string]bool {
	t.Helper()
	m, _ := corridorFixture(t)
	cap := &ddCapture{}
	d, advance := newTestPush(t, m, cap)
	d.Push(context.Background())
	advance(15 * time.Second)
	d.Push(context.Background())

	out := map[string]bool{}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	for _, payload := range cap.payloads {
		for _, s := range payload {
			out[s.Metric] = true
		}
	}
	return out
}

// dashboardQueries returns every NRQL string in the dashboard, at whatever
// depth the document nests it.
func dashboardQueries(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(dashboardPath)
	if err != nil {
		t.Fatalf("reading the dashboard: %v", err)
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("the dashboard is not valid JSON: %v", err)
	}
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			for key, child := range node {
				if key == "query" {
					if q, ok := child.(string); ok {
						out = append(out, q)
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(doc)
	return out
}

func TestDashboardOnlyQueriesMetricsTheExporterEmits(t *testing.T) {
	emitted := emittedMetrics(t)
	queries := dashboardQueries(t)
	if len(queries) == 0 {
		t.Fatal("the dashboard has no queries at all")
	}
	for _, q := range queries {
		for _, ref := range metricRef.FindAllString(q, -1) {
			switch {
			case clobberMetricsAllowed[ref]:
			case emitted[ref]:
			default:
				t.Errorf("the dashboard queries %q, which nothing emits (query: %s)\nemitted: %v", ref, q, sortedKeys(emitted))
			}
		}
	}
}

func TestEveryMetricTheExporterEmitsIsOnTheDashboard(t *testing.T) {
	emitted := emittedMetrics(t)
	queried := map[string]bool{}
	for _, q := range dashboardQueries(t) {
		for _, ref := range metricRef.FindAllString(q, -1) {
			queried[ref] = true
		}
	}
	for name := range emitted {
		if !queried[name] {
			t.Errorf("%s is pushed and drawn nowhere: either graph it or stop emitting it", name)
		}
	}
}

func TestDashboardShapeFollowsTheCellsConventions(t *testing.T) {
	raw, err := os.ReadFile(dashboardPath)
	if err != nil {
		t.Fatalf("reading the dashboard: %v", err)
	}
	var doc struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Permissions string `json:"permissions"`
		Pages       []struct {
			Name    string `json:"name"`
			Widgets []struct {
				Title         string `json:"title"`
				Visualization struct {
					ID string `json:"id"`
				} `json:"visualization"`
				RawConfiguration struct {
					NrqlQueries []struct {
						AccountID int    `json:"accountId"`
						Query     string `json:"query"`
					} `json:"nrqlQueries"`
				} `json:"rawConfiguration"`
			} `json:"widgets"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decoding the dashboard: %v", err)
	}
	if doc.Name != "Solada corridor" {
		t.Errorf("name = %q", doc.Name)
	}
	if doc.Description == "" {
		t.Error("the description is where the repo path and the applier live; it is not optional")
	}
	if len(doc.Pages) != 1 {
		t.Fatalf("want one page, got %d", len(doc.Pages))
	}
	widgets := doc.Pages[0].Widgets
	if len(widgets) < 10 {
		t.Fatalf("the corridor dashboard lost widgets: %d", len(widgets))
	}
	for _, w := range widgets {
		if w.Visualization.ID == "" {
			t.Errorf("widget %q has no visualization", w.Title)
		}
		if w.Visualization.ID == "viz.markdown" {
			continue // the group headers carry text, not a query
		}
		if len(w.RawConfiguration.NrqlQueries) == 0 {
			t.Errorf("widget %q has no query, so it renders nothing", w.Title)
		}
		for _, q := range w.RawConfiguration.NrqlQueries {
			if q.AccountID == 0 {
				t.Errorf("widget %q has a query with no account, which the applier rejects", w.Title)
			}
			// Datadog lowercased tag values at intake and New Relic does not, so a
			// filter written the old way matches nothing and the widget is silently
			// empty. This is the check that caught it.
			if strings.Contains(q.Query, "'sol-ada'") || strings.Contains(q.Query, "currency = 'sol'") {
				t.Errorf("widget %q filters on a lowercased value the exporter never emits: %s", w.Title, q.Query)
			}
		}
	}
}

// sortedKeys is for the failure messages: an unsorted map in a diff is noise.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
