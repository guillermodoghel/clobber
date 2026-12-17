// Order channels: five surfaces that are not the ticket, placing into the same book.
//
// The kit's write side is one function type. `SubmitAdapter` takes a `SubmitOrder` and answers
// whether it was placed, and the ticket is only the first thing that fills that object in. A text
// message, a bot callback, a wallet signature and an agent's tool call are the same integration
// with a different front door: something produces the order fields, your backend holds the key,
// the fill comes back on the public feed. This file is the demo of that claim.
//
// What is real here: the parser, the order fields, the venue (the same simulator the rest of the
// page runs on, crossing against the same ladder), and the fill, which arrives back through the
// feed client rather than through a return value. What is simulated: the phone, the bots, the
// wallet when no provider is installed, and the agent, which is a script and says so on the page.
// Nothing here talks to Twilio, Telegram, Meta or a model, and the page never claims it does.

const CHANNELS = ["sms", "telegram", "whatsapp", "wallet", "agent"];

/** The grammar a message has to pass before it is an order. It is deliberately small: a side, a
 * size, an optional price, an optional lifetime. On your side this runs on your backend, where
 * the key lives, and the reply it produces is what the sender reads, so every refusal here says
 * what would have worked. */
export function parseOrder(text, market) {
  const words = String(text ?? "")
    .trim()
    .toLowerCase()
    .replace(/,/g, "")
    .split(/\s+/)
    .filter(Boolean);
  if (words.length === 0) return { ok: false, error: "empty message" };

  const first = words.shift();
  const side = first === "buy" || first === "b" ? "buy" : first === "sell" || first === "s" ? "sell" : null;
  if (!side) return { ok: false, error: `start with buy or sell, as in "buy 25 @ ${market.tickSize ?? "0.62"}"` };

  let qty = null;
  let price = null;
  let type = "limit";
  let timeInForce = "ioc";
  let postOnly = false;
  let symbol = market.symbol;

  for (let i = 0; i < words.length; i++) {
    const w = words[i];
    if (w === "@" || w === "at") continue;
    if (w === "market" || w === "mkt") {
      type = "market";
      continue;
    }
    if (w === "gtc" || w === "ioc" || w === "fok") {
      timeInForce = w;
      continue;
    }
    if (w === "post" || w === "post-only" || w === "postonly") {
      postOnly = true;
      timeInForce = "gtc";
      continue;
    }
    const numeric = /^\$?\d+(\.\d+)?$/.test(w);
    if (numeric) {
      const value = w.replace("$", "");
      if (qty === null) qty = value;
      else if (price === null) price = value;
      continue;
    }
    // Anything else that is not a number is read as a symbol, so "buy 25 rain @ 0.62" works and
    // a typo comes back as a named market rather than as a silent order on the wrong one.
    if (/^[a-z0-9-]+$/.test(w)) symbol = w.toUpperCase();
  }

  if (qty === null) return { ok: false, error: "how many? as in \"buy 25 @ 0.62\"" };
  if (type === "limit" && price === null) return { ok: false, error: "at what price? add \"@ 0.62\", or say \"market\"" };
  if (symbol !== market.symbol) {
    return { ok: false, error: `this number trades ${market.symbol} only` };
  }
  if (market.lotSize && !isMultiple(qty, market.lotSize)) {
    return { ok: false, error: `size moves in steps of ${market.lotSize}` };
  }
  if (type === "limit") {
    if (market.tickSize && !isMultiple(price, market.tickSize)) {
      return { ok: false, error: `price moves in steps of ${market.tickSize}` };
    }
    if (market.kind === "binary" && (Number(price) <= 0 || Number(price) >= 1)) {
      return { ok: false, error: "a binary price sits between 0.01 and 0.99" };
    }
  }
  return {
    ok: true,
    order: { market: market.symbol, side, type, price: type === "limit" ? price : undefined, qty, timeInForce, postOnly },
  };
}

