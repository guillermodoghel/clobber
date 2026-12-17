"use server";

import { redirect } from "next/navigation";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import {
  answeredAnything,
  readAnswers,
  recordOnboarding,
} from "@/lib/onboarding";
import { orgOf, provisionEnvironment } from "@/lib/provision";
import {
  acceptedCheckbox,
  confirmedNotConsumer,
  consumerRefusal,
  entityRefusal,
  hasAccepted,
  legalEntityFrom,
  recordAcceptance,
  recordLegalEntity,
  termsRefusal,
} from "@/lib/terms";
import type { WelcomeResult } from "@/lib/types";

// The name a first sandbox gets. One word, because it is the only environment
// this org has and the console shows it by name: "sandbox" reads as what it is
// where "My first environment" reads as a placeholder somebody forgot.
const FIRST_SANDBOX_NAME = "sandbox";

function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

// The end of the sign-up: write down who arrived, then hand them a sandbox.
//
// Answering and skipping are the same call, told apart by what came in the
// form: a submit carrying no recognised answer is a skip, which is also what
// the skip link posts. Either way the row is written first, so a provisioning
// failure cannot lose the one thing we learned, and either way the sandbox is
// what the caller leaves with.
export async function finishOnboarding(
  _prev: WelcomeResult | null,
  formData: FormData,
): Promise<WelcomeResult> {
  const session = await auth();
  const who = await orgOf(session);
  if (!who.ok) return { ok: false, error: who.error };

  const posted: Record<string, string | undefined> = {};
  for (const [key, value] of formData.entries()) {
    if (typeof value === "string") posted[key] = value;
  }
  // The skip link is a submit button of its own, so a form with two answers
  // filled in and "skip" pressed keeps neither: the person said no, and half
  // an answer recorded past that is a lie in a column we would later read.
  const answers = readAnswers(posted.skip === "1" ? {} : posted);

  // The terms are not a question, so the skip link does not carry them past
  // this line: skipping skips the three questions. The refusal is here, on the
  // server, and not only in the label, because a checkbox is a suggestion
  // until something refuses without it (CLO-260).
  const accepted = acceptedCheckbox(posted);
  // Who is contracting, and that they are not a consumer. Both belong to the
  // acceptance and are refused here rather than only in the markup, for the
  // same reason the checkbox is: a required attribute is a suggestion.
  const legalEntity = legalEntityFrom(posted);
  const notConsumer = confirmedNotConsumer(posted);

  let alreadyHas = false;
  try {
    const sql = await db();
    const already = await hasAccepted(sql, who.userId);
    if (!accepted && !already) {
      return { ok: false, error: termsRefusal(), code: "terms_not_accepted" };
    }
    if (accepted && !already) {
      if (!legalEntity) {
        return { ok: false, error: entityRefusal(), code: "terms_not_accepted" };
      }
      if (!notConsumer) {
        return { ok: false, error: consumerRefusal(), code: "terms_not_accepted" };
      }
    }
    if (accepted) {
      await recordAcceptance(
        sql,
        who.userId,
        "welcome",
        undefined,
        legalEntity ? { legalEntity, notConsumer } : undefined,
      );
      if (legalEntity) await recordLegalEntity(sql, who.orgId, legalEntity);
    }
    await recordOnboarding(
      sql,
      who.userId,
      answeredAnything(answers) ? "answered" : "skipped",
      answers,
    );
    // An org that already holds an environment gets no second one here: this
    // runs once per account, but a second tab or a back button should not
    // spend a slot of the quota on a duplicate.
    const [row] = await sql<{ count: number }[]>`
      select count(*)::int as count from environments where org_id = ${who.orgId}
    `;
    alreadyHas = row.count > 0;
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }

  // Nothing to show: no key was minted in this request, so the console is the
  // honest next screen rather than a page saying "done".
  if (alreadyHas) redirect("/dashboard");

  const made = await provisionEnvironment(who.orgId, FIRST_SANDBOX_NAME);
  if (!made.ok) return { ok: false, error: made.error };
  return {
    ok: true,
    created: true,
    envId: made.envId,
    name: made.name,
    adminKey: made.adminKey,
    mgmtError: made.mgmtError,
  };
}
