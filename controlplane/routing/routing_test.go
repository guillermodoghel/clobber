package routing

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"testing"

	"github.com/clobberhq/clobber/engine"
)

func testKeyPair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return pub, priv
}

func hashOf(b byte) [32]byte {
	var h [32]byte
	h[0] = b
	return h
}

func sampleTable() Table {
	return Table{
		Version: 3,
		Cells: []Cell{
			{ID: "cell-a", Region: "us-east", Kind: CellShared, APIURL: "https://a.example/api",
				RouterURL: "https://a.example/router", FeedURL: "https://a.example/feed"},
			{ID: "cell-b", Region: "eu-west", Kind: CellDedicated, APIURL: "https://b.example/api",
				RouterURL: "https://b.example/router", FeedURL: "https://b.example/feed"},
		},
		Tenants: map[engine.TenantID]CellID{
			"env_a": "cell-a",
			"env_b": "cell-b",
		},
		Keys: map[[32]byte]engine.TenantID{
			hashOf(1): "env_a",
			hashOf(2): "env_b",
		},
		PublishableKeys: map[string]engine.TenantID{
			"pk_a": "env_a",
			"pk_b": "env_b",
		},
		Migrating: map[engine.TenantID]Migration{
			"env_b": {From: "cell-b", To: "cell-a", StartedAt: "2026-08-28T00:00:00Z"},
		},
	}
}

func TestRoundTrip(t *testing.T) {
	want := sampleTable()
	b, err := Encode(want)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertTablesEqual(t, want, got)
}

func TestSignVerifyRoundTrip(t *testing.T) {
	pub, priv := testKeyPair(t)
	want := sampleTable()

	signed, err := Sign(priv, want)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	got, err := Verify(pub, signed)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	assertTablesEqual(t, want, got)
}

func TestDeterminismByteIdentical(t *testing.T) {
	table := sampleTable()
	b1, err := Encode(table)
	if err != nil {
		t.Fatalf("encode 1: %v", err)
	}
	b2, err := Encode(table)
	if err != nil {
		t.Fatalf("encode 2: %v", err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("encode is not deterministic across two calls:\n%s\n%s", b1, b2)
	}
}

// TestDeterminismMapOrderIndependent builds the same Table content through maps populated in two
// different insertion orders (Go's map iteration order is randomized per run, but this test
// forces the point by constructing the maps with reversed insertion sequences) and checks the
// encoded bytes match regardless.
func TestDeterminismMapOrderIndependent(t *testing.T) {
	a := Table{
		Version: 1,
		Cells: []Cell{
			{ID: "cell-a", Region: "us-east", Kind: CellShared},
			{ID: "cell-b", Region: "eu-west", Kind: CellDedicated},
		},
		Tenants:         map[engine.TenantID]CellID{},
		Keys:            map[[32]byte]engine.TenantID{},
		PublishableKeys: map[string]engine.TenantID{},
		Migrating:       map[engine.TenantID]Migration{},
	}
	b := Table{
		Version: 1,
		Cells: []Cell{
			{ID: "cell-b", Region: "eu-west", Kind: CellDedicated},
			{ID: "cell-a", Region: "us-east", Kind: CellShared},
		},
		Tenants:         map[engine.TenantID]CellID{},
		Keys:            map[[32]byte]engine.TenantID{},
		PublishableKeys: map[string]engine.TenantID{},
		Migrating:       map[engine.TenantID]Migration{},
	}

	tenants := []engine.TenantID{"env_a", "env_b", "env_c", "env_d"}
	cells := []CellID{"cell-a", "cell-b", "cell-a", "cell-b"}
	for i, tenant := range tenants {
		a.Tenants[tenant] = cells[i]
	}
	for i := len(tenants) - 1; i >= 0; i-- {
		b.Tenants[tenants[i]] = cells[i]
	}

	for i := byte(0); i < 5; i++ {
		a.Keys[hashOf(i)] = engine.TenantID("env_a")
	}
	for i := byte(4); ; i-- {
		b.Keys[hashOf(i)] = engine.TenantID("env_a")
		if i == 0 {
			break
		}
	}

	ba, err := Encode(a)
	if err != nil {
		t.Fatalf("encode a: %v", err)
	}
	bb, err := Encode(b)
	if err != nil {
		t.Fatalf("encode b: %v", err)
	}
	if !bytes.Equal(ba, bb) {
		t.Fatalf("encode depends on map insertion order:\na=%s\nb=%s", ba, bb)
	}
}

func TestVerifyTamperFails(t *testing.T) {
	pub, priv := testKeyPair(t)
	signed, err := Sign(priv, sampleTable())
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	t.Run("flipped byte in bytes", func(t *testing.T) {
		tampered := Signed{
			Bytes:     append([]byte(nil), signed.Bytes...),
			Signature: append([]byte(nil), signed.Signature...),
		}
		tampered.Bytes[0] ^= 0xFF
		if _, err := Verify(pub, tampered); err == nil {
			t.Fatalf("verify accepted tampered bytes")
		}
	})

	t.Run("flipped byte in signature", func(t *testing.T) {
		tampered := Signed{
			Bytes:     append([]byte(nil), signed.Bytes...),
			Signature: append([]byte(nil), signed.Signature...),
		}
		tampered.Signature[0] ^= 0xFF
		if _, err := Verify(pub, tampered); err == nil {
			t.Fatalf("verify accepted tampered signature")
		}
	})

	t.Run("wrong key", func(t *testing.T) {
		otherPub, _ := testKeyPair(t)
		if _, err := Verify(otherPub, signed); err == nil {
			t.Fatalf("verify accepted signature under the wrong public key")
		}
	})
}

func TestIsStale(t *testing.T) {
	have := Table{Version: 5}
	cases := []struct {
		name     string
		incoming Table
		want     bool
	}{
		{"lower version is stale", Table{Version: 4}, true},
		{"equal version is stale", Table{Version: 5}, true},
		{"higher version is fresh", Table{Version: 6}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsStale(have, c.incoming); got != c.want {
				t.Fatalf("IsStale(%d, %d) = %v, want %v", have.Version, c.incoming.Version, got, c.want)
			}
		})
	}
}

