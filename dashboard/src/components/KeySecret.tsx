"use client";

import { CopyButton } from "./CopyButton";

export function KeySecret({ secret }: { secret: string }) {
  return (
    <div>
      <div className="rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-xs font-semibold text-danger">
        Shown once. Store it now: this dashboard keeps only the key id, never
        the secret. If you lose it, revoke the key and mint a new one.
      </div>
      <div className="mt-3 flex items-center gap-2">
        <code className="code-block flex-1 select-all break-all whitespace-pre-wrap">
          {secret}
        </code>
        <CopyButton text={secret} label="Copy key" />
      </div>
    </div>
  );
}
