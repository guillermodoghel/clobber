import { notFound } from "next/navigation";
import { auth } from "@/auth";
import { isStaff } from "@/lib/staff";
import { AdminTabs } from "@/components/AdminTabs";

// The operator screens (MILESTONES M5.4: the internal ops screen behind a
// staff flag). Non-staff gets the same 404 a wrong URL gets: the surface is
// invisible, not merely locked. Every mutating action re-checks staff on the
// server; this guard is the door, not the gate.
export default async function AdminLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  const session = await auth();
  if (!isStaff(session)) notFound();

  return (
    <div>
      <div className="flex items-center justify-between">
        <h1 className="text-xl font-semibold">Admin</h1>
        <span className="rounded border border-edge px-2 py-1 font-mono text-xs text-dim">
          staff
        </span>
      </div>
      <p className="mt-1 text-sm text-dim">
        The operator&apos;s view of the sandbox cell and everyone on it.
        Numbers come from the cell&apos;s own admin surface, never from
        dashboard-side counts.
      </p>
      <AdminTabs />
      <div className="mt-6">{children}</div>
    </div>
  );
}
