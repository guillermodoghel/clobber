"use client";

import { useTransition } from "react";
import { useRouter } from "next/navigation";
import { switchOrg } from "@/app/org-actions";

export interface OrgOption {
  id: number;
  name: string;
}

// Only rendered by the root layout when a signed-in user belongs to more
// than one org (org_members joined to orgs): the common case, one org, gets
// no switcher at all.
export function OrgSwitcher({
  orgs,
  currentOrgId,
}: {
  orgs: OrgOption[];
  currentOrgId: number;
}) {
  const router = useRouter();
  const [pending, startTransition] = useTransition();

  function onChange(next: string) {
    const orgId = Number(next);
    if (!Number.isInteger(orgId) || orgId === currentOrgId) return;
    startTransition(async () => {
      const res = await switchOrg(orgId);
      if (res.ok) {
        router.refresh();
      }
    });
  }

  return (
    <select
      className="input py-1 text-xs"
      value={currentOrgId}
      disabled={pending}
      onChange={(e) => onChange(e.target.value)}
      aria-label="Current org"
    >
      {orgs.map((org) => (
        <option key={org.id} value={org.id}>
          {org.name}
        </option>
      ))}
    </select>
  );
}
