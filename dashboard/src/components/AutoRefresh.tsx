"use client";

import { useEffect } from "react";
import { useRouter } from "next/navigation";

// Re-renders a server page on a timer, for the operator screens that read a
// live daemon: the page stays a server component and the browser holds no
// credential, it just asks again.
export function AutoRefresh({ seconds = 60 }: { seconds?: number }) {
  const router = useRouter();
  useEffect(() => {
    const t = window.setInterval(() => {
      if (!document.hidden) router.refresh();
    }, seconds * 1000);
    return () => window.clearInterval(t);
  }, [router, seconds]);
  return (
    <span className="text-xs text-dim">refreshes every {seconds}s</span>
  );
}
