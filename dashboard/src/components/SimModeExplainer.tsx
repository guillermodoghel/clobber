"use client";

// The two simulation modes, shown instead of named. A select with "Maker and
// taker bots" and "Traders against your own book" asked the reader to know
// clobbersim to choose; this plays a few scripted steps of each against a toy
// book, so the difference (who supplies the liquidity) is something you watch.
//
// The scripts are hand written, not a simulation: they are the fleet's
// behaviour as cmd/clobbersim/maker.go, taker.go and flow.go describe it, one
// action a frame. Choosing a mode is the Use button, not the preview: looking
// at the other mode must not change what the fleet does.

import { useEffect, useState } from "react";
import type { SimMode } from "@/lib/simRate";

type Side = "bid" | "ask";

interface Level {
  price: string;
  side: Side;
  qty: number;
  who: string;
}

interface Frame {
  // Who acts in this frame, and the one sentence of what they do.
  actor: string;
  says: string;
  book: Level[];
  // A trade printed by this frame, if any.
  trade?: { price: string; side: "buy" | "sell"; who: string };
}

interface ModeStory {
  title: string;
  short: string;
  bestFor: string;
  bullets: string[];
  frames: Frame[];
}

const MM: Level[] = [
  { price: "0.54", side: "ask", qty: 15, who: "maker" },
  { price: "0.53", side: "ask", qty: 10, who: "maker" },
  { price: "0.52", side: "ask", qty: 5, who: "maker" },
  { price: "0.48", side: "bid", qty: 5, who: "maker" },
  { price: "0.47", side: "bid", qty: 10, who: "maker" },
  { price: "0.46", side: "bid", qty: 15, who: "maker" },
];

const MM_UP: Level[] = [
  { price: "0.55", side: "ask", qty: 15, who: "maker" },
  { price: "0.54", side: "ask", qty: 10, who: "maker" },
  { price: "0.53", side: "ask", qty: 5, who: "maker" },
  { price: "0.49", side: "bid", qty: 5, who: "maker" },
  { price: "0.48", side: "bid", qty: 10, who: "maker" },
  { price: "0.47", side: "bid", qty: 15, who: "maker" },
];

const YOURS: Level[] = [
  { price: "130", side: "ask", qty: 1, who: "you" },
  { price: "125", side: "ask", qty: 1, who: "you" },
  { price: "120", side: "ask", qty: 1, who: "you" },
];

function without(book: Level[], price: string): Level[] {
  return book.filter((l) => l.price !== price);
}

function withLevel(book: Level[], level: Level): Level[] {
  return [...without(book, level.price), level];
}

