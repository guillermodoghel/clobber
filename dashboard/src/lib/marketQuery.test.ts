// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { collectPages, marketListQuery, type Page } from "./marketQuery.ts";

test("no options is no query string", () => {
  assert.equal(marketListQuery(), "");
  assert.equal(marketListQuery({}), "");
});

test("the status the caller wants reaches the server", () => {
  // The whole point of CLO-254: the demo used to ask for a page of everything
  // and keep the open ones, which is a different question with a different
  // answer once the environment has more symbols than the page holds.
  assert.equal(marketListQuery({ status: "open" }), "?status=open");
  assert.equal(
    marketListQuery({ limit: 50, status: "open" }),
    "?limit=50&status=open",
  );
});

test("a cursor rides along, encoded", () => {
  assert.equal(
    marketListQuery({ limit: 200, cursor: "mkt_a/b+c" }),
    "?limit=200&cursor=mkt_a%2Fb%2Bc",
  );
});

test("collectPages follows the cursor to the end", async () => {
  const pages: Page<string>[] = [
    { data: ["a", "b"], next_cursor: "p2" },
    { data: ["c"], next_cursor: "p3" },
    { data: ["d"] },
  ];
  const asked: (string | undefined)[] = [];
  const all = await collectPages<string>(async (cursor) => {
    asked.push(cursor);
    return pages[asked.length - 1];
  });
  assert.deepEqual(all, ["a", "b", "c", "d"]);
  assert.deepEqual(asked, [undefined, "p2", "p3"]);
});

test("a cursor that never ends stops at the cap instead of looping forever", async () => {
  let calls = 0;
  const all = await collectPages<number>(async () => {
    calls++;
    return { data: [calls], next_cursor: "always" };
  }, 3);
  assert.equal(calls, 3);
  assert.deepEqual(all, [1, 2, 3]);
});
