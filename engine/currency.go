package engine

import (
	"sort"

	"github.com/clobberhq/clobber/errors"
)

// Currency configuration: journaled tenant state, per docs/DECISIONS.md 2026-08-06.
//
// The engine holds the authoritative record of which currencies a tenant has configured and at
// what scale, because scale drives every integer conversion at the edge and replay, snapshots and
// migration must reproduce it. There are NO defaults: sandbox and production tenants start with
// zero currencies, and staging preconfiguration is the control plane's job (M5), issued as an
// ordinary ConfigureCurrency command after environment creation.
//
// Deliberately absent: any check that a market's settlement currency or a credit's currency is
// configured. That enforcement lives at the gateway edge, pre journal, so the engine stays as it
// is and an unconfigured currency never reaches the log. The engine only guards its own record:
// code shape, scale range, and uniqueness.

// Currency is one configured currency of a tenant.
type Currency struct {
	Code  CurrencyCode
	Scale uint8
	Name  string
	// CreatedAt is the IssuedAt of the command that configured it. Time the engine was given,
	// never time it read.
	CreatedAt int64
}

// maxCurrencyScale bounds the decimal places a currency may declare, per the contract: 0 to 8.
const maxCurrencyScale = 8

// currencyCodeMinLen and currencyCodeMaxLen bound the code, per the contract: uppercase letters
// and digits, 2 to 10 characters.
const (
	currencyCodeMinLen = 2
	currencyCodeMaxLen = 10
)

// validCurrencyCode enforces the contract's code shape.
func validCurrencyCode(c CurrencyCode) error {
	if len(c) < currencyCodeMinLen || len(c) > currencyCodeMaxLen {
		return errors.New(errors.CodeInvalidRequest,
			"code must be %d to %d characters", currencyCodeMinLen, currencyCodeMaxLen).WithParam("code")
	}
	for _, r := range c {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		default:
			return errors.New(errors.CodeInvalidRequest,
				"code accepts uppercase letters and digits only").WithParam("code")
		}
	}
	return nil
}

func (s *State) applyConfigureCurrency(cmd Command, body ConfigureCurrency) ([]Event, error) {
	if err := validCurrencyCode(body.Code); err != nil {
		return nil, err
	}
	if body.Scale > maxCurrencyScale {
		return nil, errors.New(errors.CodeInvalidRequest,
			"scale must be an integer between 0 and %d", maxCurrencyScale).WithParam("scale")
	}

	ts := s.tenant(cmd.Tenant)
	if _, exists := ts.currencies[body.Code]; exists {
		// Scale is immutable forever, so a repeat with a different scale is the same refusal as
		// an exact duplicate: the code is taken. Two racing configures are arbitrated here
		// deterministically, the same way idempotency races are: whichever journals second is
		// refused, and the refusal consumes no sequence.
		return nil, errors.New(errors.CodeAlreadyExists,
			"currency %s is already configured in this environment", body.Code).WithParam("code")
	}

	ts.currencies[body.Code] = Currency{
		Code:      body.Code,
		Scale:     body.Scale,
		Name:      body.Name,
		CreatedAt: cmd.IssuedAt,
	}

	return []Event{s.event(cmd, ts, CurrencyConfigured{
		Code:  body.Code,
		Scale: body.Scale,
		Name:  body.Name,
	})}, nil
}

// Currency returns one configured currency, inside one tenant.
func (s *State) Currency(t TenantID, code CurrencyCode) (Currency, bool) {
	ts, ok := s.tenants[t]
	if !ok {
		return Currency{}, false
	}
	c, ok := ts.currencies[code]
	return c, ok
}

// CurrencyScale reports the configured scale of a code, inside one tenant. It is what the gateway
// resolves at the decimal edge, per tenant and per code, on every amount it parses or formats.
func (s *State) CurrencyScale(t TenantID, code CurrencyCode) (uint8, bool) {
	c, ok := s.Currency(t, code)
	return c.Scale, ok
}

// Currencies returns the tenant's configured currencies, sorted by code. Map iteration order is
// random, so the sort is what makes a listing built on this stable across requests and restarts.
func (s *State) Currencies(t TenantID) []Currency {
	ts, ok := s.tenants[t]
	if !ok {
		return nil
	}
	out := make([]Currency, 0, len(ts.currencies))
	for _, c := range ts.currencies {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}
