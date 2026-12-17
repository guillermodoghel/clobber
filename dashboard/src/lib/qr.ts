// A minimal QR encoder, dependency free, so a deposit address can be scanned
// off the screen by a phone wallet without pulling a library into the bundle.
//
// Deliberately narrow: byte mode only, error correction level M, versions 1 to
// 10 (up to 213 bytes, which covers every Solana base58 address and every
// Cardano bech32 address by a wide margin). Everything here is the published
// QR spec (ISO/IEC 18004): the tables below are the standard ones, restricted
// to the versions this file supports.
//
// Structure follows the well known reference decomposition: encode the payload
// into data codewords, split into blocks, append Reed-Solomon parity, draw the
// function patterns, zigzag the codewords in, then pick the mask with the best
// penalty score.

// Total codewords (data + error correction) per version, v1 to v10.
const TOTAL_CODEWORDS = [26, 44, 70, 100, 134, 172, 196, 242, 292, 346];

// Error correction level M: parity codewords per block, and block count.
// Data codewords per block follow: the short blocks come first, the remainder
// is spread one codeword at a time over the trailing blocks.
const ECC_PER_BLOCK = [10, 16, 26, 18, 24, 16, 18, 22, 22, 26];
const BLOCKS = [1, 1, 1, 2, 2, 4, 4, 4, 5, 5];

// Alignment pattern centre coordinates per version.
const ALIGNMENT: number[][] = [
  [],
  [6, 18],
  [6, 22],
  [6, 26],
  [6, 30],
  [6, 34],
  [6, 22, 38],
  [6, 24, 42],
  [6, 26, 46],
  [6, 28, 50],
];

const MAX_VERSION = 10;
// The format bit pattern for error correction level M.
const ECL_FORMAT_BITS = 0;

function getBit(x: number, i: number): boolean {
  return ((x >>> i) & 1) !== 0;
}

// gfMul multiplies in GF(2^8) modulo the QR primitive polynomial 0x11d.
function gfMul(x: number, y: number): number {
  let z = 0;
  for (let i = 7; i >= 0; i--) {
    z = (z << 1) ^ ((z >>> 7) * 0x11d);
    z ^= ((y >>> i) & 1) * x;
  }
  return z & 0xff;
}

// rsGenerator returns the divisor polynomial for `degree` parity codewords,
// coefficients highest power first, the leading 1 implicit.
function rsGenerator(degree: number): number[] {
  const result = new Array<number>(degree).fill(0);
  result[degree - 1] = 1;
  let root = 1;
  for (let i = 0; i < degree; i++) {
    for (let j = 0; j < degree; j++) {
      result[j] = gfMul(result[j], root);
      if (j + 1 < degree) result[j] ^= result[j + 1];
    }
    root = gfMul(root, 0x02);
  }
  return result;
}

// rsRemainder is the parity block: data divided by the generator polynomial.
function rsRemainder(data: number[], gen: number[]): number[] {
  const result = new Array<number>(gen.length).fill(0);
  for (const b of data) {
    const factor = b ^ (result.shift() as number);
    result.push(0);
    for (let i = 0; i < gen.length; i++) {
      result[i] ^= gfMul(gen[i], factor);
    }
  }
  return result;
}

function countBits(version: number): number {
  // Byte mode character count indicator: 8 bits through version 9, 16 after.
  return version <= 9 ? 8 : 16;
}

function dataCodewords(version: number): number {
  const v = version - 1;
  return TOTAL_CODEWORDS[v] - ECC_PER_BLOCK[v] * BLOCKS[v];
}

function pickVersion(byteLen: number): number {
  for (let version = 1; version <= MAX_VERSION; version++) {
    const capacityBits = dataCodewords(version) * 8;
    if (4 + countBits(version) + byteLen * 8 <= capacityBits) return version;
  }
  throw new Error("qr: payload too long for this encoder");
}

// codewordsFor turns the payload into the interleaved data plus parity stream.
function codewordsFor(bytes: Uint8Array, version: number): number[] {
  const bits: boolean[] = [];
  const push = (value: number, width: number) => {
    for (let i = width - 1; i >= 0; i--) bits.push(getBit(value, i));
  };
  push(0b0100, 4); // byte mode
  push(bytes.length, countBits(version));
  for (const b of bytes) push(b, 8);

  const capacityBits = dataCodewords(version) * 8;
  // Terminator, then pad to a whole codeword, then the alternating pad bytes.
  for (let i = 0; i < 4 && bits.length < capacityBits; i++) bits.push(false);
  while (bits.length % 8 !== 0) bits.push(false);

  const data: number[] = [];
  for (let i = 0; i < bits.length; i += 8) {
    let byte = 0;
    for (let j = 0; j < 8; j++) byte = (byte << 1) | (bits[i + j] ? 1 : 0);
    data.push(byte);
  }
  for (let pad = 0xec; data.length < dataCodewords(version); pad ^= 0xec ^ 0x11) {
    data.push(pad);
  }

  const v = version - 1;
  const numBlocks = BLOCKS[v];
  const eccLen = ECC_PER_BLOCK[v];
  const shortLen = Math.floor(data.length / numBlocks);
  const numLong = data.length - shortLen * numBlocks;
  const gen = rsGenerator(eccLen);

  const blocks: number[][] = [];
  const parity: number[][] = [];
  let at = 0;
  for (let i = 0; i < numBlocks; i++) {
    const len = shortLen + (i >= numBlocks - numLong ? 1 : 0);
    const block = data.slice(at, at + len);
    at += len;
    blocks.push(block);
    parity.push(rsRemainder(block, gen));
  }

  // Interleave: one codeword from each block in turn, data then parity. The
  // short blocks simply have nothing to give on the last data pass.
  const out: number[] = [];
  for (let i = 0; i < shortLen + (numLong > 0 ? 1 : 0); i++) {
    for (const block of blocks) if (i < block.length) out.push(block[i]);
  }
  for (let i = 0; i < eccLen; i++) {
    for (const block of parity) out.push(block[i]);
  }
  return out;
}

