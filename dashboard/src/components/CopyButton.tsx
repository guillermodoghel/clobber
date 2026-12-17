"use client";

import { useState } from "react";

export function CopyButton({ text, label }: { text: string; label?: string }) {
  const [copied, setCopied] = useState(false);

  async function copy() {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      // Clipboard unavailable (permissions, http). Fall back to selection.
      window.prompt("Copy manually:", text);
    }
  }

  return (
    <button type="button" onClick={copy} className="btn px-3 py-1 text-xs">
      {copied ? "Copied" : (label ?? "Copy")}
    </button>
  );
}
