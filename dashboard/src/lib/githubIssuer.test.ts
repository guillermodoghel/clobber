// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  GITHUB_ISSUER_ORIGIN,
  GITHUB_ISS_ON_RECORD,
  isGitHubIssuer,
} from "./githubIssuer.ts";

test("the two issuers GitHub has actually sent both pass", () => {
  // The value the 2026-08-25 fix pinned, and the one GitHub sends today. The
  // whole point of this module is that it did not have to choose.
  assert.equal(isGitHubIssuer(GITHUB_ISSUER_ORIGIN), true);
  assert.equal(isGitHubIssuer(GITHUB_ISS_ON_RECORD), true);
});

test("a path GitHub has not used yet passes too, which is the point", () => {
  assert.equal(isGitHubIssuer("https://github.com/login/oauth/v2"), true);
  assert.equal(isGitHubIssuer("https://github.com/"), true);
});

test("no parameter is not GitHub's: there is nothing to strip", () => {
  assert.equal(isGitHubIssuer(null), false);
  assert.equal(isGitHubIssuer(undefined), false);
  assert.equal(isGitHubIssuer(""), false);
});

test("another issuer keeps its iss, so the callback is still refused", () => {
  assert.equal(isGitHubIssuer("https://gitlab.com"), false);
  assert.equal(isGitHubIssuer("https://accounts.google.com"), false);
});

test("a lookalike origin is not GitHub", () => {
  // The reason this compares an origin and not a prefix.
  assert.equal(isGitHubIssuer("https://github.com.evil.example"), false);
  assert.equal(isGitHubIssuer("https://evil.example/https://github.com"), false);
  assert.equal(isGitHubIssuer("https://github.com@evil.example"), false);
  assert.equal(isGitHubIssuer("https://api.github.com"), false);
});

test("plain http is not GitHub either: the origin carries the scheme", () => {
  assert.equal(isGitHubIssuer("http://github.com"), false);
});

test("something that is not a URL stays put rather than being trusted", () => {
  assert.equal(isGitHubIssuer("github.com"), false);
  assert.equal(isGitHubIssuer("not a url"), false);
});
