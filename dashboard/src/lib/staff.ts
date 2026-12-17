import "server-only";
import type { Session } from "next-auth";

// The staff flag behind the operator screens (MILESTONES M5.4: "internal ops
// screen, part of the dashboard behind a staff flag"). Membership is the
// ADMIN_GITHUB_LOGINS environment variable, a comma separated list of GitHub
// logins, compared case-insensitively. An env var rather than a column: staff
// is operator configuration, not user data, and it must be impossible to grant
// through the dashboard itself.
export function isStaff(session: Session | null | undefined): boolean {
  return isStaffLogin(session?.login);
}

// The same question asked of a bare GitHub login, for the callers that have an
// identity and no session: the device flow an agent runs (lib/agentSandbox.ts)
// is a sign-in without a browser, and therefore without a Session, and the
// answer to "is this the operator" cannot depend on which door they used
// (CLO-249).
export function isStaffLogin(login: string | null | undefined): boolean {
  const wanted = login?.toLowerCase();
  if (!wanted) return false;
  return (process.env.ADMIN_GITHUB_LOGINS ?? "")
    .split(",")
    .map((s) => s.trim().toLowerCase())
    .filter(Boolean)
    .includes(wanted);
}