/** The tick and lot check, in decimal, because 0.62 / 0.01 is 61.99999999999999 in binary
 * floating point and a ticket that refuses a valid price is worse than one that never checked. */
function isMultiple(value, step) {
  const places = Math.max(decimalsOf(value), decimalsOf(step));
  const scaled = Math.round(Number(value) * 10 ** places);
  const stepScaled = Math.round(Number(step) * 10 ** places);
  return stepScaled > 0 && scaled % stepScaled === 0;
}

function decimalsOf(s) {
  const dot = String(s).indexOf(".");
  return dot === -1 ? 0 : String(s).length - dot - 1;
}

function describe(order) {
  const price = order.type === "market" ? "market" : order.price;
  return `${order.side} ${order.qty} ${order.market} @ ${price}`;
}

/** The one sentence a channel sends back. It reports what the venue answered and nothing else:
 * no balance, no position, no fee, because this page has no ledger and a demo that invents one
 * is a demo that lies about the product. */
function receiptText(result) {
  if (!result.ok) return `rejected: ${result.error}`;
  if (result.status === "filled") return `filled ${result.filledQty} @ ${result.avgPrice} avg, ${result.orderId}`;
  if (result.status === "partially_filled") {
    return `${result.filledQty} filled @ ${result.avgPrice} avg, ${result.restingQty} resting, ${result.orderId}`;
  }
  if (result.status === "open") return `resting ${result.restingQty}, ${result.orderId}`;
  return `expired unfilled, ${result.orderId}`;
}

/** What the scripted agent does with an instruction, kept out here because it is the one piece of
 * this file with a rule worth testing: an agent that can spend money refuses what it cannot read
 * instead of guessing, and a limit is a ceiling on a buy and a floor on a sell, so half of the
 * obvious phrasings mean the opposite of what they say. */
export function planOrder(text, market, touch) {
  const lower = String(text ?? "").toLowerCase();
  const side = /\bsell\b/.test(lower) ? "sell" : "buy";
  const qtyMatch = lower.match(/\b(\d+(?:\.\d+)?)\b/);
  const qty = qtyMatch ? qtyMatch[1] : null;
  if (!qty) return { ok: false, error: "no size in the instruction, and I will not pick one" };

  const order = (price, timeInForce) => ({
    market: market.symbol,
    side,
    type: "limit",
    price,
    qty,
    timeInForce,
    postOnly: false,
  });

  const ceiling = lower.match(/(?:under|below|at most|max)\s*\$?(\d+(?:\.\d+)?)/);
  const floor = lower.match(/(?:over|above|at least|min)\s*\$?(\d+(?:\.\d+)?)/);
  const atMatch = lower.match(/(?:@|at)\s*\$?(\d+(?:\.\d+)?)/);

  if (/\bat the touch\b|\btouch\b/.test(lower)) {
    const price = side === "buy" ? touch.ask : touch.bid;
    if (!price) return { ok: false, error: "no touch to read, the book is empty" };
    const verb = side === "buy" ? "taking the offer" : "hitting the bid";
    return { ok: true, reason: `${verb} at ${price}, ioc`, order: order(price, "ioc") };
  }
  // A limit is a ceiling on a buy and a floor on a sell. An agent that quietly picks one sells a
  // position at a price its owner never agreed to, so this one says which word it needs.
  if (ceiling && side === "sell") {
    return {
      ok: false,
      error: `a sell limit is a floor, not a ceiling. Say "over ${ceiling[1]}" if ${ceiling[1]} is your worst acceptable price.`,
    };
  }
  if (floor && side === "buy") {
    return {
      ok: false,
      error: `a buy limit is a ceiling. Say "under ${floor[1]}" if ${floor[1]} is the most you will pay.`,
    };
  }
  const bound = ceiling ?? floor;
  if (bound) {
    return { ok: true, reason: `limit ${bound[1]}, ioc, so nothing rests on the book`, order: order(bound[1], "ioc") };
  }
  if (atMatch) {
    return { ok: true, reason: `explicit price ${atMatch[1]}`, order: order(atMatch[1], "gtc") };
  }
  return { ok: false, error: '"cheap" is not a price. Say "under 0.55", or "at the touch".' };
}

