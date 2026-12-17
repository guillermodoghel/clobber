package routing

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/clobberhq/clobber/engine"
)

// canonicalCell, canonicalTenant, canonicalKey, canonicalPubKey and canonicalMigration are the
// wire shapes Encode renders a Table's maps and slices into: every collection becomes a slice
// sorted by its natural key, so two Tables holding the same content in different insertion order
// (a Go map iterates in random order; a slice built by two different callers may list cells in a
// different order) produce byte-identical output.
type canonicalCell struct {
	ID        CellID   `json:"id"`
	Region    string   `json:"region"`
	Kind      CellKind `json:"kind"`
	APIURL    string   `json:"api_url"`
	RouterURL string   `json:"router_url"`
	FeedURL   string   `json:"feed_url"`
}

type canonicalTenant struct {
	Tenant engine.TenantID `json:"tenant"`
	Cell   CellID          `json:"cell"`
	// Plan is omitted when empty, so a table with no plan on any tenant encodes to the same
	// bytes it did before the field existed (the table is hashed and signed); absent means
	// production on the reading side, see Table.TenantPlan.
	Plan string `json:"plan,omitempty"`
	// RateOrdersPerSecond and RateOtherPerSecond are the tenant's own ceiling when it has one
	// (Table.RateLimits), and are POINTERS for the reason that field documents: 0 is a real
	// value, "no ceiling on this class", so absent and zero have to encode differently.
	// omitempty on a pointer tests nil, not the pointee, so a rate of 0 still travels as 0
	// while a tenant with no override writes neither field and encodes to the bytes it did
	// before they existed. The two are written together or not at all.
	RateOrdersPerSecond *int `json:"rate_orders_per_second,omitempty"`
	RateOtherPerSecond  *int `json:"rate_other_per_second,omitempty"`
}

type canonicalKey struct {
	// Hash is the key's sha256, lowercase hex encoded: a [32]byte cannot be a JSON object key
	// directly, and hex is the house encoding (see gateway/attestation.go).
	Hash   string          `json:"hash"`
	Tenant engine.TenantID `json:"tenant"`
}

type canonicalPubKey struct {
	Key    string          `json:"key"`
	Tenant engine.TenantID `json:"tenant"`
}

type canonicalMigration struct {
	Tenant    engine.TenantID `json:"tenant"`
	From      CellID          `json:"from"`
	To        CellID          `json:"to"`
	StartedAt string          `json:"started_at"`
	// HoldDeadlineMs is omitted when zero, so a table without one encodes to the same bytes it
	// did before the field existed.
	HoldDeadlineMs int `json:"hold_deadline_ms,omitempty"`
}

// canonicalTable is the full canonical shape a Table encodes to and decodes from.
type canonicalTable struct {
	Version         uint64               `json:"version"`
	Cells           []canonicalCell      `json:"cells"`
	Tenants         []canonicalTenant    `json:"tenants"`
	Keys            []canonicalKey       `json:"keys"`
	PublishableKeys []canonicalPubKey    `json:"publishable_keys"`
	Migrating       []canonicalMigration `json:"migrating"`
}

// toCanonical flattens a Table's maps into sorted slices.
func toCanonical(t Table) canonicalTable {
	c := canonicalTable{
		Version:         t.Version,
		Cells:           make([]canonicalCell, 0, len(t.Cells)),
		Tenants:         make([]canonicalTenant, 0, len(t.Tenants)),
		Keys:            make([]canonicalKey, 0, len(t.Keys)),
		PublishableKeys: make([]canonicalPubKey, 0, len(t.PublishableKeys)),
		Migrating:       make([]canonicalMigration, 0, len(t.Migrating)),
	}

	for _, cell := range t.Cells {
		c.Cells = append(c.Cells, canonicalCell{
			ID:        cell.ID,
			Region:    cell.Region,
			Kind:      cell.Kind,
			APIURL:    cell.APIURL,
			RouterURL: cell.RouterURL,
			FeedURL:   cell.FeedURL,
		})
	}
	sort.Slice(c.Cells, func(i, j int) bool { return c.Cells[i].ID < c.Cells[j].ID })

	for tenant, cell := range t.Tenants {
		e := canonicalTenant{Tenant: tenant, Cell: cell, Plan: t.Plans[tenant]}
		if rl, ok := t.RateLimits[tenant]; ok {
			orders, other := rl.OrdersPerSecond, rl.OtherPerSecond
			e.RateOrdersPerSecond, e.RateOtherPerSecond = &orders, &other
		}
		c.Tenants = append(c.Tenants, e)
	}
	sort.Slice(c.Tenants, func(i, j int) bool { return c.Tenants[i].Tenant < c.Tenants[j].Tenant })

	for hash, tenant := range t.Keys {
		c.Keys = append(c.Keys, canonicalKey{Hash: hex.EncodeToString(hash[:]), Tenant: tenant})
	}
	sort.Slice(c.Keys, func(i, j int) bool { return c.Keys[i].Hash < c.Keys[j].Hash })

	for key, tenant := range t.PublishableKeys {
		c.PublishableKeys = append(c.PublishableKeys, canonicalPubKey{Key: key, Tenant: tenant})
	}
	sort.Slice(c.PublishableKeys, func(i, j int) bool { return c.PublishableKeys[i].Key < c.PublishableKeys[j].Key })

	for tenant, m := range t.Migrating {
		c.Migrating = append(c.Migrating, canonicalMigration{
			Tenant: tenant, From: m.From, To: m.To, StartedAt: m.StartedAt, HoldDeadlineMs: m.HoldDeadlineMs,
		})
	}
	sort.Slice(c.Migrating, func(i, j int) bool { return c.Migrating[i].Tenant < c.Migrating[j].Tenant })

	return c
}

