package gateway

import (
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/internal/ratelimit"
)

// Rate limit behaviour is observable on any authed path; the catch-all 501 is enough, so these
// tests need no cell. The bucket is per key: one key exhausting its burst must leave another
// untouched.

func rlServer(t *testing.T, perSecond, burst int) (*Server, string, string) {
	t.Helper()
	keyA, keyB := NewKeyString(false), NewKeyString(false)
	keys := memKeys{
		HashKey(keyA): {TenantID: "ten_a", Role: RoleAdmin},
		HashKey(keyB): {TenantID: "ten_b", Role: RoleAdmin},
	}
	return NewServer(keys, WithRateLimit(perSecond, burst)), keyA, keyB
}

func TestRateLimitCountsDownAndAnswers429(t *testing.T) {
	// One token per second, three in the bucket: the whole test runs in microseconds, so no
	// meaningful refill happens between requests.
	s, keyA, keyB := rlServer(t, 1, 3)

	for i, wantRemaining := range []string{"2", "1", "0"} {
		w := do(s, "GET", "/v1/markets", keyA)
		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d: limited before the burst was spent", i+1)
		}
		if got := w.Header().Get("Clobber-RateLimit-Limit"); got != "3" {
			t.Fatalf("request %d: Limit header %q, want 3", i+1, got)
		}
		if got := w.Header().Get("Clobber-RateLimit-Remaining"); got != wantRemaining {
			t.Fatalf("request %d: Remaining %q, want %q", i+1, got, wantRemaining)
		}
		if w.Header().Get("Clobber-RateLimit-Reset") == "" {
			t.Fatalf("request %d: no Reset header", i+1)
		}
	}

	w := do(s, "GET", "/v1/markets", keyA)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("past the burst: status %d, want 429", w.Code)
	}
	code, _, _, _ := decodeError(t, w)
	if code != string(errors.CodeRateLimited) {
		t.Fatalf("code %q, want rate_limited", code)
	}
	retry, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || retry < 1 {
		t.Fatalf("Retry-After %q, want an integer of at least 1", w.Header().Get("Retry-After"))
	}
	for _, h := range []string{"Clobber-RateLimit-Limit", "Clobber-RateLimit-Remaining", "Clobber-RateLimit-Reset"} {
		if w.Header().Get(h) == "" {
			t.Fatalf("429 is missing %s", h)
		}
	}

	// The second key has its own bucket, untouched by the first key's flood.
	w = do(s, "GET", "/v1/markets", keyB)
	if w.Code == http.StatusTooManyRequests {
		t.Fatal("key B was limited by key A's traffic")
	}
	if got := w.Header().Get("Clobber-RateLimit-Remaining"); got != "2" {
		t.Fatalf("key B remaining %q, want a fresh bucket's 2", got)
	}
}

func TestRateLimitDisabledServesUnmetered(t *testing.T) {
	s, keyA, _ := rlServer(t, 0, 0) // perSecond 0 disables, the Dedicated unmetered row
	for i := 0; i < 10; i++ {
		w := do(s, "GET", "/v1/markets", keyA)
		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d limited on an unmetered server", i+1)
		}
		if w.Header().Get("Clobber-RateLimit-Limit") != "" {
			t.Fatal("unmetered server advertises a limit")
		}
	}
}

func TestRateLimiterIsSafeUnderConcurrency(t *testing.T) {
	// Correctness under the race detector, and conservation: allowed plus refused equals sent,
	// and allowed never exceeds burst plus what the elapsed time could have refilled.
	s, keyA, _ := rlServer(t, 1, 50)
	const goroutines, each = 8, 25

	var wg sync.WaitGroup
	codes := make(chan int, goroutines*each)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				codes <- do(s, "GET", "/v1/markets", keyA).Code
			}
		}()
	}
	wg.Wait()
	close(codes)

	allowed, refused := 0, 0
	for c := range codes {
		if c == http.StatusTooManyRequests {
			refused++
		} else {
			allowed++
		}
	}
	if allowed+refused != goroutines*each {
		t.Fatalf("responses %d, want %d", allowed+refused, goroutines*each)
	}
	// 50 in the bucket, 1 per second refill: even a slow run adds a handful. Overshooting this
	// bound means the bucket double-spent under contention.
	if allowed > 60 {
		t.Fatalf("allowed %d requests from a bucket of 50", allowed)
	}
	if refused == 0 {
		t.Fatal("nothing was refused, the bucket did not limit at all")
	}
}

