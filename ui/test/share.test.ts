// The share id, both ways. What matters here is not the packing, it is the two promises the
// page makes on top of it: a link survives the round trip exactly, and a string that is not one
// of these is refused rather than half read into a page pointed at the wrong venue.
import { describe, expect, it } from "vitest";
import { decodeShare, encodeShare } from "../src/core/share.js";

const key = "pk_test_Ud7InkoF5BIa06qSYQ0onEhJGM";

describe("the share id", () => {
  it("round trips an environment, a market and a view", () => {
    const token = encodeShare({
      key,
      url: "wss://feed-sandbox.clobberhq.com",
      market: "PRICETHIS-50SUBS-0921",
      view: "01f0121",
    });
    expect(token).not.toContain("pk_");
    expect(token).toMatch(/^[A-Za-z0-9_-]+$/);
    expect(decodeShare(token)).toEqual({
      key,
      url: "wss://feed-sandbox.clobberhq.com",
      market: "PRICETHIS-50SUBS-0921",
      view: "01f0121",
    });
  });

  it("is shorter than the fields it replaces", () => {
    const token = encodeShare({ key, url: "wss://feed-sandbox.clobberhq.com", market: "PRICETHIS-50SUBS-0921" });
    const readable = new URLSearchParams({
      k: key, u: "wss://feed-sandbox.clobberhq.com", m: "PRICETHIS-50SUBS-0921",
    }).toString();
    expect(token.length).toBeLessThan(readable.length);
  });

  it("carries an endpoint it has no code for", () => {
    const token = encodeShare({ key, url: "wss://feed.example.com:9443", market: "MKT" });
    expect(decodeShare(token)?.url).toBe("wss://feed.example.com:9443");
  });

  it("keeps a market out when there is none", () => {
    const token = encodeShare({ key, url: "wss://feed.clobberhq.com" });
    expect(decodeShare(token)).toEqual({ key, url: "wss://feed.clobberhq.com" });
  });

  it("refuses to put an API key in a link", () => {
    expect(() => encodeShare({ key: "ck_test_secret", url: "wss://feed.clobberhq.com" })).toThrow();
  });

  it("answers null for anything it does not recognise", () => {
    expect(decodeShare("")).toBeNull();
    expect(decodeShare("not-a-token")).toBeNull();
    expect(decodeShare("!!!!")).toBeNull();
    // A truncated paste: valid base64url, wrong shape.
    const token = encodeShare({ key, url: "wss://feed.clobberhq.com", market: "MKT" });
    expect(decodeShare(token.slice(0, 12))).toBeNull();
  });

  it("is an encoding and says so: the key comes back out", () => {
    // The page's fine print promises exactly this. A test keeps the promise honest, so nobody
    // later mistakes the token for a secret and builds something on top of that belief.
    const token = encodeShare({ key, url: "wss://feed.clobberhq.com" });
    expect(decodeShare(token)?.key).toBe(key);
  });
});
