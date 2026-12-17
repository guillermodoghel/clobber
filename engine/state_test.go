package engine

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/clobberhq/clobber/errors"
)

func cmd(t TenantID, id CommandID, at int64, body CommandBody) Command {
	return Command{Tenant: t, ID: id, IssuedAt: at, Body: body}
}

func mustApply(t *testing.T, s *State, c Command) []Event {
	t.Helper()
	events, err := s.Apply(c)
	if err != nil {
		t.Fatalf("apply %s: %v", c.Kind(), err)
	}
	return events
}

func TestCreateAccountAndCredit(t *testing.T) {
	s := NewState()

	events := mustApply(t, s, cmd(tenant, "req_1", 1000, CreateAccount{Account: alice, Reference: "user_alice"}))
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	created, ok := events[0].Body.(AccountCreated)
	if !ok {
		t.Fatalf("event body = %T, want AccountCreated", events[0].Body)
	}
	if created.Account != alice || created.Reference != "user_alice" {
		t.Errorf("event = %+v", created)
	}
	if events[0].Seq != 1 || events[0].Cause != "req_1" || events[0].At != 1000 {
		t.Errorf("event header = %+v, want seq 1 cause req_1 at 1000", events[0])
	}

	// The account is findable both ways, and carries the timestamp the command was stamped
	// with. The engine stores time it was given, never time it read.
	acct, ok := s.Account(tenant, alice)
	if !ok || acct.Reference != "user_alice" || acct.CreatedAt != 1000 {
		t.Fatalf("account = %+v, ok = %v", acct, ok)
	}
	if byRef, ok := s.AccountByReference(tenant, "user_alice"); !ok || byRef.ID != alice {
		t.Errorf("lookup by reference = %+v, ok = %v", byRef, ok)
	}

	events = mustApply(t, s, cmd(tenant, "req_2", 2000, Credit{
		Account: alice, Currency: usdc, Amount: 100000, Reason: "sandbox top up",
	}))
	changed, ok := events[0].Body.(BalanceChanged)
	if !ok {
		t.Fatalf("event body = %T, want BalanceChanged", events[0].Body)
	}
	if changed.Total != 100000 || changed.TotalDelta != 100000 || changed.Held != 0 {
		t.Errorf("balance event = %+v", changed)
	}
	if changed.Reason != ReasonCredit || changed.Note != "sandbox top up" {
		t.Errorf("balance event reason = %s note = %q", changed.Reason, changed.Note)
	}
	if events[0].Seq != 2 {
		t.Errorf("seq = %d, want 2: tenant scoped events share one increasing sequence", events[0].Seq)
	}
	if got := s.Ledger().Balance(tenant, alice, Cash(usdc)).Total; got != 100000 {
		t.Errorf("balance = %d, want 100000", got)
	}
}

func TestAccountCreationRules(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1, CreateAccount{Account: alice, Reference: "user_alice"}))

	cases := []struct {
		name string
		body CommandBody
		code errors.Code
	}{
		{"duplicate id", CreateAccount{Account: alice, Reference: "someone_else"}, errors.CodeAlreadyExists},
		{"duplicate reference", CreateAccount{Account: bob, Reference: "user_alice"}, errors.CodeAlreadyExists},
		{"no id", CreateAccount{Reference: "user_bob"}, errors.CodeInvalidRequest},
		{"no reference", CreateAccount{Account: bob}, errors.CodeInvalidRequest},
		// A customer must never be able to mint a system account: naming sys:escrow:mkt_x
		// would put them on the other side of their own market's collateral.
		{"reserved id", CreateAccount{Account: SystemFees, Reference: "sneaky"}, errors.CodeInvalidRequest},
		{"reserved escrow id", CreateAccount{Account: EscrowAccount(market), Reference: "sneaky"}, errors.CodeInvalidRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := s.Apply(cmd(tenant, "req_x", 2, c.body))
			if got := errors.CodeOf(err); got != c.code {
				t.Errorf("got %v (code %q), want %q", err, got, c.code)
			}
		})
	}
}

