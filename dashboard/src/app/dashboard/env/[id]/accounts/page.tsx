import Link from "next/link";
import { notFound } from "next/navigation";
import {
  describeApiError,
  getBalances,
  listAccounts,
  listCurrencies,
  type Account,
  type Balance,
} from "@/lib/api";
import { loadEnvironment, managementKey } from "@/lib/environments";
import { CreateAccountForm } from "@/components/CreateAccountForm";
import { CreditForm } from "@/components/CreditForm";
import { ManagementKeyNotice } from "@/components/ManagementKeyNotice";

export const dynamic = "force-dynamic";

export default async function AccountsPage({
  params,
  searchParams,
}: {
  params: { id: string };
  searchParams: { reference?: string; cursor?: string };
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

  const reference = searchParams.reference?.trim() || undefined;
  let accounts: Account[] = [];
  let nextCursor: string | undefined;
  let apiError: string | null = null;
  try {
    const res = await listAccounts(secret, {
      reference,
      cursor: searchParams.cursor,
      limit: 25,
    });
    accounts = res.data;
    nextCursor = res.next_cursor;
  } catch (err) {
    apiError = describeApiError(err);
  }

  let currencies: string[] = [];
  let currencyError: string | null = null;
  try {
    currencies = (await listCurrencies(secret)).data.map((c) => c.code);
  } catch (err) {
    currencyError = describeApiError(err);
  }

  const balances = await Promise.all(
    accounts.map(
      async (account): Promise<{ rows: Balance[]; error: string | null }> => {
        try {
          const res = await getBalances(secret, account.id);
          return { rows: res.balances, error: null };
        } catch (err) {
          return { rows: [], error: describeApiError(err) };
        }
      },
    ),
  );

  const base = `/dashboard/env/${env.id}/accounts`;

  return (
    <section>
      <h2 className="text-base font-semibold">Accounts</h2>
      <p className="mt-1 text-sm text-dim">
        Every account of the environment, listed from the API itself, however it
        was created. Search by reference: it is your own user id, unique per
        environment.
      </p>

      <div className="mt-4">
        <CreateAccountForm envId={env.id} />
      </div>

      <form method="GET" className="mt-6 flex items-center gap-2">
        <input
          type="text"
          name="reference"
          defaultValue={reference ?? ""}
          placeholder="search by reference"
          className="input w-64"
        />
        <button type="submit" className="btn">
          Search
        </button>
        {reference ? (
          <Link href={base} className="text-xs text-dim underline">
            clear
          </Link>
        ) : null}
      </form>

      {currencyError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          Currencies could not be listed, so the credit picker is empty:{" "}
          {currencyError}
        </div>
      ) : null}

      <div className="panel mt-4 overflow-x-auto">
        {apiError ? (
          <div className="p-5 text-sm text-danger">
            The account list could not be read: {apiError}
          </div>
        ) : accounts.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            {reference
              ? `No account carries the reference "${reference}".`
              : "No accounts yet. Create one above."}
          </div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-3 font-medium">Account id</th>
                <th className="px-5 py-3 font-medium">Reference</th>
                <th className="px-5 py-3 font-medium">Balances</th>
                <th className="px-5 py-3" />
              </tr>
            </thead>
            <tbody>
              {accounts.map((account, i) => {
                const balance = balances[i];
                return (
                  <tr
                    key={account.id}
                    className="border-b border-edge/50 align-top"
                  >
                    <td className="px-5 py-3 font-mono text-xs">
                      <Link
                        href={`${base}/${account.id}`}
                        className="underline decoration-edge underline-offset-2 hover:decoration-current"
                      >
                        {account.id}
                      </Link>
                    </td>
                    <td className="px-5 py-3 font-mono text-xs text-dim">
                      {account.reference || "-"}
                    </td>
                    <td className="px-5 py-3 text-xs">
                      {balance.error ? (
                        <span className="text-danger">{balance.error}</span>
                      ) : balance.rows.length === 0 ? (
                        <span className="text-dim">no balances yet</span>
                      ) : (
                        <ul className="space-y-1 font-mono">
                          {balance.rows.map((row) => (
                            <li key={row.currency}>
                              {row.currency} {row.available} available
                              <span className="text-dim">
                                {" "}
                                (total {row.total}, held {row.held})
                              </span>
                            </li>
                          ))}
                        </ul>
                      )}
                    </td>
                    <td className="px-5 py-3">
                      <CreditForm
                        envId={env.id}
                        accountId={account.id}
                        currencies={currencies}
                      />
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>

      {nextCursor ? (
        <div className="mt-3">
          <Link
            href={`${base}?${new URLSearchParams({
              ...(reference ? { reference } : {}),
              cursor: nextCursor,
            }).toString()}`}
            className="text-sm underline"
          >
            Next page
          </Link>
        </div>
      ) : null}
    </section>
  );
}
