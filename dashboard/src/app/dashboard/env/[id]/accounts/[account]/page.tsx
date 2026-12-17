import Link from "next/link";
import { notFound } from "next/navigation";
import {
  describeApiError,
  getBalances,
  getLedger,
  getPositions,
  type Balance,
  type LedgerRow,
  type Position,
} from "@/lib/api";
import { loadEnvironment, managementKey } from "@/lib/environments";
import { ManagementKeyNotice } from "@/components/ManagementKeyNotice";

export const dynamic = "force-dynamic";

// The account detail: balances, open positions marked against the last trade, and the double
// entry ledger, which is the view a support conversation actually needs. Everything through the
// documented API with the environment's own management key; the ledger answers 501 on cells
// without a projection and the panel says so instead of pretending.
export default async function AccountDetailPage({
  params,
  searchParams,
}: {
  params: { id: string; account: string };
  searchParams: { cursor?: string };
}) {
  const found = await loadEnvironment(params.id);
  if (!found.ok) {
    if (found.notFound) notFound();
    return <div className="panel p-6 text-sm text-dim">{found.error}</div>;
  }
  const env = found.env;
  const key = managementKey(env);
  if (!key.ok) {
    return <ManagementKeyNotice error={key.missing ? undefined : key.error} />;
  }
  const secret = key.secret;
  const account = params.account;

  let balances: Balance[] = [];
  let balancesError: string | null = null;
  try {
    balances = (await getBalances(secret, account)).balances;
  } catch (err) {
    balancesError = describeApiError(err);
  }

  let positions: Position[] = [];
  let positionsError: string | null = null;
  try {
    positions = (await getPositions(secret, account)).positions;
  } catch (err) {
    positionsError = describeApiError(err);
  }

  let ledger: LedgerRow[] = [];
  let ledgerCursor: string | undefined;
  let ledgerError: string | null = null;
  try {
    const res = await getLedger(secret, account, {
      limit: 50,
      cursor: searchParams.cursor,
    });
    ledger = res.data;
    ledgerCursor = res.next_cursor;
  } catch (err) {
    ledgerError = describeApiError(err);
  }

  const base = `/dashboard/env/${env.id}/accounts`;

  return (
    <section>
      <div className="flex items-baseline gap-3">
        <h2 className="font-mono text-base font-semibold">{account}</h2>
        <Link href={base} className="text-xs text-dim underline">
          all accounts
        </Link>
      </div>

      <h3 className="mt-6 text-sm font-semibold">Balances</h3>
      <div className="panel mt-2 overflow-x-auto">
        {balancesError ? (
          <div className="p-5 text-sm text-danger">{balancesError}</div>
        ) : balances.length === 0 ? (
          <div className="p-5 text-sm text-dim">No balances.</div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">Currency</th>
                <th className="px-5 py-2 font-medium">Total</th>
                <th className="px-5 py-2 font-medium">Held</th>
                <th className="px-5 py-2 font-medium">Available</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {balances.map((b) => (
                <tr key={b.currency} className="border-b border-edge/50">
                  <td className="px-5 py-2">{b.currency}</td>
                  <td className="px-5 py-2">{b.total}</td>
                  <td className="px-5 py-2">{b.held}</td>
                  <td className="px-5 py-2">{b.available}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <h3 className="mt-6 text-sm font-semibold">Positions</h3>
      <div className="panel mt-2 overflow-x-auto">
        {positionsError ? (
          <div className="p-5 text-sm text-danger">{positionsError}</div>
        ) : positions.length === 0 ? (
          <div className="p-5 text-sm text-dim">No open positions.</div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">Market</th>
                <th className="px-5 py-2 font-medium">Qty</th>
                <th className="px-5 py-2 font-medium">Avg price</th>
                <th className="px-5 py-2 font-medium">Unrealized pnl</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {positions.map((p) => (
                <tr key={p.market} className="border-b border-edge/50">
                  <td className="px-5 py-2">{p.market}</td>
                  <td className="px-5 py-2">{p.qty}</td>
                  <td className="px-5 py-2">{p.avg_price}</td>
                  <td className="px-5 py-2">{p.unrealized_pnl ?? "-"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      <h3 className="mt-6 text-sm font-semibold">Ledger</h3>
      <p className="mt-1 text-xs text-dim">
        The double entry history, newest first: this is the endpoint to
        reconcile against if the platform keeps its own books.
      </p>
      <div className="panel mt-2 overflow-x-auto">
        {ledgerError ? (
          <div className="p-5 text-sm text-danger">{ledgerError}</div>
        ) : ledger.length === 0 ? (
          <div className="p-5 text-sm text-dim">No movements yet.</div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-2 font-medium">When</th>
                <th className="px-5 py-2 font-medium">Event</th>
                <th className="px-5 py-2 font-medium">Market</th>
                <th className="px-5 py-2 font-medium">Delta</th>
                <th className="px-5 py-2 font-medium">Available after</th>
                <th className="px-5 py-2 font-medium">Note</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {ledger.map((row) => (
                <tr
                  key={`${row.market ?? "env"}-${row.seq}`}
                  className="border-b border-edge/50"
                >
                  <td className="px-5 py-2 text-dim">
                    {row.created_at.replace("T", " ").slice(0, 19)}
                  </td>
                  <td className="px-5 py-2">{row.event}</td>
                  <td className="px-5 py-2 text-dim">{row.market ?? "-"}</td>
                  <td className="px-5 py-2">
                    {row.delta} {row.currency}
                  </td>
                  <td className="px-5 py-2">{row.available}</td>
                  <td className="px-5 py-2 text-dim">{row.note ?? ""}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
      {ledgerCursor ? (
        <div className="mt-3">
          <Link
            href={`${base}/${account}?cursor=${encodeURIComponent(ledgerCursor)}`}
            className="text-sm underline"
          >
            Older movements
          </Link>
        </div>
      ) : null}
    </section>
  );
}