func TestCreditRules(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1, CreateAccount{Account: alice, Reference: "user_alice"}))

	cases := []struct {
		name string
		body CommandBody
		code errors.Code
	}{
		{"unknown account", Credit{Account: bob, Currency: usdc, Amount: 1}, errors.CodeNotFound},
		{"no currency", Credit{Account: alice, Amount: 1}, errors.CodeInvalidRequest},
		{"zero amount", Credit{Account: alice, Currency: usdc}, errors.CodeInvalidRequest},
		{"debit below zero", Credit{Account: alice, Currency: usdc, Amount: -1}, errors.CodeInsufficientBalance},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := s.Apply(cmd(tenant, "req_x", 2, c.body))
			if got := errors.CodeOf(err); got != c.code {
				t.Errorf("got %v (code %q), want %q", err, got, c.code)
			}
		})
	}
}

// The adversarial case CLAUDE.md asks for: a command authenticated to one tenant must be
// physically unable to touch another tenant's objects.
func TestCommandsCannotCrossTenants(t *testing.T) {
	s := NewState()
	victim := TenantID("env_victim")
	attacker := TenantID("env_attacker")

	mustApply(t, s, cmd(victim, "req_1", 1, CreateAccount{Account: alice, Reference: "user_alice"}))
	mustApply(t, s, cmd(victim, "req_2", 2, Credit{Account: alice, Currency: usdc, Amount: 100000}))

	// The attacker names the victim's account id exactly. It does not resolve, and the answer
	// is the same "no such account" the attacker would get for an id that never existed:
	// telling them apart would confirm the object exists somewhere.
	_, err := s.Apply(cmd(attacker, "req_3", 3, Credit{Account: alice, Currency: usdc, Amount: -100000}))
	if got := errors.CodeOf(err); got != errors.CodeNotFound {
		t.Fatalf("cross tenant credit gave %v (code %q), want not_found", err, got)
	}
	_, err = s.Apply(cmd(attacker, "req_4", 4, Credit{Account: "acc_nonexistent", Currency: usdc, Amount: -1}))
	if got := errors.CodeOf(err); got != errors.CodeNotFound {
		t.Fatalf("credit to a nonexistent account gave %v (code %q), want not_found", err, got)
	}

	if got := s.Ledger().Balance(victim, alice, Cash(usdc)).Total; got != 100000 {
		t.Errorf("victim balance changed to %d", got)
	}

	// The attacker may create an account with the same id inside their own tenant. It is a
	// different account and holds nothing.
	mustApply(t, s, cmd(attacker, "req_5", 5, CreateAccount{Account: alice, Reference: "user_alice"}))
	if got := s.Ledger().Balance(attacker, alice, Cash(usdc)).Total; got != 0 {
		t.Errorf("attacker's same named account holds %d", got)
	}

	// Sequences are per tenant, so one tenant's traffic never shifts another's numbering.
	events := mustApply(t, s, cmd(attacker, "req_6", 6, Credit{Account: alice, Currency: usdc, Amount: 5}))
	if events[0].Seq != 2 {
		t.Errorf("attacker seq = %d, want 2 (their own second event)", events[0].Seq)
	}
	events = mustApply(t, s, cmd(victim, "req_7", 7, Credit{Account: alice, Currency: usdc, Amount: 5}))
	if events[0].Seq != 3 {
		t.Errorf("victim seq = %d, want 3 (their own third event)", events[0].Seq)
	}
}

// Every declared command has a handler now: an unknown body is the only thing left that says
// not_implemented, and the sealed interface makes one impossible to construct outside the
// package. What remains of the old "unimplemented commands say so" test is the guarantee that
// a nil body is refused rather than dispatched.

func TestMalformedCommandsAreRefused(t *testing.T) {
	s := NewState()
	if _, err := s.Apply(Command{Body: CreateAccount{Account: alice, Reference: "x"}}); errors.CodeOf(err) != errors.CodeInvalidRequest {
		t.Error("a command with no tenant must be refused")
	}
	if _, err := s.Apply(Command{Tenant: tenant}); errors.CodeOf(err) != errors.CodeInvalidRequest {
		t.Error("a command with no body must be refused")
	}
}

