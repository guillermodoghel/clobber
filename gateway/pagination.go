package gateway

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"

	"github.com/clobberhq/clobber/errors"
)

// Cursor pagination, per the contract's Pagination section: list endpoints take limit (default 50,
// max 200) and return next_cursor when more rows exist; a response without next_cursor is the last
// page. Cursors are opaque to callers: base64 of the last row's sort key under a cur_ prefix, the
// shape the contract's own example shows (cur_MTQ4MjEx is base64 of a key). Because the cursor is
// a key rather than an offset, rows created or removed between pages can never shift the window:
// the next page is everything strictly after the key, whatever else changed.

const (
	pageLimitDefault = 50
	pageLimitMax     = 200
	cursorPrefix     = "cur_"
)

// parseLimit reads the limit query parameter. Absent means the default; above the max clamps to
// the max (the contract says "max 200", and clamping serves the caller better than refusing);
// zero, negative or non-numeric is the caller's mistake and answers invalid_request.
func parseLimit(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return pageLimitDefault, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, errors.New(errors.CodeInvalidRequest,
			"limit must be a positive integer, at most %d", pageLimitMax).WithParam("limit")
	}
	if n > pageLimitMax {
		n = pageLimitMax
	}
	return n, nil
}

// parseCursor reads and decodes the cursor query parameter into the sort key it wraps. Absent
// means the first page. A cursor that is not one of ours is invalid_request, never a silent first
// page: a corrupted cursor that quietly restarted the walk would make a caller double-process
// every row.
func parseCursor(r *http.Request) (string, error) {
	raw := r.URL.Query().Get("cursor")
	if raw == "" {
		return "", nil
	}
	enc, ok := strings.CutPrefix(raw, cursorPrefix)
	if !ok {
		return "", errors.New(errors.CodeInvalidRequest,
			"cursor is not a cursor this API produced").WithParam("cursor")
	}
	key, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", errors.New(errors.CodeInvalidRequest,
			"cursor is not a cursor this API produced").WithParam("cursor")
	}
	return string(key), nil
}

// encodeCursor wraps a sort key as an opaque cursor.
func encodeCursor(key string) string {
	return cursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(key))
}

// paginate cuts one page out of items, which must be sorted ascending by keyOf under the same
// total order every request uses. cursorKey is the decoded key of the last row of the previous
// page, or empty for the first page. It returns the page and the next cursor, empty when this is
// the last page.
func paginate[T any](items []T, keyOf func(T) string, cursorKey string, limit int) ([]T, string) {
	start := 0
	if cursorKey != "" {
		for start < len(items) && keyOf(items[start]) <= cursorKey {
			start++
		}
	}
	end := start + limit
	if end >= len(items) {
		return items[start:], ""
	}
	page := items[start:end]
	return page, encodeCursor(keyOf(page[len(page)-1]))
}
