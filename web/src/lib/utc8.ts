/**
 * 页面上的时间统一按 UTC+8 显示，不跟浏览器时区走（今日生图的日期也是按 UTC+8 划分）。
 *
 * 后端给的时间大多不带时区：日志的 time / started_at / ended_at 是服务器本地时间（线上容器是 UTC），
 * 账号的 created_at / imported_at 是 UTC。这些都按 UTC 解析；带 Z 或 +08:00 这类时区的按自带时区。
 */
const UTC8_OFFSET_MS = 8 * 60 * 60 * 1000;
const pad = (num: number) => String(num).padStart(2, "0");

export function parseServerTime(raw?: string | Date | null): Date | null {
  if (raw instanceof Date) return Number.isNaN(raw.getTime()) ? null : raw;
  const text = String(raw ?? "").trim();
  if (!text) return null;
  const hasZone = /[zZ]$|[+-]\d{2}:?\d{2}$/.test(text);
  const date = new Date(hasZone ? text : `${text.replace(" ", "T")}Z`);
  return Number.isNaN(date.getTime()) ? null : date;
}

/** 按 UTC+8 格式化，pattern 里的 YYYY MM DD HH mm ss 会被替换；解析不了返回空串。 */
export function formatUtc8(value: string | Date | null | undefined, pattern = "YYYY-MM-DD HH:mm:ss") {
  const date = parseServerTime(value);
  if (!date) return "";
  const shifted = new Date(date.getTime() + UTC8_OFFSET_MS);
  const parts: Record<string, string> = {
    YYYY: String(shifted.getUTCFullYear()),
    MM: pad(shifted.getUTCMonth() + 1),
    DD: pad(shifted.getUTCDate()),
    HH: pad(shifted.getUTCHours()),
    mm: pad(shifted.getUTCMinutes()),
    ss: pad(shifted.getUTCSeconds()),
  };
  return pattern.replace(/YYYY|MM|DD|HH|mm|ss/g, (token) => parts[token]);
}

/** UTC+8 的今天，YYYY-MM-DD。 */
export function todayUtc8(now: number | Date = Date.now()) {
  return formatUtc8(new Date(now), "YYYY-MM-DD");
}
