import { redirect } from "next/navigation";
import { auth } from "@/auth";
import { GoLiveForm } from "@/components/GoLiveForm";

export const dynamic = "force-dynamic";

// Where "Go live" goes (CLO-262). Production is not self serve and this page
// does not pretend otherwise: it is the start of a conversation, with the four
// things the first reply would have had to ask for.
export default async function GoLivePage() {
  const session = await auth();
  if (!session?.githubId) redirect("/");

  return (
    <div className="mx-auto max-w-2xl">
      <h1 className="text-2xl font-bold tracking-[-0.03em]">Go live</h1>
      <p className="mt-3 text-dim">
        A production environment runs your markets with real value in them, on a
        machine of its own, and it is opened with a person rather than a signup
        form. Tell us what you are taking live and we take it from there.
      </p>
      <div className="mt-10">
        <GoLiveForm email={session.user?.email ?? ""} />
      </div>
    </div>
  );
}
