"use client";

import { useState, useTransition } from "react";
import { changeMemberRole, removeMember } from "./actions";
import type { Role } from "@/lib/members";

export function MemberRow({
  userId,
  login,
  role,
  isOwner,
  isSelf,
  canManage,
}: {
  userId: number;
  login: string | null;
  role: Role;
  isOwner: boolean;
  isSelf: boolean;
  canManage: boolean;
}) {
  const [error, setError] = useState<string | null>(null);
  const [confirming, setConfirming] = useState(false);
  const [pending, startTransition] = useTransition();

  function onRoleChange(next: Role) {
    setError(null);
    startTransition(async () => {
      const res = await changeMemberRole(userId, next);
      if (!res.ok) setError(res.error);
    });
  }

  function onRemove() {
    setError(null);
    startTransition(async () => {
      const res = await removeMember(userId);
      if (!res.ok) setError(res.error);
      setConfirming(false);
    });
  }

  const locked = isOwner || isSelf || !canManage;

  return (
    <tr className="border-b border-edge/50">
      <td className="px-5 py-3 font-mono text-xs">{login ?? `user ${userId}`}</td>
      <td className="px-5 py-3 text-xs">
        {canManage && !isOwner ? (
          <select
            className="input py-1 text-xs"
            value={role}
            disabled={pending}
            onChange={(e) => onRoleChange(e.target.value as Role)}
          >
            <option value="developer">developer</option>
            <option value="admin">admin</option>
          </select>
        ) : (
          <span className="font-mono">{role}</span>
        )}
        {isOwner ? (
          <span className="ml-2 text-dim">(owner, fixed)</span>
        ) : null}
      </td>
      <td className="px-5 py-3 text-right">
        {locked ? null : confirming ? (
          <span className="inline-flex items-center gap-2">
            <button
              type="button"
              className="btn btn-danger px-3 py-1 text-xs"
              onClick={onRemove}
              disabled={pending}
            >
              {pending ? "Removing..." : "Yes, remove"}
            </button>
            <button
              type="button"
              className="btn px-3 py-1 text-xs"
              onClick={() => setConfirming(false)}
              disabled={pending}
            >
              Keep
            </button>
          </span>
        ) : (
          <button
            type="button"
            className="btn btn-danger px-3 py-1 text-xs"
            onClick={() => setConfirming(true)}
          >
            Remove
          </button>
        )}
        {error ? (
          <div className="mt-1 text-xs text-danger">{error}</div>
        ) : null}
      </td>
    </tr>
  );
}
