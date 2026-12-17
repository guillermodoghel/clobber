package cardanosign

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"testing"

	"github.com/clobberhq/clobber/solada"
)

// mkShelley builds a syntactically valid Shelley address of a given header type
// and network id, with placeholder credential bytes, using the package's own
// bech32 encoder. The payment credential is 28 bytes; the tail carries whatever
// the type also needs (a stake credential for base types, a pointer for pointer
// types, nothing for enterprise and reward), so every address is a legal length
// for its type. These are the clearly-derived example addresses the classifier
// is tested against, one per header type, on both networks.
func mkShelley(t *testing.T, hrp string, addrType, netID byte, tail []byte) string {
	t.Helper()
	raw := []byte{addrType<<4 | netID}
	raw = append(raw, bytes.Repeat([]byte{0xAB}, keyHashSize)...)
	raw = append(raw, tail...)
	s, err := bech32Encode(hrp, raw)
	if err != nil {
		t.Fatalf("bech32Encode type %d net %d: %v", addrType, netID, err)
	}
	return s
}

func TestClassifyPaymentCredential(t *testing.T) {
	stake := bytes.Repeat([]byte{0xCD}, keyHashSize) // base types carry a stake credential
	pointer := []byte{0x00, 0x00, 0x00}              // pointer types carry three varints

	type spec struct {
		name    string
		addr    string
		want    PaymentCredential
		payable bool
		script  bool // EnsurePayable returns ErrScriptAddress specifically
	}

	// build enumerates every header type on one network. Types 0..7 are the
	// payment addresses (even is a key, odd is a script); 14 and 15 are reward
	// addresses with no payment part.
	build := func(net, payHRP, stakeHRP string, netID byte) []spec {
		return []spec{
			{net + "/type0 base key", mkShelley(t, payHRP, 0, netID, stake), PaymentCredentialKey, true, false},
			{net + "/type1 base script", mkShelley(t, payHRP, 1, netID, stake), PaymentCredentialScript, false, true},
			{net + "/type2 base key stakescript", mkShelley(t, payHRP, 2, netID, stake), PaymentCredentialKey, true, false},
			{net + "/type3 base script stakescript", mkShelley(t, payHRP, 3, netID, stake), PaymentCredentialScript, false, true},
			{net + "/type4 pointer key", mkShelley(t, payHRP, 4, netID, pointer), PaymentCredentialKey, true, false},
			{net + "/type5 pointer script", mkShelley(t, payHRP, 5, netID, pointer), PaymentCredentialScript, false, true},
			{net + "/type6 enterprise key", mkShelley(t, payHRP, 6, netID, nil), PaymentCredentialKey, true, false},
			{net + "/type7 enterprise script", mkShelley(t, payHRP, 7, netID, nil), PaymentCredentialScript, false, true},
			{net + "/type14 reward key", mkShelley(t, stakeHRP, 14, netID, nil), PaymentCredentialUnknown, false, false},
			{net + "/type15 reward script", mkShelley(t, stakeHRP, 15, netID, nil), PaymentCredentialUnknown, false, false},
		}
	}

	var cases []spec
	cases = append(cases, build("testnet", "addr_test", "stake_test", 0)...)
	cases = append(cases, build("mainnet", "addr", "stake", 1)...)

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ClassifyPaymentCredential(c.addr)
			if got != c.want {
				t.Errorf("ClassifyPaymentCredential(%s) = %v, want %v (err %v)", c.addr, got, c.want, err)
			}
			if c.want == PaymentCredentialUnknown && err == nil {
				t.Errorf("expected an error classifying %s", c.addr)
			}
			if c.want != PaymentCredentialUnknown && err != nil {
				t.Errorf("unexpected error classifying %s: %v", c.addr, err)
			}

			perr := EnsurePayable(c.addr)
			switch {
			case c.payable && perr != nil:
				t.Errorf("EnsurePayable(%s) = %v, want nil", c.addr, perr)
			case c.script && !errors.Is(perr, ErrScriptAddress):
				t.Errorf("EnsurePayable(%s) = %v, want ErrScriptAddress", c.addr, perr)
			case !c.payable && !c.script && perr == nil:
				t.Errorf("EnsurePayable(%s) = nil, want a refusal", c.addr)
			case !c.payable && !c.script && errors.Is(perr, ErrScriptAddress):
				t.Errorf("EnsurePayable(%s) = ErrScriptAddress, want a plain classify error", c.addr)
			}
		})
	}
}

