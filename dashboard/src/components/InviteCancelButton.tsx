"use client";

import { useState, useTransition } from "react";
import { cancelInvite } from "@/app/admin-actions";

export function InviteCancelButton({ inviteId }: { inviteId: number }) {
  const [pending, startTransition] = useTransition();
  const [error, setError] = useState<string | null>(null);

  return (
    <div>
      <button
        type="button"
        disabled={pending}
        onClick={() =>
          startTransition(async () => {
            const res = await cancelInvite(inviteId);
            if (!res.ok) setError(res.error);
          })
        }
        className="rounded border border-edge px-2 py-0.5 text-xs text-dim hover:text-danger"
      >
        {pending ? "..." : "Cancel"}
      </button>
      {error ? <div className="mt-1 text-xs text-danger">{error}</div> : null}
    </div>
  );
}
