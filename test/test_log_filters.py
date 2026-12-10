"""日志页筛选：只看错误、关键词搜索。日志有几百 MB，粗筛不能漏行，也不能让日期范围失去提前停止。"""
from __future__ import annotations

import json
import tempfile
import unittest
from datetime import timezone
from pathlib import Path
from unittest import mock

from fastapi import FastAPI
from fastapi.testclient import TestClient

import api.system as system_module
import services.log_service as log_module
from services.log_service import LogService


class LogFilterTest(unittest.TestCase):
    def setUp(self) -> None:
        self._dir = tempfile.TemporaryDirectory()
        self.addCleanup(self._dir.cleanup)
        self.path = Path(self._dir.name) / "logs.jsonl"
        self.service = LogService(self.path)
        tz = mock.patch.object(log_module, "_server_tz", return_value=timezone.utc)
        tz.start()
        self.addCleanup(tz.stop)

    def line(self, id: str, time: str, type: str, summary: str, detail: dict, compact: bool = True) -> None:
        """直接写原始行：compact=False 是旧格式（冒号、逗号后带空格）。"""
        item = {"id": id, "time": time, "type": type, "summary": summary, "detail": detail}
        separators = (",", ":") if compact else (", ", ": ")
        with self.path.open("a", encoding="utf-8") as file:
            file.write(json.dumps(item, ensure_ascii=False, separators=separators) + "\n")

    def ids(self, **filters) -> list[str]:
        return [item["id"] for item in self.service.list(**filters)]

    def seed_mixed(self) -> None:
        self.line("ok", "2026-12-01 01:00:00", "call", "调用完成", {"endpoint": "/v1/images/generations", "model": "gpt-image-2", "status": "success", "account_email": "Alice@Example.com"})
        self.line("quota", "2026-12-01 02:00:00", "call", "调用失败", {"endpoint": "/v1/images/generations", "status": "failed", "error": "no available image quota"})
        self.line("no-msg", "2026-12-01 03:00:00", "call", "调用失败", {"endpoint": "/v1/chat/completions", "status": "failed"})
        self.line("normal", "2026-12-01 04:00:00", "account", "更新账号", {"token": "token:aaa", "status": "正常"})
        self.line("refresh", "2026-12-01 05:00:00", "account", "refresh_token 刷新 access_token 失败", {"token": "token:bbb", "error": "oauth_refresh_http_401"})
        self.line("abnormal", "2026-12-01 06:00:00", "account", "更新账号", {"token": "token:ccc", "status": "异常"})
        self.line("removed", "2026-12-01 07:00:00", "account", "自动移除异常账号", {"token": "token:ddd"})
        self.line("legacy", "2026-12-01 08:00:00", "call", "调用失败", {"status": "failed", "error": "old \"quoted\" error"}, compact=False)

    def test_errors_only_keeps_failed_calls_and_account_errors(self) -> None:
        self.seed_mixed()
        self.assertEqual(self.ids(errors_only=True), ["legacy", "abnormal", "refresh", "no-msg", "quota"])
        self.assertEqual(self.ids(type="call", errors_only=True), ["legacy", "no-msg", "quota"])
        self.assertEqual(self.ids(type="account", errors_only=True), ["abnormal", "refresh"])
        self.assertEqual(len(self.ids()), 8)

    def test_keyword_matches_values_case_insensitively(self) -> None:
        self.seed_mixed()
        self.assertEqual(self.ids(keyword="alice@example"), ["ok"])
        self.assertEqual(self.ids(keyword="  QUOTA "), ["quota"])
        self.assertEqual(self.ids(keyword="刷新 access_token"), ["refresh"])  # 摘要也搜
        self.assertEqual(self.ids(keyword="token:ccc"), ["abnormal"])

    def test_keyword_does_not_match_field_names(self) -> None:
        self.seed_mixed()
        self.assertEqual(self.ids(keyword="endpoint"), [])
        self.assertEqual(self.ids(keyword="status"), [])

    def test_keyword_with_quotes_matches_escaped_raw_lines(self) -> None:
        self.seed_mixed()
        self.assertEqual(self.ids(keyword='"quoted"'), ["legacy"])
        self.line("slash", "2026-12-01 09:00:00", "call", "调用失败", {"status": "failed", "error": "path C:\\tmp\\x"})
        self.assertEqual(self.ids(keyword="c:\\tmp"), ["slash"])

    def test_filters_combine(self) -> None:
        self.seed_mixed()
        self.assertEqual(self.ids(type="call", errors_only=True, keyword="chat/completions"), ["no-msg"])
        self.assertEqual(self.ids(type="account", keyword="quota"), [])

    def test_limit_counts_matches_not_scanned_lines(self) -> None:
        for n in range(30):
            self.line(f"ok{n}", "2026-12-01 01:00:00", "call", "调用完成", {"status": "success"})
            if n % 10 == 0:
                self.line(f"bad{n}", "2026-12-01 01:00:00", "call", "调用失败", {"status": "failed", "error": "boom"})
        self.assertEqual(self.ids(errors_only=True, limit=2), ["bad20", "bad10"])

    def test_skipped_lines_still_stop_the_scan_at_the_start_date(self) -> None:
        # 服务器 UTC：UTC+8 的 12-02 从 12-01 16:00 开始
        self.line("old-hit", "2026-12-01 15:59:59", "call", "调用失败", {"status": "failed", "error": "boom"})
        for n in range(5):
            self.line(f"old{n}", "2026-12-01 15:00:00", "account", "更新账号", {"status": "正常"})
        self.line("new-miss", "2026-12-01 16:00:00", "account", "更新账号", {"status": "正常"})
        self.line("new-hit", "2026-12-01 17:00:00", "call", "调用失败", {"status": "failed", "error": "boom"})
        consumed = []
        original = LogService._reversed_lines

        def counting(service, *args, **kwargs):
            for raw in original(service, *args, **kwargs):
                consumed.append(raw)
                yield raw

        with mock.patch.object(LogService, "_reversed_lines", counting):
            self.assertEqual(self.ids(start_date="2026-12-02", errors_only=True, keyword="boom"), ["new-hit"])
        # 读到第一行早于开始日期的就停：new-hit、new-miss、old4，不再往前读
        self.assertEqual(len(consumed), 3)

    def test_start_date_stop_reads_legacy_spaced_time(self) -> None:
        self.line("old", "2026-12-01 15:59:59", "call", "调用完成", {"status": "success"}, compact=False)
        self.line("new", "2026-12-01 16:00:00", "call", "调用完成", {"status": "success"}, compact=False)
        self.assertEqual(log_module._raw_time(self.path.read_text(encoding="utf-8").splitlines()[0]), "2026-12-01 15:59:59")
        self.assertEqual(self.ids(start_date="2026-12-02"), ["new"])


