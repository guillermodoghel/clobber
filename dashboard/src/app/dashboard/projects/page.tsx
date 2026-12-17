import { redirect } from "next/navigation";

// Projects left the product on 2026-09-27 (DECISIONS, "Environments without
// projects"): environments hang off the org directly. An old link lands on
// the environments list instead of a 404.
export default function ProjectsPage() {
  redirect("/dashboard");
}
