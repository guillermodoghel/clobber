"use client";

import Link from "next/link";
import { useEffect, useState } from "react";
import { useFormState, useFormStatus } from "react-dom";
import { createEnvironment, listRegionsAction } from "@/app/actions";
import type { CreateEnvResult } from "@/lib/types";
import { API_BASE_URL, DOCS_URL } from "@/lib/types";
import { CopyButton } from "./CopyButton";
import { KeySecret } from "./KeySecret";

function SubmitButton() {
  const { pending } = useFormStatus();
  return (
    <button type="submit" className="btn btn-primary" disabled={pending}>
      {pending ? "Creating..." : "Create sandbox environment"}
    </button>
  );
}

function quickstartCurls(secret: string): { title: string; cmd: string }[] {
  const authHeader = `-H "Authorization: Bearer ${secret}"`;
  return [
    {
      title: "1. Configure your settlement currency",
      cmd: `curl -X POST ${API_BASE_URL}/v1/currencies \\
  ${authHeader} \\
  -H "Content-Type: application/json" \\
  -d '{ "code": "USDC", "scale": 6 }'`,
    },
    {
      title: "2. Create a market",
      cmd: `curl -X POST ${API_BASE_URL}/v1/markets \\
  ${authHeader} \\
  -H "Content-Type: application/json" \\
  -d '{
    "symbol": "WILL-IT-RAIN-BA",
    "kind": "binary",
    "tick_size": "0.01",
    "settlement_currency": "USDC"
  }'`,
    },
    {
      title: "3. Create an account",
      cmd: `curl -X POST ${API_BASE_URL}/v1/accounts \\
  ${authHeader} \\
  -d '{ "reference": "user_alice" }'`,
    },
  ];
}

export function CreateEnvForm() {
  const [result, formAction] = useFormState<CreateEnvResult | null, FormData>(
    createEnvironment,
    null,
  );
  const [dismissed, setDismissed] = useState<CreateEnvResult | null>(null);

  // Screen 2 of environment creation: the region picker, fed by the control
  // plane's fleet (GET /cp/v1/fleet through listRegionsAction). Fetched once
  // on mount rather than threaded down from dashboard/page.tsx as a prop, so
  // a fleet read failure degrades to "let the server pick a region" instead
  // of failing the whole environment list.
  const [regions, setRegions] = useState<string[]>([]);
  const [regionsError, setRegionsError] = useState<string | null>(null);
  useEffect(() => {
    let cancelled = false;
    listRegionsAction().then((res) => {
      if (cancelled) return;
      if (res.ok) setRegions(res.regions);
      else setRegionsError(res.error);
    });
    return () => {
      cancelled = true;
    };
  }, []);

  const active = result !== dismissed ? result : null;
  const success = active?.ok === true ? active : null;
  const failure = active?.ok === false ? active : null;

  return (
    <div>
      <form action={formAction} className="flex flex-wrap items-center gap-3">
        <input
          type="text"
          name="name"
          required
          maxLength={64}
          placeholder="Environment name (e.g. my-prediction-app)"
          className="input w-72"
        />
        {regions.length > 0 ? (
          <select
            name="region"
            defaultValue={regions[0]}
            className="input"
            aria-label="Region"
          >
            {regions.map((region) => (
              <option key={region} value={region}>
                {region}
              </option>
            ))}
          </select>
        ) : null}
        <SubmitButton />
        {/* Production is not self-serve: it goes through the go-live
            request, which is where the operator decides. */}
        <Link href="/dashboard/go-live" className="btn">
          Create production environment
        </Link>
      </form>

      {regionsError ? (
        <p className="mt-2 text-xs text-dim">
          Could not load the fleet&apos;s regions ({regionsError}); the
          control plane will pick one.
        </p>
      ) : null}

      {failure ? (
        <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {failure.error}
        </div>
      ) : null}

      {success ? (
        <div
          className="fixed inset-0 z-50 flex items-start justify-center overflow-y-auto bg-fg/40 p-6"
          role="dialog"
          aria-modal="true"
        >
          <div className="panel w-full max-w-2xl p-6 shadow-float">
            <h2 className="text-lg font-semibold">
              Environment <span className="font-mono">{success.name}</span>{" "}
              created
            </h2>
            <p className="mt-1 font-mono text-xs text-dim">
              environment {success.envId}
            </p>

            {success.keyError ? (
              <div className="mt-5 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
                {success.keyError}
              </div>
            ) : null}

            {success.mgmtError ? (
              <div className="mt-5 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
                {success.mgmtError}
              </div>
            ) : null}

            {success.adminKey ? (
              <div className="mt-5">
                <h3 className="text-sm font-semibold">
                  Admin API key{" "}
                  <span className="font-mono text-xs text-dim">
                    ({success.adminKey.id})
                  </span>
                </h3>
                <div className="mt-2">
                  <KeySecret secret={success.adminKey.secret} />
                </div>

                <div className="mt-6">
                  <h3 className="text-sm font-semibold">Next steps</h3>
                  <p className="mt-1 text-xs text-dim">
                    The first three quickstart calls, ready to paste. The full
                    walkthrough is at{" "}
                    <a
                      href={DOCS_URL}
                      className="text-accent hover:underline"
                      target="_blank"
                      rel="noreferrer"
                    >
                      {DOCS_URL.replace("https://", "")}
                    </a>
                    .
                  </p>
                  <div className="mt-3 space-y-4">
                    {quickstartCurls(success.adminKey.secret).map((step) => (
                      <div key={step.title}>
                        <div className="flex items-center justify-between">
                          <div className="text-xs font-medium text-dim">
                            {step.title}
                          </div>
                          <CopyButton text={step.cmd} />
                        </div>
                        <pre className="code-block mt-1">{step.cmd}</pre>
                      </div>
                    ))}
                  </div>
                </div>
              </div>
            ) : null}

            <div className="mt-6 flex justify-end">
              <button
                type="button"
                className="btn"
                onClick={() => setDismissed(result)}
              >
                I stored the key, close
              </button>
            </div>
          </div>
        </div>
      ) : null}
    </div>
  );
}
