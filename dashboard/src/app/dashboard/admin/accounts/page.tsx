import { Suspense } from "react";
import Link from "next/link";
import { Sparkline } from "@/components/Sparkline";
import { count, engineTime, type AccountRow } from "@/lib/adminAccounts";
import { readAccounts, USAGE_WINDOW_DAYS } from "@/lib/adminAccountsRead";

export const dynamic = "force-dynamic";

// The same last resort the fleet page carries (CLO-271). This screen fans out to
// the control plane, one call per environment, so it is the one with the most
// doors to be slow behind; every one of them is bounded, and this is what
// catches the bound that is not.
export const maxDuration = 60;

// Who is on this platform and what are they using. Until this screen the answer
// took three tabs and a join done in somebody's head: Users had the people with
// no consumption, Tenants had the consumption with no people, Fleet had the
// whole cell with neither. This replaces Users, which it contains (CLO-272).
//
// Two clocks, never mixed in one column:
//
//   Now      one cellSnapshot(), which carries every tenant on the cell in a
//            single scrape, so the whole table costs one read and not one per
//            account.
//   Window   the control plane's usage_daily, complete UTC days only, which is
//            why the heading says so and today is not in it.

function when(ts: string | null): string {
  if (!ts) return "-";
  return new Date(ts).toLocaleString("en-US", {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function utcDay(d: Date): string {
  return d.toISOString().slice(0, 10);
}

function rate(v: number): string {
  return v === 0 ? "-" : v.toFixed(1);
}

// The environment count against the org's cap, which is the number self-serve
// signup moves and the number creation refuses at (CLO-102's quota). A cap of
// zero or less is no cap, matching isOverQuota.
function envCell(row: AccountRow) {
  const held = row.environments.length;
  const cap = row.identity.maxEnvironments;
  const missing = held - row.onCell;
  return (
    <>
      {held}
      {cap !== null && cap > 0 ? (
        <span className="text-dim"> of {cap}</span>
      ) : null}
      {missing > 0 ? (
        <span
          className="ml-1 text-danger"
          title="Environments the dashboard has that the cell does not hold. The Tenants tab calls this 'missing on cell'."
        >
          ({missing} off cell)
        </span>
      ) : null}
    </>
  );
}

async function AccountsTable() {
  let reading: Awaited<ReturnType<typeof readAccounts>>;
  try {
    reading = await readAccounts();
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return (
      <div className="panel mt-4 p-6 text-sm text-danger">
        The dashboard database is unreachable: {detail}
      </div>
    );
  }

  const { rows, unattributed } = reading;
  const active = rows.filter(
    (r) => r.window.commands > 0 || r.live.commandsPerSecond > 0,
  ).length;
  const windowCommands = rows.reduce((n, r) => n + r.window.commands, 0);

  return (
    <>
      <p className="mt-4 text-sm text-dim">
        <span className="font-mono text-fg">{rows.length}</span>{" "}
        {rows.length === 1 ? "account" : "accounts"},{" "}
        <span className="font-mono text-fg">{active}</span> of them with traffic,{" "}
        <span className="font-mono text-fg">
          {windowCommands.toLocaleString("en-US")}
        </span>{" "}
        commands over {utcDay(reading.from)} to {utcDay(reading.to)} (UTC, complete
        days only, so today is not in it).
      </p>

      {reading.cellError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The cell is unreachable, so the live columns are empty: {reading.cellError}
        </div>
      ) : null}
      {reading.usagePartial ? (
        <div className="mt-4 rounded-md border border-signal/40 bg-signal/10 px-3 py-2 text-sm">
          The control plane did not answer for every environment, so the window
          columns are a floor, not a total. The rows it is missing say so.
        </div>
      ) : null}

      {rows.length === 0 ? (
        <div className="panel mt-4 p-6 text-sm text-dim">Nobody yet.</div>
      ) : (
        <div className="panel mt-4 overflow-x-auto">
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-4 py-2 font-medium">Account</th>
                <th className="px-4 py-2 font-medium">Email</th>
                <th className="px-4 py-2 font-medium">Envs</th>
                <th
                  className="px-4 py-2 font-medium"
                  title="Environments asking the sim fleet for bots. What is actually trading is Cmd/s."
                >
                  Bots
                </th>
                <th
                  className="px-4 py-2 font-medium"
                  title="Measured now, off one scrape of the cell, summed over the account's environments."
                >
                  Cmd/s
                </th>
                <th className="px-4 py-2 font-medium">Resting</th>
                <th
                  className="px-4 py-2 font-medium"
                  title="Commands over the window, from the control plane's daily rollup. Complete UTC days only."
                >
                  Commands {USAGE_WINDOW_DAYS}d
                </th>
                <th className="px-4 py-2 font-medium">Refusals {USAGE_WINDOW_DAYS}d</th>
                <th
                  className="px-4 py-2 font-medium"
                  title="Engine time over the window: the cost this account actually put on a cell."
                >
                  Engine {USAGE_WINDOW_DAYS}d
                </th>
                <th className="px-4 py-2 font-medium">Joined</th>
                <th className="px-4 py-2 font-medium">Last seen</th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {rows.map((row) => (
                <tr key={row.identity.userId} className="border-b border-edge/50">
                  <td className="px-4 py-2">
                    {row.identity.ownerLogin ? (
                      <a
                        href={`https://github.com/${row.identity.ownerLogin}`}
                        className="hover:text-accent"
                        target="_blank"
                        rel="noreferrer"
                      >
                        {row.identity.ownerLogin}
                      </a>
                    ) : (
                      "-"
                    )}
                    {row.identity.members > 1 ? (
                      <span className="text-dim"> +{row.identity.members - 1}</span>
                    ) : null}
                  </td>
                  <td className="px-4 py-2 text-dim">{row.identity.ownerEmail ?? "-"}</td>
                  <td className="px-4 py-2">{envCell(row)}</td>
                  <td className="px-4 py-2">
                    {row.botsAsked > 0 ? row.botsAsked : "-"}
                  </td>
                  <td className="px-4 py-2">{rate(row.live.commandsPerSecond)}</td>
                  <td className="px-4 py-2">{count(row.live.restingOrders)}</td>
                  <td className="px-4 py-2">
                    {count(row.window.commands)}
                    {row.window.unread > 0 ? (
                      // signal is a mark and never text (tailwind.config.ts: 1.6:1
                      // on paper), so "this number is a floor" is a dot with a
                      // title, not a coloured word.
                      <span
                        className="ml-1.5 inline-block h-1.5 w-1.5 rounded-full bg-signal align-middle"
                        title={`${row.window.unread} of this account's environments did not answer, so this is a floor, not a total.`}
                      />
                    ) : null}
                    {row.window.daily.length > 1 ? (
                      <Sparkline
                        points={row.window.daily}
                        format={(v) => `${Math.round(v).toLocaleString("en-US")} commands`}
                        label={`last ${USAGE_WINDOW_DAYS} days`}
                      />
                    ) : null}
                  </td>
                  <td className="px-4 py-2">{count(row.window.refusals)}</td>
                  <td className="px-4 py-2">{engineTime(row.window.engineNanos)}</td>
                  <td className="px-4 py-2 text-dim">{when(row.identity.joinedAt)}</td>
                  <td className="px-4 py-2 text-dim">{when(row.identity.lastSeenAt)}</td>
                </tr>
              ))}

              {unattributed.tenants.length > 0 ? (
                <tr className="border-b border-edge/50">
                  <td className="px-4 py-2 text-dim" title={unattributed.tenants.join(", ")}>
                    (no account)
                  </td>
                  <td className="px-4 py-2 text-dim">-</td>
                  <td className="px-4 py-2 text-dim">
                    {unattributed.tenants.length} tenant
                    {unattributed.tenants.length === 1 ? "" : "s"}
                  </td>
                  <td className="px-4 py-2 text-dim">-</td>
                  <td className="px-4 py-2 text-dim">
                    {rate(unattributed.live.commandsPerSecond)}
                  </td>
                  <td className="px-4 py-2 text-dim">
                    {count(unattributed.live.restingOrders)}
                  </td>
                  <td className="px-4 py-2 text-dim" colSpan={5}>
                    on the cell, owned by nobody in this table
                  </td>
                </tr>
              ) : null}
            </tbody>
          </table>
        </div>
      )}

      <p className="mt-3 text-xs text-dim">
        Cmd/s and Resting are measured now, off one scrape of the cell, and cover
        only the environments that cell holds. The {USAGE_WINDOW_DAYS} day columns
        come from the control plane&apos;s daily rollup, which only ever holds
        complete UTC days, so an account that signed up and traded today reads as
        zero there and as a rate here. The last row is what the cell is running
        for nobody in this table: env_demo, which is the public /demo and belongs
        outside the dashboard on purpose, plus any orphan a reset left behind. Per
        environment numbers, and adopting an orphan, are on{" "}
        <Link href="/dashboard/admin/tenants" className="underline-offset-2 hover:text-fg hover:underline">
          Tenants
        </Link>
        .
      </p>
    </>
  );
}

export default function AdminAccountsPage() {
  return (
    <section>
      <h2 className="text-base font-semibold">Accounts</h2>
      <p className="mt-1 text-sm text-dim">
        One row per account: who signed up, what they hold, and what they
        consume. An account here is the organization, the billing and team
        entity, not the engine&apos;s ledger account.
      </p>
      <Suspense
        fallback={
          <div className="mt-4 text-sm text-dim">
            Reading accounts, the cell and the control plane...
          </div>
        }
      >
        <AccountsTable />
      </Suspense>
    </section>
  );
}
