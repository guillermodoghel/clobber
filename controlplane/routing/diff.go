package routing

import (
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/clobberhq/clobber/engine"
)

// Diff compares old and new and returns one line per cell, tenant, key, publishable key or
// migration that was added, removed or moved (present in both but with a different value). Lines
// are grouped by entity kind, then sorted within each kind by the entity's key, so Diff is
// deterministic and safe to write straight into a log. An unchanged entry produces no line.
func Diff(old, new Table) []string {
	var lines []string
	lines = append(lines, diffCells(old.Cells, new.Cells)...)
	lines = append(lines, diffTenants(old.Tenants, new.Tenants)...)
	lines = append(lines, diffKeys(old.Keys, new.Keys)...)
	lines = append(lines, diffPublishableKeys(old.PublishableKeys, new.PublishableKeys)...)
	lines = append(lines, diffMigrations(old.Migrating, new.Migrating)...)
	return lines
}

func diffCells(old, new []Cell) []string {
	oc := make(map[CellID]Cell, len(old))
	for _, c := range old {
		oc[c.ID] = c
	}
	nc := make(map[CellID]Cell, len(new))
	for _, c := range new {
		nc[c.ID] = c
	}

	var lines []string
	for _, id := range unionCellIDs(oc, nc) {
		o, oOk := oc[id]
		n, nOk := nc[id]
		switch {
		case !oOk && nOk:
			lines = append(lines, fmt.Sprintf("cell %s: added (region=%s kind=%s)", id, n.Region, n.Kind))
		case oOk && !nOk:
			lines = append(lines, fmt.Sprintf("cell %s: removed", id))
		case oOk && nOk && o != n:
			lines = append(lines, fmt.Sprintf(
				"cell %s: moved (region %s -> %s, kind %s -> %s, api_url %s -> %s, router_url %s -> %s, feed_url %s -> %s)",
				id, o.Region, n.Region, o.Kind, n.Kind, o.APIURL, n.APIURL, o.RouterURL, n.RouterURL, o.FeedURL, n.FeedURL))
		}
	}
	return lines
}

func unionCellIDs(a, b map[CellID]Cell) []CellID {
	seen := make(map[CellID]bool, len(a)+len(b))
	var ids []CellID
	for id := range a {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for id := range b {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func diffTenants(old, new map[engine.TenantID]CellID) []string {
	var lines []string
	for _, tenant := range unionTenantIDs(old, new) {
		o, oOk := old[tenant]
		n, nOk := new[tenant]
		switch {
		case !oOk && nOk:
			lines = append(lines, fmt.Sprintf("tenant %s: added -> cell %s", tenant, n))
		case oOk && !nOk:
			lines = append(lines, fmt.Sprintf("tenant %s: removed (was cell %s)", tenant, o))
		case oOk && nOk && o != n:
			lines = append(lines, fmt.Sprintf("tenant %s: moved cell %s -> %s", tenant, o, n))
		}
	}
	return lines
}

func unionTenantIDs[V any](a, b map[engine.TenantID]V) []engine.TenantID {
	seen := make(map[engine.TenantID]bool, len(a)+len(b))
	var ids []engine.TenantID
	for id := range a {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for id := range b {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func diffKeys(old, new map[[32]byte]engine.TenantID) []string {
	oh := make(map[string]engine.TenantID, len(old))
	for hash, tenant := range old {
		oh[hex.EncodeToString(hash[:])] = tenant
	}
	nh := make(map[string]engine.TenantID, len(new))
	for hash, tenant := range new {
		nh[hex.EncodeToString(hash[:])] = tenant
	}

	var lines []string
	for _, hash := range unionStringKeys(oh, nh) {
		o, oOk := oh[hash]
		n, nOk := nh[hash]
		switch {
		case !oOk && nOk:
			lines = append(lines, fmt.Sprintf("key %s: added -> tenant %s", hash, n))
		case oOk && !nOk:
			lines = append(lines, fmt.Sprintf("key %s: removed (was tenant %s)", hash, o))
		case oOk && nOk && o != n:
			lines = append(lines, fmt.Sprintf("key %s: moved tenant %s -> %s", hash, o, n))
		}
	}
	return lines
}

func diffPublishableKeys(old, new map[string]engine.TenantID) []string {
	var lines []string
	for _, key := range unionStringKeys(old, new) {
		o, oOk := old[key]
		n, nOk := new[key]
		switch {
		case !oOk && nOk:
			lines = append(lines, fmt.Sprintf("publishable_key %s: added -> tenant %s", key, n))
		case oOk && !nOk:
			lines = append(lines, fmt.Sprintf("publishable_key %s: removed (was tenant %s)", key, o))
		case oOk && nOk && o != n:
			lines = append(lines, fmt.Sprintf("publishable_key %s: moved tenant %s -> %s", key, o, n))
		}
	}
	return lines
}

func unionStringKeys[V any](a, b map[string]V) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var keys []string
	for k := range a {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for k := range b {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func diffMigrations(old, new map[engine.TenantID]Migration) []string {
	var lines []string
	for _, tenant := range unionTenantIDs(old, new) {
		o, oOk := old[tenant]
		n, nOk := new[tenant]
		switch {
		case !oOk && nOk:
			lines = append(lines, fmt.Sprintf("migration %s: added %s -> %s (started_at=%s)", tenant, n.From, n.To, n.StartedAt))
		case oOk && !nOk:
			lines = append(lines, fmt.Sprintf("migration %s: removed (was %s -> %s)", tenant, o.From, o.To))
		case oOk && nOk && o != n:
			lines = append(lines, fmt.Sprintf("migration %s: moved (%s -> %s, started_at=%s) -> (%s -> %s, started_at=%s)",
				tenant, o.From, o.To, o.StartedAt, n.From, n.To, n.StartedAt))
		}
	}
	return lines
}
