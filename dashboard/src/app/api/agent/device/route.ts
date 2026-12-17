import { NextResponse } from "next/server";
import { GitHubError, deviceStart } from "@/lib/deviceFlow";

// POST /api/agent/device: step one of two. No credential, because the whole
// point is that the caller has none yet.
//
// The answer is the pair a human needs (a URL and a short code they type there)
// plus the pair the program needs (the device code it polls with, and how often
// it may). Print the first, keep the second.
export async function POST(): Promise<NextResponse> {
  try {
    const start = await deviceStart();
    return NextResponse.json({
      verification_uri: start.verification_uri,
      user_code: start.user_code,
      device_code: start.device_code,
      interval: start.interval,
      expires_in: start.expires_in,
      // Said in words, because the caller is a program that has to explain this
      // to a person and should not have to invent the sentence.
      instructions:
        `Open ${start.verification_uri} and enter the code ${start.user_code}. ` +
        `Then poll POST /api/agent/token with {"device_code": "..."} every ` +
        `${start.interval} seconds until it answers a key.`,
    });
  } catch (err) {
    const detail = err instanceof GitHubError ? err.message : "Could not start sign in.";
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}
