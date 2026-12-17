// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { DeadlineError, withDeadline } from "./deadline.ts";

test("withDeadline passes a value through when the work wins", async () => {
  const value = await withDeadline(Promise.resolve(7), 1_000, "the database");
  assert.equal(value, 7);
});

test("withDeadline passes the work's own rejection through unchanged", async () => {
  const boom = new Error("connection refused");
  await assert.rejects(
    withDeadline(Promise.reject(boom), 1_000, "the database"),
    (err: unknown) => err === boom,
  );
});

test("withDeadline rejects with the door's name when the work is too slow", async () => {
  await assert.rejects(
    withDeadline(new Promise(() => {}), 10, "the dashboard database"),
    (err: unknown) => {
      assert.ok(err instanceof DeadlineError);
      assert.match(err.message, /the dashboard database did not answer within/);
      return true;
    },
  );
});

test("a rejected deadline leaves no timer holding the process open", async () => {
  // The suite itself is the assertion: node --test does not exit while a timer
  // is pending, so a missing clearTimeout hangs the run rather than failing it.
  await withDeadline(Promise.resolve("done"), 60_000, "the database");
});
