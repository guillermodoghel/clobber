// What a poll's answer means, apart from the call that produced it.
//
// The device grant has four unhappy answers and they split in two: two say
// "not yet, ask again" and two say "this code is dead, start over". Getting
// that split wrong is the one bug in this flow that a caller cannot work
// around: a client told to keep polling an expired code polls until it gives
// up, and a client told to start over on authorization_pending restarts the
// flow every few seconds and asks its human to type a new code each time.
//
// It lives here, apart from deviceFlow.ts, for the reason quota.ts lives apart
// from provision.ts: that file is "server-only" and unreachable from
// `node --test`, and a rule nobody can test is a rule that drifts.

export interface PollState {
  // The HTTP status the route answers. 202 for "not ready": nothing is wrong,
  // the answer does not exist yet.
  http: 202 | 400;
  code: string;
  message: string;
  retry: boolean;
}

const PENDING = "authorization_pending";
const SLOW_DOWN = "slow_down";

export function classifyPoll(error: string): PollState {
  if (error === PENDING) {
    return {
      http: 202,
      code: PENDING,
      message: "Nobody has approved the code yet. Keep polling.",
      retry: true,
    };
  }
  if (error === SLOW_DOWN) {
    return {
      http: 202,
      code: SLOW_DOWN,
      message: "Polling too fast: wait the interval this answer names.",
      retry: true,
    };
  }
  if (error === "expired_token") {
    return {
      http: 400,
      code: error,
      message: "The code expired. Start again with POST /api/agent/device.",
      retry: false,
    };
  }
  if (error === "access_denied") {
    return {
      http: 400,
      code: error,
      message: "The request was declined in the browser.",
      retry: false,
    };
  }
  // Anything else GitHub invents, including an incorrect device code, is final
  // here. Guessing that an unknown word means "keep trying" is how a client
  // ends up in a loop nobody wrote.
  return {
    http: 400,
    code: error || "unknown_error",
    message: "Sign in failed. Start again with POST /api/agent/device.",
    retry: false,
  };
}

export const DEFAULT_NAME = "agent-sandbox";
const MAX_NAME = 64;

// sandboxName is what decides whether a second run lands on the environment
// the first one made: same name, same environment. Trimmed and bounded here so
// that "agent-sandbox", " agent-sandbox " and an empty field all mean the one
// environment rather than three.
export function sandboxName(raw: unknown): string {
  const text = typeof raw === "string" ? raw.trim() : "";
  if (!text) return DEFAULT_NAME;
  return text.slice(0, MAX_NAME);
}
