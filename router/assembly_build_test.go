package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/clobberhq/clobber/gateway"
)

// The router is the public door, so what it is running has to be answerable from outside it.
// Before CLO-100 the only answer available was /etc/clobber/artifacts.json, the file the deployer
// itself had written, which is the deployer marking its own homework. This pins the two halves
// that make the outside answer real: the build reaches the body, and it does so without moving
// anything that was already on /healthz.
func TestHealthzCarriesTheBuild(t *testing.T) {
	h := NewHolder()
	build := gateway.Build{
		SHA: "46353ca6fb8c2830d303f6a7f8c94f6fa4a05dcb", BuiltAt: "2026-09-02T17:12:17Z",
		ArtifactHash: "9569a5012fa7484a", BehaviourVersion: 11, Dirty: false,
	}

	rec := httptest.NewRecorder()
	healthzHandler(h, nil, build)(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz answered %d", rec.Code)
	}

	var body struct {
		Version   uint64        `json:"version"`
		CellCount int           `json:"cell_count"`
		Build     gateway.Build `json:"build"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("healthz body does not parse: %v (%s)", err, rec.Body.String())
	}
	if body.Build != build {
		t.Errorf("build came back as %+v, want %+v", body.Build, build)
	}
	// The fields that were there before this change are still there and still mean what they did.
	if body.CellCount != h.CellCount() || body.Version != h.Version() {
		t.Errorf("the pre-existing fields moved: version %d cells %d", body.Version, body.CellCount)
	}
}

// An unstamped binary says so rather than naming a commit it may not be, the same bargain
// cmd/clobberd made. A zero value here would read as "sha empty", which a reader takes for a bug
// in the reporting rather than for a build nobody stamped.
func TestHealthzUnstampedBuildIsLegible(t *testing.T) {
	rec := httptest.NewRecorder()
	healthzHandler(NewHolder(), nil, gateway.Build{SHA: "unknown", BuiltAt: "unknown", ArtifactHash: "unknown"})(
		rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var body struct {
		Build gateway.Build `json:"build"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Build.SHA != "unknown" || body.Build.ArtifactHash != "unknown" {
		t.Errorf("unstamped build reads %+v", body.Build)
	}
}
