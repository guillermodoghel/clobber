import { notFound } from "next/navigation";
import { describeApiError, listCurrencies, type Currency } from "@/lib/api";
import { loadEnvironment, managementKey } from "@/lib/environments";
import { CreateCurrencyForm } from "@/components/CreateCurrencyForm";
import { ManagementKeyNotice } from "@/components/ManagementKeyNotice";

export const dynamic = "force-dynamic";

export default async function CurrenciesPage({
  params,
}: {
  params: { id: string };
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

  let currencies: Currency[] | null = null;
  let error: string | null = null;
  try {
    currencies = (await listCurrencies(key.secret)).data;
  } catch (err) {
    error = describeApiError(err);
  }

  return (
    <section>
      <h2 className="text-base font-semibold">Currencies</h2>
      <p className="mt-1 text-sm text-dim">
        A currency is a code plus a scale, and the scale is immutable once the
        currency exists; sandbox environments start empty, so define what you
        settle in before creating a market.
      </p>

      <div className="mt-4">
        <CreateCurrencyForm envId={env.id} />
      </div>

      <div className="panel mt-6 overflow-x-auto">
        {error ? (
          <div className="p-5 text-sm text-danger">
            Currencies could not be listed: {error}
          </div>
        ) : currencies && currencies.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            No currencies yet. Add one above.
          </div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-3 font-medium">Code</th>
                <th className="px-5 py-3 font-medium">Scale</th>
                <th className="px-5 py-3 font-medium">Name</th>
                <th className="px-5 py-3 font-medium">Created</th>
              </tr>
            </thead>
            <tbody>
              {(currencies ?? []).map((currency) => (
                <tr key={currency.code} className="border-b border-edge/50">
                  <td className="px-5 py-3 font-mono text-xs">
                    {currency.code}
                  </td>
                  <td className="px-5 py-3 font-mono text-xs">
                    {currency.scale}
                  </td>
                  <td className="px-5 py-3 text-xs text-dim">
                    {currency.name || "-"}
                  </td>
                  <td className="px-5 py-3 text-xs text-dim">
                    {new Date(currency.created_at).toLocaleString("en-US")}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
    </section>
  );
}