export const STORIES: Record<SimMode, ModeStory> = {
  maker_taker: {
    title: "Maker and taker bots",
    short: "The fleet brings the whole market: a maker quotes, a taker trades against it.",
    bestFor: "An empty sandbox you want to look alive, or a UI to build against.",
    bullets: [
      "One maker per open market quotes a ladder of 5 levels a side around a fair value that random walks.",
      "One taker per market crosses the spread at the pace you set.",
      "The faucet funds both bots, minting what a market needs, pair base included.",
      "Costs grow with markets: every market has its own pair.",
    ],
    frames: [
      {
        actor: "maker",
        says: "The maker quotes a ladder on both sides of its fair value, 0.50.",
        book: MM,
      },
      {
        actor: "taker",
        says: "The taker arrives and buys the best ask: a trade at 0.52.",
        book: without(MM, "0.52"),
        trade: { price: "0.52", side: "buy", who: "taker" },
      },
      {
        actor: "maker",
        says: "Two seconds later the maker requotes: cancel_all, then a new ladder one tick higher.",
        book: MM_UP,
      },
      {
        actor: "taker",
        says: "The taker comes back and sells into the best bid: a trade at 0.49.",
        book: without(MM_UP, "0.49"),
        trade: { price: "0.49", side: "sell", who: "taker" },
      },
      {
        actor: "maker",
        says: "The maker requotes again. It loops like this in every open market.",
        book: MM,
      },
    ],
  },
  flow: {
    title: "Traders against your own book",
    short: "Your book, your prices: a crowd of traders only buys, bids and resells.",
    bestFor: "An environment whose venue already quotes its own liquidity (tickets, reservations).",
    bullets: [
      "No maker: nobody quotes prices your venue would not.",
      "A crowd of 5 trader accounts takes one action at a time, across every market.",
      "Nothing is minted: a trader only sells what it bought, so resale falls out of the crowd.",
      "The pace is for the whole environment, so 400 markets cost what 4 do.",
    ],
    frames: [
      {
        actor: "you",
        says: "Your venue's own offers are the book. The crowd adds no liquidity of its own.",
        book: YOURS,
      },
      {
        actor: "trader A",
        says: "Trader A buys what is offered: the best ask, 120.",
        book: without(YOURS, "120"),
        trade: { price: "120", side: "buy", who: "trader A" },
      },
      {
        actor: "trader B",
        says: "Trader B rests a bid a few per cent below the best ask.",
        book: withLevel(without(YOURS, "120"), {
          price: "118",
          side: "bid",
          qty: 1,
          who: "trader B",
        }),
      },
      {
        actor: "trader A",
        says: "Trader A offers back what it bought, above what it paid: a resale at 128.",
        book: withLevel(
          withLevel(without(YOURS, "120"), { price: "118", side: "bid", qty: 1, who: "trader B" }),
          { price: "128", side: "ask", qty: 1, who: "trader A" },
        ),
      },
      {
        actor: "trader C",
        says: "Trader C buys the best ask, your 125. Next it may buy A's resale at 128.",
        book: withLevel(
          withLevel(without(without(YOURS, "120"), "125"), {
            price: "118",
            side: "bid",
            qty: 1,
            who: "trader B",
          }),
          { price: "128", side: "ask", qty: 1, who: "trader A" },
        ),
        trade: { price: "125", side: "buy", who: "trader C" },
      },
      {
        actor: "trader B",
        says: "Trader B's bid went stale, so it cancels it. A cancel is an action too.",
        book: withLevel(without(without(YOURS, "120"), "125"), {
          price: "128",
          side: "ask",
          qty: 1,
          who: "trader A",
        }),
      },
    ],
  },
};

const STEP_MS = 2200;

function usePrefersReducedMotion(): boolean {
  const [reduced, setReduced] = useState(false);
  useEffect(() => {
    const q = window.matchMedia("(prefers-reduced-motion: reduce)");
    setReduced(q.matches);
    const on = () => setReduced(q.matches);
    q.addEventListener("change", on);
    return () => q.removeEventListener("change", on);
  }, []);
  return reduced;
}

// The price rows a story ever shows, so the ladder keeps its shape between
// frames and a level appearing or leaving reads as motion, not as a reflow.
function priceRows(story: ModeStory): string[] {
  const all = new Set<string>();
  for (const f of story.frames) for (const l of f.book) all.add(l.price);
  return [...all].sort((a, b) => Number(b) - Number(a));
}

function levelKey(l: Level | undefined): string {
  return l ? `${l.side}:${l.qty}:${l.who}` : "";
}

