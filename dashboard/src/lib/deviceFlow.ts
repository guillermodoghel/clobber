import "server-only";

// The device authorization grant, which is how a program with no browser gets
// a key: it asks for a code, prints it for its human, and polls while the
// human approves it in a browser somewhere else. The same shape a terminal
// tool uses for its own login, and the reason it is worth the two round trips
// is what it does NOT need: no signup form, no password, no callback URL, no
// state kept anywhere on our side between the two calls.
//
// Identity stays exactly what it already was. The approval comes back as a
// GitHub access token, that token names a GitHub user, and ensureUser maps
// that user to the org it always had. So the environment quota keeps meaning
// something (the scarce thing is a GitHub account, which is what quota.ts
// assumes), the terms are accepted by a person, and there is no second idea of
// who somebody is.
//
// We hold no device codes. GitHub is the state: it minted the code, it knows
// whether it has been approved, and its answer to a poll is the whole truth.
// Anything we stored beside that would be a copy that can disagree.

const DEVICE_CODE_URL = "https://github.com/login/device/code";
const ACCESS_TOKEN_URL = "https://github.com/login/oauth/access_token";
const USER_URL = "https://api.github.com/user";

// Identity only. The device flow mints a credential for a program we do not
// control, so it asks for the least that still answers "who approved this":
// the same two scopes the dashboard's own sign in uses, and nothing that can
// write to anybody's repositories.
const SCOPE = "read:user user:email";

export interface DeviceStart {
  device_code: string;
  user_code: string;
  verification_uri: string;
  expires_in: number;
  interval: number;
}

// The poll's four unhappy answers are GitHub's own words, passed through
// unchanged: a client that knows the grant knows what to do with each, and
// renaming them would only mean it has to learn ours too.
export type PollOutcome =
  | { ok: true; accessToken: string }
  | { ok: false; error: string; description?: string; interval?: number };

export class GitHubError extends Error {}

function appCredentials(): { id: string; secret: string } {
  const id = process.env.AUTH_GITHUB_ID;
  const secret = process.env.AUTH_GITHUB_SECRET;
  if (!id || !secret) {
    throw new GitHubError("The sign in application is not configured here.");
  }
  return { id, secret };
}

async function postForm(url: string, body: Record<string, string>) {
  const res = await fetch(url, {
    method: "POST",
    headers: {
      Accept: "application/json",
      "Content-Type": "application/x-www-form-urlencoded",
    },
    body: new URLSearchParams(body).toString(),
    cache: "no-store",
  });
  const text = await res.text();
  let parsed: Record<string, unknown>;
  try {
    parsed = JSON.parse(text);
  } catch {
    throw new GitHubError(
      `Sign in service answered ${res.status} with something that is not JSON.`,
    );
  }
  return parsed;
}

export async function deviceStart(): Promise<DeviceStart> {
  const { id } = appCredentials();
  const body = await postForm(DEVICE_CODE_URL, { client_id: id, scope: SCOPE });
  if (typeof body.device_code !== "string" || typeof body.user_code !== "string") {
    // The one error worth naming, because it is a setting rather than a bug:
    // an application with the device flow switched off answers here.
    const err = typeof body.error === "string" ? body.error : "unknown_error";
    throw new GitHubError(`Sign in service refused to start the flow: ${err}`);
  }
  return {
    device_code: body.device_code,
    user_code: body.user_code,
    verification_uri:
      typeof body.verification_uri === "string"
        ? body.verification_uri
        : "https://github.com/login/device",
    expires_in: typeof body.expires_in === "number" ? body.expires_in : 900,
    interval: typeof body.interval === "number" ? body.interval : 5,
  };
}

export async function devicePoll(deviceCode: string): Promise<PollOutcome> {
  const { id, secret } = appCredentials();
  const body = await postForm(ACCESS_TOKEN_URL, {
    client_id: id,
    client_secret: secret,
    device_code: deviceCode,
    grant_type: "urn:ietf:params:oauth:grant-type:device_code",
  });
  if (typeof body.access_token === "string") {
    return { ok: true, accessToken: body.access_token };
  }
  return {
    ok: false,
    error: typeof body.error === "string" ? body.error : "unknown_error",
    description:
      typeof body.error_description === "string" ? body.error_description : undefined,
    interval: typeof body.interval === "number" ? body.interval : undefined,
  };
}

export interface GitHubIdentity {
  githubId: string;
  login: string;
  email: string | null;
}

export async function identity(accessToken: string): Promise<GitHubIdentity> {
  const res = await fetch(USER_URL, {
    headers: {
      Accept: "application/vnd.github+json",
      Authorization: `Bearer ${accessToken}`,
      "User-Agent": "clobber-dashboard",
    },
    cache: "no-store",
  });
  if (!res.ok) {
    throw new GitHubError(`Sign in service would not name the user (${res.status}).`);
  }
  const body = (await res.json()) as { id?: number; login?: string; email?: string | null };
  if (typeof body.id !== "number" || !body.login) {
    throw new GitHubError("Sign in service named a user with no id.");
  }
  return {
    githubId: String(body.id),
    login: body.login,
    email: typeof body.email === "string" ? body.email : null,
  };
}
