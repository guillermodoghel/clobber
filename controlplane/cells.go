package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/errors"
)

// cellDTO is the wire shape of one cell, in and out of the /cp/v1/cells endpoints (W6-B2).
// AdminURL and AdminTokenRef ride here because these endpoints are dashboard-only; the router
// audience never reaches this handler and never sees routing.Cell's AdminURL-shaped sibling
// because there is no such field on routing.Cell.
type cellDTO struct {
	ID        string `json:"id"`
	Region    string `json:"region"`
	Kind      string `json:"kind"`
	APIURL    string `json:"api_url"`
	AdminURL  string `json:"admin_url"`
	RouterURL string `json:"router_url"`
	FeedURL   string `json:"feed_url"`
	// AdminTokenRef has omitempty: getFleet zeroes it before marshalling (the card: the fleet
	// view renders the record minus admin_token_ref), which then drops the key entirely rather
	// than shipping an empty string a client could mistake for "no ref set".
	AdminTokenRef string `json:"admin_token_ref,omitempty"`
	// MaxTenants is the cell's tenant ceiling as STORED (CLO-258): 0 is "the row never said",
	// which is not the same as "no ceiling". The resolved number rides the fleet view as
	// tenant_ceiling, next to tenant_count, so a caller never has to know the convention to
	// render "6 of 100".
	MaxTenants int `json:"max_tenants,omitempty"`
}

func cellRecordToDTO(c CellRecord) cellDTO {
	return cellDTO{
		ID:            string(c.Cell.ID),
		Region:        c.Cell.Region,
		Kind:          string(c.Cell.Kind),
		APIURL:        c.Cell.APIURL,
		AdminURL:      c.AdminURL,
		RouterURL:     c.Cell.RouterURL,
		FeedURL:       c.Cell.FeedURL,
		AdminTokenRef: c.AdminTokenRef,
		MaxTenants:    c.MaxTenants,
	}
}

func cellDTOToRecord(d cellDTO) CellRecord {
	return CellRecord{
		Cell: routing.Cell{
			ID:        routing.CellID(d.ID),
			Region:    d.Region,
			Kind:      routing.CellKind(d.Kind),
			APIURL:    d.APIURL,
			RouterURL: d.RouterURL,
			FeedURL:   d.FeedURL,
		},
		AdminURL:      d.AdminURL,
		AdminTokenRef: d.AdminTokenRef,
		MaxTenants:    d.MaxTenants,
	}
}

// validateCellDTO checks the fields postCell requires, per the card: id, region, kind (shared or
// dedicated), api_url, admin_url, router_url, feed_url, admin_token_ref, all non-empty.
func validateCellDTO(d cellDTO) *errors.Error {
	switch {
	case d.ID == "":
		return errors.New(errors.CodeInvalidRequest, "id is required").WithParam("id")
	case d.Region == "":
		return errors.New(errors.CodeInvalidRequest, "region is required").WithParam("region")
	case d.Kind != string(routing.CellShared) && d.Kind != string(routing.CellDedicated):
		return errors.New(errors.CodeInvalidRequest, "kind must be \"shared\" or \"dedicated\"").WithParam("kind")
	case d.APIURL == "":
		return errors.New(errors.CodeInvalidRequest, "api_url is required").WithParam("api_url")
	case d.AdminURL == "":
		return errors.New(errors.CodeInvalidRequest, "admin_url is required").WithParam("admin_url")
	case d.RouterURL == "":
		return errors.New(errors.CodeInvalidRequest, "router_url is required").WithParam("router_url")
	case d.FeedURL == "":
		return errors.New(errors.CodeInvalidRequest, "feed_url is required").WithParam("feed_url")
	case d.AdminTokenRef == "":
		return errors.New(errors.CodeInvalidRequest, "admin_token_ref is required").WithParam("admin_token_ref")
	}
	return nil
}

func (s *Server) postCell(w http.ResponseWriter, r *http.Request) {
	var d cellDTO
	if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "malformed JSON body"))
		return
	}
	if verr := validateCellDTO(d); verr != nil {
		writeError(w, r, verr)
		return
	}

	rec := cellDTOToRecord(d)
	if err := s.store.PutCell(r.Context(), rec); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "storing cell: %v", err))
		return
	}
	if _, err := s.publishCells(r.Context()); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}
	writeJSON(w, http.StatusCreated, cellRecordToDTO(rec))
}

