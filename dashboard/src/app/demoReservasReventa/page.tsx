import type { Metadata } from "next";
import { DM_Mono, Hanken_Grotesk, Young_Serif } from "next/font/google";
import { stateView, type StateView } from "@/lib/reservasStore";
import { ReservasApp } from "./ReservasApp";
import "./reservas.css";

// The reservations demo (CLO-283): a restaurant that sells its tables through
// Clobber and lets them be resold on the same books, with a simulated crowd of
// people and AI agents moving a few times a minute. Everything on it is a real
// order on a real cell, in the demo's own environment; the model is in
// src/lib/reservas.ts.

export const dynamic = "force-dynamic";

export const metadata: Metadata = {
  title: "Cinder & Rye Reservations",
  description:
    "A Clobber demo: restaurant reservations priced per table, with official resale on an order book.",
};

const display = Young_Serif({ weight: "400", subsets: ["latin"], variable: "--rsv-display" });
const body = Hanken_Grotesk({ weight: ["400", "500", "600", "700"], subsets: ["latin"], variable: "--rsv-body" });
const mono = DM_Mono({ weight: ["400", "500"], subsets: ["latin"], variable: "--rsv-mono" });

export default async function ReservasPage() {
  let initial: StateView | null = null;
  let error: string | null = null;
  try {
    initial = await stateView(Date.now());
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }
  return (
    <div className={`rsv ${display.variable} ${body.variable} ${mono.variable}`}>
      <ReservasApp initial={initial} initialError={error} />
    </div>
  );
}
