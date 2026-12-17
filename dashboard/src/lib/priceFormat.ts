// How a price, a quantity and a volume are written in a LIST (CLO-124).
//
// The feed sends decimal strings at full currency scale, which is right for a
// wire format and wrong for a table: SOL-ADA arrives as "4850.290000" and the
// six trailing zeros carry no information a reader wants, while the column
// they widen is the reason the markets table stopped fitting on a screen. And
// because the string's length changes with the value, every ticker frame
// resized the column under the cursor.
//
// So a list cell shows the precision the MARKET itself defines, its tick size,
// and the exact string stays in the cell's title. Nothing here rounds a value
// that is then used for anything: this is display, and the only consumer is a
// table cell.
//
// Pure, so priceFormat.test.ts drives it, house style (halts.ts, limits.ts,
// simActivity.ts).

// The dash every column uses for "no reading". One character, one meaning:
// nothing came, as opposed to a zero somebody measured.
export const NO_READING = "-";

// decimalsFromTick reads how many decimals a tick size actually distinguishes:
// "0.01" is two, "1" is none, and "0.010000" is still two, because trailing
// zeros are scale, not precision. An unparseable tick falls back to two, which
// is what a price column looked like before this existed.
export function decimalsFromTick(tick: string | undefined): number {
  if (!tick || !Number.isFinite(Number(tick))) return 2;
  const dot = tick.indexOf(".");
  if (dot < 0) return 0;
  const fraction = tick.slice(dot + 1).replace(/0+$/, "");
  return fraction.length;
}

// formatDecimal writes a decimal string with a fixed number of decimals, so a
// column of them lines up and keeps its width as the values move. A value the
// number line cannot hold (longer than a float's honest range) comes back
// untouched rather than mangled.
export function formatDecimal(
  value: string | undefined | null,
  decimals: number,
): string {
  if (value === undefined || value === null || value === "") return NO_READING;
  const n = Number(value);
  if (!Number.isFinite(n) || Math.abs(n) >= 1e15) return value;
  return n.toFixed(Math.max(0, Math.min(decimals, 12)));
}

// formatVolume is the same idea for a traded amount, where the interesting
// digits are at the other end: thousands get separators and no decimals, and
// small amounts keep two so a market that trades fractions does not read as
// zero.
export function formatVolume(value: string | undefined | null): string {
  if (value === undefined || value === null || value === "") return NO_READING;
  const n = Number(value);
  if (!Number.isFinite(n)) return value;
  if (Math.abs(n) >= 1000) {
    return Math.round(n).toLocaleString("en-US");
  }
  if (n === 0) return "0";
  return n.toFixed(2);
}
