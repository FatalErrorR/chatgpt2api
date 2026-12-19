"""账号巡检：限流账号到了额度重置时间才查，正常账号按「账号刷新间隔」整体刷新；
refresh_token 被 OAuth 拒绝的账号退避，不再每拍重试。"""
from __future__ import annotations

import base64
import json
import tempfile
import time
import unittest
import uuid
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

    def test_accounts_without_a_reset_time_can_be_left_out(self):
        self.add("not-yet", "限流", (self.now + timedelta(hours=20)).isoformat())
        self.add("due", "限流", (self.now - timedelta(minutes=1)).isoformat())
        self.add("no-time", "限流", None)
        self.add("bad-time", "限流", "soon")

        due = self.accounts.list_due_limited_tokens(self.now, include_unknown=False)

        self.assertEqual(due, ["due"])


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
        self.service.list_due_limited_tokens.assert_called_once_with(include_unknown=True)

    def test_limited_accounts_without_reset_time_wait_for_the_refresh_interval(self):
        support.account_watch_tick(1000.0 + 5 * 60, 1000.0)
        self.service.list_due_limited_tokens.assert_called_once_with(include_unknown=False)

        self.service.list_due_limited_tokens.reset_mock()
        support.account_watch_tick(1000.0 + 60 * 60, 1000.0)
        self.service.list_due_limited_tokens.assert_called_once_with(include_unknown=True)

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


def fake_jwt(expires_in: int) -> str:
    def part(data: dict) -> str:
        return base64.urlsafe_b64encode(json.dumps(data).encode()).decode().rstrip("=")
    now = int(time.time())
    claims = {"iat": now, "exp": now + expires_in, "jti": uuid.uuid4().hex}
    return f"{part({'alg': 'none'})}.{part(claims)}.sig"


REUSED = ("oauth_refresh_http_401: {'message': 'Your refresh token has already been used to generate a new access "
          "token. Please try signing in again.', 'type': 'invalid_request_error', 'param': None, 'code': 'refresh_token_reused'}")
NETWORK = "Failed to perform, curl: (56) Recv failure: Connection reset by peer."


class RefreshBackoffTests(unittest.TestCase):
    """生产 2026-12-19：164 个账号的 refresh_token 全被拒（reused / invalidated），巡检每 5 分钟把快过期的
    都重刷一遍再查 /me，代理请求量是用户调用的好几倍，被代理商按异常访问量警告。"""

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.accounts = AccountService(JSONStorageBackend(Path(self.tmp.name) / "accounts.json"))
        self.refresh = mock.patch.object(self.accounts, "_request_access_token_refresh").start()
        self.addCleanup(mock.patch.stopall)
        log_patcher = mock.patch("services.account_service.log_service")
        log_patcher.start()

    def add(self, *, expires_in: int = 3600, status: str = "正常", error: str | None = None,
            error_age: timedelta = timedelta(0)) -> str:
        token = fake_jwt(expires_in)
        self.accounts.add_account_items([{"access_token": token, "refresh_token": f"rt-{token[-12:]}"}])
        updates: dict = {"status": status}
        if error is not None:
            updates["last_token_refresh_error"] = error
            updates["last_token_refresh_error_at"] = (datetime.now(timezone.utc) - error_age).isoformat()
        self.accounts.update_account(token, updates, quiet=True)
        return token

    def test_rejected_refresh_token_is_not_retried_even_when_forced(self):
        token = self.add()
        self.refresh.side_effect = RuntimeError(REUSED)

        self.assertEqual(self.accounts.refresh_access_token(token), token)
        self.assertEqual(self.refresh.call_count, 1)

        self.accounts.refresh_access_token(token)
        self.accounts.refresh_access_token(token, force=True)
        self.assertEqual(self.refresh.call_count, 1)

    def test_rejected_refresh_token_is_retried_after_one_day(self):
        token = self.add(error=REUSED, error_age=timedelta(hours=23, minutes=50))
        self.accounts.refresh_access_token(token, force=True)
        self.refresh.assert_not_called()

        token = self.add(error=REUSED, error_age=timedelta(hours=24, minutes=1))
        self.refresh.side_effect = RuntimeError(REUSED)
        self.accounts.refresh_access_token(token)
        self.assertEqual(self.refresh.call_count, 1)

    def test_network_error_backs_off_five_minutes_but_force_retries(self):
        token = self.add(error=NETWORK, error_age=timedelta(minutes=1))
        self.accounts.refresh_access_token(token)
        self.refresh.assert_not_called()

        self.refresh.return_value = {"access_token": fake_jwt(10 * 86400), "refresh_token": "rt-new", "id_token": ""}
        new_token = self.accounts.refresh_access_token(token, force=True)
        self.assertEqual(self.refresh.call_count, 1)
        self.assertNotEqual(new_token, token)

    def test_expiring_list_skips_accounts_whose_refresh_is_backing_off(self):
        fresh = self.add()
        rejected = self.add(error=REUSED, error_age=timedelta(minutes=10))
        rejected_long_ago = self.add(error=REUSED, error_age=timedelta(hours=25))
        rejected_hours_ago = self.add(error=REUSED, error_age=timedelta(hours=7))
        network_recent = self.add(error=NETWORK, error_age=timedelta(minutes=1))
        network_old = self.add(error=NETWORK, error_age=timedelta(minutes=6))
        disabled = self.add(status="禁用")
        not_expiring = self.add(expires_in=5 * 86400)

        expiring = self.accounts.list_expiring_access_tokens()

        self.assertCountEqual(expiring, [fresh, rejected_long_ago, network_old])
        for token in (rejected, rejected_hours_ago, network_recent, disabled, not_expiring):
            self.assertNotIn(token, expiring)

    def test_keepalive_waits_a_day_after_a_rejection_but_six_hours_after_other_errors(self):
        now = datetime.now(timezone.utc)
        for error, age, expected in (
            (REUSED, timedelta(hours=7), True),
            (REUSED, timedelta(hours=24, minutes=1), False),
            (NETWORK, timedelta(hours=5), True),
            (NETWORK, timedelta(hours=7), False),
        ):
            with self.subTest(error=error[:30], age=age):
                account = {"last_token_refresh_error": error,
                           "last_token_refresh_error_at": (now - age).isoformat()}
                self.assertEqual(self.accounts._recent_refresh_token_keepalive_error(account, now), expected)

    def test_relogin_clears_the_rejection(self):
        token = self.add(error=REUSED, error_age=timedelta(minutes=10))
        new_token = self.accounts._apply_refreshed_tokens(
            token, {"access_token": fake_jwt(3600), "refresh_token": "rt-relogin"}, "manual_relogin:password_relogin")

        self.refresh.side_effect = RuntimeError(REUSED)
        self.accounts.refresh_access_token(new_token)
        self.assertEqual(self.refresh.call_count, 1)


if __name__ == "__main__":
    unittest.main()
