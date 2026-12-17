"use client";

import { useState, useTransition } from "react";
import { revokeKeyAction } from "@/app/actions";

export function RevokeButton({
  envId,
  keyId,
}: {
  envId: string;
  keyId: string;
}) {
  const [confirming, setConfirming] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [pending, startTransition] = useTransition();

  function revoke() {
    setError(null);
    startTransition(async () => {
      const res = await revokeKeyAction(envId, keyId);
      if (!res.ok) {
        setError(res.error ?? "Revoke failed.");
      }
      setConfirming(false);
    });
  }

  return (
    <span className="inline-flex flex-col items-end gap-1">
      {confirming ? (
        <span className="inline-flex items-center gap-2">
          <span className="text-xs text-dim">Revoke this key for good?</span>
          <button
            type="button"
            className="btn btn-danger px-3 py-1 text-xs"
            onClick={revoke}
            disabled={pending}
          >
            {pending ? "Revoking..." : "Yes, revoke"}
          </button>
          <button
            type="button"
            className="btn px-3 py-1 text-xs"
            onClick={() => setConfirming(false)}
            disabled={pending}
          >
            Keep it
          </button>
        </span>
      ) : (
        <button
          type="button"
          className="btn btn-danger px-3 py-1 text-xs"
          onClick={() => setConfirming(true)}
        >
          Revoke
        </button>
      )}
      {error ? <span className="text-xs text-danger">{error}</span> : null}
    </span>
  );
}
