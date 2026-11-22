// 页面上的时间统一按 UTC+8 显示，不跟浏览器时区走
import assert from "node:assert/strict";
import { test } from "node:test";

import { formatDetailValue } from "../src/lib/log-detail.ts";
import { formatUtc8, parseServerTime, todayUtc8 } from "../src/lib/utc8.ts";

test("不带时区的服务器时间按 UTC 解析，再换成 UTC+8", () => {
  assert.equal(formatUtc8("2026-11-22 06:38:48"), "2026-11-22 14:38:48");
  assert.equal(formatUtc8("2026-11-21 16:00:00", "MM-DD HH:mm:ss"), "11-22 00:00:00"); // 跨天
  assert.equal(formatUtc8("2026-12-31 20:00:00", "YYYY-MM-DD"), "2027-01-01"); // 跨年
});

test("自带时区的时间按自带时区解析", () => {
  assert.equal(formatUtc8("2026-11-22T09:00:00+08:00"), "2026-11-22 09:00:00");
  assert.equal(formatUtc8("2026-11-22T01:00:00Z", "HH:mm"), "09:00");
  assert.equal(formatUtc8("2026-11-22T01:00:00.123456+00:00", "HH:mm"), "09:00");
});

test("解析不了返回空串", () => {
  assert.equal(formatUtc8(""), "");
  assert.equal(formatUtc8(null), "");
  assert.equal(formatUtc8("not a time"), "");
  assert.equal(parseServerTime(undefined), null);
});

test("UTC+8 的今天：UTC 16:00 之后已经是第二天", () => {
  assert.equal(todayUtc8(Date.parse("2026-11-22T15:59:59Z")), "2026-11-22");
  assert.equal(todayUtc8(Date.parse("2026-11-22T16:00:00Z")), "2026-11-23");
});

test("日志详情里的开始、结束时间按 UTC+8 显示", () => {
  assert.equal(formatDetailValue("started_at", "2026-11-22 06:38:40"), "2026-11-22 14:38:40");
  assert.equal(formatDetailValue("ended_at", "2026-11-22 06:38:48"), "2026-11-22 14:38:48");
  assert.equal(formatDetailValue("model", "gpt-image-2"), "gpt-image-2");
});
