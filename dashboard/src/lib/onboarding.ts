// The three questions a new account answers on the way to the console, and
// the one table that holds the answers (CLO-256).
//
// Why these three: the sandbox is free and self-serve, so the only thing we
// ever learn about who arrived is what we ask on the way in. What they are
// building says which market this product is actually finding, when they would
// go to production says whether it is a conversation or a bookmark, and how
// they got here says which channel did the work. Anything past that is a form
// people close.
//
// Skipping is a link, not a trap: a person who came to read code should be one
// click from the console. The row is written either way, so "arrived and said
// nothing" is a fact we hold rather than a gap.
//
// No "server-only" import here, for members.ts's reason: this module never
// opens a connection, it builds SQL and reads answers against a postgres.Sql
// the caller already holds. That keeps it importable by `node --test`, which
// is where the questions, the validation and the migration are pinned.

import type postgres from "postgres";

export interface OnboardingQuestion {
  // The form field name, and the column it lands in.
  id: "building" | "timeline" | "source";
  prompt: string;
  options: { value: string; label: string }[];
}

export const ONBOARDING_QUESTIONS: OnboardingQuestion[] = [
  {
    id: "building",
    prompt: "What are you building?",
    options: [
      { value: "prediction", label: "Prediction markets" },
      { value: "exchange", label: "An exchange or trading app" },
      { value: "ingame", label: "An in-game or virtual economy" },
      { value: "marketplace", label: "A marketplace or auctions" },
      { value: "looking", label: "Still looking around" },
    ],
  },
  {
    id: "timeline",
    prompt: "When would this go to production?",
    options: [
      { value: "now", label: "Right away" },
      { value: "months", label: "In a few months" },
      { value: "exploring", label: "Just exploring" },
    ],
  },
  {
    id: "source",
    prompt: "How did you get here?",
    options: [
      { value: "search", label: "Search or the docs" },
      { value: "x", label: "X" },
      { value: "agent", label: "An agent or an LLM told me" },
      { value: "referral", label: "Somebody sent me" },
      { value: "other", label: "Somewhere else" },
    ],
  },
];

// How a row got there. `answered` and `skipped` are the two doors this flow
// has; `before` is every account that existed when the table did not, written
// by the migration so nobody who already has a sandbox is asked to introduce
// themselves.
export type OnboardingStatus = "answered" | "skipped" | "before";

export interface OnboardingAnswers {
  building: string | null;
  timeline: string | null;
  source: string | null;
}

// readAnswers takes what the form posted and keeps only values this file
// offers. An unknown value is dropped rather than refused: the answers are
// market research, and failing a sign-up over a hand-edited radio button would
// trade a customer for a data point that does not exist either way.
export function readAnswers(
  posted: Record<string, string | undefined>,
): OnboardingAnswers {
  const answers: OnboardingAnswers = { building: null, timeline: null, source: null };
  for (const q of ONBOARDING_QUESTIONS) {
    const value = posted[q.id]?.trim();
    if (value && q.options.some((o) => o.value === value)) {
      answers[q.id] = value;
    }
  }
  return answers;
}

// answeredAnything is what separates the two doors: a submit that carries no
// recognised answer is a skip, whichever button was pressed.
export function answeredAnything(answers: OnboardingAnswers): boolean {
  return Boolean(answers.building || answers.timeline || answers.source);
}

// onboardingMigrationSQL is the migration schema.ts runs, in order. Additive,
// and the backfill is the load-bearing statement: every user that exists when
// this runs is marked `before`, so the questions only ever meet an account
// created after them.
export function onboardingMigrationSQL(): string[] {
  return [
    `create table if not exists onboarding (
      user_id bigint primary key references users (id),
      status text not null,
      building text,
      timeline text,
      source text,
      created_at timestamptz not null default now()
    )`,
    `insert into onboarding (user_id, status)
       select id, 'before' from users
       on conflict (user_id) do nothing`,
  ];
}

// hasOnboarded answers whether this user has already been through the door,
// whichever way they left it: answered, skipped, or an account that predates
// the questions. One row, written once, is the whole state of this flow.
export async function hasOnboarded(
  sql: postgres.Sql,
  userId: number,
): Promise<boolean> {
  const [row] = await sql<{ user_id: number }[]>`
    select user_id from onboarding where user_id = ${userId}
  `;
  return Boolean(row);
}

// recordOnboarding writes that row. "on conflict do nothing" because the first
// pass through the door is the true one: a double submit, or a second tab,
// must not overwrite an answer with a skip.
export async function recordOnboarding(
  sql: postgres.Sql,
  userId: number,
  status: OnboardingStatus,
  answers: OnboardingAnswers,
): Promise<void> {
  await sql`
    insert into onboarding (user_id, status, building, timeline, source)
    values (${userId}, ${status}, ${answers.building}, ${answers.timeline}, ${answers.source})
    on conflict (user_id) do nothing
  `;
}