// A rejected command must leave nothing behind: no account, no balance, no consumed sequence
// number. A burnt sequence number would put a gap in a feed that promises none.
func TestRejectedCommandsChangeNothing(t *testing.T) {
	s := NewState()
	mustApply(t, s, cmd(tenant, "req_1", 1, CreateAccount{Account: alice, Reference: "user_alice"}))
	mustApply(t, s, cmd(tenant, "req_2", 2, Credit{Account: alice, Currency: usdc, Amount: 1000}))

	before := s.Ledger().Len()
	if _, err := s.Apply(cmd(tenant, "req_3", 3, Credit{Account: alice, Currency: usdc, Amount: -5000})); err == nil {
		t.Fatal("expected the over debit to fail")
	}
	if _, err := s.Apply(cmd(tenant, "req_4", 4, CreateAccount{Account: alice, Reference: "dup"})); err == nil {
		t.Fatal("expected the duplicate account to fail")
	}
	if got := s.Ledger().Len(); got != before {
		t.Errorf("ledger entries = %d, want %d", got, before)
	}
	if _, exists := s.AccountByReference(tenant, "dup"); exists {
		t.Error("a rejected account creation registered its reference")
	}

	events := mustApply(t, s, cmd(tenant, "req_5", 5, Credit{Account: alice, Currency: usdc, Amount: 1}))
	if events[0].Seq != 3 {
		t.Errorf("seq = %d, want 3: rejected commands must not consume sequence numbers", events[0].Seq)
	}
}

func TestAPIKeyLifecycle(t *testing.T) {
	s := NewState()
	hash := sha256.Sum256([]byte("ck_test_secret"))

	events := mustApply(t, s, cmd(tenant, "req_1", 1000, CreateAPIKey{
		Key: "key_1", Hash: hash, Role: KeyRoleAdmin, Live: false,
	}))
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	created, ok := events[0].Body.(APIKeyCreated)
	if !ok {
		t.Fatalf("event body = %T, want APIKeyCreated", events[0].Body)
	}
	if created.Key != "key_1" || created.Role != KeyRoleAdmin || created.Live {
		t.Errorf("event = %+v", created)
	}
	if events[0].Seq != 1 || events[0].Market != "" {
		t.Errorf("event header = %+v, want tenant scoped seq 1", events[0])
	}

	events = mustApply(t, s, cmd(tenant, "req_2", 2000, RevokeAPIKey{Key: "key_1"}))
	revoked, ok := events[0].Body.(APIKeyRevoked)
	if !ok {
		t.Fatalf("event body = %T, want APIKeyRevoked", events[0].Body)
	}
	if revoked.Key != "key_1" || events[0].Seq != 2 {
		t.Errorf("event = %+v seq %d, want key_1 seq 2", revoked, events[0].Seq)
	}

	// A second revoke finds nothing usable, and a revoked id can never be minted again.
	if _, err := s.Apply(cmd(tenant, "req_3", 3000, RevokeAPIKey{Key: "key_1"})); errors.CodeOf(err) != errors.CodeNotFound {
		t.Errorf("double revoke gave %v, want not_found", err)
	}
	if _, err := s.Apply(cmd(tenant, "req_4", 4000, CreateAPIKey{
		Key: "key_1", Hash: hash, Role: KeyRoleReadOnly,
	})); errors.CodeOf(err) != errors.CodeAlreadyExists {
		t.Errorf("reusing a revoked id gave %v, want already_exists", err)
	}
}

func TestAPIKeyRules(t *testing.T) {
	s := NewState()
	hash := sha256.Sum256([]byte("secret"))
	mustApply(t, s, cmd(tenant, "req_1", 1, CreateAPIKey{Key: "key_1", Hash: hash, Role: KeyRoleTrading, Live: true}))

	cases := []struct {
		name string
		body CommandBody
		code errors.Code
	}{
		{"duplicate id", CreateAPIKey{Key: "key_1", Hash: hash, Role: KeyRoleAdmin}, errors.CodeAlreadyExists},
		{"no id", CreateAPIKey{Hash: hash, Role: KeyRoleAdmin}, errors.CodeInvalidRequest},
		{"unknown role", CreateAPIKey{Key: "key_2", Hash: hash, Role: KeyRole(9)}, errors.CodeInvalidRequest},
		{"revoke missing key", RevokeAPIKey{Key: "key_nope"}, errors.CodeNotFound},
		// The cross tenant answer is the same not_found a nonexistent id gets.
		{"revoke from empty tenant", RevokeAPIKey{Key: "key_1"}, errors.CodeNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			at := tenant
			if c.name == "revoke from empty tenant" {
				at = "env_other"
			}
			_, err := s.Apply(cmd(at, "req_x", 2, c.body))
			if got := errors.CodeOf(err); got != c.code {
				t.Errorf("got %v (code %q), want %q", err, got, c.code)
			}
		})
	}

	// Rejections consumed no sequence number: the next event follows straight after the create.
	events := mustApply(t, s, cmd(tenant, "req_5", 5, CreateAPIKey{Key: "key_2", Hash: hash, Role: KeyRoleReadOnly}))
	if events[0].Seq != 2 {
		t.Errorf("seq = %d, want 2: rejected commands must not consume sequence numbers", events[0].Seq)
	}
}