class Symbol_ {
  readonly size: number;
  readonly modules: boolean[][];
  private readonly reserved: boolean[][];

  constructor(readonly version: number) {
    this.size = version * 4 + 17;
    this.modules = Array.from({ length: this.size }, () =>
      new Array<boolean>(this.size).fill(false),
    );
    this.reserved = Array.from({ length: this.size }, () =>
      new Array<boolean>(this.size).fill(false),
    );
  }

  // set writes a function module: dark or light, and never carries data.
  private set(x: number, y: number, dark: boolean): void {
    this.modules[y][x] = dark;
    this.reserved[y][x] = true;
  }

  isReserved(x: number, y: number): boolean {
    return this.reserved[y][x];
  }

  drawFunctionPatterns(): void {
    for (let i = 0; i < this.size; i++) {
      this.set(6, i, i % 2 === 0);
      this.set(i, 6, i % 2 === 0);
    }
    this.drawFinder(3, 3);
    this.drawFinder(this.size - 4, 3);
    this.drawFinder(3, this.size - 4);

    const centres = ALIGNMENT[this.version - 1];
    for (let i = 0; i < centres.length; i++) {
      for (let j = 0; j < centres.length; j++) {
        // The three corners are already finder patterns.
        const corner =
          (i === 0 && j === 0) ||
          (i === 0 && j === centres.length - 1) ||
          (i === centres.length - 1 && j === 0);
        if (!corner) this.drawAlignment(centres[i], centres[j]);
      }
    }

    this.drawFormat(0); // placeholder, redrawn once the mask is chosen
    this.drawVersion();
  }

  private drawFinder(cx: number, cy: number): void {
    for (let dy = -4; dy <= 4; dy++) {
      for (let dx = -4; dx <= 4; dx++) {
        const x = cx + dx;
        const y = cy + dy;
        if (x < 0 || x >= this.size || y < 0 || y >= this.size) continue;
        const ring = Math.max(Math.abs(dx), Math.abs(dy));
        this.set(x, y, ring !== 2 && ring !== 4);
      }
    }
  }

  private drawAlignment(cx: number, cy: number): void {
    for (let dy = -2; dy <= 2; dy++) {
      for (let dx = -2; dx <= 2; dx++) {
        this.set(cx + dx, cy + dy, Math.max(Math.abs(dx), Math.abs(dy)) !== 1);
      }
    }
  }

  drawFormat(mask: number): void {
    const value = (ECL_FORMAT_BITS << 3) | mask;
    let rem = value;
    for (let i = 0; i < 10; i++) rem = (rem << 1) ^ ((rem >>> 9) * 0x537);
    const bits = ((value << 10) | rem) ^ 0x5412;

    for (let i = 0; i <= 5; i++) this.set(8, i, getBit(bits, i));
    this.set(8, 7, getBit(bits, 6));
    this.set(8, 8, getBit(bits, 7));
    this.set(7, 8, getBit(bits, 8));
    for (let i = 9; i < 15; i++) this.set(14 - i, 8, getBit(bits, i));

    for (let i = 0; i < 8; i++) {
      this.set(this.size - 1 - i, 8, getBit(bits, i));
    }
    for (let i = 8; i < 15; i++) {
      this.set(8, this.size - 15 + i, getBit(bits, i));
    }
    this.set(8, this.size - 8, true); // the always dark module
  }

  private drawVersion(): void {
    if (this.version < 7) return;
    let rem = this.version;
    for (let i = 0; i < 12; i++) rem = (rem << 1) ^ ((rem >>> 11) * 0x1f25);
    const bits = (this.version << 12) | rem;
    for (let i = 0; i < 18; i++) {
      const bit = getBit(bits, i);
      const a = this.size - 11 + (i % 3);
      const b = Math.floor(i / 3);
      this.set(a, b, bit);
      this.set(b, a, bit);
    }
  }