class LogFilterApiTest(unittest.TestCase):
    def setUp(self) -> None:
        self._dir = tempfile.TemporaryDirectory()
        self.addCleanup(self._dir.cleanup)
        self.service = LogService(Path(self._dir.name) / "logs.jsonl")
        self.service.add("call", "调用完成", {"status": "success", "account_email": "a@example.com"})
        self.service.add("call", "调用失败", {"status": "failed", "error": "Cloudflare challenge", "account_email": "b@example.com"})
        for patch in (
            mock.patch.object(system_module, "log_service", self.service),
            mock.patch.object(system_module, "require_admin", lambda _authorization: {"role": "admin"}),
        ):
            patch.start()
            self.addCleanup(patch.stop)
        app = FastAPI()
        app.include_router(system_module.create_router("test"))
        self.client = TestClient(app)

    def get(self, query: str) -> dict:
        response = self.client.get(f"/api/logs?{query}")
        self.assertEqual(response.status_code, 200, response.text)
        return response.json()

    def test_errors_and_keyword_params(self) -> None:
        self.assertEqual(len(self.get("type=call")["items"]), 2)
        self.assertEqual([item["detail"]["error"] for item in self.get("type=call&errors=true")["items"]], ["Cloudflare challenge"])
        self.assertEqual([item["detail"]["account_email"] for item in self.get("q=A%40EXAMPLE")["items"]], ["a@example.com"])
        self.assertEqual(self.get("errors=true&q=a%40example")["items"], [])
        self.assertEqual(self.get("type=call")["limit"], log_module.LOG_LIST_LIMIT)


if __name__ == "__main__":
    unittest.main()
