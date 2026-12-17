"use client";

// The sandbox bots panel. Two facts, read from two places and never conflated
// (CLO-109): the switch is a REQUEST the sim fleet polls, and the line above it
// is the traffic the control plane actually saw. The old panel had only the
// first and narrated it as if it were the second, which read as Off over the
// demo tenant's four live markets.
//
// The optimistic flip keeps the click honest; a refusal snaps it back with the
// reason. The reading refreshes on its own, because the interesting states
// (the fleet has not polled yet, the fleet is not serving this environment)
// are the ones that change while you are looking at the page.

import { useCallback, useEffect, useState } from "react";
import {
  readSimActivityAction,
  setSimModeAction,
  setSimRateAction,
  setSimulateActivityAction,
} from "@/app/env-actions";
import {
  DEFAULT_SIM_RATE,
  FLEET_REQUESTS_PER_SECOND,
  SIM_MODES,
  asCount,
  commandsLabel,
  describeRate,
  estimateCommands,
  isSimMode,
  presetsFor,
  toRate,
  unitsFor,
  validateRate,
  type CommandEstimate,
  type RateUnit,
  type SimMode,
} from "@/lib/simRate";
import type { SimActivitySnapshot } from "@/lib/simActivityRead";
import {
  describeSimState,
  needsDoubleBotsWarning,
  simState,
  type SimTone,
} from "@/lib/simActivity";
import { ModeDemo, STORIES } from "@/components/SimModeExplainer";

// Often enough that a request turns into a reading while the page is open,
// rarely enough that a dashboard left open all day is not a load generator.
const REFRESH_MS = 30_000;

const TONE_CLASS: Record<SimTone, string> = {
  live: "text-accent",
  pending: "text-dim",
  notice: "text-fg",
  warn: "text-danger",
  quiet: "text-dim",
};

