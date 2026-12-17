import { redirect } from "next/navigation";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { hasOnboarded } from "@/lib/onboarding";
import { hasAccepted } from "@/lib/terms";
import { orgOf } from "@/lib/provision";
import { isStaff } from "@/lib/staff";
import { WelcomeForm } from "@/components/WelcomeForm";

export const dynamic = "force-dynamic";

// Where a brand new account lands, once: three questions, then a sandbox with
// a key in it (CLO-256). /dashboard sends people here and this sends them
// back, on the one condition that decides it, so the two cannot loop: a row in
// onboarding means the door has been used.
//
// A database this page cannot reach is not a reason to hold somebody at the
// gate. It falls through to the console, which reports the same failure in the
// place built to report it, and the questions are asked again next time.
export default async function WelcomePage({
  searchParams,
}: {
  searchParams: { again?: string };
}) {
  const session = await auth();
  if (!session?.githubId) redirect("/");

  const who = await orgOf(session);
  if (!who.ok) redirect("/dashboard");

  // Never call redirect() inside the try: it works by throwing, and a catch
  // around it swallows the redirect. Read first, decide after.
  let onboarded = true;
  let accepted = true;
  try {
    const sql = await db();
    onboarded = await hasOnboarded(sql, who.userId);
    // An account that predates the terms row has no acceptance and is asked
    // here, once, whatever its onboarding says (CLO-260).
    accepted = await hasAccepted(sql, who.userId);
  } catch {
    onboarded = true;
    accepted = true;
  }
  // Staff can look at this screen after their own account has been through it
  // (every account that predates the questions is backfilled, so otherwise
  // nobody who works here can ever see what a stranger sees). It is the real
  // page, not a mock: submitting records nothing a second time and provisions
  // nothing, because the org already holds an environment, so it ends on the
  // console the way a second pass should.
  const preview = searchParams.again === "1" && isStaff(session);
  if (onboarded && accepted && !preview) redirect("/dashboard");

  return (
    <div className="mx-auto mt-12 max-w-2xl">
      <h1 className="text-2xl font-bold tracking-[-0.03em]">
        Welcome to Clobber
      </h1>
      <p className="mt-3 text-dim">
        Three questions, so we know who we are building for, and then a sandbox
        of your own: your markets, your accounts, play money, the same matching
        engine production runs.
      </p>
      <div className="mt-10">
        <WelcomeForm />
      </div>
    </div>
  );
}
