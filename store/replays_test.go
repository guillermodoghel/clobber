package store_test

import (
	"context"
	"crypto/sha256"
	"reflect"
	"testing"
	"time"

	"github.com/clobberhq/clobber/engine"
)

// The projector stores every keyed command's response under the key hash the engine
// arbitrates by, so a replay that arrives after the engine let the bytes go (its hot window)
// is answered from here, with the same events. And it purges them on the journal's own clock
// at the contract's window plus an hour of grace, whether or not retention is configured.
func TestProjectorStoresKeyedResponsesForColdReplays(t *testing.T) {
	f := newFixture(t)
	key := f.bootstrap(t, "ten_replay")
	alice := f.account(t, key, "alice")
	tenant := engine.TenantID("ten_replay")
	ctx := context.Background()

	t0 := time.Now().UnixNano()
	hash := sha256.Sum256([]byte("POST /credits body"))
	cmd := engine.Command{
		Tenant: tenant, IssuedAt: t0, IdemKey: "key-replay", RequestHash: hash,
		Body: engine.Credit{Account: engine.AccountID(alice), Currency: "USDC", Amount: 500},
	}
	original, err := f.cell.Submit(ctx, cmd)
	if err != nil {
		t.Fatalf("keyed credit: %v", err)
	}
	// A duplicate, journaled too, projects no second row and no second anything.
	if _, err := f.cell.Submit(ctx, cmd); err != engine.ErrIdemReplay {
		t.Fatalf("duplicate: %v, want ErrIdemReplay while the record is hot", err)
	}
	f.catchUp(t)

	got, ok, err := f.st.IdemReplay(ctx, tenant, engine.IdemKeyHash("key-replay"))
	if err != nil || !ok {
		t.Fatalf("stored response: ok=%v err=%v", ok, err)
	}
	if !reflect.DeepEqual(got, original) {
		t.Fatalf("the projection's response differs from the engine's:\n got %+v\nwant %+v", got, original)
	}
	if _, ok, _ := f.st.IdemReplay(ctx, engine.TenantID("ten_other"), engine.IdemKeyHash("key-replay")); ok {
		t.Fatal("another tenant read the response")
	}
	if _, ok, _ := f.st.IdemReplay(ctx, tenant, engine.IdemKeyHash("key-unknown")); ok {
		t.Fatal("an unknown key answered")
	}

	// Twenty-six hours on, by the journal's clock, a flush purges it: the engine has long
	// forgotten the key by then, so nothing can ask for it.
	if _, err := f.cell.Submit(ctx, engine.Command{
		Tenant: tenant, IssuedAt: t0 + int64(26*time.Hour),
		Body: engine.Credit{Account: engine.AccountID(alice), Currency: "USDC", Amount: 1},
	}); err != nil {
		t.Fatalf("later credit: %v", err)
	}
	f.catchUp(t)
	if _, ok, _ := f.st.IdemReplay(ctx, tenant, engine.IdemKeyHash("key-replay")); ok {
		t.Fatal("a response older than the window survived the purge")
	}
}
