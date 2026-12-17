import "server-only";
import type { Session } from "next-auth";
import { db } from "./db";
import { ensureUser } from "./users";
import { createKey } from "./cp";
import { provisionEnvironment } from "./provision";
import { isStaffLogin } from "./staff";
import { hasAccepted, recordAcceptance, termsRefusal } from "./terms";
import type { GitHubIdentity } from "./deviceFlow";
// The name lives with sandboxName, which is what normalises it: two constants
// for one default is the drift this file would otherwise start.
export { DEFAULT_NAME } from "./devicePollState";

// What an approved device flow is worth: one sandbox environment and an admin
// key for it, through the paths that already exist. ensureUser maps the GitHub
// identity to its org (minting the personal org on a first sign in, exactly as
// the browser does), and provisionEnvironment is the one way an environment
// comes to exist, quota included.
//
// A second run returns the SAME environment with a NEW key rather than a
// second environment. An agent that reruns its own setup is the normal case,
// not a new customer, and the quota is three: a fresh environment per run would
// spend a person's allowance in an afternoon and leave two abandoned tenants on
// a shared cell. The answer says which of the two happened, so a caller that
// cares can tell.
//
// The name is how the caller chooses between them: same name, same environment.

const KEY_KIND = "test" as const;

export type GrantResult =
  | {
      ok: true;
      environment: string;
      name: string;
      key: string;
      created: boolean;
    }
  | { ok: false; error: string; environments?: string[]; code?: string };

// ensureUser reads three fields off a session and nothing else. The device
// flow has all three and no session, so this is the shape it hands over:
// a real sign in and an approved device code are the same fact about the same
// person, and giving the second one its own user lookup would be a second
// answer to "who is this" waiting to disagree with the first.
function sessionFor(who: GitHubIdentity): Session {
  return {
    githubId: who.githubId,
    login: who.login,
    user: { email: who.email ?? undefined },
    expires: new Date(Date.now() + 60_000).toISOString(),
  } as Session;
}

function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

// The org's environment names, for a refusal that would otherwise be a wall.
// Names only: this answers "which of mine can I ask for", never anything about
// what is inside one.
async function names(orgId: number): Promise<string[]> {
  try {
    const sql = await db();
    const rows = await sql<{ name: string }[]>`
      select name from environments where org_id = ${orgId} order by created_at asc
    `;
    return rows.map((r) => r.name);
  } catch {
    return [];
  }
}

export async function grantSandbox(
  who: GitHubIdentity,
  name: string,
  acceptTerms: boolean,
): Promise<GrantResult> {
  let orgId: number;
  let userId: number;
  try {
    ({ orgId, userId } = await ensureUser(sessionFor(who)));
  } catch (err) {
    return { ok: false, error: `Could not resolve your account: ${errorMessage(err)}` };
  }

  // The terms, before anything exists to hold them against (CLO-260). A
  // program cannot tick a checkbox, so this door takes the same acceptance as
  // a field, and the row it writes names the person who approved the device
  // code a moment ago in a browser. Somebody who already accepted this version
  // through either door is never asked twice.
  try {
    const sql = await db();
    if (!(await hasAccepted(sql, userId))) {
      if (!acceptTerms) {
        return { ok: false, error: termsRefusal(), code: "terms_not_accepted" };
      }
      await recordAcceptance(sql, userId, "device");
    }
  } catch (err) {
    return {
      ok: false,
      error: `Could not record your acceptance of the terms: ${errorMessage(err)}`,
    };
  }

  let existing: { id: string; cell_tenant_id: string } | undefined;
  try {
    const sql = await db();
    [existing] = await sql<{ id: string; cell_tenant_id: string }[]>`
      select id, cell_tenant_id from environments
      where org_id = ${orgId} and name = ${name}
      order by created_at asc
      limit 1
    `;
  } catch (err) {
    return { ok: false, error: `Could not reach the database: ${errorMessage(err)}` };
  }

  if (existing) {
    try {
      const key = await createKey(existing.cell_tenant_id, "admin", KEY_KIND);
      const sql = await db();
      await sql`
        insert into api_keys (id, environment_id, role, kind)
        values (${key.id}, ${existing.id}, 'admin', ${KEY_KIND})
        on conflict (id) do nothing
      `;
      return {
        ok: true,
        environment: existing.id,
        name,
        key: key.secret,
        created: false,
      };
    } catch (err) {
      return { ok: false, error: `Key not minted: ${errorMessage(err)}` };
    }
  }

  // The last argument is the environment quota bypass (CLO-102). Staff skips
  // it here for the reason it skips it on the self-serve form (CLO-246): the
  // cap bounds what a stranger takes before anybody decides anything, and the
  // operator is who decides, which does not change with the door they came
  // through (CLO-249). Everybody else keeps the cap, and the refusal below
  // names the environments they already hold.
  const made = await provisionEnvironment(
    orgId,
    name,
    null,
    undefined,
    undefined,
    isStaffLogin(who.login),
  );
  if (!made.ok) {
    // A refusal an agent cannot act on is a dead end, and the commonest one
    // here is the environment quota: the caller asked for a name it does not
    // have, the org is full, and nothing in the answer says what it DOES have.
    // So the refusal carries the names. Asking again with one of them mints a
    // key for that environment instead of a fourth one, which is the move the
    // caller wanted and could not see.
    return { ok: false, error: made.error, environments: await names(orgId) };
  }
  if (!made.adminKey) {
    // The environment exists and its key does not, which is the one outcome
    // that cannot be papered over: the caller has nothing to authenticate with
    // and a second run would find the environment and mint one.
    return {
      ok: false,
      error:
        made.keyError ??
        "The environment was created but its key was not. Ask again to mint one.",
    };
  }
  return {
    ok: true,
    environment: made.envId,
    name: made.name,
    key: made.adminKey.secret,
    created: true,
  };
}
