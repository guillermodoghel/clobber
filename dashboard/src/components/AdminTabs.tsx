"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";

const TABS = [
  { slug: "", label: "Fleet" },
  { slug: "migrations", label: "Migrations" },
  { slug: "tenants", label: "Tenants" },
  { slug: "corridor", label: "Corridor" },
  { slug: "accounts", label: "Accounts" },
  { slug: "access", label: "Access" },
  { slug: "go-live", label: "Go live" },
];

export function AdminTabs() {
  const pathname = usePathname();
  const base = "/dashboard/admin";

  return (
    <nav className="mt-6 flex gap-1 border-b border-edge text-sm">
      {TABS.map((tab) => {
        const href = tab.slug ? `${base}/${tab.slug}` : base;
        const active = tab.slug
          ? pathname.startsWith(href)
          : pathname === base || pathname === `${base}/`;
        return (
          <Link
            key={tab.label}
            href={href}
            className={
              active
                ? "-mb-px border-b-2 border-accent px-4 py-2 font-medium text-fg"
                : "-mb-px border-b-2 border-transparent px-4 py-2 text-dim hover:text-fg"
            }
          >
            {tab.label}
          </Link>
        );
      })}
    </nav>
  );
}
