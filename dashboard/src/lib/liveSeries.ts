// The Trading panel's own live series (CLO-118): samples the panel collects
// from its own polls while the page stays open, never a claim of history the
// dashboard does not hold. Pure buffer management, no IO, no Date.now() calls
// inside: the caller stamps each sample, so this stays exercised directly by
// liveSeries.test.ts, the same split simActivity.ts / overviewActivity.ts use.

export interface LiveSample {
  t: number; // unix ms, when the panel took this reading
  perSecond: number;
}

// Long enough to draw a line, short enough that it never reads as more
// history than "since you opened this page": at the panel's 30s poll this is
// 15 minutes, and a session left open longer than that keeps only its most
// recent 15 minutes instead of growing forever.
export const MAX_LIVE_SAMPLES = 30;

export function appendSample(
  buffer: LiveSample[],
  sample: LiveSample,
  max: number = MAX_LIVE_SAMPLES,
): LiveSample[] {
  const next = [...buffer, sample];
  return next.length > max ? next.slice(next.length - max) : next;
}

export function toSparklinePoints(buffer: LiveSample[]): [number, number][] {
  return buffer.map((s): [number, number] => [s.t, s.perSecond]);
}
