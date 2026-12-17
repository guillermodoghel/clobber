"use client";

// The migrate-environment form (W7-D5, docs/BACKLOG.md): environment id, target cell (from the
// fleet), now or window, and a confirmation field that must equal the environment id. The button
// stays disabled until the typed text matches exactly, but startMigration re-checks the same
// guard server side: this is a safety rail, not the gate.

import { useState } from "react";
import { useFormState } from "react-dom";
import { startMigration } from "@/app/admin-actions";
import { confirmationMatches } from "@/lib/migrations";
import { SubmitButton } from "./SubmitButton";
import type { FleetCell } from "@/lib/cp";
import type { StartMigrationResult } from "@/lib/types";

export function MigrateEnvironmentForm({ cells }: { cells: FleetCell[] }) {
  const [result, formAction] = useFormState<StartMigrationResult | null, FormData>(
    startMigration,
    null,
  );
  const [env, setEnv] = useState("");
  const [confirm, setConfirm] = useState("");

  const ready = confirmationMatches(env, confirm);

  return (
    <form action={formAction} className="panel flex flex-col gap-3 p-4">
      <div className="flex flex-wrap items-end gap-3">
        <label className="text-sm">
          <div className="text-xs text-dim">Environment id</div>
          <input
            type="text"
            name="env"
            required
            value={env}
            onChange={(e) => setEnv(e.target.value)}
            placeholder="env_abc123"
            className="input mt-1 w-56 font-mono"
          />
        </label>
        <label className="text-sm">
          <div className="text-xs text-dim">Target cell</div>
          <select name="target_cell" required defaultValue="" className="input mt-1 w-56">
            <option value="" disabled>
              Pick a cell
            </option>
            {cells.map((c) => (
              <option key={c.id} value={c.id}>
                {c.id} ({c.region}, {c.kind})
              </option>
            ))}
          </select>
        </label>
        <label className="text-sm">
          <div className="text-xs text-dim">When</div>
          <select name="when" defaultValue="now" className="input mt-1">
            <option value="now">Now</option>
            <option value="window">Maintenance window</option>
          </select>
        </label>
      </div>

      <label className="text-sm">
        <div className="text-xs text-dim">
          Type <span className="font-mono">{env || "the environment id"}</span> to confirm
        </div>
        <input
          type="text"
          name="confirm"
          required
          value={confirm}
          onChange={(e) => setConfirm(e.target.value)}
          placeholder="env_abc123"
          className="input mt-1 w-56 font-mono"
        />
      </label>

      <div>
        <SubmitButton
          label="Migrate environment"
          pendingLabel="Migrating..."
          disabled={!ready}
        />
      </div>

      {result && !result.ok ? (
        <div className="rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {result.error}
        </div>
      ) : null}
      {result && result.ok ? (
        <div className="rounded-md border border-edge px-3 py-2 text-sm">
          Migration <span className="font-mono">{result.migrationId}</span> is{" "}
          <span className="font-mono">{result.state}</span>
          {result.detail ? `: ${result.detail}` : "."}
        </div>
      ) : null}
    </form>
  );
}
