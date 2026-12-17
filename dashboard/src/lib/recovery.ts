// The recovery point arithmetic, kept free of imports on purpose (like limits.ts and
// halts.ts) so recovery.test.ts can exercise it directly under node --test: the moment this
// file imports @/lib/newrelic it inherits server-only and the path alias, and neither survives
// outside Next.
//
// Reading is the structural shape of newrelic.ts's MetricReading, not the type itself, for the
// same reason.
export interface Reading {
  value: number;
  windowS: number;
}

// Seconds at the scale this page reads them: a shipping lag is single digit seconds and a
// stalled one is minutes, and neither wants three decimals.
export function formatSeconds(v: number): string {
  return v >= 10 ? `${Math.round(v)} s` : `${v.toFixed(1)} s`;
}

// The recovery point: how far the off-site copy is behind the journal, in the two units a
// reader needs. Both the surface row and the page's tile read this one function, so they
// cannot end up saying different things about the same lag.
//
// Commands come from clobber_ship_lag_commands, the peak since the last scrape, and fall back
// to subtracting the two watermarks when that series is absent (a cell whose shipper has not
// uploaded yet in this epoch, or a build older than 2026-08-30). `peak` says which one the
// number is, because "the widest it got in half an hour" and "right now" are different claims
// and the copy has to make the difference.
//
// Seconds are that lag over the rate journal_seq itself moved across the window. A lag of
// thirty commands means nothing on its own: it is five seconds of writing on a cell doing six
// commands a second and fifty milliseconds on one doing six hundred. Absent, not zero, when
// the cell wrote nothing in the window, since dividing by that rate would be a division by
// zero dressed up as an answer.
export interface RecoveryPoint {
  commands: number;
  seconds: number | null;
  peak: boolean;
  windowS: number;
}

export function recoveryPoint(m: Record<string, Reading | undefined>): RecoveryPoint | null {
  const journal = m.journal_seq;
  const peak = m.ship_lag_commands;
  const shipped = m.shipped_seq;

  let commands: number | null = null;
  let isPeak = false;
  if (peak) {
    commands = Math.round(peak.value);
    isPeak = true;
  } else if (journal && shipped) {
    commands = Math.round(journal.value - shipped.value);
  }
  if (commands === null || commands < 0) return null;

  const windowS = peak?.windowS ?? journal?.windowS ?? 0;
  let seconds: number | null = null;
  const first = m.journal_seq_first;
  if (journal && first && journal.windowS > 0) {
    const rate = (journal.value - first.value) / journal.windowS;
    if (rate > 0) seconds = commands / rate;
  }
  return { commands, seconds, peak: isPeak, windowS };
}