export function SimulateActivityToggle({
  envId,
  initial,
  openMarkets,
}: {
  envId: string;
  initial: SimActivitySnapshot;
  // For the pace's commands/s estimate; null when it could not be counted.
  openMarkets: number | null;
}) {
  const [snapshot, setSnapshot] = useState(initial);
  const [pending, setPending] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const [notice, setNotice] = useState<{ ok: boolean; text: string } | null>(
    null,
  );
  // Each section answers where it was clicked, not at the top of the page.
  const [settingsNotice, setSettingsNotice] = useState<Notice | null>(null);
  const [paceNotice, setPaceNotice] = useState<Notice | null>(null);
  // The clock the labels are rendered against, moved by the same tick that
  // refreshes the reading so that "2 minutes ago" ages instead of freezing at
  // the value the server rendered.
  const [now, setNow] = useState(() => new Date());

  const refresh = useCallback(async () => {
    const res = await readSimActivityAction(envId);
    setNow(new Date());
    if (res.ok) setSnapshot(res.snapshot);
  }, [envId]);

  useEffect(() => {
    const id = setInterval(() => {
      void refresh();
    }, REFRESH_MS);
    return () => clearInterval(id);
  }, [refresh]);

  const state = simState({
    enabled: snapshot.enabled,
    reading: snapshot.reading,
    since: snapshot.since,
    now,
  });
  const said = describeSimState(state, now);

  async function apply(next: boolean) {
    setConfirming(false);
    setPending(true);
    setNotice(null);
    // Optimistic: the switch answers the click, and the reading catches up on
    // the refresh right after it.
    setSnapshot((s) => ({
      ...s,
      enabled: next,
      since: next ? new Date().toISOString() : null,
    }));
    const res = await setSimulateActivityAction(envId, next);
    if (!res.ok) {
      setSnapshot((s) => ({ ...s, enabled: !next, since: snapshot.since }));
      setNotice({ ok: false, text: res.error });
    } else {
      setNotice({ ok: true, text: res.message });
      await refresh();
    }
    setPending(false);
  }

  function flip() {
    const next = !snapshot.enabled;
    if (needsDoubleBotsWarning(state, next)) {
      setConfirming(true);
      return;
    }
    void apply(next);
  }

  return (
    <>
    <div className="panel mt-6 p-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <h3 className="text-sm font-semibold">Fleet</h3>
          <p className="mt-1 text-sm text-dim">
            {STORIES[snapshot.mode].short} The switch is a request: the sandbox
            bot fleet picks it up on its next poll, about a minute.
          </p>
          <p className={`mt-2 text-sm ${TONE_CLASS[said.tone]}`}>{said.text}</p>
          {notice ? (
            <p
              className={
                notice.ok ? "mt-1 text-xs text-accent" : "mt-1 text-xs text-danger"
              }
            >
              {notice.text}
            </p>
          ) : null}
        </div>
        <button
          type="button"
          onClick={flip}
          disabled={pending}
          className={snapshot.enabled ? "btn btn-primary" : "btn"}
          aria-pressed={snapshot.enabled}
        >
          {snapshot.enabled ? "On" : "Off"}
        </button>
      </div>
      {confirming ? (
        // The cell box runs both bot paths at once (a static CLOBBERSIM_KEY and
        // the targets listing this switch feeds), so over an environment that
        // already trades without the fleet this is not a no-op: it is a second
        // maker and taker pair on the same tenant.
        <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 p-3">
          <p className="text-sm text-fg">
            This environment is already trading without the fleet. Turning the
            fleet on starts a SECOND maker and taker pair on the same tenant,
            with its own key and its own request budget, and the first pair can
            only be stopped where it was started (the cell&apos;s clobbersim
            configuration). Turn the fleet on anyway?
          </p>
          <div className="mt-2 flex gap-2">
            <button
              type="button"
              className="btn btn-primary"
              disabled={pending}
              onClick={() => void apply(true)}
            >
              Turn on anyway
            </button>
            <button
              type="button"
              className="btn"
              disabled={pending}
              onClick={() => setConfirming(false)}
            >
              Cancel
            </button>
          </div>
        </div>
      ) : null}
    </div>

    <div className="panel mt-6 p-4">
      <ModeControl
        envId={envId}
        mode={snapshot.mode}
        onSaved={(mode, text) => {
          setSnapshot((s) => ({ ...s, mode }));
          setSettingsNotice({ ok: true, text });
        }}
        onError={(text) => setSettingsNotice({ ok: false, text })}
      />
      <SettingsNotice notice={settingsNotice} />
    </div>

    <div className="panel mt-6 p-4">
      <PaceControl
        // Keyed by mode: the presets and units are the mode's, so the
        // control starts over when the mode changes.
        key={snapshot.mode}
        envId={envId}
        mode={snapshot.mode}
        rate={snapshot.rate}
        openMarkets={openMarkets}
        onSaved={(rate, text) => {
          setSnapshot((s) => ({ ...s, rate }));
          setPaceNotice({ ok: true, text });
        }}
        onError={(text) => setPaceNotice({ ok: false, text })}
      />
      <SettingsNotice notice={paceNotice} />
    </div>
    </>
  );
}

interface Notice {
  ok: boolean;
  text: string;
}

function SettingsNotice({ notice }: { notice: Notice | null }) {
  if (!notice) return null;
  return (
    <p className={notice.ok ? "mt-2 text-xs text-accent" : "mt-2 text-xs text-danger"}>
      {notice.text}
    </p>
  );
}

// The pace (CLO-284): a preset for the common answers and a count per unit for
// the rest, from a few a second to one a day per market. Saved on its own
// button, because it is a second request with its own confirmation, not part
// of the switch.
const CUSTOM = "custom";