func TestDiffNoChange(t *testing.T) {
	table := sampleTable()
	if diff := Diff(table, table); len(diff) != 0 {
		t.Fatalf("diff of identical tables is not empty: %v", diff)
	}
}

func TestDiffCellAddedRemovedMoved(t *testing.T) {
	old := Table{Cells: []Cell{
		{ID: "cell-a", Region: "us-east", Kind: CellShared},
		{ID: "cell-b", Region: "eu-west", Kind: CellShared},
	}}
	newT := Table{Cells: []Cell{
		{ID: "cell-a", Region: "us-west", Kind: CellShared},  // moved (region changed)
		{ID: "cell-c", Region: "ap-south", Kind: CellShared}, // added
		// cell-b removed
	}}
	diff := Diff(old, newT)
	wantContains(t, diff, "cell cell-c: added")
	wantContains(t, diff, "cell cell-b: removed")
	wantContains(t, diff, "cell cell-a: moved")
}

func TestDiffTenantAddedRemovedMoved(t *testing.T) {
	old := Table{Tenants: map[engine.TenantID]CellID{
		"env_a": "cell-a",
		"env_b": "cell-a",
	}}
	newT := Table{Tenants: map[engine.TenantID]CellID{
		"env_a": "cell-b", // moved
		"env_c": "cell-a", // added
		// env_b removed
	}}
	diff := Diff(old, newT)
	wantContains(t, diff, "tenant env_a: moved cell cell-a -> cell-b")
	wantContains(t, diff, "tenant env_b: removed (was cell cell-a)")
	wantContains(t, diff, "tenant env_c: added -> cell cell-a")
}

func TestDiffKeyAddedRemovedMoved(t *testing.T) {
	old := Table{Keys: map[[32]byte]engine.TenantID{
		hashOf(1): "env_a",
		hashOf(2): "env_a",
	}}
	newT := Table{Keys: map[[32]byte]engine.TenantID{
		hashOf(1): "env_b", // moved
		hashOf(3): "env_a", // added
		// hashOf(2) removed
	}}
	diff := Diff(old, newT)
	wantContains(t, diff, "moved tenant env_a -> env_b")
	wantContains(t, diff, "removed (was tenant env_a)")
	wantContains(t, diff, "added -> tenant env_a")
}

