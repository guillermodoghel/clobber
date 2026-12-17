package fake_test

import (
	"context"
	"errors"
	"testing"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/fake"
)

func TestAddressesAreIdempotentPerSwap(t *testing.T) {
	c := fake.New(solada.ChainSolana)
	ctx := context.Background()
	first, err := c.NewDepositAddress(ctx, "sw_1")
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.NewDepositAddress(ctx, "sw_1")
	if err != nil {
		t.Fatal(err)
	}
	if first != again {
		t.Fatalf("the same swap got two addresses, %q and %q: funds would sit where nobody watches", first, again)
	}
	other, err := c.NewDepositAddress(ctx, "sw_2")
	if err != nil {
		t.Fatal(err)
	}
	if other == first {
		t.Fatal("two swaps must not share a deposit address: attribution is the address")
	}
}

func TestPollFiltersByAddressAndAdvancesTheCursor(t *testing.T) {
	c := fake.New(solada.ChainCardano)
	ctx := context.Background()
	mine, _ := c.NewDepositAddress(ctx, "sw_1")
	theirs, _ := c.NewDepositAddress(ctx, "sw_2")
	c.Deposit(theirs, 1)
	tx := c.Deposit(mine, 5_000_000)

	got, cur, err := c.Poll(ctx, nil, []string{mine})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].TxID != tx || got[0].AmountMinor != 5_000_000 {
		t.Fatalf("poll returned %+v", got)
	}
	// Past the cursor there is nothing new.
	got, cur, err = c.Poll(ctx, cur, []string{mine})
	if err != nil || len(got) != 0 {
		t.Fatalf("poll after the cursor returned %+v, %v", got, err)
	}
	// And the same cursor twice is safe: the caller dedupes by identity.
	before, _, _ := c.Poll(ctx, nil, []string{mine})
	after, _, _ := c.Poll(ctx, nil, []string{mine})
	if len(before) != 1 || len(after) != 1 || before[0].TxID != after[0].TxID {
		t.Fatal("replaying a cursor must return the same deposits")
	}
	_ = cur
}

func TestSendNeverPaysAWithdrawalTwice(t *testing.T) {
	c := fake.New(solada.ChainSolana)
	ctx := context.Background()
	p := solada.Payout{Chain: solada.ChainSolana, WithdrawalID: "wd-1", ToAddress: "user", AmountMinor: 1_000}
	first, err := c.Send(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.Send(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if first != again {
		t.Fatalf("the second send answered %q, want the first attempt %q", again, first)
	}
	amount, to, state, ok := c.Paid("wd-1")
	if !ok || amount != 1_000 || to != "user" || state != solada.PayoutFinal {
		t.Fatalf("paid %d to %q, state %s", amount, to, state)
	}
	st, err := c.Status(ctx, "wd-2")
	if err != nil || st.State != solada.PayoutUnknown {
		t.Fatalf("an unknown withdrawal is %s, %v", st.State, err)
	}
}

func TestPendingUntilConfirmed(t *testing.T) {
	c := fake.New(solada.ChainCardano)
	c.SetOutcome(fake.OutcomePending)
	ctx := context.Background()
	if _, err := c.Send(ctx, solada.Payout{WithdrawalID: "wd-1", AmountMinor: 1}); err != nil {
		t.Fatal(err)
	}
	if st, _ := c.Status(ctx, "wd-1"); st.State != solada.PayoutPending {
		t.Fatalf("state %s, want pending", st.State)
	}
	c.Confirm("wd-1")
	if st, _ := c.Status(ctx, "wd-1"); st.State != solada.PayoutFinal {
		t.Fatalf("state %s after the block, want final", st.State)
	}
}

func TestInjectedFailures(t *testing.T) {
	c := fake.New(solada.ChainSolana)
	ctx := context.Background()
	boom := errors.New("boom")
	c.FailNextSend(boom)
	if _, err := c.Send(ctx, solada.Payout{WithdrawalID: "wd-1", AmountMinor: 1}); !errors.Is(err, boom) {
		t.Fatalf("send error %v", err)
	}
	if _, _, _, ok := c.Paid("wd-1"); ok {
		t.Fatal("a send that failed before paying must leave nothing behind")
	}
	c.FailNextSendAfter(boom)
	if _, err := c.Send(ctx, solada.Payout{WithdrawalID: "wd-1", AmountMinor: 1}); !errors.Is(err, boom) {
		t.Fatalf("send error %v", err)
	}
	if _, _, _, ok := c.Paid("wd-1"); !ok {
		t.Fatal("a send that failed after paying must have paid")
	}
}
