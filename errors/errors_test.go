package errors_test

import (
	stderrors "errors"
	"net/http"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

// The statuses in this table come from docs/api-contract.md, "Common error codes". If the
// contract changes, this test is the first thing that should fail.
func TestCatalogMatchesContract(t *testing.T) {
	cases := []struct {
		code   errors.Code
		status int
	}{
		{errors.CodeAccountRequired, http.StatusBadRequest},
		{errors.CodeInvalidTick, http.StatusUnprocessableEntity},
		{errors.CodeInvalidLot, http.StatusUnprocessableEntity},
		{errors.CodePriceOutOfBounds, http.StatusUnprocessableEntity},
		{errors.CodeInsufficientBalance, http.StatusUnprocessableEntity},
		{errors.CodeMarketHalted, http.StatusUnprocessableEntity},
		{errors.CodeWouldTakeLiquidity, http.StatusUnprocessableEntity},
		{errors.CodeSelfTradeBlocked, http.StatusUnprocessableEntity},
		{errors.CodeOrderNotCancellable, http.StatusConflict},
		{errors.CodeIdempotencyKeyReused, http.StatusConflict},
		{errors.CodeMarketNotResolvable, http.StatusConflict},
		{errors.CodeNotImplemented, http.StatusNotImplemented},
	}
	for _, c := range cases {
		if got := errors.Status(c.code); got != c.status {
			t.Errorf("Status(%q) = %d, contract says %d", c.code, got, c.status)
		}
		if !errors.Known(c.code) {
			t.Errorf("Known(%q) = false, want true", c.code)
		}
	}
}

func TestUnknownCodeIsServerError(t *testing.T) {
	if got := errors.Status("wat"); got != http.StatusInternalServerError {
		t.Errorf("Status of an unknown code = %d, want 500", got)
	}
	if errors.Known("wat") {
		t.Error("Known(\"wat\") = true, want false")
	}
}

func TestErrorComparesOnCode(t *testing.T) {
	err := errors.New(errors.CodeInsufficientBalance,
		"account has %s available, order requires %s", "12.40", "152.50").WithParam("qty")

	if !stderrors.Is(err, errors.Sentinel(errors.CodeInsufficientBalance)) {
		t.Error("errors.Is did not match on the same code")
	}
	if stderrors.Is(err, errors.Sentinel(errors.CodeInvalidTick)) {
		t.Error("errors.Is matched a different code")
	}
	if got := errors.CodeOf(err); got != errors.CodeInsufficientBalance {
		t.Errorf("CodeOf = %q, want %q", got, errors.CodeInsufficientBalance)
	}
	if got := errors.CodeOf(stderrors.New("plain")); got != "" {
		t.Errorf("CodeOf of a foreign error = %q, want empty", got)
	}
}

// WithParam must not mutate the receiver: sentinels and package level errors are shared.
func TestWithParamCopies(t *testing.T) {
	base := errors.New(errors.CodeInvalidTick, "price off grid")
	withParam := base.WithParam("price")

	if base.Param != "" {
		t.Errorf("WithParam mutated the receiver: param = %q", base.Param)
	}
	if withParam.Param != "price" {
		t.Errorf("copy param = %q, want \"price\"", withParam.Param)
	}
	if got := withParam.Error(); got != "invalid_tick (price): price off grid" {
		t.Errorf("Error() = %q", got)
	}
}