func TestDiffPublishableKeyAddedRemovedMoved(t *testing.T) {
	old := Table{PublishableKeys: map[string]engine.TenantID{
		"pk_a": "env_a",
		"pk_b": "env_a",
	}}
	newT := Table{PublishableKeys: map[string]engine.TenantID{
		"pk_a": "env_b", // moved
		"pk_c": "env_a", // added
		// pk_b removed
	}}
	diff := Diff(old, newT)
	wantContains(t, diff, "publishable_key pk_a: moved tenant env_a -> env_b")
	wantContains(t, diff, "publishable_key pk_b: removed (was tenant env_a)")
	wantContains(t, diff, "publishable_key pk_c: added -> tenant env_a")
}

func TestDiffMigrationAddedRemovedMoved(t *testing.T) {
	old := Table{Migrating: map[engine.TenantID]Migration{
		"env_a": {From: "cell-a", To: "cell-b", StartedAt: "t0"},
		"env_b": {From: "cell-a", To: "cell-b", StartedAt: "t0"},
	}}
	newT := Table{Migrating: map[engine.TenantID]Migration{
		"env_a": {From: "cell-a", To: "cell-c", StartedAt: "t0"}, // moved
		"env_c": {From: "cell-b", To: "cell-a", StartedAt: "t1"}, // added
		// env_b removed
	}}
	diff := Diff(old, newT)
	wantContains(t, diff, "migration env_a: moved")
	wantContains(t, diff, "migration env_b: removed")
	wantContains(t, diff, "migration env_c: added")
}

func TestDiffSorted(t *testing.T) {
	old := Table{}
	newT := Table{Tenants: map[engine.TenantID]CellID{
		"env_z": "cell-a",
		"env_a": "cell-a",
		"env_m": "cell-a",
	}}
	diff := Diff(old, newT)
	sorted := append([]string(nil), diff...)
	sort.Strings(sorted)
	for i := range diff {
		if diff[i] != sorted[i] {
			t.Fatalf("Diff is not sorted: %v", diff)
		}
	}
}

func wantContains(t *testing.T, lines []string, substr string) {
	t.Helper()
	for _, l := range lines {
		if bytes.Contains([]byte(l), []byte(substr)) {
			return
		}
	}
	t.Fatalf("diff %v does not contain a line with %q", lines, substr)
}

func assertTablesEqual(t *testing.T, a, b Table) {
	t.Helper()
	if a.Version != b.Version {
		t.Fatalf("version: got %d, want %d", b.Version, a.Version)
	}
	aEncoded, err := Encode(a)
	if err != nil {
		t.Fatalf("encode a: %v", err)
	}
	bEncoded, err := Encode(b)
	if err != nil {
		t.Fatalf("encode b: %v", err)
	}
	if !bytes.Equal(aEncoded, bEncoded) {
		t.Fatalf("tables differ:\na=%s\nb=%s", aEncoded, bEncoded)
	}
}

