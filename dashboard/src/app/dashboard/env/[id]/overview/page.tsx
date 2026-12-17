import { redirect } from "next/navigation";

// The overview moved to the environment root on 2026-09-02 (CLO-114), which
// was the whole point: the first screen of an environment is now the one that
// says whether it is alive. This stub is here so the URL that existed until
// that day, and any bookmark or link carrying it, lands on the content rather
// than on a 404.
export default function OverviewMoved({ params }: { params: { id: string } }) {
  redirect(`/dashboard/env/${params.id}`);
}
