package engine

import (
	"bytes"
	stderrors "errors"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

func TestConfigureCurrency(t *testing.T) {
	s := NewState()

	events := mustApply(t, s, cmd(tenant, "req_1", 1000, ConfigureCurrency{
		Code: usdc, Scale: 2, Name: "USD Coin",
	}))
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	configured, ok := events[0].Body.(CurrencyConfigured)
	if !ok {
		t.Fatalf("event body = %T, want CurrencyConfigured", events[0].Body)
	}
	if configured.Code != usdc || configured.Scale != 2 || configured.Name != "USD Coin" {
		t.Errorf("event = %+v", configured)
	}
	if events[0].Seq != 1 || events[0].Market != "" || events[0].At != 1000 {
		t.Errorf("event header = %+v, want tenant scoped seq 1 at 1000", events[0])
	}

	// The record is readable, scale and all, and carries the timestamp the command was stamped
	// with: the engine stores time it was given, never time it read.
	c, ok := s.Currency(tenant, usdc)
	if !ok || c.Scale != 2 || c.Name != "USD Coin" || c.CreatedAt != 1000 {
		t.Fatalf("currency = %+v, ok = %v", c, ok)
	}
	if sc, ok := s.CurrencyScale(tenant, usdc); !ok || sc != 2 {
		t.Errorf("CurrencyScale = %d, ok = %v, want 2", sc, ok)
	}

	// A second code coexists, and the listing comes back sorted by code.
	mustApply(t, s, cmd(tenant, "req_2", 1001, ConfigureCurrency{Code: "GEMS", Scale: 0}))
	list := s.Currencies(tenant)
	if len(list) != 2 || list[0].Code != "GEMS" || list[1].Code != usdc {
		t.Fatalf("listing = %+v, want GEMS then USDC", list)
	}
}

func TestConfigureCurrencyValidation(t *testing.T) {
	cases := []struct {
		name  string
		body  ConfigureCurrency
		code  errors.Code
		param string
	}{
		{"empty code", ConfigureCurrency{Scale: 2}, errors.CodeInvalidRequest, "code"},
		{"one character", ConfigureCurrency{Code: "U", Scale: 2}, errors.CodeInvalidRequest, "code"},
		{"eleven characters", ConfigureCurrency{Code: "ABCDEFGHIJK", Scale: 2}, errors.CodeInvalidRequest, "code"},
		{"lowercase", ConfigureCurrency{Code: "usdc", Scale: 2}, errors.CodeInvalidRequest, "code"},
		{"punctuation", ConfigureCurrency{Code: "US-D", Scale: 2}, errors.CodeInvalidRequest, "code"},
		{"scale too fine", ConfigureCurrency{Code: "USDC", Scale: 9}, errors.CodeInvalidRequest, "scale"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewState()
			_, err := s.Apply(cmd(tenant, "req_1", 1, c.body))
			if errors.CodeOf(err) != c.code {
				t.Fatalf("code = %v (err %v), want %s", errors.CodeOf(err), err, c.code)
			}
			var e *errors.Error
			if !stderrors.As(err, &e) || e.Param != c.param {
				t.Fatalf("param = %q, want %q", e.Param, c.param)
			}
		})
	}

	// The boundary values are all fine: 2 and 10 character codes, scales 0 and 8, digits.
	s := NewState()
	for i, body := range []ConfigureCurrency{
		{Code: "AB", Scale: 0},
		{Code: "ABCDEFGHIJ", Scale: 8},
		{Code: "X2", Scale: 4},
	} {
		mustApply(t, s, cmd(tenant, CommandID("req_ok"), int64(i+1), body))
	}
}

func TestConfigureCurrencyDuplicates(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1, ConfigureCurrency{Code: usdc, Scale: 2}))

	// An exact duplicate and a re-denomination attempt are the same refusal: the code is taken
	// and scale is immutable forever.
	for name, scale := range map[string]uint8{"same scale": 2, "different scale": 6} {
		if _, err := s.Apply(cmd(tenant, "req_dup", 2, ConfigureCurrency{Code: usdc, Scale: scale})); errors.CodeOf(err) != errors.CodeAlreadyExists {
			t.Errorf("%s: code = %v, want already_exists", name, errors.CodeOf(err))
		}
	}
	if c, _ := s.Currency(tenant, usdc); c.Scale != 2 {
		t.Fatalf("the refusal touched the record: %+v", c)
	}

	// Rejections consume no sequence: the next success continues at 2.
	events := mustApply(t, s, cmd(tenant, "req_2", 3, ConfigureCurrency{Code: "GEMS", Scale: 0}))
	if events[0].Seq != 2 {
		t.Errorf("seq after two rejections = %d, want 2", events[0].Seq)
	}

	// Two tenants may each own the same code at different scales: currencies are tenant state.
	other := TenantID("env_other")
	mustApply(t, s, cmd(other, "req_3", 4, ConfigureCurrency{Code: usdc, Scale: 6}))
	if sc, _ := s.CurrencyScale(tenant, usdc); sc != 2 {
		t.Errorf("tenant scale = %d, want 2", sc)
	}
	if sc, _ := s.CurrencyScale(other, usdc); sc != 6 {
		t.Errorf("other tenant scale = %d, want 6", sc)
	}
}

// The engine deliberately does NOT enforce currency existence on markets or credits: that check
// lives at the gateway edge, pre journal, so no existing engine behaviour changes. This test pins
// the division of labour so a future "helpful" engine check announces itself.
func TestEngineDoesNotEnforceCurrencyExistence(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_a", 1, CreateAccount{Account: alice, Reference: "user_alice"}))
	mustApply(t, s, cmd(tenant, "req_c", 2, Credit{Account: alice, Currency: "NOTCONF", Amount: 100}))
	mustApply(t, s, cmd(tenant, "req_m", 3, quickstartMarket()))
}

func TestCurrencySnapshotRoundTrip(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1000, ConfigureCurrency{Code: usdc, Scale: 2, Name: "USD Coin"}))
	mustApply(t, s, cmd(tenant, "req_2", 1001, ConfigureCurrency{Code: "GEMS", Scale: 0}))
	mustApply(t, s, cmd("env_other", "req_3", 1002, ConfigureCurrency{Code: usdc, Scale: 6}))

	original := snapshotBytes(t, s, 7)
	restored, seq, err := RestoreState(bytes.NewReader(original))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if seq != 7 {
		t.Errorf("restored at seq %d, want 7", seq)
	}

	// The restore-then-resnapshot-is-byte-identical property, the same one every other piece of
	// tenant state holds.
	if again := snapshotBytes(t, restored, 7); !bytes.Equal(again, original) {
		t.Errorf("a restored state snapshots to different bytes (%d vs %d)", len(again), len(original))
	}

	// The records came back whole, per tenant.
	if c, ok := restored.Currency(tenant, usdc); !ok || c.Scale != 2 || c.Name != "USD Coin" || c.CreatedAt != 1000 {
		t.Errorf("restored USDC = %+v, ok = %v", c, ok)
	}
	if sc, _ := restored.CurrencyScale("env_other", usdc); sc != 6 {
		t.Errorf("restored other tenant scale = %d, want 6", sc)
	}

	// And the restored state keeps refusing what the original would: the code is still taken.
	if _, err := restored.Apply(cmd(tenant, "req_x", 2000, ConfigureCurrency{Code: usdc, Scale: 4})); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Errorf("re-configuring after restore gave %v, want already_exists", err)
	}
}
