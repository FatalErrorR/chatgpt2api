"""账号巡检：限流账号到了额度重置时间才查，正常账号按「账号刷新间隔」整体刷新。"""
from __future__ import annotations

import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest import mock

from api import support
from services.account_service import AccountService
from services.storage.json_storage import JSONStorageBackend


class DueLimitedTokensTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.accounts = AccountService(JSONStorageBackend(Path(self.tmp.name) / "accounts.json"))
        self.now = datetime(2026, 11, 30, 12, 0, tzinfo=timezone.utc)

    def add(self, token: str, status: str, restore_at: str | None) -> None:
        self.accounts.add_account_items([{"access_token": token}])
        self.accounts.update_account(token, {"status": status, "quota": 0, "restore_at": restore_at}, quiet=True)

    def test_only_limited_accounts_past_their_reset_time_are_due(self):
        self.add("not-yet", "限流", (self.now + timedelta(hours=20)).isoformat())
        self.add("due", "限流", (self.now - timedelta(minutes=1)).isoformat())
        self.add("due-z", "限流", "2026-11-30T11:00:00Z")
        self.add("no-time", "限流", None)
        self.add("bad-time", "限流", "soon")
        self.add("normal-past", "正常", (self.now - timedelta(hours=1)).isoformat())

        due = self.accounts.list_due_limited_tokens(self.now)

        self.assertEqual(sorted(due), ["bad-time", "due", "due-z", "no-time"])


class WatchTickTests(unittest.TestCase):
    def setUp(self) -> None:
        self.service = mock.MagicMock()
        self.service.list_due_limited_tokens.return_value = ["limited-due"]
        self.service.list_normal_tokens.return_value = ["normal"]
        self.service.list_expiring_access_tokens.return_value = []
        self.service.list_refresh_token_keepalive_tokens.return_value = []
        patcher = mock.patch.object(support, "account_service", self.service)
        patcher.start()
        self.addCleanup(patcher.stop)
        config_patcher = mock.patch.object(type(support.config), "refresh_account_interval_minute",
                                           new_callable=mock.PropertyMock, return_value=60)
        self.interval = config_patcher.start()
        self.addCleanup(config_patcher.stop)

    def refreshed(self) -> list[str]:
        return self.service.refresh_accounts.call_args.args[0]

    def test_first_tick_refreshes_normal_accounts_too(self):
        last = support.account_watch_tick(1000.0, None)
        self.assertEqual(last, 1000.0)
        self.assertEqual(self.refreshed(), ["limited-due", "normal"])

    def test_normal_accounts_wait_for_the_refresh_interval(self):
        last = support.account_watch_tick(1000.0 + 5 * 60, 1000.0)
        self.assertEqual(last, 1000.0)
        self.service.list_normal_tokens.assert_not_called()
        self.assertEqual(self.refreshed(), ["limited-due"])

        last = support.account_watch_tick(1000.0 + 60 * 60, 1000.0)
        self.assertEqual(last, 1000.0 + 60 * 60)
        self.assertEqual(self.refreshed(), ["limited-due", "normal"])

    def test_interval_change_applies_without_restart(self):
        self.interval.return_value = 10
        last = support.account_watch_tick(1000.0 + 10 * 60, 1000.0)
        self.assertEqual(last, 1000.0 + 10 * 60)
        self.assertIn("normal", self.refreshed())

    def test_nothing_due_sends_no_requests(self):
        self.service.list_due_limited_tokens.return_value = []
        support.account_watch_tick(1000.0 + 5 * 60, 1000.0)
        self.service.refresh_accounts.assert_not_called()
        self.service.keepalive_refresh_tokens.assert_not_called()


if __name__ == "__main__":
    unittest.main()
