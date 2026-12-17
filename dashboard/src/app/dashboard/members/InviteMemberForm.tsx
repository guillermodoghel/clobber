"use client";

import { useFormState, useFormStatus } from "react-dom";
import { inviteMember } from "./actions";
import type { ActionResult } from "@/lib/types";

function SubmitButton() {
  const { pending } = useFormStatus();
  return (
    <button type="submit" className="btn btn-primary" disabled={pending}>
      {pending ? "Inviting..." : "Invite"}
    </button>
  );
}

export function InviteMemberForm() {
  const [result, formAction] = useFormState<ActionResult | null, FormData>(
    inviteMember,
    null,
  );

  return (
    <div>
      <form action={formAction} className="flex flex-wrap items-center gap-3">
        <input
          type="text"
          name="github_login"
          required
          maxLength={39}
          placeholder="GitHub login"
          className="input w-56"
        />
        <label className="text-sm text-dim" htmlFor="member-role">
          Role
        </label>
        <select
          id="member-role"
          name="role"
          className="input"
          defaultValue="developer"
        >
          <option value="developer">developer</option>
          <option value="admin">admin</option>
        </select>
        <SubmitButton />
      </form>

      {result && !result.ok ? (
        <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {result.error}
        </div>
      ) : null}

      {result && result.ok ? (
        <div className="mt-3 rounded-md border border-edge bg-edge/20 px-3 py-2 text-sm">
          {result.message}
        </div>
      ) : null}
    </div>
  );
}
