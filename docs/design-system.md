# The matching instrument: Clobber's design system

The system for everything Clobber puts on a screen. It ships as one stylesheet,
`site/landing/design/clobber.css`, served at `/design/clobber.css` on clobberhq.com, with a
reference page of every component and state at `/design/` (`noindex`, never linked from the
public navigation). This file is the why and the rules; the reference page is the what.

Content rules are not here: `site/CLAUDE.md` governs what a page may claim. This file governs
how it looks and behaves.

## Concept

Clobber sells a matching engine, so the identity comes from instruments of precision, financial
publications and market data systems, not from interchangeable fintech or speculative crypto.
The personality is exact, technical, direct and independent.

One visual idea does the work: **two sides meet around a central space.** Bid, spread, ask.
It appears as facing columns that range toward a central rule (the "you keep / Clobber runs"
split), as the spread line in the order book, and as a right-ranged label meeting a left-ranged
one. It is used at a few moments per page, never as the layout of the whole page.

## Tokens

Every value is a custom property on `:root`. Components read semantic aliases (`--bg`, `--fg`,
`--pos`, `--accent`), never the raw palette, so a region wrapped in `.on-ink` remaps every alias
at once and the same markup works on paper and on ink.

### Colour is function

| Token | Value | Role | Contrast |
| --- | --- | --- | --- |
| `--paper` | `#F4F3EE` | page ground | |
| `--surface` | `#FFFFFF` | functional surfaces: tables, forms, panels | |
| `--ink` | `#142029` | text on light; the ground of dark regions | 14.9 on paper |
| `--muted` | `#56646D` | secondary text on light | 5.5 on paper |
| `--rule` | `#D3D7D3` | separators; never text | |
| `--bid` | `#167A5B` | buying, positive, success | 4.8 on paper |
| `--ask` | `#BD493B` | selling, negative, error | 4.5 on paper |
| `--signal` | `#F0BB48` | the primary action on ink, and a mark on light | 9.4 on ink, 1.6 on paper |

On ink the same roles take values that clear 4.5:1 against `#142029`: `--ink-fg #F4F3EE`,
`--ink-muted #9AA8B0` (6.8), `--ink-bid #3DB58A` (6.5), `--ink-ask #E8806F` (6.1), separators
`--ink-rule #2C3A44`, raised surface `--ink-2 #1B2A34`, recessed `--ink-3 #0E171E` (code, tape).

Rules that follow from the table:

- **Signal never carries text on a light surface.** There it is a two pixel mark: the kicker's
  dash, the underline of the current navigation item, the top rule of the highlighted pricing
  column. The primary button on light is ink with paper text.
- **Bid and ask mean buying and selling first**, and success and error second. A word is never
  painted green or red to decorate it.
- **Colour is never the only channel.** Status labels carry a shape (circle good, triangle
  attention, square failure, ring idle, dashed ring disconnected, spinning ring working) and a
  word. Form errors carry a square and a sentence. Focus is a two pixel ring with a two pixel
  offset.

### Typography

Archivo (400, 500, 600, 700) for interface and prose. IBM Plex Mono (400, 500) for endpoints,
prices, quantities, sequence numbers and labels. Both from Google Fonts with `display=swap` and
real fallback stacks. Nothing else is monospace: a paragraph that mentions a price sets the price
in `.price` and leaves the sentence in Archivo.

| Style | Size | Notes |
| --- | --- | --- |
| `.display` | 44 to 88 px, fluid | Archivo 700, tracking -0.03em, line height 1.02, `text-wrap: balance` |
| `.h2` | 28 to 44 px, fluid | Archivo 700, tracking -0.02em |
| `.h3` | 18 to 22 px | Archivo 600 |
| `.lead` | 18 to 22 px | muted, on the measure |
| body | 17 to 19 px, fluid | line height 1.55, measure 65ch (`.prose`) |
| `.small`, `.caption` | 15, 13 px | |
| `.kicker`, `.label`, `.field__label` | 12 px | Plex Mono 500, uppercase, tracking 0.08em, with a signal dash before a kicker |
| `.price`, `.qty`, `.num`, `.seq` | inherit | Plex Mono, tabular lining figures, never wrapped; `.price` is 500 |
| `.unit` | 0.6em of its number | Archivo 500, muted, sits after the number |
| `.annot` | 13 px | muted, for the condition under a figure or a table |
| `.wordmark` | 22 px | Archivo 700, tracking -0.035em, "clobber" with the dot in the mark colour |

