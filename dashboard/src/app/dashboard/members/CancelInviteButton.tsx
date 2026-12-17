"use client";

import { useState, useTransition } from "react";
import { cancelMemberInvite } from "./actions";

export function CancelInviteButton({ inviteId }: { inviteId: number }) {
  const [error, setError] = useState<string | null>(null);
  const [pending, startTransition] = useTransition();

  function onCancel() {
    setError(null);
    startTransition(async () => {
      const res = await cancelMemberInvite(inviteId);
      if (!res.ok) setError(res.error);
    });
  }

  return (
    <span className="inline-flex flex-col items-end gap-1">
      <button
        type="button"
        className="btn px-3 py-1 text-xs"
        onClick={onCancel}
        disabled={pending}
      >
        {pending ? "Cancelling..." : "Cancel invite"}
      </button>
      {error ? <span className="text-xs text-danger">{error}</span> : null}
    </span>
  );
}