func (s *Server) getCells(w http.ResponseWriter, r *http.Request) {
	recs, err := s.store.Cells(r.Context())
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing cells: %v", err))
		return
	}
	out := make([]cellDTO, len(recs))
	for i, rec := range recs {
		out[i] = cellRecordToDTO(rec)
	}
	writeJSON(w, http.StatusOK, struct {
		Cells []cellDTO `json:"cells"`
	}{out})
}

func (s *Server) getCell(w http.ResponseWriter, r *http.Request) {
	id := routing.CellID(chi.URLParam(r, "id"))
	rec, err := s.store.Cell(r.Context(), id)
	if err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such cell"))
		return
	}
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading cell: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, cellRecordToDTO(rec))
}

func (s *Server) deleteCell(w http.ResponseWriter, r *http.Request) {
	id := routing.CellID(chi.URLParam(r, "id"))
	ctx := r.Context()

	if _, err := s.store.Cell(ctx, id); err == ErrNotFound {
		writeError(w, r, errors.New(errors.CodeNotFound, "no such cell"))
		return
	} else if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "reading cell: %v", err))
		return
	}

	tenants, err := s.store.Tenants(ctx)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing tenants: %v", err))
		return
	}
	for _, t := range tenants {
		if t.Cell == id {
			writeError(w, r, errors.New(errors.CodeCellHasTenants,
				"cell %s still has tenants placed on it; evict them before deleting the cell", id))
			return
		}
	}

	if err := s.store.DeleteCell(ctx, id); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "deleting cell: %v", err))
		return
	}
	if _, err := s.publishCells(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// publishCells bumps the routing version with the store's current cell list projected into
// Table.Cells: every cell write (create, update, delete) must move the version, per the card.
func (s *Server) publishCells(ctx context.Context) (routing.Signed, error) {
	recs, err := s.store.Cells(ctx)
	if err != nil {
		return routing.Signed{}, err
	}
	cells := make([]routing.Cell, len(recs))
	for i, rec := range recs {
		cells[i] = rec.Cell
	}
	return s.Publish(ctx, func(prev routing.Table) routing.Table {
		next := prev
		next.Cells = cells
		return next
	})
}

// fleetCell is one row of GET /cp/v1/fleet: the cell (minus AdminTokenRef, per the card), its
// latest scrape and its tenant count.
type fleetCell struct {
	cellDTO
	TenantCount int `json:"tenant_count"`
	// TenantCeiling is what placement will actually enforce, already resolved through
	// TenantCeiling: a reader renders "tenant_count of tenant_ceiling" without knowing that a
	// stored 0 means the default. Absent when the cell is uncapped, which is the one case where
	// there is no number to compare against.
	TenantCeiling int `json:"tenant_ceiling,omitempty"`

	Reachable    bool      `json:"reachable"`
	Scraped      bool      `json:"scraped"`
	LastScrapeAt time.Time `json:"last_scrape_at,omitempty"`
	AgeS         *float64  `json:"age_s,omitempty"`
	Capacity     *Capacity `json:"capacity,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
}

func (s *Server) getFleet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	recs, err := s.store.Cells(ctx)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing cells: %v", err))
		return
	}
	tenants, err := s.store.Tenants(ctx)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "listing tenants: %v", err))
		return
	}
	counts := make(map[routing.CellID]int, len(recs))
	for _, t := range tenants {
		counts[t.Cell]++
	}

	out := make([]fleetCell, len(recs))
	for i, rec := range recs {
		fc := fleetCell{cellDTO: cellRecordToDTO(rec), TenantCount: counts[rec.Cell.ID]}
		if limit, unlimited := TenantCeiling(rec.MaxTenants); !unlimited {
			fc.TenantCeiling = limit
		}
		fc.AdminTokenRef = "" // the card: fleet renders the record minus admin_token_ref.
		if result, ok := s.scraper.Latest(rec.Cell.ID); ok {
			fc.Scraped = true
			fc.Reachable = result.Reachable
			fc.LastScrapeAt = result.At
			age := time.Since(result.At).Seconds()
			fc.AgeS = &age
			fc.Capacity = result.Capacity
			fc.LastError = result.LastError
		}
		out[i] = fc
	}
	writeJSON(w, http.StatusOK, struct {
		Cells []fleetCell `json:"cells"`
	}{out})
}