// rlOneTenant is two distinct API keys belonging to the SAME tenant, which is the shape the
// per-key limiter could not meter: minting the second key doubled the ceiling the first had
// bought.
func rlOneTenant(t *testing.T, perSecond, burst int) (*Server, string, string) {
	t.Helper()
	keyA, keyB := NewKeyString(false), NewKeyString(false)
	keys := memKeys{
		HashKey(keyA): {TenantID: "ten_one", Role: RoleAdmin},
		HashKey(keyB): {TenantID: "ten_one", Role: RoleAdmin},
	}
	return NewServer(keys, WithRateLimit(perSecond, burst)), keyA, keyB
}

// The hole this project exists to close, stated as a test: an environment's allowance is the
// environment's, and a second credential does not buy a second one.
func TestTwoKeysOfOneTenantShareTheirCeiling(t *testing.T) {
	const burst = 3
	s, keyA, keyB := rlOneTenant(t, 1, burst)

	// Three requests spread across the two keys, which the tenant can afford.
	for i, key := range []string{keyA, keyB, keyA} {
		if w := do(s, "GET", "/v1/markets", key); w.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d: limited inside the tenant's burst of %d", i+1, burst)
		}
	}

	// The fourth is refused on either key. Before this change key B still had its own full
	// bucket here and the tenant served six requests on a burst of three.
	for _, key := range []string{keyB, keyA} {
		w := do(s, "GET", "/v1/markets", key)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("a second key bought request %d out of a tenant burst of %d: status %d",
				burst+1, burst, w.Code)
		}
		if got := w.Header().Get("Clobber-RateLimit-Scope"); got != "tenant" {
			t.Fatalf("scope header %q on a tenant refusal, want tenant", got)
		}
	}
}

// The mirror, which must not regress: two keys of DIFFERENT tenants keep independent ceilings.
// A shared limiter that capped across tenants would be a far worse bug than the one being fixed.
func TestTwoTenantsKeepIndependentCeilings(t *testing.T) {
	s, keyA, keyB := rlServer(t, 1, 2)
	for i := 0; i < 2; i++ {
		if w := do(s, "GET", "/v1/markets", keyA); w.Code == http.StatusTooManyRequests {
			t.Fatalf("ten_a request %d limited inside its own burst", i+1)
		}
	}
	if w := do(s, "GET", "/v1/markets", keyA); w.Code != http.StatusTooManyRequests {
		t.Fatal("ten_a was not limited past its burst")
	}
	// ten_b is untouched by ten_a having exhausted itself.
	for i := 0; i < 2; i++ {
		if w := do(s, "GET", "/v1/markets", keyB); w.Code == http.StatusTooManyRequests {
			t.Fatalf("ten_b request %d was limited by ten_a's traffic", i+1)
		}
	}
}

// A client that hits a ceiling has to be able to tell which one, or its only move is to mint
// another key, which is the behaviour the tenant bucket exists to stop paying for.
func TestA429NamesTheScopeThatBound(t *testing.T) {
	s := NewServer(memKeys{}, WithRateLimits(ratelimit.ClassRates{Other: ratelimit.Rates{
		Key:    ratelimit.Rate{PerSecond: 1, Burst: 50},
		Tenant: ratelimit.Rate{PerSecond: 1, Burst: 1},
	}}))
	key := NewKeyString(false)
	s.keys = memKeys{HashKey(key): {TenantID: "ten_scope", Role: RoleAdmin}}

	if w := do(s, "GET", "/v1/markets", key); w.Code == http.StatusTooManyRequests {
		t.Fatal("the first request was limited")
	}
	w := do(s, "GET", "/v1/markets", key)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", w.Code)
	}
	if got := w.Header().Get("Clobber-RateLimit-Scope"); got != "tenant" {
		t.Fatalf("scope %q, want tenant: the key bucket had 49 left, the tenant is what bound", got)
	}
	retry, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || retry < 1 {
		t.Fatalf("Retry-After %q, want an integer of at least 1", w.Header().Get("Retry-After"))
	}
}