  drawCodewords(codewords: number[]): void {
    let i = 0;
    const total = codewords.length * 8;
    for (let right = this.size - 1; right >= 1; right -= 2) {
      if (right === 6) right = 5; // the vertical timing column is skipped
      for (let vert = 0; vert < this.size; vert++) {
        for (let j = 0; j < 2; j++) {
          const x = right - j;
          const upward = ((right + 1) & 2) === 0;
          const y = upward ? this.size - 1 - vert : vert;
          if (!this.reserved[y][x] && i < total) {
            this.modules[y][x] = getBit(codewords[i >>> 3], 7 - (i & 7));
            i++;
          }
          // Modules past the payload stay light: those are the remainder bits.
        }
      }
    }
  }

  // applyMask toggles every data module the mask selects. It is its own
  // inverse, which is how the mask search undoes a candidate.
  applyMask(mask: number): void {
    for (let y = 0; y < this.size; y++) {
      for (let x = 0; x < this.size; x++) {
        if (this.reserved[y][x]) continue;
        let invert = false;
        switch (mask) {
          case 0:
            invert = (x + y) % 2 === 0;
            break;
          case 1:
            invert = y % 2 === 0;
            break;
          case 2:
            invert = x % 3 === 0;
            break;
          case 3:
            invert = (x + y) % 3 === 0;
            break;
          case 4:
            invert = (Math.floor(x / 3) + Math.floor(y / 2)) % 2 === 0;
            break;
          case 5:
            invert = ((x * y) % 2) + ((x * y) % 3) === 0;
            break;
          case 6:
            invert = (((x * y) % 2) + ((x * y) % 3)) % 2 === 0;
            break;
          default:
            invert = (((x + y) % 2) + ((x * y) % 3)) % 2 === 0;
            break;
        }
        if (invert) this.modules[y][x] = !this.modules[y][x];
      }
    }
  }

  // penalty is the standard mask score: long runs, blocks, finder lookalikes
  // and dark/light imbalance. Lower is better.
  penalty(): number {
    const n = this.size;
    let score = 0;

    const line = (get: (i: number) => boolean): void => {
      let run = 1;
      for (let i = 1; i < n; i++) {
        if (get(i) === get(i - 1)) {
          run++;
          if (run === 5) score += 3;
          else if (run > 5) score += 1;
        } else {
          run = 1;
        }
      }
    };
    for (let y = 0; y < n; y++) line((x) => this.modules[y][x]);
    for (let x = 0; x < n; x++) line((y) => this.modules[y][x]);

    for (let y = 0; y < n - 1; y++) {
      for (let x = 0; x < n - 1; x++) {
        const a = this.modules[y][x];
        if (
          a === this.modules[y][x + 1] &&
          a === this.modules[y + 1][x] &&
          a === this.modules[y + 1][x + 1]
        ) {
          score += 3;
        }
      }
    }

    // 1:1:3:1:1 surrounded by four light modules, in either orientation.
    const finder = [true, false, true, true, true, false, true];
    const light4 = [false, false, false, false];
    const forward = [...finder, ...light4];
    const backward = [...light4, ...finder];
    const matches = (get: (i: number) => boolean, at: number, pat: boolean[]) => {
      for (let k = 0; k < pat.length; k++) {
        if (get(at + k) !== pat[k]) return false;
      }
      return true;
    };
    const scan = (get: (i: number) => boolean): void => {
      for (let i = 0; i + 11 <= n; i++) {
        if (matches(get, i, forward)) score += 40;
        if (matches(get, i, backward)) score += 40;
      }
    };
    for (let y = 0; y < n; y++) scan((x) => this.modules[y][x]);
    for (let x = 0; x < n; x++) scan((y) => this.modules[y][x]);

    let dark = 0;
    for (const row of this.modules) for (const m of row) if (m) dark++;
    const total = n * n;
    // Deviation from half, in whole steps of five percent.
    const k = Math.floor(Math.abs(dark * 20 - total * 10) / total);
    score += k * 10;

    return score;
  }
}

// qrMatrix encodes text as a QR symbol and returns its modules, row major,
// true where the module is dark. The quiet zone is the caller's business.
export function qrMatrix(text: string): boolean[][] {
  const bytes = new TextEncoder().encode(text);
  const version = pickVersion(bytes.length);
  const symbol = new Symbol_(version);
  symbol.drawFunctionPatterns();
  symbol.drawCodewords(codewordsFor(bytes, version));

  let best = -1;
  let bestScore = Number.POSITIVE_INFINITY;
  for (let mask = 0; mask < 8; mask++) {
    symbol.applyMask(mask);
    symbol.drawFormat(mask);
    const score = symbol.penalty();
    if (score < bestScore) {
      bestScore = score;
      best = mask;
    }
    symbol.applyMask(mask); // undo
  }
  symbol.applyMask(best);
  symbol.drawFormat(best);
  return symbol.modules;
}

// qrPath renders the modules as a single SVG path, one square per dark module,
// offset by a quiet zone of `quiet` modules.
export function qrPath(modules: boolean[][], quiet: number): string {
  const parts: string[] = [];
  for (let y = 0; y < modules.length; y++) {
    for (let x = 0; x < modules[y].length; x++) {
      if (modules[y][x]) parts.push(`M${x + quiet} ${y + quiet}h1v1h-1z`);
    }
  }
  return parts.join("");
}
