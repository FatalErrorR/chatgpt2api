"""日志按日期筛选时按 UTC+8 的日期算，和页面上的显示、今日生图一致。"""
import json
import tempfile
import unittest
from datetime import timezone, timedelta
from pathlib import Path
from unittest import mock

import services.log_service as log_module
from services.log_service import LogService

# 服务器本地时间（线上容器是 UTC）
LINES = [
    ("a", "2026-11-21 15:59:59"),  # UTC+8 11-21 23:59:59
    ("b", "2026-11-21 16:00:00"),  # UTC+8 11-22 00:00:00
    ("c", "2026-11-22 06:38:48"),  # UTC+8 11-22 14:38:48
    ("d", "2026-11-22 15:59:59"),  # UTC+8 11-22 23:59:59
    ("e", "2026-11-22 16:00:00"),  # UTC+8 11-23 00:00:00
]


class LogUtc8FilterTest(unittest.TestCase):
    def setUp(self) -> None:
        self._dir = tempfile.TemporaryDirectory()
        self.addCleanup(self._dir.cleanup)
        path = Path(self._dir.name) / "logs.jsonl"
        path.write_text("".join(json.dumps({"id": i, "time": t, "type": "call", "summary": "", "detail": {}}) + "\n"
                                for i, t in LINES), encoding="utf-8")
        self.service = LogService(path)

    def ids(self, server_tz=timezone.utc, **filters) -> list[str]:
        with mock.patch.object(log_module, "_server_tz", return_value=server_tz):
            return sorted(item["id"] for item in self.service.list(**filters))

    def test_a_day_is_the_utc8_day(self) -> None:
        self.assertEqual(self.ids(start_date="2026-11-22", end_date="2026-11-22"), ["b", "c", "d"])
        self.assertEqual(self.ids(start_date="2026-11-23"), ["e"])
        self.assertEqual(self.ids(end_date="2026-11-21"), ["a"])

    def test_a_server_already_on_utc8_needs_no_shift(self) -> None:
        utc8 = timezone(timedelta(hours=8))
        self.assertEqual(self.ids(server_tz=utc8, start_date="2026-11-22", end_date="2026-11-22"), ["c", "d", "e"])


if __name__ == "__main__":
    unittest.main()