// CLO-76: the order path gets its own bucket, so a flood of order placements must not exhaust the
// budget for GET /v1/markets, and the reverse. The catch-all 501 is enough here too: the rate
// limit middleware runs before the router even knows the endpoint is unimplemented.
func TestOrderPathAndOtherPathHaveIndependentBudgets(t *testing.T) {
	rates := ratelimit.Rates{
		Key:    ratelimit.Rate{PerSecond: 1, Burst: 2},
		Tenant: ratelimit.Rate{PerSecond: 1, Burst: 2},
	}
	key := NewKeyString(false)
	key2 := NewKeyString(false)
	keys := memKeys{
		HashKey(key):  {TenantID: "ten_split", Role: RoleAdmin},
		HashKey(key2): {TenantID: "ten_split_b", Role: RoleAdmin},
	}
	s := NewServer(keys, WithRateLimits(ratelimit.ClassRates{Orders: rates, Other: rates}))

	// Drain the order class.
	for i := 0; i < 2; i++ {
		if w := do(s, "POST", "/v1/orders", key); w.Code == http.StatusTooManyRequests {
			t.Fatalf("order request %d limited inside its own burst of 2", i+1)
		}
	}
	if w := do(s, "POST", "/v1/orders", key); w.Code != http.StatusTooManyRequests {
		t.Fatal("the order class was not exhausted by its own flood")
	}

	// The other class, same key and tenant, is untouched.
	for i := 0; i < 2; i++ {
		if w := do(s, "GET", "/v1/markets", key); w.Code == http.StatusTooManyRequests {
			t.Fatalf("other-class request %d refused by the order class's flood", i+1)
		}
	}
	if w := do(s, "GET", "/v1/markets", key); w.Code != http.StatusTooManyRequests {
		t.Fatal("the other class was not exhausted by its own flood")
	}

	// And the reverse direction: the order class, now that other is exhausted, still has nothing
	// left either (it was drained above), but a fresh tenant proves the classes are independent,
	// not that the server stopped limiting.
	if w := do(s, "POST", "/v1/orders", key2); w.Code == http.StatusTooManyRequests {
		t.Fatal("a different tenant's order bucket was refused by ten_split's traffic on either class")
	}
}

// The headers and scope on an order-path response must describe the order-path bucket, not the
// other one, and a 429 on the order path still names its scope so the two axes compose.
func TestOrderPathHeadersDescribeTheOrderBucket(t *testing.T) {
	s := NewServer(memKeys{}, WithRateLimits(ratelimit.ClassRates{
		Orders: ratelimit.Rates{Key: ratelimit.Rate{PerSecond: 1, Burst: 3}, Tenant: ratelimit.Rate{PerSecond: 1, Burst: 3}},
		Other:  ratelimit.Rates{Key: ratelimit.Rate{PerSecond: 1, Burst: 50}, Tenant: ratelimit.Rate{PerSecond: 1, Burst: 50}},
	}))
	key := NewKeyString(false)
	s.keys = memKeys{HashKey(key): {TenantID: "ten_hdr", Role: RoleAdmin}}

	w := do(s, "POST", "/v1/orders", key)
	if got := w.Header().Get("Clobber-RateLimit-Limit"); got != "3" {
		t.Fatalf("order-path Limit header %q, want the order bucket's 3, not the other bucket's 50", got)
	}
	if got := w.Header().Get("Clobber-RateLimit-Remaining"); got != "2" {
		t.Fatalf("order-path Remaining header %q, want 2", got)
	}

	for i := 0; i < 2; i++ {
		do(s, "POST", "/v1/orders", key)
	}
	w = do(s, "POST", "/v1/orders", key)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d past the order burst of 3, want 429", w.Code)
	}
	if got := w.Header().Get("Clobber-RateLimit-Scope"); got == "" {
		t.Fatal("a 429 on the order path carries no Clobber-RateLimit-Scope")
	}
	// The other class is untouched by the four order-path requests above.
	if w := do(s, "GET", "/v1/markets", key); w.Code == http.StatusTooManyRequests {
		t.Fatal("the other class was limited by the order path's own flood")
	}
}
