// Pure shaping for the Trading panel's command mix (CLO-118): how much of
// the tenant's current rate is place_order against cancel_all against
// everything else. cp.ts's tenantMetrics sums clobber_commands_total across
// kinds for the headline rate; this reads the same counter's kind label
// instead of collapsing it, over the same two-scrape window, so the mix and
// the rate above it are never describing different moments.
//
// Kept apart from cp.ts (server-only) so commandMix.test.ts can drive it
// directly, same split simActivity.ts / overviewActivity.ts use.

export interface KindShare {
  kind: string;
  count: number;
  share: number; // 0..1 of the total counted
}

// Past this many kinds, the rest collapse into one "other" row: the panel is
// a glance, not a full breakdown, and a dozen thin bars reads as noise.
const MAX_ROWS = 4;

// commandMix turns raw per-kind counts (or deltas) into shares. Null means
// nothing was observed in the window (every count zero, or no kinds at
// all), a different fact from "100% one kind": the panel says so rather
// than drawing a mix out of no commands.
export function commandMix(
  counts: { kind: string; count: number }[],
): KindShare[] | null {
  const positive = counts.filter((c) => c.count > 0);
  const total = positive.reduce((sum, c) => sum + c.count, 0);
  if (total <= 0) return null;
  const sorted = [...positive].sort((a, b) => b.count - a.count);
  const head = sorted.slice(0, MAX_ROWS);
  const tail = sorted.slice(MAX_ROWS);
  const rows: KindShare[] = head.map((c) => ({
    kind: c.kind,
    count: c.count,
    share: c.count / total,
  }));
  if (tail.length > 0) {
    const tailCount = tail.reduce((sum, c) => sum + c.count, 0);
    rows.push({ kind: "other", count: tailCount, share: tailCount / total });
  }
  return rows;
}