// The mode (CLO-286): which bots the fleet runs. Applied on change, like the
// switch, because it is one choice with its own confirmation line.
function ModeControl({
  envId,
  mode,
  onSaved,
  onError,
}: {
  envId: string;
  mode: SimMode;
  onSaved: (mode: SimMode, text: string) => void;
  onError: (text: string) => void;
}) {
  const [saving, setSaving] = useState(false);

  async function change(next: string) {
    if (!isSimMode(next) || next === mode) return;
    setSaving(true);
    const res = await setSimModeAction(envId, next);
    setSaving(false);
    if (res.ok) onSaved(next, res.message);
    else onError(res.error);
  }

  // What the demo plays: the saved mode until you look at the other one.
  const [preview, setPreview] = useState<SimMode>(mode);

  return (
    <div>
      <h3 className="text-sm font-semibold">Mode</h3>
      <p className="mt-1 text-sm text-dim">
        The difference is who supplies the liquidity: the fleet, or your own
        book. Pick a card to watch it; Use switches the fleet.
      </p>
      <div className="mt-3 grid gap-3 md:grid-cols-2" role="radiogroup" aria-label="Mode">
        {SIM_MODES.map((m) => {
          const story = STORIES[m];
          const active = m === mode;
          const shown = m === preview;
          return (
            <div
              key={m}
              className={`rounded-md border p-3 ${
                shown ? "border-fg" : "border-edge"
              }`}
            >
              <button
                type="button"
                role="radio"
                aria-checked={shown}
                onClick={() => setPreview(m)}
                className="block w-full text-left"
              >
                <span className="flex items-center justify-between gap-2">
                  <span className="text-sm font-semibold">{story.title}</span>
                  {active ? (
                    <span className="rounded border border-accent px-1.5 py-px font-mono text-[10px] text-accent">
                      in use
                    </span>
                  ) : null}
                </span>
                <span className="mt-1 block text-sm text-dim">{story.short}</span>
                <ul className="mt-2 list-disc space-y-0.5 pl-4 text-xs text-dim">
                  {story.bullets.map((b) => (
                    <li key={b}>{b}</li>
                  ))}
                </ul>
                <span className="mt-2 block text-xs text-fg">
                  Best for: <span className="text-dim">{story.bestFor}</span>
                </span>
              </button>
              {active ? null : (
                <button
                  type="button"
                  className="btn mt-3 text-xs"
                  disabled={saving}
                  onClick={() => void change(m)}
                >
                  {saving ? "Saving" : "Use this mode"}
                </button>
              )}
            </div>
          );
        })}
      </div>
      <div className="mt-3">
        <ModeDemo mode={preview} />
      </div>
    </div>
  );
}

