// Run with: npm test (node --test, type stripping, no runner to install).

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  buildAccountRows,
  count,
  engineTime,
  NO_LIVE,
  sumLive,
  sumWindow,
  unattributedTenants,
  type AccountEnvironment,
  type AccountIdentity,
  type DailyUsage,
  type TenantLive,
} from "./adminAccounts.ts";

const live = (over: Partial<TenantLive> = {}): TenantLive => ({
  ...NO_LIVE,
  ...over,
});

const env = (
  id: string,
  orgId: number | null,
  tenant: string,
  over: Partial<AccountEnvironment> = {},
): AccountEnvironment => ({
  id,
  orgId,
  name: id,
  kind: "sandbox",
  cellTenantId: tenant,
  simulateActivity: false,
  ...over,
});

const who = (
  userId: number,
  orgId: number | null,
  over: Partial<AccountIdentity> = {},
): AccountIdentity => ({
  userId,
  orgId,
  maxEnvironments: 3,
  ownerLogin: `user${userId}`,
  ownerEmail: null,
  joinedAt: "2026-09-01T00:00:00Z",
  lastSeenAt: null,
  members: 1,
  ...over,
});

const day = (d: string, commands: number, over: Partial<DailyUsage> = {}): DailyUsage => ({
  day: d,
  commands,
  trades: 0,
  refusals: 0,
  engineNanos: 0,
  ...over,
});

test("sumLive adds the tenants the cell holds and counts them", () => {
  const answer = sumLive(["a", "b", "gone"], {
    a: live({ commandsPerSecond: 1.5, commandsTotal: 100, restingOrders: 4 }),
    b: live({ commandsPerSecond: 0.5, commandsTotal: 20, restingOrders: 1 }),
  });
  assert.equal(answer.onCell, 2);
  assert.equal(answer.live.commandsPerSecond, 2);
  assert.equal(answer.live.commandsTotal, 120);
  assert.equal(answer.live.restingOrders, 5);
});

test("sumLive of a tenant the cell does not hold is zero, not a crash", () => {
  const answer = sumLive(["missing"], {});
  assert.equal(answer.onCell, 0);
  assert.deepEqual(answer.live, NO_LIVE);
});

test("sumWindow adds every environment's days into one series", () => {
  const window = sumWindow(["a", "b"], {
    a: [day("2026-09-10T00:00:00Z", 10), day("2026-09-11T00:00:00Z", 5)],
    b: [day("2026-09-11T00:00:00Z", 7)],
  });
  assert.equal(window.commands, 22);
  assert.equal(window.unread, 0);
  assert.deepEqual(window.daily, [
    [Date.parse("2026-09-10T00:00:00Z"), 10],
    [Date.parse("2026-09-11T00:00:00Z"), 12],
  ]);
});

test("sumWindow counts an environment it could not read instead of reading it as zero", () => {
  const window = sumWindow(["a", "unreachable"], {
    a: [day("2026-09-10T00:00:00Z", 10, { refusals: 2, engineNanos: 5_000 })],
  });
  assert.equal(window.commands, 10);
  assert.equal(window.refusals, 2);
  assert.equal(window.engineNanos, 5_000);
  assert.equal(window.unread, 1);
});

test("buildAccountRows gives every account only its own environments", () => {
  const rows = buildAccountRows(
    [who(1, 10), who(2, 20)],
    [
      env("e1", 10, "ten_1", { simulateActivity: true }),
      env("e2", 10, "ten_2"),
      env("e3", 20, "ten_3"),
    ],
    { ten_1: live({ commandsTotal: 5 }), ten_3: live({ commandsTotal: 9 }) },
    { ten_1: [day("2026-09-10T00:00:00Z", 5)] },
  );

  assert.equal(rows.length, 2);
  assert.deepEqual(
    rows[0].environments.map((e) => e.id),
    ["e1", "e2"],
  );
  assert.equal(rows[0].botsAsked, 1);
  assert.equal(rows[0].live.commandsTotal, 5);
  // ten_2 is a dashboard row the cell does not hold, so the account has two
  // environments and one of them is on the cell.
  assert.equal(rows[0].onCell, 1);
  // and its usage is a floor: one of the two never answered.
  assert.equal(rows[0].window.commands, 5);
  assert.equal(rows[0].window.unread, 1);

  assert.equal(rows[1].live.commandsTotal, 9);
  assert.equal(rows[1].botsAsked, 0);
});

test("buildAccountRows keeps an account that owns no org and no environments", () => {
  const rows = buildAccountRows([who(1, null)], [env("e1", 10, "ten_1")], {}, {});
  assert.equal(rows.length, 1);
  assert.deepEqual(rows[0].environments, []);
  assert.deepEqual(rows[0].live, NO_LIVE);
});

test("unattributedTenants is everything on the cell that no account owns", () => {
  const answer = unattributedTenants(
    {
      ten_1: live({ commandsTotal: 1 }),
      env_demo: live({ commandsTotal: 400, commandsPerSecond: 3 }),
      orphan: live({ commandsTotal: 2 }),
    },
    [env("e1", 10, "ten_1")],
  );
  assert.deepEqual(answer.tenants, ["env_demo", "orphan"]);
  assert.equal(answer.live.commandsTotal, 402);
  assert.equal(answer.live.commandsPerSecond, 3);
});

test("engineTime reads each magnitude in its own unit", () => {
  assert.equal(engineTime(0), "0");
  assert.equal(engineTime(4_000_000), "4 ms");
  assert.equal(engineTime(2_500_000_000), "2.5 s");
  assert.equal(engineTime(300 * 1e9), "5m 0s");
  assert.equal(engineTime(7_200 * 1e9), "2h 0m");
});

test("count dashes a zero so an idle table reads as idle", () => {
  assert.equal(count(0), "-");
  assert.equal(count(1234567), "1,234,567");
});
