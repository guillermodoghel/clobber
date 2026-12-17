package gateway

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/journal/tape"
)

// The journal's read side on the admin surface. Two routes:
//
//	GET /admin/v1/journal            where the tape stands: floors, last sequence, epoch
//	GET /admin/v1/journal/commands   a page of commands
//
// Positioning, exactly one of: cursor (continue a forward page), from (a sequence, forward),
// before (a sequence, newest first), at (an RFC 3339 time, resolved to a sequence; order picks
// the direction). With none, the newest page. Filters: tenant, market (an id), symbol (needs
// tenant, resolved against the live state), account, kind. limit defaults to 100, at most 1000.
//
// Operator only, like everything on this listener: the tape is cell-wide, and a tenant's own
// view of it is a control plane feature that would pin tenant= on the way in.

const (
	tapeDefaultLimit = 100
	tapeMaxLimit     = 1000
)

func (a *AdminServer) journalHead(w http.ResponseWriter, r *http.Request) {
	if a.tape == nil {
		WriteError(w, r, errors.New(errors.CodeNotImplemented, "this cell serves no journal read side"))
		return
	}
	head, err := a.tape.Head(r.Context())
	if err != nil {
		WriteError(w, r, tapeError(err))
		return
	}
	WriteJSON(w, http.StatusOK, head)
}

func (a *AdminServer) journalCommands(w http.ResponseWriter, r *http.Request) {
	if a.tape == nil {
		WriteError(w, r, errors.New(errors.CodeNotImplemented, "this cell serves no journal read side"))
		return
	}
	q := r.URL.Query()

	limit := tapeDefaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > tapeMaxLimit {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"limit must be an integer from 1 to %d", tapeMaxLimit).WithParam("limit"))
			return
		}
		limit = n
	}

	f := tape.Filter{
		Tenant:  engine.TenantID(q.Get("tenant")),
		Market:  engine.MarketID(q.Get("market")),
		Account: engine.AccountID(q.Get("account")),
	}
	if v := q.Get("kind"); v != "" {
		if f.Kind = tape.KindOf(v); f.Kind == engine.CmdInvalid {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest, "no such command kind: %s", v).WithParam("kind"))
			return
		}
	}
	if sym := q.Get("symbol"); sym != "" {
		if f.Tenant == "" {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest,
				"symbol needs tenant: symbols are unique per tenant, not per cell").WithParam("symbol"))
			return
		}
		if f.Market != "" {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest, "send market or symbol, not both").WithParam("symbol"))
			return
		}
		var id engine.MarketID
		got, err := a.adminReads().MarketStatus(MarketStatusReq{Tenant: f.Tenant, Symbol: sym})
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if got.Found {
			id = got.Market
		}
		if id == "" {
			WriteError(w, r, errors.New(errors.CodeNotFound, "no market %s in tenant %s", sym, f.Tenant).WithParam("symbol"))
			return
		}
		f.Market = id
	}

	order := q.Get("order")
	if order != "" && order != "asc" && order != "desc" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest, "order is asc or desc").WithParam("order"))
		return
	}
	positions := 0
	for _, k := range []string{"cursor", "from", "before", "at"} {
		if q.Get(k) != "" {
			positions++
		}
	}
	if positions > 1 {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest, "send one of cursor, from, before, at"))
		return
	}

	ctx := r.Context()
	var (
		page *tape.Page
		err  error
	)
	switch {
	case q.Get("cursor") != "":
		c, perr := tape.ParseCursor(q.Get("cursor"))
		if perr != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest, "the cursor does not parse").WithParam("cursor"))
			return
		}
		page, err = a.tape.Continue(ctx, c, limit, f)
	case q.Get("from") != "":
		from, perr := strconv.ParseUint(q.Get("from"), 10, 64)
		if perr != nil || from == 0 {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest, "from is a sequence, 1 or more").WithParam("from"))
			return
		}
		page, err = a.tape.Forward(ctx, from, limit, f)
	case q.Get("before") != "":
		before, perr := strconv.ParseUint(q.Get("before"), 10, 64)
		if perr != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest, "before is a sequence").WithParam("before"))
			return
		}
		page, err = a.tape.Backward(ctx, before, limit, f)
	case q.Get("at") != "":
		at, perr := time.Parse(time.RFC3339Nano, q.Get("at"))
		if perr != nil {
			WriteError(w, r, errors.New(errors.CodeInvalidRequest, "at is an RFC 3339 timestamp").WithParam("at"))
			return
		}
		seq, ok, serr := a.tape.SeekTime(ctx, at)
		if serr != nil {
			WriteError(w, r, tapeError(serr))
			return
		}
		if !ok {
			page = &tape.Page{Data: []tape.Record{}, Exhausted: true}
			break
		}
		if order == "asc" {
			page, err = a.tape.Forward(ctx, seq, limit, f)
		} else {
			page, err = a.tape.Backward(ctx, seq, limit, f)
		}
	default:
		if order == "asc" {
			page, err = a.tape.Forward(ctx, 1, limit, f)
			break
		}
		before := uint64(math.MaxUint64)
		if last, aerr := a.cell.Applied(); aerr == nil && last > 0 {
			before = last + 1
		}
		page, err = a.tape.Backward(ctx, before, limit, f)
	}
	if err != nil {
		WriteError(w, r, tapeError(err))
		return
	}
	WriteJSON(w, http.StatusOK, page)
}

// tapeError maps the tape's sentinels onto the catalog; anything else is our fault.
func tapeError(err error) error {
	switch {
	case stdIs(err, tape.ErrBusy):
		return errors.New(errors.CodeRateLimited, "too many journal reads in flight on this cell; retry shortly")
	case stdIs(err, tape.ErrBelowFloor):
		return errors.New(errors.CodeNotFound,
			"that position is below every readable floor: local retention moved it out and the bucket's lifecycle expired it")
	}
	return errors.New(errors.CodeInternal, "reading the journal: %v", err)
}
