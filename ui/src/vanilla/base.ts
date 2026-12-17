// What every widget in the kit is, and the three things they all need: a place to mount, a
// panel to draw in, and the current skin's colours.
//
// The contract is deliberately small, because it is the thing a host integrates against and the
// thing the React wrappers stand on. A widget is created by a mount function, it takes new state
// through update(), it repaints itself on retheme(), and destroy() leaves the page as it was.
// Nothing else is public: no classes to subclass, no events to register, no internal DOM to
// reach into (if a host needs to reach into the markup, that is a missing option and it should
// be reported as one).

import { CSS } from "../styles/css.js";

export type Skin = "dashboard" | "terminal" | "neon" | "contrast";

export interface Widget<S = void> {
  /** The widget's root element, already in the page. */
  readonly el: HTMLElement;
  /** Hand it new state. Cheap enough to call on every frame of the feed. */
  update(state: S): void;
  /** Re-read the skin's variables. Only the canvas widgets need it; the DOM ones inherit. */
  retheme(): void;
  /** Remove the markup and release observers, timers and listeners. */
  destroy(): void;
}

export interface BaseOptions {
  /** Element or selector the widget mounts into. Its previous content is left alone: the widget
   * appends one root element and removes exactly that on destroy. */
  target: HTMLElement | string;
  /** Skin for this widget's subtree. Omitted means it inherits whatever an ancestor declares,
   * which is how a host themes a whole page with one attribute. */
  skin?: Skin;
  /** Panel heading. Pass an empty string for a widget with no chrome. */
  title?: string;
  /** Inject the kit's stylesheet once into the document. Set false when the host links
   * dist/clobber-ui.css itself. */
  styles?: boolean;
}

const STYLE_ID = "clobber-ui-styles";

export function ensureStyles(doc: Document): void {
  if (doc.getElementById(STYLE_ID)) return;
  const style = doc.createElement("style");
  style.id = STYLE_ID;
  style.textContent = CSS;
  doc.head.appendChild(style);
}

export function resolveTarget(target: HTMLElement | string, doc: Document): HTMLElement {
  if (typeof target !== "string") return target;
  const found = doc.querySelector(target);
  if (!found) throw new Error(`@clobber/ui: no element matches ${target}`);
  return found as HTMLElement;
}

