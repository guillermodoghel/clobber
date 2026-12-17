"use client";

import type { ActionResult } from "@/lib/types";

// One place to render what an action answered. Failures show the API's own
// words, code included, because a developer debugging a 400 needs the code.
export function FormNotice({ result }: { result: ActionResult | null }) {
  if (!result) return null;
  if (result.ok) {
    return (
      <div className="mt-3 rounded-md border border-accent/40 bg-accent/10 px-3 py-2 text-sm text-accent">
        {result.message}
      </div>
    );
  }
  return (
    <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
      {result.error}
    </div>
  );
}
