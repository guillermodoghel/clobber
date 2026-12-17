// The environment overview's headline row: is this environment trading
// right now (CLO-114). The overview used to render eight same-size tiles
// with no hierarchy, so "is this thing alive" carried the same weight as
// "how many price levels does its book hold". This module picks the one
// sentence that answers the alive question and puts it ahead of everything
// else.
//
// It is built entirely out of simActivity.ts (CLO-109): the same reading
// shape, the same fresh/trading windows, the same rate and ago wording. The
// bots panel on the Simulated activity tab answers a narrower question (is the switch
// doing what it was asked), this one answers the plain question every
// environment has an answer to, sandbox or not. Reusing the same functions
// is the point: the two screens read one window of usage and say one thing
// about it, never two.

import {
  agoLabel,
  isTradingNow,
  isUsageFresh,
  rateLabel,
  type ActivityReading,
  type SimTone,
} from "./simActivity.ts";

export interface ActivityHeadline {
  tone: SimTone;
  text: string;
}

// activityHeadline never shows a bare dash: a null reading, an empty
// reading and a stale reading each get their own sentence saying which of
// those it is, instead of collapsing to "-".
export function activityHeadline(
  reading: ActivityReading | null,
  now: Date,
): ActivityHeadline {
  if (reading === null) {
    return {
      tone: "quiet",
      text: "No reading: the control plane's usage is unreachable and the cell's own counters did not answer either.",
    };
  }

  if (isTradingNow(reading, now)) {
    const rate = rateLabel(reading.perSecond);
    const measured =
      reading.source === "metrics"
        ? `${rate} measured now`
        : `${rate} on average over the last hour, last command ${agoLabel(
            reading.lastActive,
            now,
          )}`;
    return { tone: "live", text: `Trading now: ${measured}.` };
  }

  if (reading.lastReading === null) {
    return {
      tone: "quiet",
      text: "Not trading. The control plane wrote no usage minute for this window.",
    };
  }

  if (!isUsageFresh(reading, now)) {
    return {
      tone: "warn",
      text: `Not trading, and the newest usage reading is stale (written ${agoLabel(
        reading.lastReading,
        now,
      )}), so this may not reflect what is happening right now.`,
    };
  }

  const nothing =
    reading.source === "metrics"
      ? "Not trading. Nothing is trading here at this moment."
      : "Not trading. Nothing has traded here in the last hour.";
  return { tone: "quiet", text: nothing };
}
