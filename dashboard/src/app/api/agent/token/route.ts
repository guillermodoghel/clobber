import { NextResponse } from "next/server";
import { grantSandbox } from "@/lib/agentSandbox";
import { GitHubError, devicePoll, identity } from "@/lib/deviceFlow";
import { classifyPoll, sandboxName } from "@/lib/devicePollState";
import { TERMS_DOCUMENTS, acceptedFlag } from "@/lib/terms";
import { API_BASE_URL, FEED_BASE_URL } from "@/lib/types";

// POST /api/agent/token: step two, polled. Body: { device_code, name? }.
//
// While the human has not approved yet this answers 202 with GitHub's own
// error word (authorization_pending, slow_down), because a client that knows
// this grant already knows what to do with those and inventing our own
// vocabulary would only mean it has to learn ours as well. 202 rather than an
// error status: nothing is wrong, the answer is not ready.
//
// Once approved, the whole thing resolves in one shot: the token names a
// GitHub user, that user has an org, and the org gets a sandbox environment
// with an admin key. Polling again after that mints another key on the same
// environment, which is the documented behaviour rather than an accident.
export async function POST(req: Request): Promise<NextResponse> {
  let body: { device_code?: string; name?: string; accept_terms?: unknown };
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "Malformed request." }, { status: 400 });
  }
  const deviceCode = String(body.device_code ?? "").trim();
  if (!deviceCode) {
    return NextResponse.json(
      { error: "device_code is required: start with POST /api/agent/device." },
      { status: 400 },
    );
  }
  const name = sandboxName(body.name);

  let outcome;
  try {
    outcome = await devicePoll(deviceCode);
  } catch (err) {
    const detail = err instanceof GitHubError ? err.message : "Could not check sign in.";
    return NextResponse.json({ error: detail }, { status: 502 });
  }

  if (!outcome.ok) {
    const state = classifyPoll(outcome.error);
    if (state.retry) {
      return NextResponse.json(
        { status: state.code, interval: outcome.interval, message: state.message },
        { status: state.http },
      );
    }
    return NextResponse.json(
      {
        error: outcome.description ?? state.message,
        code: state.code,
        message: state.message,
      },
      { status: state.http },
    );
  }

  let who;
  try {
    who = await identity(outcome.accessToken);
  } catch (err) {
    const detail = err instanceof GitHubError ? err.message : "Could not read the identity.";
    return NextResponse.json({ error: detail }, { status: 502 });
  }

  const granted = await grantSandbox(who, name, acceptedFlag(body.accept_terms));
  if (!granted.ok && granted.code === "terms_not_accepted") {
    // 403 and not 409: this is not a conflict with something the caller holds,
    // it is a thing the caller has not done. The documents travel with the
    // refusal because a program cannot go and look for them.
    return NextResponse.json(
      {
        error: granted.error,
        code: granted.code,
        documents: TERMS_DOCUMENTS,
        message:
          'Read them, then ask again with "accept_terms": true in the body.',
      },
      { status: 403 },
    );
  }
  if (!granted.ok) {
    const has = granted.environments ?? [];
    return NextResponse.json(
      {
        error: granted.error,
        environments: has,
        message: has.length
          ? `Ask again with one of these names to get a key for it: ${has.join(", ")}.`
          : undefined,
      },
      { status: 409 },
    );
  }

  return NextResponse.json({
    environment: granted.environment,
    name: granted.name,
    key: granted.key,
    created: granted.created,
    login: who.login,
    base_url: API_BASE_URL,
    feed_url: FEED_BASE_URL,
    docs: "https://docs.clobberhq.com/llms-full.txt",
    // The key is shown once and stored as a hash, same as every key this
    // product mints. Said here because the caller is a program and this is the
    // only moment it can act on it.
    note: granted.created
      ? "New environment. This key is shown once: store it now."
      : "Existing environment, new key. This key is shown once: store it now.",
  });
}
