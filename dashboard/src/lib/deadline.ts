// The bound the database reads never had.
//
// Every fetch in this dashboard carries AbortSignal.timeout, so a door that
// stops answering eventually gives up and the screen says which one. Postgres
// has no equivalent here: postgres.js takes no per query timeout, and a panel
// that reads the database inside a Suspense boundary simply never arrives when
// the answer never comes. No error, no line, just a section that spins until
// the function's maxDuration kills the whole request. That is how
// /dashboard/admin spent 300 seconds saying "Loading environments..."
// (CLO-271).
//
// withDeadline is that missing bound, and ONLY that: it cannot cancel the
// query (nothing on this side can), it stops the SCREEN from waiting on it. The
// query keeps running on its connection, so a caller that gets this rejection
// has learned "the database did not answer in time", not "nothing happened".
export class DeadlineError extends Error {
  constructor(what: string, ms: number) {
    super(`${what} did not answer within ${Math.round(ms / 1000)}s.`);
    this.name = "DeadlineError";
  }
}

export function withDeadline<T>(
  work: Promise<T>,
  ms: number,
  what: string,
): Promise<T> {
  let timer: ReturnType<typeof setTimeout>;
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new DeadlineError(what, ms)), ms);
  });
  // clearTimeout on both outcomes, not unref: an unreffed timer lets the event
  // loop close before the deadline fires, which is a race that never rejects.
  return Promise.race([work, deadline]).finally(() => clearTimeout(timer));
}

// The one number the operator screens use, named once so raising it is a
// decision and not a search. Ten seconds is the same ceiling every fetch in
// cp.ts carries, so no door on these screens waits longer than any other.
export const READ_DEADLINE_MS = 10_000;
