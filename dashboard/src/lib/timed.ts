import "server-only";

// Which door took how long, in the function's own log.
//
// Every read on the operator screens carries a ceiling: fetch has
// AbortSignal.timeout, Postgres has withDeadline (lib/deadline.ts). CLO-271 put
// those ceilings in and /dashboard/admin kept dying at its maxDuration anyway,
// which means a ceiling that does not hold. A bound that fails leaves no trace
// by itself: the platform log says "Task timed out after 60 seconds" and
// nothing at all about which await the function was sitting in.
//
// This says it. One line per door as it answers, with its duration, so a
// timed-out request is read by what is MISSING: the door with no line is the
// one that never came back, and the door with a line longer than its own
// ceiling is the one whose ceiling is a lie.
export async function timed<T>(what: string, work: () => Promise<T>): Promise<T> {
  const started = Date.now();
  try {
    const value = await work();
    console.log(`[timing] ${what} ok ${Date.now() - started}ms`);
    return value;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    console.log(`[timing] ${what} failed ${Date.now() - started}ms: ${detail}`);
    throw err;
  }
}
