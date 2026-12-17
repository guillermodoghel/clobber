"use client";

// A QR code as inline SVG, from src/lib/qr.ts, so a deposit address can go
// from the screen to a phone wallet without a library in the bundle.
//
// The code is always painted light on dark modules over a white plate: the
// dashboard is a dark theme, and a scanner wants the contrast the spec assumes.

import { useMemo } from "react";
import { qrMatrix, qrPath } from "@/lib/qr";

const QUIET = 4; // the quiet zone the spec asks for, in modules

export function QrCode({
  text,
  size = 168,
  label,
}: {
  text: string;
  size?: number;
  label: string;
}) {
  const code = useMemo(() => {
    try {
      const modules = qrMatrix(text);
      return { dim: modules.length + QUIET * 2, path: qrPath(modules, QUIET) };
    } catch {
      return null;
    }
  }, [text]);

  if (!code) {
    // Nothing scannable, but the address itself is always on screen as text.
    return (
      <p className="text-xs text-dim">
        This address is too long to draw as a QR code. Copy it instead.
      </p>
    );
  }

  return (
    <svg
      role="img"
      aria-label={label}
      viewBox={`0 0 ${code.dim} ${code.dim}`}
      width={size}
      height={size}
      className="rounded-md border border-edge bg-white"
      shapeRendering="crispEdges"
    >
      <rect width={code.dim} height={code.dim} fill="#ffffff" />
      <path d={code.path} fill="#142029" />
    </svg>
  );
}