// fromCanonical rebuilds a Table's maps from the canonical, decoded shape.
func fromCanonical(c canonicalTable) (Table, error) {
	t := Table{
		Version:         c.Version,
		Cells:           make([]Cell, 0, len(c.Cells)),
		Tenants:         make(map[engine.TenantID]CellID, len(c.Tenants)),
		Keys:            make(map[[32]byte]engine.TenantID, len(c.Keys)),
		PublishableKeys: make(map[string]engine.TenantID, len(c.PublishableKeys)),
		Migrating:       make(map[engine.TenantID]Migration, len(c.Migrating)),
	}

	for _, cell := range c.Cells {
		t.Cells = append(t.Cells, Cell{
			ID:        cell.ID,
			Region:    cell.Region,
			Kind:      cell.Kind,
			APIURL:    cell.APIURL,
			RouterURL: cell.RouterURL,
			FeedURL:   cell.FeedURL,
		})
	}
	for _, e := range c.Tenants {
		t.Tenants[e.Tenant] = e.Cell
		if e.Plan != "" {
			if t.Plans == nil {
				t.Plans = make(map[engine.TenantID]string)
			}
			t.Plans[e.Tenant] = e.Plan
		}
		// Either field present makes an override; the missing one reads as 0, which is
		// Unmetered. A table that carries only one of the two is not something this package
		// writes, and taking the half that is there beats dropping an operator's exception.
		if e.RateOrdersPerSecond != nil || e.RateOtherPerSecond != nil {
			if t.RateLimits == nil {
				t.RateLimits = make(map[engine.TenantID]RateLimit)
			}
			var rl RateLimit
			if e.RateOrdersPerSecond != nil {
				rl.OrdersPerSecond = *e.RateOrdersPerSecond
			}
			if e.RateOtherPerSecond != nil {
				rl.OtherPerSecond = *e.RateOtherPerSecond
			}
			t.RateLimits[e.Tenant] = rl
		}
	}
	for _, e := range c.Keys {
		raw, err := hex.DecodeString(e.Hash)
		if err != nil {
			return Table{}, fmt.Errorf("routing: key hash %q is not valid hex: %w", e.Hash, err)
		}
		if len(raw) != 32 {
			return Table{}, fmt.Errorf("routing: key hash %q decodes to %d bytes, want 32", e.Hash, len(raw))
		}
		var hash [32]byte
		copy(hash[:], raw)
		t.Keys[hash] = e.Tenant
	}
	for _, e := range c.PublishableKeys {
		t.PublishableKeys[e.Key] = e.Tenant
	}
	for _, e := range c.Migrating {
		t.Migrating[e.Tenant] = Migration{From: e.From, To: e.To, StartedAt: e.StartedAt, HoldDeadlineMs: e.HoldDeadlineMs}
	}

	return t, nil
}

// Encode returns the canonical bytes for t: deterministic JSON, maps flattened into slices sorted
// by key, key hashes hex encoded. The same Table always encodes to the same bytes, regardless of
// the order its maps were populated in. This is what Sign signs and Verify checks against.
func Encode(t Table) ([]byte, error) {
	b, err := json.Marshal(toCanonical(t))
	if err != nil {
		return nil, fmt.Errorf("routing: encode: %w", err)
	}
	return b, nil
}

// Decode reverses Encode: canonical bytes back to a Table. It does not check a signature; use
// Verify for signed bytes.
func Decode(b []byte) (Table, error) {
	var c canonicalTable
	if err := json.Unmarshal(b, &c); err != nil {
		return Table{}, fmt.Errorf("routing: decode: %w", err)
	}
	return fromCanonical(c)
}
