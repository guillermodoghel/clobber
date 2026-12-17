// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import { DEFAULT_NAME, classifyPoll, sandboxName } from "./devicePollState.ts";

test("the two answers that mean keep polling do not look like failures", () => {
  for (const error of ["authorization_pending", "slow_down"]) {
    const state = classifyPoll(error);
    assert.equal(state.http, 202, error);
    assert.equal(state.retry, true, error);
    assert.equal(state.code, error);
  }
});

test("a dead code stops the loop instead of feeding it", () => {
  for (const error of ["expired_token", "access_denied", "incorrect_device_code"]) {
    const state = classifyPoll(error);
    assert.equal(state.http, 400, error);
    assert.equal(state.retry, false, error);
  }
});

test("an answer nobody anticipated is final, not a retry", () => {
  // The dangerous default is the other one: an unknown word treated as "not
  // yet" is a client polling forever against a code that will never be good.
  const state = classifyPoll("something_github_added_later");
  assert.equal(state.http, 400);
  assert.equal(state.retry, false);
  assert.equal(state.code, "something_github_added_later");

  const empty = classifyPoll("");
  assert.equal(empty.http, 400);
  assert.equal(empty.code, "unknown_error");
});

test("every state carries a message a program can print", () => {
  for (const error of [
    "authorization_pending",
    "slow_down",
    "expired_token",
    "access_denied",
    "",
  ]) {
    assert.ok(classifyPoll(error).message.length > 10, error);
  }
});

test("the name is what makes a second run find the first one's environment", () => {
  assert.equal(sandboxName(undefined), DEFAULT_NAME);
  assert.equal(sandboxName(""), DEFAULT_NAME);
  assert.equal(sandboxName("   "), DEFAULT_NAME);
  assert.equal(sandboxName(42), DEFAULT_NAME);
  // The three spellings of one intention resolve to one environment.
  assert.equal(sandboxName("my-bot"), "my-bot");
  assert.equal(sandboxName("  my-bot  "), "my-bot");
  assert.equal(sandboxName("my-bot"), sandboxName(" my-bot"));
  // Bounded, because the column and the cell both have opinions about length.
  assert.equal(sandboxName("x".repeat(200)).length, 64);
});
