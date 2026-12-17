"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";

const TABS: { slug: string; label: string; sandboxOnly?: boolean }[] = [
  { slug: "", label: "Overview" },
  { slug: "markets", label: "Markets" },
  { slug: "accounts", label: "Accounts" },
  { slug: "currencies", label: "Currencies" },
  { slug: "keys", label: "API keys" },
  { slug: "webhooks", label: "Webhooks" },
  { slug: "activity", label: "Simulated activity", sandboxOnly: true },
];

// The environment's sections. A column beside the content from lg up, where
// the screen has room for it and the section you are in stays visible while
// the page scrolls; a row that scrolls sideways below that. Ordered by how
// often somebody opens them: what is trading first, the setup after.
export function EnvTabs({ envId, kind }: { envId: string; kind: string }) {
  const pathname = usePathname();
  const base = `/dashboard/env/${envId}`;

  return (
    <nav
      aria-label="Environment sections"
      className="-mx-6 flex gap-1 overflow-x-auto [scrollbar-width:none] border-b border-edge px-6 text-sm lg:mx-0 lg:flex-col lg:gap-0.5 lg:overflow-visible lg:border-b-0 lg:px-0"
    >
      {TABS.filter((tab) => !tab.sandboxOnly || kind === "sandbox").map((tab) => {
        const href = tab.slug ? `${base}/${tab.slug}` : base;
        const active = tab.slug
          ? pathname.startsWith(href)
          : pathname === base || pathname === `${base}/`;
        return (
          <Link
            key={tab.label}
            href={href}
            aria-current={active ? "page" : undefined}
            className={
              active
                ? "-mb-px shrink-0 border-b-2 border-fg px-3 py-2 font-medium text-fg lg:mb-0 lg:rounded-md lg:border-b-0 lg:bg-panel lg:shadow-[inset_0_0_0_1px_#D3D7D3]"
                : "-mb-px shrink-0 border-b-2 border-transparent px-3 py-2 text-dim hover:text-fg lg:mb-0 lg:rounded-md lg:border-b-0 lg:hover:bg-panel/60"
            }
          >
            {tab.label}
          </Link>
        );
      })}
    </nav>
  );
}
