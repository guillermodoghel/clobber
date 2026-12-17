// The per-org environment quota (CLO-102).
//
// Signing in mints a personal org whose owner is an admin, and creating an
// environment provisions a real tenant on a real cell that other tenants
// share. Nothing else bounds how many a single account can take: the engine's
// per tenant caps bound one tenant's blast radius and explicitly not the count
// of tenants (docs/KNOWN-ISSUES.md 2), so this is the only place the answer to
// "how many can one stranger take" is written down.
//
// The decision and the wording live here, apart from provision.ts, for the
// reason members.ts keeps orgMembersMigrationSQL: provision.ts is server-only
// and cannot be imported by `node --test`, and a rule nobody can test is a rule
// that drifts.
//
// Who the cap does NOT apply to (CLO-246): staff, the GitHub logins in
// ADMIN_GITHUB_LOGINS (lib/staff.ts). A stranger is the whole reason there is a
// number here, and an operator is not one, so the self-serve create path passes
// provision.ts's bypassQuota for them exactly as the direct-provisioning and
// invite-claim paths already did. Raising the number for one customer org is
// still an UPDATE on this column, which is why it is a column.

// DEFAULT_MAX_ENVIRONMENTS is what a new org gets, and it is the column's
// default rather than a constant read at runtime: the number has to be
// raisable per org with an UPDATE, not a deploy.
//
// Three, because it holds a sandbox, a staging and a spare, and because anyone
// who wants a fourth is someone worth talking to before they get it.
export const DEFAULT_MAX_ENVIRONMENTS = 3;

// orgEnvironmentQuotaMigrationSQL is the migration schema.ts runs. Additive and
// idempotent: existing orgs get the default, which is above what almost all of
// them already hold, so nobody wakes up over their cap. An org that IS already
// over it keeps everything it has and simply cannot add more, which is the same
// rule engine.SetLimits follows for the caps it owns.
export function orgEnvironmentQuotaMigrationSQL(): string[] {
  return [
    `alter table orgs add column if not exists max_environments int not null default ${DEFAULT_MAX_ENVIRONMENTS}`,
  ];
}

// isOverQuota answers whether one more environment is allowed. A cap of zero or
// less means no limit, matching engine.Limits.Unlimited so the two ideas of "a
// cap" in this product cannot mean opposite things at zero.
export function isOverQuota(count: number, cap: number): boolean {
  if (cap <= 0) return false;
  return count >= cap;
}

// quotaMessage is what the refusal says. It names the number, because a limit a
// user cannot see is a bug report, and it names both ways out.
export function quotaMessage(cap: number): string {
  return (
    `This org is at its limit of ${cap} environment${cap === 1 ? "" : "s"}. ` +
    `Delete one you are finished with, or ask for the limit to be raised.`
  );
}
