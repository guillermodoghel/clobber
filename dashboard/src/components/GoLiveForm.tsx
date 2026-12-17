"use client";

import { useFormState, useFormStatus } from "react-dom";
import { requestProduction } from "@/app/go-live-actions";
import { GO_LIVE_CHOICES } from "@/lib/goLive";
import type { GoLiveResult } from "@/lib/types";

function Submit() {
  const { pending } = useFormStatus();
  return (
    <button type="submit" className="btn btn-primary mt-8" disabled={pending}>
      {pending ? "Sending..." : "Send it"}
    </button>
  );
}

// The form behind "Go live" (CLO-262). Four questions, and every one of them
// is something the first reply would otherwise have to ask for. Nothing here
// asks who they are: the session already answers that.
export function GoLiveForm({ email }: { email: string }) {
  const [result, formAction] = useFormState<GoLiveResult | null, FormData>(
    requestProduction,
    null,
  );

  if (result?.ok) {
    return (
      <div className="panel p-6">
        <h2 className="text-lg font-semibold">We have it.</h2>
        <p className="mt-2 text-sm text-dim">
          A person reads this one, not a funnel. We answer at{" "}
          <span className="font-mono">{result.email}</span>, usually within a
          day, with either the questions we still have or a time to talk.
        </p>
        <p className="mt-4 text-sm text-dim">
          Your sandbox keeps working exactly as it did. Nothing about it changes
          while we talk.
        </p>
      </div>
    );
  }

  return (
    <form action={formAction}>
      <div className="space-y-8">
        <div>
          <label htmlFor="building" className="text-sm font-semibold">
            What would you take live?
          </label>
          <p className="mt-1 text-xs text-dim">
            The markets, what they settle in, and who trades on them.
          </p>
          <textarea
            id="building"
            name="building"
            rows={4}
            required
            className="input mt-2 w-full"
            placeholder="Binary markets on match results, settled in USDC, for our own users."
          />
        </div>

        {GO_LIVE_CHOICES.map((choice) => (
          <fieldset key={choice.id}>
            <legend className="text-sm font-semibold">{choice.prompt}</legend>
            <div className="mt-3 flex flex-wrap gap-2">
              {choice.options.map((option) => (
                <label
                  key={option.value}
                  className="cursor-pointer rounded-md border border-edge bg-panel px-3 py-2 text-sm hover:border-fg has-[:checked]:border-accent has-[:checked]:text-accent"
                >
                  <input
                    type="radio"
                    name={choice.id}
                    value={option.value}
                    className="sr-only"
                  />
                  {option.label}
                </label>
              ))}
            </div>
          </fieldset>
        ))}

        <div>
          <label htmlFor="email" className="text-sm font-semibold">
            Where do we answer?
          </label>
          <input
            id="email"
            name="email"
            type="email"
            required
            defaultValue={email}
            className="input mt-2 w-full"
            placeholder="you@company.com"
          />
        </div>

        <div>
          <label htmlFor="notes" className="text-sm font-semibold">
            Anything else{" "}
            <span className="font-normal text-dim">optional</span>
          </label>
          <textarea
            id="notes"
            name="notes"
            rows={3}
            className="input mt-2 w-full"
            placeholder="Regulated in, running a matching engine today, a date we have to hit."
          />
        </div>
      </div>

      {result && !result.ok ? (
        <div className="mt-6 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {result.error}
        </div>
      ) : null}

      <Submit />
    </form>
  );
}