Numbers that sit in a column are tabular and right aligned. A number in prose gets thousands
separators; a number in the order book too (the script formats with `en-US`).

### Space and grid

Container 1240 px. Twelve columns from 1024 px, six from 1023 down, four from 639 down, with a
24 px gap (16 on phones). Margins are fluid, `clamp(20px, 5vw - 8px, 64px)`. The spacing scale is
4, 8, 12, 16, 24, 32, 48, 64, 96, 128 as `--s-1` to `--s-32`; sections use 64 to 96 fluid.

Space states a relationship: things that belong together sit 8 to 16 apart, things that are
siblings 24 to 32, sections 64 to 96. A gap larger than 128 is a mistake.

### Form and detail

Borders are one pixel. Radii are 2 (tags, inline code), 4 (buttons, inputs) and 6 (panels,
tables, code). Buttons are rectangles, never pills. The only shadow is `--shadow-float`, for
things that float over the page (menus). No glass, no glow, no gradients except the depth wash
in the order book, no blobs, no stock illustration, no grids of cards.

Motion is feedback: 120 ms for the smallest state changes, 160 for colour, 180 for the order
book's depth. `prefers-reduced-motion` zeroes every animation and transition, and the book stops
updating. No scroll effects, no parallax, no custom cursors, no entrance animations.

## Components

The reference page shows each one with every state. The list, so a page knows what exists:

- **Type**: `.display .h2 .h3 .lead .prose .small .caption .kicker .label .annot`, data styles
  `.price .qty .num .seq .unit`, `.wordmark`.
- **Layout**: `.container`, `.grid` with `.col-N` (and `.md-col-N`, `.sm-col-N`), `.facing`
  (the signature: `__side--bid`, `__axis`, `__side--ask`), `.section`, `.section__head`,
  `.rule` (`--strong`, `--dotted`), `.panel` (`__head __body __foot`), `.rows` (label and value).
- **Buttons and links**: `.btn` with `--primary --secondary --quiet --sm --block`, states
  hover, active, focus-visible, `[disabled]`, `.is-loading` (label hidden, spinner, `aria-busy`);
  `.link` (rule coloured underline), `.link-arrow`.
- **Navigation**: `.nav` with `__inner __links __cta __toggle`; `aria-current="page"` gets the
  mark underline; below 1024 px the links collapse behind the toggle and `.is-open` shows them.
- **Forms**: `.field` with `__label` (and `.opt` for optional), `.input .select .textarea`,
  `[aria-invalid=true]`, `[disabled]`, `__hint`, `__error` (square plus sentence); `.form-msg`
  with `--ok --err --info` and `.is-visible`.
- **Tables**: `.table-wrap` (scrolls horizontally, never the page), `.table`, `.num` cells right
  aligned; `.table--compare` with `th[scope=row]` labels, `thead th.is-hot`, a `tfoot` of actions.
- **Code**: `.code` on a surface, with `__head` and `<pre>`, tokens `.c-k .c-s .c-p .c-n .c-c .c-arrow`;
  `.copy` with `__idle __done __fail` and states `.is-done` (Copied, 1.8 s) and `.is-fail`
  (text selected instead, and says so).
- **Metrics**: `.metric` with `__value` (and `.unit`), `__what`, `__cond`, `__source`; all five
  required; `.metric--target` marks a target rather than a measurement. `.metrics` lays out four
  across, two on tablet, one on a phone.
- **Status labels**: `.tag` with `--ok --warn --err --idle --off --busy` and a `.glyph`; add
  `--on-ink` on a dark region.
- **Data states**: `.state` with `--empty --loading --off --error`, a `__title` and a sentence;
  `.skeleton` for loading bars. Empty, loading, disconnected and error are four states with four
  names. A dash is none of them.
- **Order book**: `.book` with `__head __cols __row--ask __row--bid` (`--depth` custom property
  drives the wash), `.spread` (`__bid __mid __ask`), `.tape` with `__cols` and `__row`,
  `__foot`. `.is-changed` flashes a two pixel signal rule on the row's left edge; rows never
  move and columns never change width. Simulated data is labelled in the head and the foot.