// TestMigrationHoldDeadlineRoundTripsAndIsOmittedWhenZero: the per-move hold bound survives
// Encode and Decode, and a table without one encodes to the bytes it did before the field
// existed, so nothing signed earlier changes under a router.
func TestMigrationHoldDeadlineRoundTripsAndIsOmittedWhenZero(t *testing.T) {
	want := sampleTable()
	m := want.Migrating["env_b"]
	m.HoldDeadlineMs = 15000
	want.Migrating["env_b"] = m
	b, err := Encode(want)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !bytes.Contains(b, []byte(`"hold_deadline_ms":15000`)) {
		t.Fatalf("encoded table does not carry the bound: %s", b)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Migrating["env_b"].HoldDeadlineMs != 15000 {
		t.Fatalf("decoded bound: got %d, want 15000", got.Migrating["env_b"].HoldDeadlineMs)
	}
	assertTablesEqual(t, want, got)

	plain, err := Encode(sampleTable())
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if bytes.Contains(plain, []byte("hold_deadline_ms")) {
		t.Fatalf("a table without a bound must encode without the key: %s", plain)
	}
}

// TestPlanlessTableHashIsUnchanged (CLO-177): the table is hashed and signed, so adding the plan
// field must not move a single byte of a table that carries no plan. The recorded digest is
// sha256(Encode(sampleTable())) as it was before canonicalTenant.Plan existed.
func TestPlanlessTableHashIsUnchanged(t *testing.T) {
	const recorded = "d92ad181138adbc263ead0609b3c41cafabb3a9e89c0fad534a2046a8a5332e7"
	b, err := Encode(sampleTable())
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != recorded {
		t.Fatalf("plan-less table hash moved: got %s, want %s\n%s", got, recorded, b)
	}
	if bytes.Contains(b, []byte(`"plan"`)) {
		t.Fatalf("a table without plans must encode without the key: %s", b)
	}
}

// TestPlanRoundTripsAndDefaultsToBasic: a plan survives Encode and Decode, sits on the tenant
// entry, and a tenant without one reads as basic through TenantPlan.
func TestPlanRoundTripsAndDefaultsToBasic(t *testing.T) {
	want := sampleTable()
	want.Plans = map[engine.TenantID]string{"env_a": PlanSandbox}
	b, err := Encode(want)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !bytes.Contains(b, []byte(`{"tenant":"env_a","cell":"cell-a","plan":"sandbox"}`)) {
		t.Fatalf("plan not on the tenant entry: %s", b)
	}
	if !bytes.Contains(b, []byte(`{"tenant":"env_b","cell":"cell-b"}`)) {
		t.Fatalf("a tenant without a plan must encode without the key: %s", b)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertTablesEqual(t, want, got)
	if p := got.TenantPlan("env_a"); p != PlanSandbox {
		t.Fatalf("TenantPlan(env_a): got %q, want sandbox", p)
	}
	if p := got.TenantPlan("env_b"); p != PlanBasic {
		t.Fatalf("TenantPlan(env_b) without an entry: got %q, want basic", p)
	}
	if p := (Table{}).TenantPlan("nobody"); p != PlanBasic {
		t.Fatalf("TenantPlan on a zero table: got %q, want basic", p)
	}
	// A plan-less table decoded from bytes written before the field existed has no Plans map at
	// all, and that is fine for every reader.
	plain, err := Decode([]byte(`{"version":1,"cells":[],"tenants":[{"tenant":"env_x","cell":"c"}],"keys":[],"publishable_keys":[],"migrating":[]}`))
	if err != nil {
		t.Fatalf("decode plain: %v", err)
	}
	if plain.Plans != nil {
		t.Fatalf("plan-less bytes must decode to a nil Plans map, got %v", plain.Plans)
	}
	if p := plain.TenantPlan("env_x"); p != PlanBasic {
		t.Fatalf("TenantPlan on plan-less bytes: got %q, want basic", p)
	}
}

// TestPlanFor: the six kind x tier combinations. Sandbox kind wins over tier, then a dedicated
// TIER (the cell's tenancy model, whose vocabulary the 2026-09-06 plan rename left alone), then
// basic. The kind and tier arguments are the control plane's own stored strings and are not
// renamed; only the plan that comes out is.
func TestPlanFor(t *testing.T) {
	cases := []struct {
		kind, tier, want string
	}{
		{"sandbox", "shared", PlanSandbox},
		{"sandbox", "dedicated", PlanSandbox},
		{"production", "shared", PlanBasic},
		{"production", "dedicated", PlanPro},
		{"staging", "shared", PlanBasic},
		{"staging", "dedicated", PlanPro},
	}
	for _, c := range cases {
		if got := PlanFor(c.kind, c.tier); got != c.want {
			t.Errorf("PlanFor(%q, %q) = %q, want %q", c.kind, c.tier, got, c.want)
		}
	}
	// Unknown or empty strings fall to basic rather than to a fourth value.
	if got := PlanFor("", ""); got != PlanBasic {
		t.Errorf("PlanFor(\"\", \"\") = %q, want basic", got)
	}
}

// TestCanonicalPlanAcceptsBothVocabularies is the compatibility half of CLO-207. The ladder became
// Sandbox / Basic / Pro on 2026-09-06 and PlanFor emits the new names, but nothing PERSISTS a plan
// string: the control plane derives it at publish time from the tenant's kind and tier, so there
// is no stored value to migrate and the next publish carries the new names on its own.
//
// What is live is the table already published. Every router holds a signed snapshot in memory, and
// the one serving sandbox-1 right now says "production" and "dedicated". Across a deploy a router
// serves from that table, and an old router proxies to a new cell, so the READING side accepts both
// spellings forever rather than on a flag day. A cell that stopped understanding its own published
// table on the first deploy is the failure this exists to avoid.
func TestCanonicalPlanAcceptsBothVocabularies(t *testing.T) {
	for in, want := range map[string]string{
		PlanSandbox:     PlanSandbox,
		PlanBasic:       PlanBasic,
		PlanPro:         PlanPro,
		PlanLegacyBasic: PlanBasic,
		PlanLegacyPro:   PlanPro,
		// Anything else is basic, the same default TenantPlan applies to an absent entry and
		// the same one gateway's scheduler falls back to, so no layer disagrees about a tenant
		// nobody can name.
		"":           PlanBasic,
		"gold":       PlanBasic,
		"enterprise": PlanBasic,
		"Pro":        PlanBasic,
	} {
		if got := CanonicalPlan(in); got != want {
			t.Errorf("CanonicalPlan(%q) = %q, want %q", in, got, want)
		}
	}
	// PlanFor never emits a legacy name: the aliases are read, never written.
	for _, c := range [][2]string{{"sandbox", "shared"}, {"production", "shared"}, {"production", "dedicated"}, {"staging", "dedicated"}, {"", ""}} {
		got := PlanFor(c[0], c[1])
		if got == PlanLegacyBasic || got == PlanLegacyPro {
			t.Errorf("PlanFor(%q, %q) emitted the legacy name %q", c[0], c[1], got)
		}
		if got != CanonicalPlan(got) {
			t.Errorf("PlanFor(%q, %q) = %q, which is not canonical", c[0], c[1], got)
		}
	}
}

// TestTenantPlanFoldsALegacyTable is the same guarantee where a router actually meets it: a table
// published before the rename, decoded from its own bytes, still reports the current plan names
// through TenantPlan, so every consumer downstream (the router's rate buckets, the Clobber-Plan
// header, the cell's scheduler) sees one vocabulary.
//
// The folding is on READ and the Plans map keeps what was published, because the table is hashed
// and signed: rewriting a value in place would make the verified bytes and the in-memory table
// disagree.
func TestTenantPlanFoldsALegacyTable(t *testing.T) {
	legacy := []byte(`{"version":7,"cells":[],"tenants":[` +
		`{"tenant":"env_old_basic","cell":"c","plan":"production"},` +
		`{"tenant":"env_old_pro","cell":"c","plan":"dedicated"},` +
		`{"tenant":"env_sb","cell":"c","plan":"sandbox"}` +
		`],"keys":[],"publishable_keys":[],"migrating":[]}`)
	tbl, err := Decode(legacy)
	if err != nil {
		t.Fatalf("decode a table published before the rename: %v", err)
	}
	for tenant, want := range map[engine.TenantID]string{
		"env_old_basic": PlanBasic,
		"env_old_pro":   PlanPro,
		"env_sb":        PlanSandbox,
	} {
		if got := tbl.TenantPlan(tenant); got != want {
			t.Errorf("TenantPlan(%q) on a pre-rename table = %q, want %q", tenant, got, want)
		}
	}
	// The published bytes are untouched, so the signature over them still means what it meant.
	if got := tbl.Plans["env_old_pro"]; got != PlanLegacyPro {
		t.Errorf("Plans kept %q, want the published %q: folding is a read, never a rewrite", got, PlanLegacyPro)
	}
	again, err := Encode(tbl)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if !bytes.Equal(again, legacy) {
		t.Errorf("re-encoding a decoded table changed the signed bytes:\n got %s\nwant %s", again, legacy)
	}
}

// TestRateLimitlessTableHashIsUnchanged (CLO-227): a table where nobody carries a rate exception
// encodes to exactly the bytes it did before the field existed. The table is hashed and signed
// and every live router holds a signature over those bytes, so a field that changed them for the
// whole fleet would be a flag day rather than an additive change. Same guard, same reason, as
// TestPlanlessTableHashIsUnchanged above.
func TestRateLimitlessTableHashIsUnchanged(t *testing.T) {
	const recorded = "d92ad181138adbc263ead0609b3c41cafabb3a9e89c0fad534a2046a8a5332e7"
	b, err := Encode(sampleTable())
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != recorded {
		t.Fatalf("rate-limit-less table hash moved: got %s, want %s\n%s", got, recorded, b)
	}
	if bytes.Contains(b, []byte(`rate_`)) {
		t.Fatalf("a table with no rate exception must encode without the keys: %s", b)
	}
}

// TestRateLimitRoundTripsAndZeroIsNotAbsent (CLO-227) pins the distinction the whole design
// rests on: ratelimit.Unmetered is 0, so a ceiling of zero is a real instruction, "no ceiling on
// this class", and it must survive the encoding as something different from having no exception
// at all. Plain omitempty on an int would collapse the two and quietly hand an unmetered tenant
// its plan's rate back, which is the opposite of what an operator asked for.
func TestRateLimitRoundTripsAndZeroIsNotAbsent(t *testing.T) {
	want := sampleTable()
	want.RateLimits = map[engine.TenantID]RateLimit{
		"env_a": {OrdersPerSecond: 500, OtherPerSecond: 200},
		"env_b": {OrdersPerSecond: 0, OtherPerSecond: 0},
	}
	b, err := Encode(want)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !bytes.Contains(b, []byte(`"rate_orders_per_second":500,"rate_other_per_second":200`)) {
		t.Fatalf("the exception is not on the tenant entry: %s", b)
	}
	// The zero one is WRITTEN, not omitted. This is the assertion that fails the moment someone
	// changes the canonical fields from pointers back to plain ints.
	if !bytes.Contains(b, []byte(`"rate_orders_per_second":0,"rate_other_per_second":0`)) {
		t.Fatalf("a ceiling of zero must encode as zero, not vanish: %s", b)
	}

	got, err := Decode(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertTablesEqual(t, want, got)

	if rl, ok := got.TenantRateLimit("env_a"); !ok || rl.OrdersPerSecond != 500 || rl.OtherPerSecond != 200 {
		t.Fatalf("TenantRateLimit(env_a): got %+v ok=%v, want 500/200 present", rl, ok)
	}
	if rl, ok := got.TenantRateLimit("env_b"); !ok || rl != (RateLimit{}) {
		t.Fatalf("TenantRateLimit(env_b): got %+v ok=%v, want a present zero ceiling", rl, ok)
	}
	if _, ok := got.TenantRateLimit("nobody"); ok {
		t.Fatalf("TenantRateLimit on a tenant with no exception must report absent")
	}
	if _, ok := (Table{}).TenantRateLimit("nobody"); ok {
		t.Fatalf("TenantRateLimit on a zero table must report absent")
	}

	// Bytes written before the field existed decode to no map at all, and every tenant in them
	// reads as "meter it at its plan".
	plain, err := Decode([]byte(`{"version":1,"cells":[],"tenants":[{"tenant":"env_x","cell":"c"}],"keys":[],"publishable_keys":[],"migrating":[]}`))
	if err != nil {
		t.Fatalf("decode plain: %v", err)
	}
	if plain.RateLimits != nil {
		t.Fatalf("bytes with no exception must decode to a nil map, got %v", plain.RateLimits)
	}
	if _, ok := plain.TenantRateLimit("env_x"); ok {
		t.Fatalf("a tenant in exception-less bytes must report absent")
	}
}
