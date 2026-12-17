// The admin's live throughput (LiveThroughput): a rate taken between the
// tile's own polls of a lifetime counter, never between two scrapes 800 ms
// apart. Pure buffer management, no IO and no clock: the caller stamps every
// reading, the same split liveSeries.ts uses, so liveRate.test.ts drives it
// directly.

export interface CounterReading {
  t: number; // unix ms, stamped by the server right after the scrape
  total: number; // the counter's lifetime value at t
}

// How far back the headline rate looks. Long enough that a burst every few
// seconds reads as the steady rate it is, short enough to still be "now".
export const RATE_WINDOW_MS = 10_000;

// How much the tile keeps: five minutes of readings at its 2.5 s poll.
export const MAX_READINGS = 120;

// appendReading adds a reading and keeps the buffer bounded. A counter that
// went backwards was reset (a cell restart): the readings before it describe
// a different counter, so the buffer starts over from the new one.
export function appendReading(
  buffer: CounterReading[],
  r: CounterReading,
  max: number = MAX_READINGS,
): CounterReading[] {
  const last = buffer[buffer.length - 1];
  if (last && (r.total < last.total || r.t <= last.t)) {
    return r.total < last.total ? [r] : buffer;
  }
  const next = [...buffer, r];
  return next.length > max ? next.slice(next.length - max) : next;
}

// rateAt is the rate over the window that ends at buffer[end]: from the
// oldest reading still inside the window (or the one just before it, when
// none is) to that one. Null until two readings exist.
export function rateAt(
  buffer: CounterReading[],
  end: number = buffer.length - 1,
  windowMs: number = RATE_WINDOW_MS,
): number | null {
  if (end < 1 || end >= buffer.length) return null;
  const last = buffer[end];
  let start = end - 1;
  while (start > 0 && last.t - buffer[start - 1].t <= windowMs) start--;
  const first = buffer[start];
  const dt = (last.t - first.t) / 1000;
  return dt > 0 ? Math.max(0, (last.total - first.total) / dt) : null;
}

// ratePoints is the sparkline: the windowed rate at every reading that has
// one, so the line is as smooth as the headline and never plots a single
// interval's burst.
export function ratePoints(
  buffer: CounterReading[],
  windowMs: number = RATE_WINDOW_MS,
): [number, number][] {
  const out: [number, number][] = [];
  for (let i = 1; i < buffer.length; i++) {
    const r = rateAt(buffer, i, windowMs);
    if (r !== null) out.push([buffer[i].t, r]);
  }
  return out;
}