- **Facing book** (`.hbook`, the hero's instrument): bids and asks meet across a one pixel
  axis, quantities outside, prices against the axis, depth growing outward, the spread pinned
  at the foot of the axis (`__head __grid __cols--bid __cols--ask __mid __axis __level--bid
  __level--ask __foot __last`). `--levels` on the grid sets the row count and each level carries
  an explicit `grid-row`, because auto placement fills by row and would stack one side under the
  other. On the landing it has **one** state, **illustrative** (`.tag--idle`, a seeded simulation
  in the page, the foot saying so), since CLO-239: it read the sandbox demo live until then, and
  a page selling durability cannot be the least durable thing in the system. The component keeps
  its live state (`.tag--ok`, the market's real symbol, the foot naming the environment and how
  the data arrives) for a surface that has a real book to show, and the rule that goes with it is
  the one that matters: **the label says which one is on screen at all times**, and the foot
  never claims a source better than the one it has. A level the book
  does not have stays blank, which is what blank means in a book; a side with nothing in it says
  so (`.is-none`); and the row count never changes, so the instrument does not resize while a
  reader looks at it. `.hbook__tabs` (a `role="tablist"` of `.hbook__tab`) carries one tab per
  market when there is more than one, labelled by kind because the kind is the product's own word
  and does not roll at midnight the way a dated symbol does. It sits **above** the market's own
  line, not under it: the tabs choose which market the instrument is showing, so they come before
  the name of the one it settled on, the way a tab bar precedes what it opened. A reader who
  picks a tab is never moved off it by anything the instrument does on its own.
- **Candles** (`.chart`): a market's price over a window, as SVG. `__head` (symbol and kind),
  `__body` holding `__plot` (the `__svg`, plus `__mark--hi` and `__mark--lo`) and `__times`, then
  `__foot` for the last price. Up is bid, down is ask. **The SVG carries no text**: it is
  stretched to its container, and stretched text is distorted and tiny, so every label is HTML
  positioned against the drawing. The price scale is padded by a fixed fraction of its own range,
  which is what lets the two price labels sit at a constant offset whatever the numbers are.
  Drawn by hand rather than with a charting library: the pages have no build, a third party
  runtime on a public page is a dependency nobody audits, and a chart in the system's own colours
  reads as part of the instrument rather than as an embed. A market with too few bars to draw
  shows **no chart**, not an empty one: a quiet market and an upstream that is not answering look
  identical from here, and the page will not tell a reader which it was. `__times` labels the
  **window**, not a wall clock, whenever the series does not come off one: the landing's candles
  run on a simulated clock at twenty times real, so a UTC label on them would be wrong inside
  half a minute, and the axis reads `-200m` to `latest` instead.
- **Footer**: `.footer` with `__inner __links`.
- **Document** (`.doc`): the layout of a long form page. A sticky `.doc__nav` (a table of
  contents, not a menu: the set of documents, with the open one expanded into its own sections)
  beside a `.doc__body`. **The body carries no classes**, because it is generated from markdown,
  so every rule inside it selects an element. Two widths on purpose: prose sits at the measure,
  and figures, tables, code and the section rules take the whole column. A section head draws a
  rule above itself, except the one that opens the document and one the source already divided
  with a horizontal rule. `.thm`, `.proof` and `.eq` set mathematics: a claim is a named block,
  its proof is visibly a different thing. Below 1024 the sidebar collapses behind a Contents
  button; below 640 a figure keeps a legible size and scrolls, because a diagram scaled to a
  phone's width is a picture of a diagram. A table column whose data cells are all numbers is
  set in mono with tabular figures and aligned right, decided by the renderer reading the table,
  because markdown has no way to say it.

## Composition rules for a page

1. Every public page is light. Paper is the ground; sections that need to stand apart sit on a
   surface band (`.section--surface`, white with a rule above and below), never on ink. `.on-ink`
   stays in the system for an embedded dark instrument and is used on no public page today
   (decided 2026-09-06 after the first cut shipped a dark hero and two dark bands).
2. The order of a landing page is fixed: what it is and what it lets you build, how it
   integrates, why trust the matching and the ledger, what the customer keeps, which plan, how
   to start.
3. Sections alternate composition: a wide head over a full width table, a five and seven column
   split, the facing split, a table, a five and seven split again. No two adjacent sections share
   a layout.
4. One primary button per composition. The hero has one. The pricing table has one.
5. Every metric shows the number, the unit, what it measures, the conditions and the source.
   Engine time, durable acknowledgement and client round trip are three clocks and are never
   mixed in one figure.
6. Headings balance (`text-wrap: balance`) and never exceed twelve characters a line at display
   size. Check the breaks at 390, 768 and 1440 before shipping.

## How the other surfaces consume it

- **Landing** (`site/landing/index.html`): links `/design/clobber.css` and carries only page
  composition in its own `<style>`. That inline block is the only place a page may add CSS, and
  it may only lay components out, never restyle them.
- **The generated pages** (`/whitepaper/`, `/fundamentals/`, `/reliability/`, `/performance/`,
  `/solada/`, `/integrity/`): on the system since 2026-09-07. `site/page_chrome.py` builds the
  head and the top bar for both renderers, so a document is the landing with a different body.
  The prose documents use the document layer (section 17); the integrity page is composed, so it
  carries its own arrangement CSS in tokens, the way the landing does. Diagrams inside the
  markdown draw in `currentColor`, `var(--fg)`, `var(--fg-muted)` and `var(--mark)`, never in a
  hex value, so they follow the system.
- **The legal set** (`/legal/` and its seven documents, generated by `site/render_legal.py`):
  on the system from the day it was written. Same arrangement as the other generated pages, the
  document layer and no CSS of its own, which is why it inherited the corrected type scale
  without anyone editing it.
- **Docs** (`site/docs/index.html`): on the system since 2026-09-07. It is on its own hostname,
  so it links `https://clobberhq.com/design/clobber.css` absolutely, stamped like every other
  page. It keeps **every one of its own class names** and maps them onto the tokens in its own
  `<style>` block, rather than adopting the component classes: `site/snapshot.py` reads
  `codeblock`, `codehead`, `endpoint`, `note`, `nt`, `grid2`, `en` and `eu` out of that file by
  name to write `docs/api-contract.md`, so a rename there silently rewrites the contract
  snapshot. `make check-contract-snapshot` is the proof the move changed no content.
- **Dashboard** (Next.js, Tailwind, and with it the status and corridor pages): on the system
  since 2026-09-07. It does not import the stylesheet: `tailwind.config.ts` carries the palette,
  the two families (loaded with `next/font`), the radii and the one shadow, and `globals.css`
  rebuilds the four primitives it needs (`.btn`, `.btn-primary`, `.input`, `.panel`) from those.
  The token NAMES there are the dashboard's own (`ink` is the page ground, `panel` the raised
  surface, `fg` the text, `accent` is bid, `danger` is ask), because they are used semantically
  across sixty six files and renaming them would be a diff nobody could review. The mapping is a
  comment at the top of that file. Two system rules had to be applied by hand: the primary action
  on light is ink rather than the accent, and the signal marks a dot but never carries a word.

