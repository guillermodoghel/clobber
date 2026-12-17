// The record that somebody accepted the Terms (CLO-260).
//
// Two things already said it and neither is evidence: the sign in page carries
// "By signing in you accept the Terms of Service and the Acceptable Use
// Policy" (CLO-256), and the Terms themselves are accepted "by creating an
// account, by signing an order form that references them, or by using the
// Service". Both are true. Neither names a person, a moment and a version,
// which is the only thing worth having the day it matters.
//
// So a row: who, which version, which door, when. It is written where a
// sandbox is minted self serve, the two doors that exist (the welcome screen a
// person sees, and the device flow a program drives), and nowhere else. The
// operator paths do not pass through here because the operator is not a
// stranger accepting anything.
//
// No "server-only" import, for onboarding.ts's reason: this builds SQL and
// reads rows against a postgres.Sql the caller already holds, so `node --test`
// can pin the version, the migration and the refusal.

import type postgres from "postgres";

// The version accepted, which is the effective date the published documents
// carry. site/render_legal.py holds EFFECTIVE and stamps it on every page of
// the set; this string has to move when that one does, and the column exists
// so that the day it moves, everybody's acceptance is a row against the old
// version rather than a fact nobody can date.
export const TERMS_VERSION = "2026-09-15";

// The two documents that bind somebody using a free sandbox. The rest of the
// set (SLA, DPA, subprocessors, security) is linked from them and applies to
// customers with a contract, so naming all seven at a person who wants a test
// key would be noise pretending to be rigour.
export const TERMS_DOCUMENTS = [
  { name: "Terms of Service", url: "https://clobberhq.com/legal/terms/" },
  {
    name: "Acceptable Use Policy",
    url: "https://clobberhq.com/legal/acceptable-use/",
  },
] as const;

// Which door the acceptance came through. "welcome" is the checkbox on the
// sign-up screen; "device" is a program that sent accept_terms on behalf of
// the human who had just approved its device code in a browser.
export type AcceptanceSource = "welcome" | "device";

// The sentence the refusal says, in both doors, so a person and a program are
// told the same thing about the same documents.
export function termsRefusal(): string {
  const named = TERMS_DOCUMENTS.map((d) => `${d.name} (${d.url})`).join(" and the ");
  return `Accept the ${named} first.`;
}

// The contracting party, named by the person accepting (CLO T14). The Terms are
// offered to entities acting for business purposes and not to consumers, and a
// sign up that goes through GitHub can be anybody, so the two facts that keep
// that true are collected at the moment of acceptance: who is contracting, and
// an explicit statement that they are not accepting as a consumer.
//
// A sole trader is an entity here: the field takes the name they trade under.
// The limit is a column guard, not a policy.
export const LEGAL_ENTITY_MAX = 200;

// legalEntityFrom trims and refuses what is not a name. Whitespace only is the
// shape a required field actually arrives in when somebody tabs past it.
export function legalEntityFrom(
  posted: Record<string, string | undefined>,
): string | null {
  const raw = (posted.legal_entity ?? "").trim();
  if (raw.length === 0 || raw.length > LEGAL_ENTITY_MAX) return null;
  return raw;
}

// confirmedNotConsumer reads its own checkbox, the same way acceptedCheckbox
// does: a tick that is not there is not posted, and only our own value counts.
export function confirmedNotConsumer(
  posted: Record<string, string | undefined>,
): boolean {
  return posted.not_consumer === "1";
}

export function entityRefusal(): string {
  return "Name the legal entity that is contracting. The Service is offered to businesses.";
}

export function consumerRefusal(): string {
  return "Confirm that you are not accepting as a consumer.";
}

// acceptedCheckbox reads the form field. A checkbox that is not ticked is not
// posted at all, so anything other than the value we put in the input is a no:
// the refusal lives on the server, and the label is only where it is explained.
export function acceptedCheckbox(posted: Record<string, string | undefined>): boolean {
  return posted.accept_terms === "1";
}

// acceptedFlag reads the device flow's body. Only a real JSON true counts: a
// string "true", a 1, or the field missing are all "did not accept", because
// the one thing this row is for is being unambiguous later.
export function acceptedFlag(value: unknown): boolean {
  return value === true;
}

export function termsMigrationSQL(): string[] {
  return [
    `create table if not exists terms_acceptances (
      user_id bigint not null references users (id),
      version text not null,
      source text not null,
      accepted_at timestamptz not null default now(),
      primary key (user_id, version)
    )`,
  ];
}

// The contracting party, added on 2026-09-15 with the entities only rule in the
// Terms. Nullable on purpose: the acceptances already recorded were made before
// the question existed, and inventing an entity name for them would be the one
// thing this table must never contain. The device door records an acceptance
// without one too, and an environment reaching production goes through the
// verification in section 2.3 regardless, which is where the entity is really
// established.
export function legalEntityMigrationSQL(): string[] {
  return [
    `alter table orgs add column if not exists legal_entity text`,
    `alter table terms_acceptances add column if not exists legal_entity text`,
    `alter table terms_acceptances add column if not exists not_consumer boolean not null default false`,
  ];
}

// hasAccepted is asked before a sandbox is minted, and it asks about THIS
// version: an acceptance of an older set of documents is a fact we keep and
// not an answer to today's question.
export async function hasAccepted(
  sql: postgres.Sql,
  userId: number,
  version: string = TERMS_VERSION,
): Promise<boolean> {
  const [row] = await sql<{ user_id: number }[]>`
    select user_id from terms_acceptances
    where user_id = ${userId} and version = ${version}
  `;
  return Boolean(row);
}

// recordAcceptance writes it. "on conflict do nothing" so the FIRST acceptance
// keeps its timestamp and its door: a second tab, a re-run of an agent's setup
// or a back button must not move the moment somebody agreed.
export async function recordAcceptance(
  sql: postgres.Sql,
  userId: number,
  source: AcceptanceSource,
  version: string = TERMS_VERSION,
  declared?: { legalEntity: string; notConsumer: boolean },
): Promise<void> {
  await sql`
    insert into terms_acceptances (user_id, version, source, legal_entity, not_consumer)
    values (${userId}, ${version}, ${source}, ${declared?.legalEntity ?? null},
            ${declared?.notConsumer ?? false})
    on conflict (user_id, version) do nothing
  `;
}

// The org carries the name it is contracting under, because that is a fact
// about the org and not about one acceptance. Written next to the acceptance,
// in the same call, so the two cannot disagree about who signed.
export async function recordLegalEntity(
  sql: postgres.Sql,
  orgId: number,
  legalEntity: string,
): Promise<void> {
  await sql`update orgs set legal_entity = ${legalEntity} where id = ${orgId}`;
}
