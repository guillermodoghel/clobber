import type { Metadata } from "next";
import { corridorConfig, corridorFeedUrl } from "@/lib/corridor";
import { SOLADA_SETTLEMENT_CURRENCY } from "@/lib/solada";
import { SoladaCorridor } from "@/components/SoladaCorridor";

export const dynamic = "force-dynamic";

// The corridor on its own, at solada.clobberhq.com (the middleware rewrites
// that host here, and marks the request so the root layout drops the dashboard
// chrome). Same corridor, same component, same environment as the tab inside
// /demo: this page adds a name, a line about what it is, and a footer, and
// nothing else. Every claim on it is a claim the running system makes good on.
//
// With no corridor configured (no SOLADA_PK) the page still renders: an empty
// book and the panel's own offline state, which is the honest thing to show.

const ONE_LINER =
  "Swap native SOL and ADA on test networks, at a price you can see: every swap crosses a live order book, not a pool.";

export const metadata: Metadata = {
  metadataBase: new URL("https://solada.clobberhq.com"),
  title: "Solada",
  description: ONE_LINER,
  openGraph: {
    type: "website",
    url: "https://solada.clobberhq.com/",
    siteName: "Solada",
    title: "Solada",
    description: ONE_LINER,
  },
  twitter: {
    card: "summary",
    title: "Solada",
    description: ONE_LINER,
  },
};

export default async function SoladaPage() {
  const corridor = await corridorConfig();

  return (
    <main className="mx-auto max-w-5xl px-6 py-10">
      <header className="flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="font-mono text-2xl font-bold">
            solada<span className="text-accent">.</span>
          </h1>
          <p className="mt-1 max-w-2xl text-sm text-dim">{ONE_LINER}</p>
        </div>
        <a href="https://clobberhq.com" className="btn px-3 py-1 text-xs">
          Built on Clobber
        </a>
      </header>

      <SoladaCorridor
        publishableKey={corridor?.publishableKey ?? ""}
        feedUrl={corridorFeedUrl()}
        settlementCurrency={
          corridor?.market?.settlement_currency ?? SOLADA_SETTLEMENT_CURRENCY
        }
      />

      <footer className="mt-10 border-t border-edge pt-6 text-xs text-dim">
        <p className="text-fg">
          Non-custodial settlement: every payout is released by an on-chain
          contract, on both Solana and Cardano, only against a signed
          attestation from the engine that matched the swap, never by us.{" "}
          <a
            href="https://clobberhq.com/solada/"
            className="text-accent underline"
            rel="noreferrer noopener"
          >
            How it works
          </a>
          .
        </p>
        <p className="mt-2">
          Solada is a testnet corridor built on{" "}
          <a
            href="https://clobberhq.com"
            className="text-accent underline"
            rel="noreferrer noopener"
          >
            Clobber
          </a>
          , the order book it swaps through.
        </p>
        <p className="mt-2">
          SOL is Solana devnet and ADA is Cardano preprod: the coins have no
          monetary value. The corridor runs continuously, and the only clock is
          per swap, the deposit window of about thirty minutes you are given
          when you start one.
        </p>
        <p className="mt-2 text-fg">
          Never send mainnet funds to an address on this page.
        </p>
      </footer>
    </main>
  );
}
