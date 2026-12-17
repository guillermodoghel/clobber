import type { Metadata } from "next";
import { Big_Shoulders_Display, DM_Mono, Instrument_Sans } from "next/font/google";
import { stateView, type StateView } from "@/lib/entradasStore";
import { EntradasApp } from "./EntradasApp";
import "./entradas.css";

// The concert tickets demo (CLO-289): a stadium residency whose box office
// sells every section on its own book, in price tiers, and lets fans and AI
// agents resell on the same book under a cap, with the sandbox fleet's crowd
// trading around the clock. Everything on it is a real order on a real cell,
// in the demo's own environment; the model is in src/lib/entradas.ts.

export const dynamic = "force-dynamic";

export const metadata: Metadata = {
  title: "Juniper Vale at Meridian Stadium: tickets",
  description:
    "A Clobber demo: stadium concert tickets sold in price tiers and resold fan to fan on the same order book, under a cap.",
};

const display = Big_Shoulders_Display({ weight: ["700", "800", "900"], subsets: ["latin"], variable: "--tix-display" });
const body = Instrument_Sans({ weight: ["400", "500", "600", "700"], subsets: ["latin"], variable: "--tix-body" });
const mono = DM_Mono({ weight: ["400", "500"], subsets: ["latin"], variable: "--tix-mono" });

export default async function EntradasPage() {
  let initial: StateView | null = null;
  let error: string | null = null;
  try {
    initial = await stateView(Date.now());
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }
  return (
    <div className={`tix ${display.variable} ${body.variable} ${mono.variable}`}>
      <EntradasApp initial={initial} initialError={error} />
    </div>
  );
}