function PaceControl({
  envId,
  mode,
  rate,
  openMarkets,
  onSaved,
  onError,
}: {
  envId: string;
  mode: SimMode;
  rate: number | null;
  openMarkets: number | null;
  onSaved: (rate: number, text: string) => void;
  onError: (text: string) => void;
}) {
  const presets = presetsFor(mode);
  const units = unitsFor(mode);
  const current = rate ?? DEFAULT_SIM_RATE;
  const presetOf = (r: number) =>
    presets.find((p) => Math.abs(p.rate - r) / r < 1e-6)?.label ?? CUSTOM;
  const [choice, setChoice] = useState(presetOf(current));
  const start = asCount(current, units);
  const [count, setCount] = useState(String(start.n));
  const [unit, setUnit] = useState<RateUnit>(start.unit);
  const [saving, setSaving] = useState(false);

  const wanted =
    choice === CUSTOM
      ? toRate(Number(count), unit)
      : (presets.find((p) => p.label === choice)?.rate ?? current);
  const invalid = validateRate(wanted, mode);
  const unchanged = Math.abs(wanted - current) / current < 1e-6;

  async function save() {
    if (invalid) return onError(invalid);
    setSaving(true);
    const res = await setSimRateAction(envId, wanted);
    setSaving(false);
    if (res.ok) onSaved(wanted, res.message);
    else onError(res.error);
  }

  const estimate = invalid ? null : estimateCommands(wanted, mode, openMarkets);

  return (
    <div>
      <h3 className="text-sm font-semibold">Pace</h3>
      <div className="mt-2 flex flex-wrap items-end gap-3">
        <label className="text-sm">
          <span className="block text-xs text-dim">
            {mode === "flow" ? "Actions across the environment" : "Trades per market"}
          </span>
          <select
            id="sim-pace"
            className="mt-1 rounded-md border border-edge bg-transparent px-2 py-1 text-sm"
            value={choice}
            onChange={(e) => setChoice(e.target.value)}
          >
            {presets.map((p) => (
              <option key={p.label} value={p.label}>
                {p.label}
              </option>
            ))}
            <option value={CUSTOM}>Custom</option>
          </select>
        </label>
        {choice === CUSTOM ? (
          <div className="flex items-end gap-2 text-sm">
            <label>
              <span className="block text-xs text-dim">
                {mode === "flow" ? "Actions" : "Trades"}
              </span>
              <input
                id="sim-pace-count"
                inputMode="decimal"
                className="mt-1 w-20 rounded-md border border-edge bg-transparent px-2 py-1 font-mono text-sm"
                value={count}
                onChange={(e) => setCount(e.target.value)}
              />
            </label>
            <label>
              <span className="block text-xs text-dim">per</span>
              <select
                id="sim-pace-unit"
                className="mt-1 rounded-md border border-edge bg-transparent px-2 py-1 text-sm"
                value={unit}
                onChange={(e) => setUnit(e.target.value as RateUnit)}
              >
                {units.map((u) => (
                  <option key={u} value={u}>
                    {u}
                  </option>
                ))}
              </select>
            </label>
          </div>
        ) : null}
        <button
          type="button"
          className="btn"
          disabled={saving || unchanged || invalid !== null}
          onClick={() => void save()}
        >
          {saving ? "Saving" : "Set pace"}
        </button>
      </div>
      {estimate ? <EstimateLine estimate={estimate} mode={mode} markets={openMarkets} /> : null}
      <p className={`mt-2 text-xs ${invalid ? "text-danger" : "text-dim"}`}>
        {invalid ??
          (mode === "flow"
            ? `Now: ${describeRate(rate, mode)}. One budget for the whole environment, spread over its open markets (a trader holding something goes back to its own markets more often), so more markets means fewer actions each. An action is a buy, a resting bid, a resting offer of what the trader bought, or a cancel.`
            : `Now: ${describeRate(rate)}. The taker crosses the spread at this pace in every open market, and the maker requotes less often as it slows. Above about one a second the environment's bot budget, 8 requests a second, is what limits it.`)}
      </p>
    </div>
  );
}

// The pace in the unit the overview reads, so "30 a minute" and the
// Commands/s tile can be compared: an estimate from the fleet's arithmetic
// (simRate.ts's estimateCommands), said as one.
function EstimateLine({
  estimate,
  mode,
  markets,
}: {
  estimate: CommandEstimate;
  mode: SimMode;
  markets: number | null;
}) {
  let text: string;
  if (mode === "flow") {
    text = `${commandsLabel(estimate.perSecond ?? 0)} on the engine, one order or cancel per action, whatever the number of markets.`;
  } else if (estimate.perSecond === null) {
    text = `${commandsLabel(estimate.perMarket ?? 0)} per open market on the engine: the taker's orders plus the maker's requotes (a cancel_all and up to 10 orders each).`;
  } else {
    const where = `${markets} open ${markets === 1 ? "market" : "markets"}`;
    text = estimate.budgetBound
      ? `${commandsLabel(estimate.perSecond)} on the engine at ${where}: the fleet's budget of ${FLEET_REQUESTS_PER_SECOND} requests a second binds before this pace does, so a faster pace adds nothing here.`
      : `${commandsLabel(estimate.perSecond)} on the engine at ${where} (${commandsLabel(estimate.perMarket ?? 0).replace("~", "")} each): the taker's orders plus the maker's requotes, a cancel_all and up to 10 orders each.`;
  }
  return <p className="mt-2 text-sm font-medium text-fg">{text}</p>;
}