// The retention window: an engine that keeps every order it has ever seen grows with its traffic
// rather than with its book, which was measured at 207 bytes per command, permanently, and worked
// out to a clock on every cell.
//
// What has to stay true while bounding it: a finished order is still answerable for a useful while,
// because the contract makes cancel idempotent, and eviction has to be deterministic, because
// replaying the same log has to evict exactly the same orders.
func TestFinishedOrdersAreEvictedInOrder(t *testing.T) {
	s := tradingState(t, quickstartMarket())

	// Place and immediately cancel more orders than the window holds.
	const extra = 50
	for i := 0; i < maxRetiredOrders+extra; i++ {
		id := OrderID(fmt.Sprintf("ord_%d", i))
		mustApply(t, s, cmd(tenant, "req_p", int64(i), place(PlaceOrder{
			Order: id, Account: alice, Side: SideBuy, Price: 30, Qty: 1,
		})))
		mustApply(t, s, cmd(tenant, "req_c", int64(i), CancelOrder{Order: id, Account: alice}))
	}

	if got := s.OrderCount(tenant); got > maxRetiredOrders+10 {
		t.Fatalf("the tenant holds %d orders after finishing %d, so nothing is being evicted",
			got, maxRetiredOrders+extra)
	}

	// The oldest are gone and the newest are still answerable, which is the useful half of the
	// bargain: a retry about a recent order still works.
	if _, ok := s.Order(tenant, "ord_0"); ok {
		t.Error("the oldest finished order survived the window")
	}
	newest := OrderID(fmt.Sprintf("ord_%d", maxRetiredOrders+extra-1))
	o, ok := s.Order(tenant, newest)
	if !ok {
		t.Fatalf("the newest finished order %s was evicted", newest)
	}
	if o.Status != OrderStatusCancelled {
		t.Errorf("the retained order says %s, want cancelled", o.Status)
	}
}

// clobber_retired_orders (CLO-17) counts what the eviction window currently retains, not what
// has ever finished: it must grow with each finished order below the window, hold steady at the
// window's size once orders start falling off the front, and read 0 for a tenant with none.
func TestRetiredOrdersMatchesAHandBuiltWindow(t *testing.T) {
	s := tradingState(t, quickstartMarket())
	if got := s.RetiredOrders(tenant); got != 0 {
		t.Fatalf("a fresh tenant reads %d retired orders, want 0", got)
	}
	if got := s.RetiredOrders("no_such_tenant"); got != 0 {
		t.Fatalf("unknown tenant reads %d retired orders, want 0", got)
	}

	const below = 5
	for i := 0; i < below; i++ {
		id := OrderID(fmt.Sprintf("ord_%d", i))
		mustApply(t, s, cmd(tenant, "req_p", int64(i), place(PlaceOrder{
			Order: id, Account: alice, Side: SideBuy, Price: 30, Qty: 1,
		})))
		mustApply(t, s, cmd(tenant, "req_c", int64(i), CancelOrder{Order: id, Account: alice}))
	}
	if got := s.RetiredOrders(tenant); got != below {
		t.Fatalf("retired orders = %d after finishing %d, want %d", got, below, below)
	}

	const extra = 50
	for i := below; i < maxRetiredOrders+extra; i++ {
		id := OrderID(fmt.Sprintf("ord_%d", i))
		mustApply(t, s, cmd(tenant, "req_p", int64(i), place(PlaceOrder{
			Order: id, Account: alice, Side: SideBuy, Price: 30, Qty: 1,
		})))
		mustApply(t, s, cmd(tenant, "req_c", int64(i), CancelOrder{Order: id, Account: alice}))
	}
	if got := s.RetiredOrders(tenant); got != maxRetiredOrders {
		t.Fatalf("retired orders = %d once past the window, want the window's own size %d", got, maxRetiredOrders)
	}
}

