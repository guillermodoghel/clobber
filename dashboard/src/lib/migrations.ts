// Pure shaping helpers for the migrations screen (W7-D5, docs/BACKLOG.md): the confirmation
// guard the "migrate environment" form and the execute-proposal button both use, halt duration
// formatting, and turning a migration's step rows into a timeline with a duration per step. No
// IO here, so migrations.test.ts exercises this directly, the same split usage.ts uses.

export interface StepRow {
  step: string;
  startedAt: string | null;
  finishedAt: string | null;
  ok: boolean;
  detail: string;
}

export interface TimelineStep {
  step: string;
  ok: boolean;
  detail: string;
  durationMs: number | null;
}

// confirmationMatches: the typed confirmation must equal the environment id exactly, trimmed of
// surrounding whitespace only (a trailing space from a copy-paste should not block the button; a
// wrong id, even by one character, must). An empty envId never matches anything: there is no
// environment to confirm against.
export function confirmationMatches(envId: string, typed: string): boolean {
  return envId.length > 0 && typed.trim() === envId;
}

// formatHaltDuration renders a millisecond count the way the migrations list shows it: whole
// milliseconds under a second, seconds to one decimal under a minute, minutes and seconds past
// that. null/undefined/0 (halt_duration_ms is only filled in once the resume step finishes) reads
// as "-", never "0ms".
export function formatHaltDuration(ms: number | null | undefined): string {
  if (ms == null || ms <= 0) return "-";
  if (ms < 1000) return `${Math.round(ms)}ms`;
  const totalSeconds = ms / 1000;
  if (totalSeconds < 60) return `${totalSeconds.toFixed(1)}s`;
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = Math.round(totalSeconds - minutes * 60);
  return `${minutes}m ${seconds.toString().padStart(2, "0")}s`;
}

// shapeSteps turns the wire's per-step started_at/finished_at pair into a duration, preserving
// the runbook's own order (halt, quiesce, snapshot, merge, hash, flip, resume, evict, done) since
// it does not reorder the input. A step the choreography never reached (an earlier one failed)
// is simply not among the rows the server sends, so it is not in the output either.
export function shapeSteps(steps: StepRow[]): TimelineStep[] {
  return steps.map((s) => {
    let durationMs: number | null = null;
    if (s.startedAt && s.finishedAt) {
      const start = Date.parse(s.startedAt);
      const finish = Date.parse(s.finishedAt);
      if (!Number.isNaN(start) && !Number.isNaN(finish) && finish >= start) {
        durationMs = finish - start;
      }
    }
    return { step: s.step, ok: s.ok, detail: s.detail, durationMs };
  });
}
