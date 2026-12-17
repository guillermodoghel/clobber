// GitHub's RFC 9207 issuer parameter on the OAuth callback, and the one
// question worth asking about it: did this authorization response come from
// GitHub?
//
// The history, because it has now cost two outages. next-auth 5.0.0-beta.29
// hands oauth4webapi an authorization server whose issuer is whatever the
// provider config names, falling back to a placeholder, and oauth4webapi
// refuses any response whose `iss` is not that exact string:
//
//     if (iss && iss !== as.issuer) throw 'unexpected "iss" ... value'
//
// GitHub started sending the parameter (2026-08-25, CLO-247's first half),
// every sign-in broke against the placeholder, and the fix pinned
// "https://github.com". GitHub actually sends "https://github.com/login/oauth",
// so sign-in stayed broken and nobody saw it for 17 days: the JWT sessions
// already issued kept working, and the only sign-in anything tests is the e2e
// credentials provider, which never touches this path.
//
// Pinning a second exact string would leave the same trap armed, so the check
// moves here and asks what the parameter is actually for. RFC 9207 defends
// against an IdP mix-up, which needs two authorization servers to mix up; this
// dashboard has exactly one, and the state and PKCE cookies (both checked, and
// both in the request that follows this one) are what stand between a stranger
// and a session. So anything GitHub issued passes, by ORIGIN rather than by
// exact string, and the route drops the parameter before @auth/core can
// compare it. Anything else keeps its `iss` and is refused as it was before.
//
// Pure on purpose, imported by the route and by `node --test`: this is the
// rule, and a rule nobody can test is a rule that drifts (lib/quota.ts).

// The origin every GitHub issuer has. Not a full URL: the path has moved once
// already, and the path is not what identifies the issuer.
export const GITHUB_ISSUER_ORIGIN = "https://github.com";

// What GitHub is sending as of 2026-09-11, kept so the route can say in the
// log when that changes again. Not a gate: nothing refuses a different path.
export const GITHUB_ISS_ON_RECORD = "https://github.com/login/oauth";

// The two paths the door knows, and the mark it leaves on a refusal.
//
// The mark exists because next-auth answers every server-side failure with the
// same error=Configuration page: from outside, "this one callback carried a
// foreign issuer" and "every sign-in is broken" are the same three hundred and
// two. Making them different is what lets a deploy assert that the door is
// open (CLO-248, make verify-dashboard-signin), which is the check CLO-247
// did not have. The probe compares these strings literally, so changing one
// changes the Makefile.
export const GITHUB_CALLBACK_PATH = "/api/auth/callback/github";
export const AUTH_ERROR_PATH = "/api/auth/error";
export const ISS_REJECTED_PARAM = "iss";
export const ISS_REJECTED_VALUE = "rejected";

// isGitHubIssuer answers whether this `iss` is one GitHub could have issued:
// the origin, then nothing or the start of a path, query or fragment, so
// "https://github.com.evil.example" and "https://github.com@evil.example" are
// not GitHub and "https://github.com/login/oauth" is.
//
// Compared as text rather than with `new URL`, for two reasons that point the
// same way. The value arrives from a stranger, and text comparison has no
// parser quirks to be clever about (a URL parse would fold case and backslashes
// into something that reads as GitHub); and scripts/egress-check.mjs counts
// every `new URL` in src/ as a network call site that must resolve to a
// documented door, which this one is not. Anything this refuses keeps its
// `iss` and is refused downstream, so failing closed on an odd string costs a
// sign-in retry and nothing else.
export function isGitHubIssuer(iss: string | null | undefined): boolean {
  if (!iss || !iss.startsWith(GITHUB_ISSUER_ORIGIN)) return false;
  const rest = iss.slice(GITHUB_ISSUER_ORIGIN.length);
  return rest === "" || rest[0] === "/" || rest[0] === "?" || rest[0] === "#";
}