// Eviction is part of deterministic state, so a snapshot has to carry it. A restored cell that
// evicted different orders than the one it replaced would diverge slowly and silently, and the
// state hash would only notice once a balance moved.
func TestEvictionSurvivesASnapshot(t *testing.T) {
	build := func() *State {
		s := tradingState(t, quickstartMarket())
		for i := 0; i < maxRetiredOrders/2; i++ {
			id := OrderID(fmt.Sprintf("ord_%d", i))
			mustApply(t, s, cmd(tenant, "req_p", int64(i), place(PlaceOrder{
				Order: id, Account: alice, Side: SideBuy, Price: 30, Qty: 1,
			})))
			mustApply(t, s, cmd(tenant, "req_c", int64(i), CancelOrder{Order: id, Account: alice}))
		}
		return s
	}

	original := build()
	restored, _, err := RestoreState(bytes.NewReader(snapshotBytes(t, original, 1)))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}

	// Push both past the window with the same commands and check they evict identically.
	for i := maxRetiredOrders / 2; i < maxRetiredOrders+100; i++ {
		for _, st := range []*State{original, restored} {
			id := OrderID(fmt.Sprintf("ord_%d", i))
			mustApply(t, st, cmd(tenant, "req_p", int64(i), place(PlaceOrder{
				Order: id, Account: alice, Side: SideBuy, Price: 30, Qty: 1,
			})))
			mustApply(t, st, cmd(tenant, "req_c", int64(i), CancelOrder{Order: id, Account: alice}))
		}
	}

	if a, b := original.OrderCount(tenant), restored.OrderCount(tenant); a != b {
		t.Fatalf("the restored engine holds %d orders and the original %d: they evicted differently", b, a)
	}
	if a, b := snapshotBytes(t, original, 1), snapshotBytes(t, restored, 1); !bytes.Equal(a, b) {
		t.Error("the two diverged: their snapshots differ")
	}
}

// MarketCount and AccountCount are the readings behind clobber_markets and clobber_accounts, the
// two caps that had no gauge until 2026-09-14. They count what the caps count: markets in ANY
// status (a resolved market still holds its ledger history and still counts against MaxMarkets)
// and every account ever created.
func TestMarketAndAccountCountsAreWhatTheCapsCount(t *testing.T) {
	s := tradingState(t, quickstartMarket())

	// tradingState makes one market and two accounts.
	if got := s.MarketCount(tenant); got != 1 {
		t.Fatalf("market count = %d, want 1", got)
	}
	if got := s.AccountCount(tenant); got != 2 {
		t.Fatalf("account count = %d, want 2", got)
	}

	// An unknown tenant reads zero rather than panicking, the same as every other count here.
	if got := s.MarketCount("no_such_tenant"); got != 0 {
		t.Fatalf("unknown tenant markets = %d, want 0", got)
	}
	if got := s.AccountCount("no_such_tenant"); got != 0 {
		t.Fatalf("unknown tenant accounts = %d, want 0", got)
	}

	mustApply(t, s, cmd(tenant, "req_acct_c", 90, CreateAccount{Account: "acc_carol", Reference: "carol"}))
	if got := s.AccountCount(tenant); got != 3 {
		t.Fatalf("account count = %d after a third account, want 3", got)
	}

	// The counts agree with the slice-returning readers they exist to avoid calling.
	if got, want := s.MarketCount(tenant), len(s.Markets(tenant)); got != want {
		t.Fatalf("MarketCount = %d but Markets() has %d", got, want)
	}
	if got, want := s.AccountCount(tenant), len(s.Accounts(tenant)); got != want {
		t.Fatalf("AccountCount = %d but Accounts() has %d", got, want)
	}
}
