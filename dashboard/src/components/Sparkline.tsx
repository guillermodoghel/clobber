// A stat tile's trend: one series, drawn thin over a faint area so the shape
// reads at a glance, with the current reading marked. The line takes the
// direction of the window (bid green up, ask red down, muted flat) when
// `tone` asks for it. Server-rendered SVG, no
// script. The title carries the range so the line is never the only reading of
// it (a hover shows it; the number above the line is the current value).
export function Sparkline({
  points,
  format,
  label = "last hour",
  height = 28,
  tone = "neutral",
  className = "mt-2",
}: {
  // [unix ms, value], ascending
  points: [number, number][];
  // how a value reads in the tooltip, in the tile's own unit
  format: (v: number) => string;
  label?: string;
  // Drawing height in px; the width is the container's.
  height?: number;
  // "trend" colours the line by first-to-last direction.
  tone?: "neutral" | "trend";
  className?: string;
}) {
  if (points.length < 2) return null;

  const W = 100;
  const H = height;
  const PAD = 3;
  const t0 = points[0][0];
  const t1 = points[points.length - 1][0];
  let min = Infinity;
  let max = -Infinity;
  for (const [, v] of points) {
    if (v < min) min = v;
    if (v > max) max = v;
  }
  // A flat line sits mid-height instead of collapsing onto the top edge.
  const span = max - min || 1;
  const x = (t: number) =>
    t1 === t0 ? W / 2 : PAD + ((t - t0) / (t1 - t0)) * (W - 2 * PAD);
  const y = (v: number) =>
    max === min ? H / 2 : H - PAD - ((v - min) / span) * (H - 2 * PAD);
  const d = points
    .map(([t, v], i) => `${i === 0 ? "M" : "L"}${x(t).toFixed(2)} ${y(v).toFixed(2)}`)
    .join(" ");
  const [lastT, lastV] = points[points.length - 1];
  const title = `${label}: min ${format(min)}, max ${format(max)}, now ${format(lastV)}`;
  const firstV = points[0][1];
  const stroke =
    tone === "trend"
      ? lastV > firstV
        ? "#167A5B"
        : lastV < firstV
          ? "#BD493B"
          : "#56646D"
      : "#142029";
  const area = `${d} L${x(lastT).toFixed(2)} ${H} L${x(t0).toFixed(2)} ${H} Z`;

  // The svg stretches to its box (preserveAspectRatio none), which would turn
  // a circle into an ellipse, so the current-reading dot is a span placed in
  // percentages over it instead.
  return (
    <div
      className={`relative w-full ${className}`}
      style={{ height: H }}
      role="img"
      aria-label={title}
      title={title}
    >
      <svg
        className="absolute inset-0 h-full w-full overflow-visible"
        viewBox={`0 0 ${W} ${H}`}
        preserveAspectRatio="none"
        aria-hidden="true"
      >
        <path d={area} fill={stroke} fillOpacity="0.07" stroke="none" />
        <path
          d={d}
          fill="none"
          stroke={stroke}
          strokeOpacity="0.85"
          strokeWidth="1.25"
          strokeLinejoin="round"
          strokeLinecap="round"
          vectorEffect="non-scaling-stroke"
        />
      </svg>
      <span
        className="absolute h-[5px] w-[5px] -translate-x-1/2 -translate-y-1/2 rounded-full"
        style={{
          left: `${(x(lastT) / W) * 100}%`,
          top: `${(y(lastV) / H) * 100}%`,
          background: stroke,
        }}
      />
    </div>
  );
}