export function mountChannels(opts) {
  const doc = opts.root.ownerDocument;
  const market = opts.market;
  const submit = opts.submit;
  const log = opts.log ?? (() => {});
  const el = (tag, cls, text) => {
    const node = doc.createElement(tag);
    if (cls) node.className = cls;
    if (text !== undefined) node.textContent = text;
    return node;
  };

  const timers = [];
  const later = (fn, ms) => timers.push(setTimeout(fn, ms));

  /** Every surface funnels through here, which is the point of the section: five doors, one
   * order, one venue. The result comes back to the surface for its receipt, and the fill itself
   * reaches the page the way a real one does, on the feed, drawn by the kit's own tape. */
  function place(order, via) {
    const result = submit(order);
    log(`${via}: ${describe(order)} ${result.ok ? "-> " + result.status : "-> " + result.error}`, result.ok ? "good" : "warn");
    return result;
  }

  const top = () => opts.venue.top(market.symbol) ?? { bid: null, ask: null, last: null };

  // ---------------------------------------------------------------- a chat surface
  // SMS, Telegram and WhatsApp differ in their furniture and in nothing else, so they are one
  // widget with three costumes. The differences that matter are in the code beside them: which
  // field carries the sender, and which one is safe to use as an idempotency key.
  function chat(spec) {
    const root = el("div", `chan chan-${spec.kind}`);
    const head = el("div", "chanhead");
    head.append(el("span", "chanwho", spec.who), el("span", "simtag", "simulated"));
    const thread = el("div", "thread");
    const compose = el("form", "compose");
    const input = el("input");
    input.type = "text";
    input.placeholder = spec.placeholder;
    input.setAttribute("aria-label", `message to ${spec.who}`);
    const send = el("button", null, spec.sendLabel ?? "send");
    send.type = "submit";
    compose.append(input, send);
    const chips = el("div", "chips");
    root.append(head, thread, chips, compose);

    const bubble = (from, text, cls) => {
      const row = el("div", `bubrow ${from}`);
      const bub = el("div", `bub ${from}${cls ? " " + cls : ""}`, text);
      row.appendChild(bub);
      thread.appendChild(row);
      thread.scrollTop = thread.scrollHeight;
      return bub;
    };

    const keyboard = (buttons) => {
      const row = el("div", "kbd");
      for (const [label, value] of buttons) {
        const b = el("button", "key", label);
        b.type = "button";
        b.addEventListener("click", () => handle(value, label));
        row.appendChild(b);
      }
      thread.appendChild(row);
      thread.scrollTop = thread.scrollHeight;
      return row;
    };

    function handle(text, shownAs) {
      bubble("you", shownAs ?? text);
      input.value = "";
      later(() => spec.onMessage({ text, bubble, keyboard, receipt }), spec.latency ?? 420);
    }

    /** A receipt as the channel's own furniture: WhatsApp answers with a card, the other two
     * answer with a line, which is what each one actually supports. */
    function receipt(result, order) {
      if (!result.ok) return bubble("them", `rejected: ${result.error}`, "bad");
      const card = el("div", "receipt");
      const rows = [
        ["market", order.market],
        ["side", `${order.side} ${order.qty}`],
        ["avg price", result.avgPrice ?? "no fill"],
        ["status", result.status],
        ["order", result.orderId],
      ];
      for (const [k, v] of rows) {
        const line = el("div", "rrow");
        line.append(el("span", "rk", k), el("span", "rv", v));
        card.appendChild(line);
      }
      const row = el("div", "bubrow them");
      const bub = el("div", "bub them card");
      bub.appendChild(card);
      row.appendChild(bub);
      thread.appendChild(row);
      thread.scrollTop = thread.scrollHeight;
      return bub;
    }

    compose.addEventListener("submit", (ev) => {
      ev.preventDefault();
      const text = input.value.trim();
      if (text) handle(text);
    });

    const chipButtons = [];
    for (const chip of spec.chips) {
      const b = el("button", "chip");
      b.type = "button";
      b.addEventListener("click", () => handle(chip.value(top()), chip.label(top())));
      chips.appendChild(b);
      chipButtons.push({ b, chip });
    }
    const paintChips = () => {
      const t = top();
      for (const { b, chip } of chipButtons) b.textContent = chip.label(t);
    };
    paintChips();

    spec.greeting({ bubble, keyboard });
    return { root, paintChips };
  }

  // ---------------------------------------------------------------- SMS
  const sms = chat({
    kind: "sms",
    who: "CLOBBER 24587",
    placeholder: "buy 25 @ 0.62",
    latency: 520,
    chips: [
      { label: (t) => `buy 25 @ ${t.ask ?? "0.62"}`, value: (t) => `buy 25 @ ${t.ask ?? "0.62"}` },
      { label: (t) => `sell 25 @ ${t.bid ?? "0.61"}`, value: (t) => `sell 25 @ ${t.bid ?? "0.61"}` },
      { label: () => "help", value: () => "help" },
    ],
    greeting: ({ bubble }) => {
      bubble("them", `Clobber sandbox. Text an order for ${market.symbol}: BUY 25 @ 0.62. Text HELP for the grammar.`);
    },
    onMessage: ({ text, bubble, receipt }) => {
      if (/^help$/i.test(text.trim())) {
        bubble("them", "BUY|SELL <size> @ <price>, or BUY <size> MARKET. Add IOC, FOK or POST. Sizes move in 1, prices in 0.01.");
        return;
      }
      const read = parseOrder(text, market);
      if (!read.ok) {
        bubble("them", read.error, "bad");
        return;
      }
      const result = place(read.order, "sms");
      bubble("them", receiptText(result), result.ok ? "good" : "bad");
    },
  });

  // ---------------------------------------------------------------- Telegram
  const telegram = chat({
    kind: "telegram",
    who: "@clobber_bot",
    placeholder: "/buy 25 @ 0.62",
    chips: [
      { label: () => "/book", value: () => "/book" },
      { label: (t) => `buy 50 @ ${t.ask ?? "0.62"}`, value: (t) => `buy 50 @ ${t.ask ?? "0.62"}` },
      { label: () => "sell 50 market", value: () => "sell 50 market" },
    ],
    greeting: ({ bubble, keyboard }) => {
      bubble("them", `I quote ${market.symbol}. Tap a price, or type an order.`);
      const t = top();
      keyboard([
        [`Buy 25 @ ${t.ask ?? "0.62"}`, `buy 25 @ ${t.ask ?? "0.62"}`],
        [`Sell 25 @ ${t.bid ?? "0.61"}`, `sell 25 @ ${t.bid ?? "0.61"}`],
        ["Book", "/book"],
      ]);
    },
    onMessage: ({ text, bubble, keyboard }) => {
      const clean = text.trim().replace(/^\/(buy|sell)/i, "$1");
      if (/^\/?book$/i.test(clean)) {
        const t = top();
        bubble("them", `${market.symbol}\nbid ${t.bid} x ${t.bidQty}\nask ${t.ask} x ${t.askQty}\nlast ${t.last}`, "mono");
        return;
      }
      const read = parseOrder(clean, market);
      if (!read.ok) {
        bubble("them", read.error, "bad");
        return;
      }
      const result = place(read.order, "telegram");
      bubble("them", receiptText(result), result.ok ? "good" : "bad");
      const t = top();
      keyboard([
        [`Buy 25 @ ${t.ask ?? "0.62"}`, `buy 25 @ ${t.ask ?? "0.62"}`],
        [`Sell 25 @ ${t.bid ?? "0.61"}`, `sell 25 @ ${t.bid ?? "0.61"}`],
      ]);
    },
  });

  // ---------------------------------------------------------------- WhatsApp
  const whatsapp = chat({
    kind: "whatsapp",
    who: "Clobber Markets",
    placeholder: "buy 25 @ 0.62",
    chips: [
      { label: (t) => `buy 25 @ ${t.ask ?? "0.62"}`, value: (t) => `buy 25 @ ${t.ask ?? "0.62"}` },
      { label: () => "sell 25 market", value: () => "sell 25 market" },
      { label: () => "price", value: () => "price" },
    ],
    greeting: ({ bubble }) => {
      bubble("them", `Clobber Markets, business account. Send an order for ${market.symbol}, or "price" for the touch.`);
    },
    onMessage: ({ text, bubble, receipt }) => {
      if (/^price$/i.test(text.trim())) {
        const t = top();
        bubble("them", `${market.symbol}: ${t.bid} bid, ${t.ask} ask, ${t.last} last.`);
        return;
      }
      const read = parseOrder(text, market);
      if (!read.ok) {
        bubble("them", read.error, "bad");
        return;
      }
      const result = place(read.order, "whatsapp");
      receipt(result, read.order);
    },
  });

  // ---------------------------------------------------------------- browser wallet
  // The wallet never holds a trading key: it holds an address, and a signature is how the address
  // says it meant the order. A real integration has two halves, and both are in the code beside
  // this: the browser signs typed data, the backend recovers the signer and places with its own
  // key, or mints that address an account key and lets the browser place directly.
  function walletSurface() {
    const root = el("div", "chan chan-wallet");
    const head = el("div", "chanhead");
    const who = el("span", "chanwho", "Browser wallet");
    const tag = el("span", "simtag", "simulated");
    head.append(who, tag);
    const body = el("div", "wallet");
    root.append(head, body);

    const addressRow = el("div", "wrow");
    const connect = el("button", "wbtn");
    connect.type = "button";
    connect.textContent = "Connect wallet";
    const address = el("span", "waddr", "not connected");
    addressRow.append(address, connect);

    const form = el("div", "wform");
    const sideSel = el("select");
    for (const s of ["buy", "sell"]) {
      const o = el("option", null, s);
      o.value = s;
      sideSel.appendChild(o);
    }
    const qtyIn = el("input");
    qtyIn.type = "text";
    qtyIn.value = "25";
    qtyIn.setAttribute("aria-label", "size");
    const priceIn = el("input");
    priceIn.type = "text";
    priceIn.setAttribute("aria-label", "price");
    form.append(labelled("side", sideSel), labelled("size", qtyIn), labelled("price", priceIn));

    const preview = el("pre", "wdata");
    const sign = el("button", "wbtn primary", "Sign order intent");
    sign.type = "button";
    const steps = el("div", "wsteps");

    body.append(addressRow, form, preview, sign, steps);

    function labelled(text, control) {
      const wrap = el("label", "wfield");
      wrap.append(el("span", "wlabel", text), control);
      return wrap;
    }

    let account = null;
    let nonce = 1;

    const typedData = () => ({
      domain: { name: "Clobber", version: "1", chainId: 1 },
      primaryType: "Order",
      types: {
        Order: [
          { name: "market", type: "string" },
          { name: "side", type: "string" },
          { name: "price", type: "string" },
          { name: "qty", type: "string" },
          { name: "nonce", type: "uint256" },
          { name: "expiry", type: "uint256" },
        ],
      },
      message: {
        market: market.symbol,
        side: sideSel.value,
        price: priceIn.value.trim(),
        qty: qtyIn.value.trim(),
        nonce,
        expiry: Math.floor(Date.now() / 1000) + 60,
      },
    });

    const paint = () => {
      preview.textContent = JSON.stringify(typedData().message, null, 2);
    };
    for (const control of [sideSel, qtyIn, priceIn]) control.addEventListener("input", paint);
    sideSel.addEventListener("change", paint);

    const step = (text, cls) => {
      const row = el("div", `wstep ${cls ?? ""}`, text);
      steps.appendChild(row);
      while (steps.childElementCount > 5) steps.firstElementChild.remove();
      return row;
    };

    const shorten = (s) => (s.length > 14 ? `${s.slice(0, 8)}...${s.slice(-6)}` : s);

    connect.addEventListener("click", async () => {
      const provider = typeof window !== "undefined" ? window.ethereum : null;
      if (provider?.request) {
        // The wallet's own prompt is a window this page does not control and cannot hurry, so the
        // button says where the reader should be looking instead of sitting there unchanged.
        connect.disabled = true;
        connect.textContent = "check your wallet";
        try {
          const accounts = await provider.request({ method: "eth_requestAccounts" });
          account = accounts?.[0] ?? null;
          if (account) {
            tag.textContent = "live wallet";
            address.textContent = shorten(account);
            connect.textContent = "Connected";
            connect.disabled = false;
            log(`wallet: connected ${shorten(account)} through the injected provider`, "good");
            return;
          }
        } catch (err) {
          log(`wallet: the provider refused, falling back to a simulated address (${err?.message ?? err})`, "warn");
        } finally {
          connect.disabled = false;
        }
      }
      // No wallet installed, or the reader said no. The demo keeps working and says which one it
      // is, because a page that draws a fake address without saying so is the same page that
      // draws a fake fill without saying so.
      account = "0xA1b2C3d4E5f60718293a4B5c6D7e8F9012345678";
      tag.textContent = "simulated";
      address.textContent = shorten(account);
      connect.textContent = "Reconnect";
      log("wallet: no injected provider, using a simulated address", "warn");
    });

    sign.addEventListener("click", async () => {
      if (!account) {
        step("connect a wallet first", "bad");
        return;
      }
      const data = typedData();
      let signature = null;
      const provider = typeof window !== "undefined" ? window.ethereum : null;
      if (provider?.request && account.startsWith("0x") && tag.textContent === "live wallet") {
        try {
          signature = await provider.request({
            method: "eth_signTypedData_v4",
            params: [account, JSON.stringify(data)],
          });
          step(`signed in the wallet: ${shorten(signature)}`, "good");
        } catch (err) {
          step(`the wallet refused: ${err?.message ?? err}`, "bad");
          return;
        }
      }
      if (!signature) {
        signature = "0x" + Array.from({ length: 16 }, () => Math.floor(Math.random() * 256).toString(16).padStart(2, "0")).join("");
        step(`signature (simulated): ${shorten(signature)}`, "");
      }
      step(`backend recovers ${shorten(account)} and finds its account`, "");
      const order = {
        market: market.symbol,
        side: data.message.side,
        type: "limit",
        price: data.message.price,
        qty: data.message.qty,
        timeInForce: "ioc",
        postOnly: false,
      };
      const read = parseOrder(`${order.side} ${order.qty} @ ${order.price}`, market);
      if (!read.ok) {
        step(read.error, "bad");
        return;
      }
      const result = place(read.order, "wallet");
      step(receiptText(result), result.ok ? "good" : "bad");
      nonce += 1;
      paint();
    });

    const refresh = () => {
      if (doc.activeElement !== priceIn && !priceIn.value) priceIn.value = top().ask ?? "0.62";
      paint();
    };
    refresh();
    return { root, paintChips: refresh };
  }
  const wallet = walletSurface();

  // ---------------------------------------------------------------- agent
  // An agent is a caller with a tool, and the tool's arguments are the order fields. The steps
  // drawn here are the ones a real run produces: it reads the touch, it emits a tool call, the
  // call is executed against the API, and the result comes back into the transcript. What is
  // scripted is the model: this page runs no inference, and the header says so.
  function agentSurface() {
    const root = el("div", "chan chan-agent");
    const head = el("div", "chanhead");
    head.append(el("span", "chanwho", "place_order agent"), el("span", "simtag", "scripted, no model"));
    const transcript = el("div", "agent");
    const compose = el("form", "compose");
    const input = el("input");
    input.type = "text";
    input.placeholder = "buy 25 at the touch";
    input.setAttribute("aria-label", "instruction for the agent");
    const send = el("button", null, "run");
    send.type = "submit";
    compose.append(input, send);
    const chips = el("div", "chips");
    const PROMPTS = ["buy 25 at the touch", "sell 40 over 0.55", "sell 40 under 0.55"];
    for (const prompt of PROMPTS) {
      const b = el("button", "chip", prompt);
      b.type = "button";
      b.addEventListener("click", () => run(prompt));
      chips.appendChild(b);
    }
    root.append(head, transcript, chips, compose);

    const step = (label, text, cls) => {
      const row = el("div", `arow ${cls ?? ""}`);
      row.append(el("span", "alabel", label));
      const value = el("div", "aval", text);
      row.appendChild(value);
      transcript.appendChild(row);
      transcript.scrollTop = transcript.scrollHeight;
      return value;
    };

    function run(prompt) {
      input.value = "";
      step("you", prompt, "you");
      later(() => {
        const plan = planOrder(prompt, market, top());
        if (!plan.ok) {
          step("agent", plan.error, "bad");
          return;
        }
        const t = top();
        step("reads", `feed: ${market.symbol} ${t.bid} bid / ${t.ask} ask. ${plan.reason}`, "muted");
        const call = {
          type: "tool_use",
          id: "toolu_" + Math.random().toString(36).slice(2, 10),
          name: "place_order",
          input: {
            market: plan.order.market,
            side: plan.order.side,
            type: "limit",
            price: plan.order.price,
            qty: plan.order.qty,
            time_in_force: plan.order.timeInForce,
          },
        };
        step("tool_use", JSON.stringify(call, null, 2), "code");
        later(() => {
          const result = place(plan.order, "agent");
          const payload = result.ok
            ? {
                id: result.orderId,
                status: result.status,
                filled_qty: result.filledQty,
                avg_fill_price: result.avgPrice,
                remaining_qty: result.restingQty,
              }
            : { error: { code: "order_rejected", message: result.error } };
          step("tool_result", JSON.stringify(payload, null, 2), "code");
          step("agent", result.ok ? receiptText(result) : `the venue refused it: ${result.error}`, result.ok ? "good" : "bad");
        }, 420);
      }, 380);
    }

    compose.addEventListener("submit", (ev) => {
      ev.preventDefault();
      const text = input.value.trim();
      if (text) run(text);
    });

    step("system", "You place orders on Clobber with the place_order tool. Prices are decimal strings on the tick grid.", "muted");
    return { root, paintChips: () => {} };
  }
  const agent = agentSurface();

  // ---------------------------------------------------------------- the switch
  const surfaces = { sms, telegram, whatsapp, wallet, agent };
  for (const name of CHANNELS) {
    surfaces[name].root.dataset.channel = name;
    surfaces[name].root.hidden = name !== CHANNELS[0];
    opts.root.appendChild(surfaces[name].root);
  }

  function show(name) {
    if (!CHANNELS.includes(name)) return;
    for (const key of CHANNELS) surfaces[key].root.hidden = key !== name;
    for (const tab of opts.tabs) tab.setAttribute("aria-selected", String(tab.dataset.channel === name));
    for (const pane of opts.codes) pane.hidden = pane.dataset.channel !== name;
    surfaces[name].paintChips();
  }

  for (const tab of opts.tabs) tab.addEventListener("click", () => show(tab.dataset.channel));
  show(CHANNELS[0]);

  // The chip labels quote a price, so they go stale the moment the market moves. One timer for
  // all of them, and only for the surface on screen.
  const ticking = setInterval(() => {
    for (const name of CHANNELS) {
      if (!surfaces[name].root.hidden) surfaces[name].paintChips();
    }
  }, 1500);

  return {
    show,
    destroy() {
      clearInterval(ticking);
      for (const t of timers) clearTimeout(t);
      for (const name of CHANNELS) surfaces[name].root.remove();
    },
  };
}