export function ModeDemo({ mode }: { mode: SimMode }) {
  const story = STORIES[mode];
  const reduced = usePrefersReducedMotion();
  const [step, setStep] = useState(0);
  const [playing, setPlaying] = useState(true);
  const running = playing && !reduced;

  useEffect(() => {
    setStep(0);
  }, [mode]);

  useEffect(() => {
    if (!running) return;
    const id = setInterval(
      () => setStep((s) => (s + 1) % story.frames.length),
      STEP_MS,
    );
    return () => clearInterval(id);
  }, [running, story.frames.length]);

  const frame = story.frames[step % story.frames.length];
  const prev =
    story.frames[(step + story.frames.length - 1) % story.frames.length];
  const rows = priceRows(story);
  const maxQty = Math.max(...story.frames.flatMap((f) => f.book.map((l) => l.qty)));
  const at = (book: Level[], price: string) => book.find((l) => l.price === price);

  return (
    <div className="rounded-md border border-edge bg-ink p-3">
      <div className="flex items-center justify-between gap-2">
        <span className="font-mono text-[11px] uppercase tracking-wide text-dim">
          {story.title}: step {step + 1} of {story.frames.length}
        </span>
        <div className="flex gap-1">
          <button
            type="button"
            className="btn px-2 py-0.5 text-xs"
            onClick={() => setStep((s) => (s + story.frames.length - 1) % story.frames.length)}
            aria-label="Previous step"
          >
            &lsaquo;
          </button>
          {reduced ? null : (
            <button
              type="button"
              className="btn px-2 py-0.5 text-xs"
              onClick={() => setPlaying((p) => !p)}
            >
              {playing ? "Pause" : "Play"}
            </button>
          )}
          <button
            type="button"
            className="btn px-2 py-0.5 text-xs"
            onClick={() => setStep((s) => (s + 1) % story.frames.length)}
            aria-label="Next step"
          >
            &rsaquo;
          </button>
        </div>
      </div>

      <div className="mt-3 grid gap-4 sm:grid-cols-[minmax(0,19rem)_minmax(0,1fr)]">
        <div className="font-mono text-xs" aria-hidden="true">
          <div className="grid grid-cols-[1fr_3rem_1fr] pb-1 text-[10px] text-dim">
            <span className="text-right">bids</span>
            <span className="text-center">price</span>
            <span>asks</span>
          </div>
          {rows.map((price) => {
            const level = at(frame.book, price);
            const changed = levelKey(level) !== levelKey(at(prev.book, price));
            const traded = frame.trade?.price === price;
            const width = level ? `${Math.max(60, (level.qty / maxQty) * 100)}%` : "0%";
            const bar = (side: Side) =>
              level && level.side === side ? (
                <div
                  className={`flex h-5 items-center overflow-hidden whitespace-nowrap px-1 text-[10px] text-panel transition-all duration-500 ${
                    side === "bid" ? "ml-auto justify-end bg-accent" : "justify-start bg-danger"
                  }`}
                  style={{ width }}
                  title={level.who}
                >
                  {level.who}
                </div>
              ) : (
                <div className="h-5" />
              );
            return (
              <div
                key={price}
                className={`grid grid-cols-[1fr_3rem_1fr] items-center gap-1 py-px transition-colors duration-500 ${
                  traded ? "bg-signal/60" : changed ? "bg-signal/20" : ""
                }`}
              >
                {bar("bid")}
                <span className="text-center text-fg">{price}</span>
                {bar("ask")}
              </div>
            );
          })}
        </div>

        <div className="min-w-0">
          <p className="text-xs text-dim">
            <span className="rounded border border-edge bg-panel px-1.5 py-px font-mono text-[11px] text-fg">
              {frame.actor}
            </span>
          </p>
          <p className="mt-2 min-h-[3rem] text-sm text-fg" aria-live="polite">
            {frame.says}
          </p>
          <p className="mt-2 font-mono text-xs text-dim">
            {frame.trade ? (
              <>
                trade{" "}
                <span className={frame.trade.side === "buy" ? "text-accent" : "text-danger"}>
                  {frame.trade.side} {frame.trade.price}
                </span>{" "}
                by {frame.trade.who}
              </>
            ) : (
              "no trade this step"
            )}
          </p>
          <div className="mt-3 flex gap-1" aria-hidden="true">
            {story.frames.map((_, i) => (
              <span
                key={i}
                className={`h-1 flex-1 rounded ${i === step ? "bg-fg" : "bg-edge"}`}
              />
            ))}
          </div>
        </div>
      </div>
    </div>
  );
}
