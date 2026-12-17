"use client";

// The rebalance proposals panel (W7-D5, docs/BACKLOG.md), against W8-B7's shipped shape:
// GET /cp/v1/rebalance/proposals?state= answers { proposals: [{ id, created_at, cell_id,
// tenant, target_cell, reason, metrics, state }] }; POST .../{id}/dismiss and .../{id}/execute
// take no body. Dismiss needs no confirmation (it only discards a suggestion); execute actually
// moves a tenant, so it carries the same typed-confirmation gate as the migrate form.

import { useState, useTransition } from "react";
import {
  dismissRebalanceProposal,
  executeRebalanceProposal,
} from "@/app/admin-actions";
import { confirmationMatches } from "@/lib/migrations";
import type { RebalanceProposal } from "@/lib/cp";

// tenantLabel: the environment's cell tenant id, with the dashboard's own name for it alongside
// when this screen knows it (envNames, keyed by tenant id); otherwise the raw tenant id alone.
function tenantLabel(tenant: string, envNames: Record<string, string>): string {
  const name = envNames[tenant];
  return name ? `${name} (${tenant})` : tenant;
}

function ProposalRow({
  proposal,
  envNames,
}: {
  proposal: RebalanceProposal;
  envNames: Record<string, string>;
}) {
  const [confirming, setConfirming] = useState(false);
  const [confirm, setConfirm] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [pending, startTransition] = useTransition();

  function dismiss() {
    setError(null);
    startTransition(async () => {
      const res = await dismissRebalanceProposal(proposal.id);
      if (!res.ok) setError(res.error ?? "Dismiss failed.");
    });
  }

  function execute() {
    setError(null);
    startTransition(async () => {
      const res = await executeRebalanceProposal(proposal.id, proposal.tenant, confirm);
      if (!res.ok) {
        setError(res.error ?? "Execute failed.");
        return;
      }
      setConfirming(false);
      setConfirm("");
    });
  }

  return (
    <div className="panel flex flex-col gap-2 p-3">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <div className="text-sm">
          <span className="font-mono">{tenantLabel(proposal.tenant, envNames)}</span>:{" "}
          {proposal.cellId} to {proposal.targetCell ?? "(not yet chosen)"}
          <span className="ml-2 text-xs text-dim">{proposal.state}</span>
        </div>
        {!confirming ? (
          <div className="flex gap-2">
            <button
              type="button"
              className="btn px-3 py-1 text-xs"
              onClick={dismiss}
              disabled={pending}
            >
              Dismiss
            </button>
            <button
              type="button"
              className="btn btn-primary px-3 py-1 text-xs"
              onClick={() => setConfirming(true)}
              disabled={pending}
            >
              Execute
            </button>
          </div>
        ) : null}
      </div>
      {proposal.reason ? <div className="text-xs text-dim">{proposal.reason}</div> : null}
      {confirming ? (
        <div className="flex flex-wrap items-end gap-2">
          <label className="text-sm">
            <div className="text-xs text-dim">
              Type <span className="font-mono">{proposal.tenant}</span> to confirm
            </div>
            <input
              type="text"
              value={confirm}
              onChange={(e) => setConfirm(e.target.value)}
              className="input mt-1 w-56 font-mono"
            />
          </label>
          <button
            type="button"
            className="btn btn-primary px-3 py-1 text-xs"
            onClick={execute}
            disabled={pending || !confirmationMatches(proposal.tenant, confirm)}
          >
            {pending ? "Executing..." : "Confirm execute"}
          </button>
          <button
            type="button"
            className="btn px-3 py-1 text-xs"
            onClick={() => {
              setConfirming(false);
              setConfirm("");
            }}
            disabled={pending}
          >
            Cancel
          </button>
        </div>
      ) : null}
      {error ? <div className="text-xs text-danger">{error}</div> : null}
    </div>
  );
}

export function RebalanceProposals({
  proposals,
  unavailable,
  envNames,
}: {
  proposals: RebalanceProposal[];
  unavailable: boolean;
  envNames?: Record<string, string>;
}) {
  if (unavailable) {
    return <div className="text-sm text-dim">Rebalance proposals are not available yet.</div>;
  }
  if (proposals.length === 0) {
    return <div className="text-sm text-dim">No open proposals.</div>;
  }
  return (
    <div className="flex flex-col gap-2">
      {proposals.map((p) => (
        <ProposalRow key={p.id} proposal={p} envNames={envNames ?? {}} />
      ))}
    </div>
  );
}
