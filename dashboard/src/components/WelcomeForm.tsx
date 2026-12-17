"use client";

import Link from "next/link";
import { useFormState, useFormStatus } from "react-dom";
import { finishOnboarding } from "@/app/welcome-actions";
import { ONBOARDING_QUESTIONS } from "@/lib/onboarding";
import { TERMS_DOCUMENTS } from "@/lib/terms";
import type { WelcomeResult } from "@/lib/types";
import { API_BASE_URL, DOCS_URL } from "@/lib/types";
import { CopyButton } from "./CopyButton";
import { KeySecret } from "./KeySecret";

// The one call worth putting in front of somebody holding a new key: it is the
// first line of the published quickstart, it needs nothing else to exist, and
// it answers in a second. The rest of the walkthrough is the docs' job.
function firstCall(secret: string): string {
  return `curl -X POST ${API_BASE_URL}/v1/currencies \\
  -H "Authorization: Bearer ${secret}" \\
  -H "Content-Type: application/json" \\
  -d '{ "code": "USDC", "scale": 6 }'`;
}

function Buttons() {
  const { pending } = useFormStatus();
  return (
    <div className="mt-8 flex flex-wrap items-center gap-4">
      <button type="submit" className="btn btn-primary" disabled={pending}>
        {pending ? "Creating your sandbox..." : "Create my sandbox"}
      </button>
      {/* The skip is a link, not a trap. It posts the same form with a flag
          that tells the action to keep nothing: somebody who does not want to
          answer should not have half an answer recorded on their way past. */}
      <button
        type="submit"
        name="skip"
        value="1"
        disabled={pending}
        className="text-sm text-dim hover:text-fg hover:underline disabled:opacity-50"
      >
        Skip for now
      </button>
    </div>
  );
}

export function WelcomeForm() {
  const [result, formAction] = useFormState<WelcomeResult | null, FormData>(
    finishOnboarding,
    null,
  );
  const ready = result?.ok === true ? result : null;
  const failure = result?.ok === false ? result : null;

  if (ready) {
    return (
      <div className="panel p-6">
        <h2 className="text-lg font-semibold">
          Your sandbox <span className="font-mono">{ready.name}</span> is ready
        </h2>
        <p className="mt-1 font-mono text-xs text-dim">
          environment {ready.envId}
        </p>

        {ready.mgmtError ? (
          <div className="mt-5 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
            {ready.mgmtError}
          </div>
        ) : null}

        {ready.adminKey ? (
          <div className="mt-5">
            <h3 className="text-sm font-semibold">
              Admin API key{" "}
              <span className="font-mono text-xs text-dim">
                ({ready.adminKey.id})
              </span>
            </h3>
            <p className="mt-1 text-xs text-dim">
              Shown once, here. Store it now; you can mint another from the
              console whenever you need one.
            </p>
            <div className="mt-2">
              <KeySecret secret={ready.adminKey.secret} />
            </div>

            <div className="mt-6">
              <div className="flex items-center justify-between">
                <div className="text-xs font-medium text-dim">
                  Your first call: define a settlement currency
                </div>
                <CopyButton text={firstCall(ready.adminKey.secret)} />
              </div>
              <pre className="code-block mt-1">
                {firstCall(ready.adminKey.secret)}
              </pre>
              <p className="mt-2 text-xs text-dim">
                The rest of the quickstart, from a market to a matched trade, is
                at{" "}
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
            </div>
          </div>
        ) : (
          <p className="mt-5 text-sm text-dim">
            The environment exists and its first key does not. Mint one from the
            console.
          </p>
        )}

        {/* The environment this signup just made, not the list it is the only
            row of: everything a new key is for (currencies, markets, accounts,
            more keys) lives on that page. An org that already had environments
            still leaves through the list, in finishOnboarding, because there
            is more than one and no right answer among them. */}
        <div className="mt-8">
          <Link
            href={`/dashboard/env/${ready.envId}`}
            className="btn btn-primary"
          >
            Open your sandbox
          </Link>
        </div>
      </div>
    );
  }

  return (
    <form action={formAction}>
      <div className="space-y-8">
        {ONBOARDING_QUESTIONS.map((question) => (
          <fieldset key={question.id}>
            <legend className="text-sm font-semibold">{question.prompt}</legend>
            <div className="mt-3 flex flex-wrap gap-2">
              {question.options.map((option) => (
                <label
                  key={option.value}
                  className="cursor-pointer rounded-md border border-edge bg-panel px-3 py-2 text-sm hover:border-fg has-[:checked]:border-accent has-[:checked]:text-accent"
                >
                  <input
                    type="radio"
                    name={question.id}
                    value={option.value}
                    className="sr-only"
                  />
                  {option.label}
                </label>
              ))}
            </div>
          </fieldset>
        ))}
      </div>

      {/* Who is contracting. Not a question either: the Terms are offered to
          entities acting for business purposes and not to consumers, and a
          GitHub sign in can be anybody, so the name and the statement are
          collected at the moment of acceptance and refused on the server. */}
      <fieldset className="mt-10">
        <legend className="text-sm font-semibold">
          Which legal entity is contracting?
        </legend>
        <p className="mt-1 text-xs text-dim">
          The company, partnership or sole trader name this account belongs to.
          Clobber is offered to businesses, not to consumers.
        </p>
        <input
          type="text"
          name="legal_entity"
          required
          maxLength={200}
          autoComplete="organization"
          placeholder="Acme Markets Inc."
          className="mt-3 w-full rounded-md border border-edge bg-panel px-3 py-2 text-sm placeholder:text-dim focus:border-accent focus:outline-none"
        />
      </fieldset>

      <label className="mt-6 flex items-start gap-3 text-sm">
        <input
          type="checkbox"
          name="not_consumer"
          value="1"
          className="mt-0.5 h-4 w-4 shrink-0 accent-accent"
        />
        <span className="text-dim">
          I am accepting for that entity, for business purposes, and not as a
          consumer.
        </span>
      </label>

      {/* Not a question, so the skip link does not carry it past: skipping
          skips the three above. Unticked by default and refused on the server
          (welcome-actions.ts), which is what makes it an acceptance instead of
          a decoration (CLO-260). */}
      <label className="mt-6 flex items-start gap-3 text-sm">
        <input
          type="checkbox"
          name="accept_terms"
          value="1"
          className="mt-0.5 h-4 w-4 shrink-0 accent-accent"
        />
        <span className="text-dim">
          I accept the{" "}
          {TERMS_DOCUMENTS.map((doc, i) => (
            <span key={doc.url}>
              {i > 0 ? " and the " : ""}
              <a
                href={doc.url}
                className="text-accent hover:underline"
                target="_blank"
                rel="noreferrer"
              >
                {doc.name}
              </a>
            </span>
          ))}
          .
        </span>
      </label>

      {failure ? (
        <div className="mt-6 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          <p>{failure.error}</p>
          {failure.code === "terms_not_accepted" ? null : (
            <p className="mt-2">
              Your answers are saved.{" "}
              <Link href="/dashboard" className="underline">
                Open the console
              </Link>{" "}
              and create the sandbox there.
            </p>
          )}
        </div>
      ) : null}

      <Buttons />
    </form>
  );
}