// TestScriptAddressCodeIsStable pins the API error code and message the creation
// path surfaces, so a doc or a client that quotes them does not drift.
func TestScriptAddressCodeIsStable(t *testing.T) {
	var coded interface{ Code() string }
	if !errors.As(ErrScriptAddress, &coded) {
		t.Fatal("ErrScriptAddress must carry an API error code")
	}
	if coded.Code() != "script_address" {
		t.Errorf("code %q, want script_address", coded.Code())
	}
	const want = "this Cardano address is a script address; payouts to script addresses are refused because funds can be permanently locked"
	if ErrScriptAddress.Error() != want {
		t.Errorf("message %q, want %q", ErrScriptAddress.Error(), want)
	}
}

// TestEnsurePayableRejectsWhatItCannotClassify covers the conservative refusals:
// byron/legacy base58, a stake address, garbage, an undefined header type, and
// the empty string. None is a script address, so none may report
// ErrScriptAddress, but all must be refused.
func TestEnsurePayableRejectsWhatItCannotClassify(t *testing.T) {
	stake := bytes.Repeat([]byte{0xCD}, keyHashSize)
	cases := map[string]string{
		"byron mainnet base58":  "Ae2tdPwUPEZ4YjgvykNpoFeYUxoyhNj2kg8KfKWN2FizsSpLUPv68MpTVDo",
		"reward address":        mkShelley(t, "stake_test", 14, 0, nil),
		"not bech32":            "not-an-address",
		"empty":                 "",
		"undefined header type": mkShelley(t, "addr_test", 9, 0, stake),
	}
	for name, addr := range cases {
		t.Run(name, func(t *testing.T) {
			err := EnsurePayable(addr)
			if err == nil {
				t.Fatalf("EnsurePayable(%q) = nil, want a refusal", addr)
			}
			if errors.Is(err, ErrScriptAddress) {
				t.Errorf("EnsurePayable(%q) = ErrScriptAddress, want a plain classify error", addr)
			}
		})
	}
}

// TestEnterpriseAddressIsPayable is the real anchor: an address the corridor's
// own KeyStore mints (enterprise, key payment credential) must classify as a key
// and be payable, on both networks. A predicate that refused what the corridor
// itself hands out would be a self-inflicted outage.
func TestEnterpriseAddressIsPayable(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, net := range []Network{NetworkPreprod, NetworkMainnet} {
		addr, err := EnterpriseAddress(pub, net)
		if err != nil {
			t.Fatalf("EnterpriseAddress(%s): %v", net, err)
		}
		kind, err := ClassifyPaymentCredential(addr)
		if err != nil || kind != PaymentCredentialKey {
			t.Errorf("%s: classified %s as %v (err %v), want key", net, addr, kind, err)
		}
		if err := EnsurePayable(addr); err != nil {
			t.Errorf("%s: EnsurePayable(%s) = %v, want nil", net, addr, err)
		}
	}
}

// TestSendRefusesScriptAddress is the defensive gate: no payout path may reach a
// script address, so Send refuses one before it writes an intent or spawns the
// sidecar.
func TestSendRefusesScriptAddress(t *testing.T) {
	te := newTestExecutor(t, nil)
	// A preprod enterprise SCRIPT address (type 7, network id 0), hrp matching
	// the executor's network so the refusal is the script check, not the hrp.
	script := mkShelley(t, "addr_test", 7, 0, nil)

	_, err := te.Send(context.Background(), solada.Payout{
		Chain:        solada.ChainCardano,
		WithdrawalID: "wd-script-1",
		ToAddress:    script,
		AmountMinor:  2_500_000,
	})
	if !errors.Is(err, ErrScriptAddress) {
		t.Fatalf("Send to a script address = %v, want ErrScriptAddress", err)
	}
	if n := te.stub.calls(t); n != 0 {
		t.Errorf("sidecar ran %d times for a refused address, want 0", n)
	}
	if _, lerr := te.store.load("wd-script-1"); !errors.Is(lerr, os.ErrNotExist) {
		t.Errorf("a refused payout must leave no intent record, load err = %v", lerr)
	}
}
