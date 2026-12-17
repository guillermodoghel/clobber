// Pure parsing off the cell's Prometheus text exposition (gateway's
// /metrics), split out of cp.ts because cp.ts guards itself with
// "server-only" and this needs to be exercised directly by
// promMetrics.test.ts (house style: pure logic lives apart from the fetch
// that feeds it, the same split cp.ts / cp-client.ts already uses).
//
// parseMetricByKind reads a counter labelled by both tenant and kind
// (clobber_commands_total{tenant="...",kind="place_order"} and friends) and
// sums each kind's lines separately, the same anchoring cp.ts's own
// parseMetric uses for its tenant-only sum: the closing quote after tenant
// is part of the match, so tenant "ten_a" never picks up tenant "ten_abc".

export interface KindCount {
  kind: string;
  count: number;
}

export function parseMetricByKind(
  text: string,
  name: string,
  tenant: string,
): KindCount[] {
  const prefix = `${name}{tenant="${tenant}"`;
  const totals = new Map<string, number>();
  for (const line of text.split("\n")) {
    if (!line.startsWith(prefix)) continue;
    const next = line[prefix.length];
    if (next !== "}" && next !== ",") continue;
    const braceEnd = line.indexOf("}");
    if (braceEnd < 0) continue;
    const labels = line.slice(prefix.length, braceEnd);
    const kindMatch = labels.match(/,kind="([^"]*)"/);
    const kind = kindMatch ? kindMatch[1] : "unlabelled";
    const space = line.lastIndexOf(" ");
    if (space < 0) continue;
    const v = Number(line.slice(space + 1));
    if (Number.isNaN(v)) continue;
    totals.set(kind, (totals.get(kind) ?? 0) + v);
  }
  return [...totals.entries()].map(([kind, count]) => ({ kind, count }));
}
