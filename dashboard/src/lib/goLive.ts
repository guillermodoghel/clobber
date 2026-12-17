// The request to go live (CLO-262), and the one table that holds it.
//
// Production is not self serve on purpose: a real order book with real money
// is a conversation. What was missing is the door into that conversation from
// inside the console, so somebody who has built on a sandbox had to leave,
// find the landing page and start by explaining who they are, which we already
// know from their session.
//
// Four questions, and every one of them is something the first reply would
// otherwise have to ask for. The answers stay in our own database: the email
// path out of this product goes through a form service that is not in
// site/legal/subprocessors.md, and a second flow sending customer contact
// details to an unlisted subprocessor is exactly the thing this feature exists
// to avoid. The operator screen is the notification.
//
// No "server-only" import, house style (onboarding.ts, terms.ts): this builds
// SQL and validates a posted form against a postgres.Sql the caller holds, so
// `node --test` pins the validation and the migration.

import type postgres from "postgres";

export interface GoLiveChoice {
  id: "volume" | "when";
  prompt: string;
  options: { value: string; label: string }[];
}

export const GO_LIVE_CHOICES: GoLiveChoice[] = [
  {
    id: "volume",
    prompt: "How many orders a day, once it is live?",
    options: [
      { value: "under10k", label: "Under 10,000" },
      { value: "10k-100k", label: "10,000 to 100,000" },
      { value: "100k-1m", label: "100,000 to a million" },
      { value: "over1m", label: "More than a million" },
      { value: "unknown", label: "No idea yet" },
    ],
  },
  {
    id: "when",
    prompt: "When would you want to be live?",
    options: [
      { value: "month", label: "This month" },
      { value: "quarter", label: "This quarter" },
      { value: "year", label: "This year" },
      { value: "exploring", label: "Still exploring" },
    ],
  },
];

export interface GoLiveRequest {
  building: string;
  volume: string | null;
  when: string | null;
  email: string;
  notes: string | null;
}

// Bounded because they are free text from the internet, and long enough that
// nobody has to summarise a market design into a tweet.
const MAX_TEXT = 4000;
const MAX_EMAIL = 320;

export type GoLiveValidation =
  | { ok: true; request: GoLiveRequest }
  | { ok: false; error: string };

// readRequest is the whole validation, and it is deliberately strict about
// exactly two fields: what they are building and where to answer them. An
// unrecognised choice is dropped rather than refused, the way onboarding
// treats its radios: this is the start of a conversation, and losing it over a
// hand edited select would trade the conversation for a clean column.
export function readRequest(
  posted: Record<string, string | undefined>,
): GoLiveValidation {
  const building = (posted.building ?? "").trim();
  if (!building) {
    return { ok: false, error: "Say what you would take live, in a line or two." };
  }
  const email = (posted.email ?? "").trim();
  // Not a validator, a sanity check: anything shaped like an address passes,
  // because the cost of refusing a real one is a lead we never hear from and
  // the cost of accepting a wrong one is one bounced reply.
  if (!/^[^@\s]+@[^@\s]+\.[^@\s]+$/.test(email) || email.length > MAX_EMAIL) {
    return { ok: false, error: "Leave an email address we can answer." };
  }
  const choice = (id: GoLiveChoice["id"]): string | null => {
    const value = posted[id]?.trim();
    const known = GO_LIVE_CHOICES.find((c) => c.id === id);
    return value && known?.options.some((o) => o.value === value) ? value : null;
  };
  const notes = (posted.notes ?? "").trim();
  return {
    ok: true,
    request: {
      building: building.slice(0, MAX_TEXT),
      volume: choice("volume"),
      when: choice("when"),
      email,
      notes: notes ? notes.slice(0, MAX_TEXT) : null,
    },
  };
}

export function goLiveMigrationSQL(): string[] {
  return [
    `create table if not exists production_requests (
      id bigserial primary key,
      user_id bigint not null references users (id),
      org_id bigint references orgs (id),
      building text not null,
      volume text,
      when_live text,
      email text not null,
      notes text,
      answered_at timestamptz,
      created_at timestamptz not null default now()
    )`,
    `create index if not exists production_requests_open
      on production_requests (created_at desc) where answered_at is null`,
  ];
}

export async function recordRequest(
  sql: postgres.Sql,
  userId: number,
  orgId: number | null,
  request: GoLiveRequest,
): Promise<void> {
  await sql`
    insert into production_requests (user_id, org_id, building, volume, when_live, email, notes)
    values (${userId}, ${orgId}, ${request.building}, ${request.volume},
            ${request.when}, ${request.email}, ${request.notes})
  `;
}

export interface GoLiveRow {
  id: number;
  login: string | null;
  building: string;
  volume: string | null;
  when_live: string | null;
  email: string;
  notes: string | null;
  answered_at: string | null;
  created_at: string;
}

export async function listRequests(sql: postgres.Sql): Promise<GoLiveRow[]> {
  return sql<GoLiveRow[]>`
    select r.id, u.login, r.building, r.volume, r.when_live, r.email, r.notes,
           r.answered_at::text, r.created_at::text
    from production_requests r
    join users u on u.id = r.user_id
    order by r.created_at desc
    limit 200
  `;
}

// What the operator's front page shows: a request nobody has answered is the
// only state this feature can fail in, since there is no email going out.
export async function openRequestCount(sql: postgres.Sql): Promise<number> {
  const [row] = await sql<{ count: number }[]>`
    select count(*)::int as count from production_requests where answered_at is null
  `;
  return row?.count ?? 0;
}

// The label a stored value reads as, for the operator screen. An unknown value
// prints itself rather than disappearing: a row that says "10k-100k" is worth
// more than a blank cell.
export function labelFor(id: GoLiveChoice["id"], value: string | null): string {
  if (!value) return "-";
  const choice = GO_LIVE_CHOICES.find((c) => c.id === id);
  return choice?.options.find((o) => o.value === value)?.label ?? value;
}
