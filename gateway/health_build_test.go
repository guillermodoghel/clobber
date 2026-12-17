package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"testing"
)

// healthBuild reads the build object off /healthz, which is the only place anything can learn
// what code a cell is running.
func healthBuild(t *testing.T, h *Health) Build {
	t.Helper()
	w := httptest.NewRecorder()
	h.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	var body struct {
		Build Build `json:"build"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding healthz body %q: %v", w.Body.String(), err)
	}
	return body.Build
}

// TestHealthzBuildUnstamped: a binary built without the ldflags says so. The default matters as
// much as the stamp, because the failure it prevents is a cell naming a commit it is not running.
func TestHealthzBuildUnstamped(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	build := healthBuild(t, NewHealth(cell))
	if build.SHA != "unknown" || build.BuiltAt != "unknown" {
		t.Fatalf("unstamped build = %+v, want sha and built_at both \"unknown\"", build)
	}
	if build.Dirty {
		t.Fatalf("unstamped build reports dirty, want false")
	}
}

// TestHealthzBuildStamped: with the linker's variables filled in, healthz carries a full commit
// sha, the build time and the dirty flag, which is what the board compares against main.
func TestHealthzBuildStamped(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	const sha = "0123456789abcdef0123456789abcdef01234567"
	health := NewHealth(cell).SetBuild(Build{SHA: sha, BuiltAt: "2026-08-31T23:00:00Z", Dirty: true})

	build := healthBuild(t, health)
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(build.SHA) {
		t.Fatalf("build.sha = %q, want 40 hex characters", build.SHA)
	}
	if build.SHA != sha {
		t.Fatalf("build.sha = %q, want %q", build.SHA, sha)
	}
	if build.BuiltAt != "2026-08-31T23:00:00Z" {
		t.Fatalf("build.built_at = %q, want the stamped time", build.BuiltAt)
	}
	if !build.Dirty {
		t.Fatalf("build.dirty = false, want the stamped true")
	}
}

// TestHealthzBuildPartialStamp: half a stamp is still not a lie. An empty sha falls back to
// "unknown" rather than travelling as an empty string a reader could mistake for a commit.
func TestHealthzBuildPartialStamp(t *testing.T) {
	cell, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("new cell: %v", err)
	}
	t.Cleanup(func() { cell.Close() })

	build := healthBuild(t, NewHealth(cell).SetBuild(Build{BuiltAt: "2026-08-31T23:00:00Z"}))
	if build.SHA != "unknown" {
		t.Fatalf("build.sha = %q with no sha stamped, want \"unknown\"", build.SHA)
	}
}
