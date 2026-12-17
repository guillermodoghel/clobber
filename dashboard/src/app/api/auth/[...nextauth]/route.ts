import { NextRequest, NextResponse } from "next/server";
import { handlers } from "@/auth";
import {
  AUTH_ERROR_PATH,
  GITHUB_CALLBACK_PATH,
  GITHUB_ISS_ON_RECORD,
  ISS_REJECTED_PARAM,
  ISS_REJECTED_VALUE,
  isGitHubIssuer,
} from "@/lib/githubIssuer";

// The auth routes, with one decision taken before @auth/core sees the request:
// what to do with GitHub's RFC 9207 `iss` on the OAuth callback. The library
// can only compare it against one exact string, and GitHub has now sent two
// (CLO-247), so the whole decision lives at this door instead. Three outcomes,
// and lib/githubIssuer.ts carries the reasoning:
//
//   no iss            pass through untouched, there is nothing to decide
//   GitHub's iss      drop the parameter and pass through: the state and PKCE
//                     cookies, which are what actually protect this callback,
//                     are checked on the request the handler gets
//   any other iss     refused here, and the refusal says so
//
// The refusal is marked because next-auth answers every server-side failure
// with the same error=Configuration page, so from outside, "the door refused
// this" and "sign-in is broken for everyone" look identical. That is what let
// CLO-247 live for 17 days. The marker is what make verify-dashboard-signin
// reads on every deploy; the two constants are shared with it by name.
//
// Only GET is wrapped: GitHub redirects to a GET, and POST (sign in, sign out,
// the credentials provider) never carries an `iss`.
export async function GET(req: NextRequest): Promise<Response> {
  if (req.nextUrl.pathname !== GITHUB_CALLBACK_PATH) return handlers.GET(req);

  const iss = req.nextUrl.searchParams.get("iss");
  if (iss === null) return handlers.GET(req);

  if (!isGitHubIssuer(iss)) {
    // Either an authorization response that did not come from GitHub, or
    // GitHub moving to an origin this build has never heard of. The second one
    // would break every sign-in, so it is worth a line that names the value.
    console.warn("[auth] refused a callback whose iss is not GitHub's: %s", iss);
    const error = req.nextUrl.clone();
    error.pathname = AUTH_ERROR_PATH;
    error.search = "";
    error.searchParams.set("error", "Configuration");
    error.searchParams.set(ISS_REJECTED_PARAM, ISS_REJECTED_VALUE);
    // The same page @auth/core would have sent this to, and the same status,
    // so a person sees no difference. The extra parameter is for the probe.
    return NextResponse.redirect(error, 302);
  }

  if (iss !== GITHUB_ISS_ON_RECORD) {
    // GitHub moved the value inside its own origin. Sign-in still works, and
    // this line is the evidence that would have found the 2026-08-25 pin in an
    // hour instead of in 17 days.
    console.warn(
      "[auth] github iss is %s, the value on record is %s",
      iss,
      GITHUB_ISS_ON_RECORD,
    );
  }

  const url = req.nextUrl.clone();
  url.searchParams.delete("iss");
  return handlers.GET(
    new NextRequest(url, { method: req.method, headers: req.headers }),
  );
}

export const POST = handlers.POST;