## Checks

`make check-emdash` covers the CSS and both pages. `make verify-site` compares `/design/` and
`/design/clobber.css` against the edge like every other surface. Before a change ships, the
reference page is opened at 390, 768 and 1440 and every state on it is still visible: that page
is the regression suite for the system, and a component with no specimen there is not part of it.

### Measure the widths, do not look at them

"Check it at 390" is two different questions and a screenshot answers neither. Measure both, on
every page the change touches:

- **Does the page scroll sideways?** `documentElement.scrollWidth - documentElement.clientWidth`.
  This must be **0**. Anything else is a defect, and it is the one the brief rules out by name.
- **Does a wide thing scroll inside its own box?** The same measure on each `.table-wrap`,
  `figure` or `pre`. Here a positive number is **correct**: a table that does not fit a phone is
  supposed to scroll in place rather than push the page. Zero everywhere is not the goal.

The two numbers move independently, which is why one screenshot cannot report either. A page can
look fine and scroll four pixels; a container can be clipped rather than scrollable and look
identical until someone tries to read the column that is cut off.

Measuring beats resizing, too: on a Mac with the browser under automation, `resize_window` does
not move `innerWidth`. Load the page in an offscreen iframe of the width you want and measure
inside it. That is how the legal set was checked at 390 and 768: zero page overflow on all eight
pages, and six containers legitimately scrolling at 390.

One more, after every deploy: a green pipeline is not evidence. Open the page on the apex and
confirm the stylesheet it links is the one you just shipped, by hash, not by eye. The zone
overrides the cache headers Pages sends (see `site/stylesheet_version.py`), which is exactly how
the hero's tabs once shipped unstyled on a green deploy.
