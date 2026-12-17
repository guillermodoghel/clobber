// Shown when the dashboard cannot use this environment's management key: the
// environment predates the management key (created before the dashboard started
// minting one), or the stored key does not decrypt. Either way the screen says
// so plainly instead of half working.
export function ManagementKeyNotice({ error }: { error?: string }) {
  return (
    <div className="panel border-danger/40 p-5">
      <h2 className="text-sm font-semibold text-danger">
        Management key missing
      </h2>
      <p className="mt-2 text-sm text-dim">
        {error ??
          "This environment was created before the dashboard held a management key of its own, so it cannot call the API on your behalf."}{" "}
        Recreate this environment to use the currencies, markets and accounts
        screens. Your existing API keys keep working: everything here is also
        doable with a curl against the documented API.
      </p>
    </div>
  );
}