export function el<K extends keyof HTMLElementTagNameMap>(
  doc: Document,
  tag: K,
  className?: string,
  text?: string,
): HTMLElementTagNameMap[K] {
  const node = doc.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

export interface Panel {
  root: HTMLElement;
  head: HTMLElement | null;
  title: HTMLElement | null;
  meta: HTMLElement | null;
  body: HTMLElement;
  doc: Document;
}

/** panel builds the shared chrome: a bordered surface, an optional heading row with a slot for
 * status on the right, and a body the widget fills. */
export function panel(opts: BaseOptions, kind: string, bodyClass: string): Panel {
  const host = resolveTarget(opts.target, document);
  const doc = host.ownerDocument;
  if (opts.styles !== false) ensureStyles(doc);

  const root = el(doc, "div", "clb");
  root.dataset.clobber = kind;
  if (opts.skin) root.dataset.clobberSkin = opts.skin;

  let head: HTMLElement | null = null;
  let title: HTMLElement | null = null;
  let meta: HTMLElement | null = null;
  if (opts.title !== "") {
    head = el(doc, "div", "clb-head");
    title = el(doc, "div", "clb-head-title", opts.title ?? "");
    meta = el(doc, "div", "clb-head-meta");
    head.append(title, meta);
    root.appendChild(head);
  }

  const body = el(doc, "div", bodyClass);
  root.appendChild(body);
  host.appendChild(root);
  return { root, head, title, meta, body, doc };
}

/** statusDot is the connection light every live widget carries: one element, one attribute, the
 * stylesheet decides what it looks like. A resyncing feed pulses, which is the one piece of feed
 * mechanics a trader should be able to see without opening a console. */
export function statusDot(doc: Document): HTMLElement {
  const dot = el(doc, "span", "clb-dot");
  dot.dataset.status = "connecting";
  dot.title = "connecting";
  return dot;
}

export function setStatus(dot: HTMLElement, status: string): void {
  dot.dataset.status = status;
  dot.title = status;
}

export interface Theme {
  fg: string;
  muted: string;
  grid: string;
  gridSoft: string;
  bid: string;
  ask: string;
  bidWash: string;
  askWash: string;
  panel: string;
  sunken: string;
  accent: string;
  mono: string;
}

/** readTheme resolves the skin's variables to real colours. The canvas widgets cannot inherit a
 * CSS variable the way markup does, so they ask for the values and repaint; this is the only
 * bridge between the stylesheet and a canvas, and it means a host's own skin themes the charts
 * without touching JavaScript. */
export function readTheme(node: HTMLElement): Theme {
  const view = node.ownerDocument.defaultView;
  const s = view ? view.getComputedStyle(node) : null;
  const v = (name: string, fallback: string): string => {
    const got = s?.getPropertyValue(name).trim();
    return got ? got : fallback;
  };
  return {
    fg: v("--clobber-fg", "#142029"),
    muted: v("--clobber-muted", "#56646D"),
    grid: v("--clobber-grid", "#D3D7D3"),
    gridSoft: v("--clobber-grid-soft", "#E4E6E2"),
    bid: v("--clobber-bid", "#167A5B"),
    ask: v("--clobber-ask", "#BD493B"),
    bidWash: v("--clobber-bid-wash", "rgba(22,122,91,.11)"),
    askWash: v("--clobber-ask-wash", "rgba(189,73,59,.11)"),
    panel: v("--clobber-panel", "#FFFFFF"),
    sunken: v("--clobber-sunken", "#F4F3EE"),
    accent: v("--clobber-accent", "#142029"),
    mono: v("--clobber-mono", "ui-monospace, Menlo, monospace"),
  };
}

/** onSkinChange fires when any ancestor's skin attribute changes, so a canvas widget repaints
 * itself the moment a host flips the theme. Attribute-only, so the observer is cheap. */
export function onSkinChange(node: HTMLElement, cb: () => void): () => void {
  const doc = node.ownerDocument;
  const view = doc.defaultView as (Window & typeof globalThis) | null;
  if (!view || typeof view.MutationObserver !== "function") return () => {};
  const obs = new view.MutationObserver(() => cb());
  obs.observe(doc.documentElement, {
    attributes: true,
    subtree: true,
    attributeFilter: ["data-clobber-skin", "class"],
  });
  return () => obs.disconnect();
}

/** onResize watches one element's box. Canvas widgets need pixels, and pixels change without a
 * window resize (a grid cell, a collapsing sidebar), so ResizeObserver is the right instrument
 * and the window fallback exists for runtimes that lack it. */
export function onResize(node: HTMLElement, cb: () => void): () => void {
  const view = node.ownerDocument.defaultView as (Window & typeof globalThis) | null;
  if (!view) return () => {};
  if (typeof view.ResizeObserver === "function") {
    const obs = new view.ResizeObserver(() => cb());
    obs.observe(node);
    return () => obs.disconnect();
  }
  const handler = () => cb();
  view.addEventListener("resize", handler);
  return () => view.removeEventListener("resize", handler);
}

/** fitCanvas sizes a canvas to its box in device pixels and returns the CSS size plus a context
 * already scaled, so every widget draws in CSS pixels and stays sharp on a retina screen. */
export function fitCanvas(
  canvas: HTMLCanvasElement,
): { ctx: CanvasRenderingContext2D; w: number; h: number } | null {
  const view = canvas.ownerDocument.defaultView;
  const dpr = view?.devicePixelRatio ?? 1;
  const rect = canvas.getBoundingClientRect();
  const w = Math.max(1, Math.floor(rect.width));
  const h = Math.max(1, Math.floor(rect.height));
  canvas.width = Math.floor(w * dpr);
  canvas.height = Math.floor(h * dpr);
  const ctx = canvas.getContext("2d");
  if (!ctx) return null;
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, w, h);
  return { ctx, w, h };
}
