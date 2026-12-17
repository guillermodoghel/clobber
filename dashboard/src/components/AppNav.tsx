"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";

// The org's own screens, beside the wordmark. Members used to be a small
// link on the environments list and nowhere else, so from inside
// an environment the only way to them was back through that list.
const LINKS = [
  { href: "/dashboard", label: "Environments", match: (p: string) => p === "/dashboard" || p.startsWith("/dashboard/env/") },
  { href: "/dashboard/members", label: "Members", match: (p: string) => p.startsWith("/dashboard/members") },
];

export function AppNav() {
  const pathname = usePathname() ?? "";
  return (
    <nav aria-label="Organization" className="hidden items-center gap-1 text-sm md:flex">
      {LINKS.map((l) => {
        const active = l.match(pathname);
        return (
          <Link
            key={l.href}
            href={l.href}
            aria-current={active ? "page" : undefined}
            className={
              active
                ? "rounded-md px-2.5 py-1 font-medium text-fg"
                : "rounded-md px-2.5 py-1 text-dim hover:text-fg"
            }
          >
            {l.label}
          </Link>
        );
      })}
    </nav>
  );
}
