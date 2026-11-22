"""账号导入时间（imported_at）：每次导入都要写上这次的时间。"""
from __future__ import annotations

import tempfile
import unittest
from pathlib import Path
from unittest import mock

from services import protocol_login_service as pls
from services.account_service import AccountService
from services.storage.json_storage import JSONStorageBackend


class ImportedAtTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.store = Path(self.tmp.name) / "accounts.json"
        self.accounts = AccountService(JSONStorageBackend(self.store))
        self.clock = mock.patch.object(AccountService, "_now", staticmethod(lambda: self.now))
        self.clock.start()
        self.addCleanup(self.clock.stop)
        self.now = "2026-11-22 01:00:00"

    def account(self, token: str) -> dict:
        return self.accounts.get_account(token)

    def test_every_import_path_records_the_import_time(self):
        # 纯 token、账号 JSON / Codex JSON / OAuth（add_account_items），CPA / Sub2API（add_accounts）
        self.accounts.add_accounts(["plain"])
        self.accounts.add_accounts(["cpa"], source_type="codex")
        self.accounts.add_account_items([{"access_token": "json", "email": "a@example.com"}])
        self.accounts.add_account_items([{"access_token": "oauth", "source_type": "oauth_login"}])
        for token in ("plain", "cpa", "json", "oauth"):
            with self.subTest(token=token):
                self.assertEqual(self.account(token)["imported_at"], "2026-11-22 01:00:00")
                self.assertEqual(self.account(token)["created_at"], "2026-11-22 01:00:00")
        self.assertTrue(all(item["imported_at"] for item in self.accounts.list_accounts()))

    def test_reimport_updates_the_import_time_and_keeps_the_first_added_time(self):
        self.accounts.add_accounts(["one"])
        self.now = "2026-11-23 08:30:00"
        result = self.accounts.add_accounts(["one"])
        self.assertEqual(result["skipped"], 1)
        self.assertEqual(self.account("one")["imported_at"], "2026-11-23 08:30:00")
        self.assertEqual(self.account("one")["created_at"], "2026-11-22 01:00:00")

    def test_an_imported_file_cannot_bring_its_own_import_time(self):
        # 导出的账号 JSON 里带着旧的时间，再导入时导入时间仍是这一次
        self.accounts.add_account_items([{"access_token": "old", "created_at": "2026-10-01 00:00:00",
                                          "imported_at": "2026-10-01 00:00:00"}])
        self.assertEqual(self.account("old")["imported_at"], "2026-11-22 01:00:00")
        self.assertEqual(self.account("old")["created_at"], "2026-10-01 00:00:00")

    def test_other_updates_do_not_touch_the_import_time(self):
        self.accounts.add_accounts(["one"])
        self.now = "2026-11-24 00:00:00"
        self.accounts.update_account("one", {"status": "限流", "quota": 0})
        self.accounts._apply_refreshed_tokens("one", {"access_token": "one-rotated"}, "test")
        self.assertEqual(self.account("one-rotated")["imported_at"], "2026-11-22 01:00:00")

    def test_accounts_without_an_import_record_fall_back_to_the_first_added_time(self):
        self.store.write_text('[{"access_token": "legacy", "created_at": "2026-10-31 04:52:03"}]', encoding="utf-8")
        accounts = AccountService(JSONStorageBackend(self.store))
        self.assertEqual(accounts.get_account("legacy")["imported_at"], "2026-10-31 04:52:03")
        self.assertEqual(accounts.list_accounts()[0]["imported_at"], "2026-10-31 04:52:03")

    def test_protocol_login_records_the_import_time_for_new_and_existing_emails(self):
        with mock.patch.object(pls, "account_service", self.accounts), \
                mock.patch.object(self.accounts, "refresh_accounts", return_value={}):
            entry = {"email": "a@example.com", "password": "pw", "totp_secret": ""}
            pls.ProtocolLoginService._save_account(entry, {"access_token": "first"}, "")
            self.assertEqual(self.account("first")["imported_at"], "2026-11-22 01:00:00")

            self.now = "2026-11-25 09:00:00"
            token = pls.ProtocolLoginService._save_account(entry, {"access_token": "second"}, "")
            self.assertEqual(token, "second")
            self.assertEqual(self.account("second")["imported_at"], "2026-11-25 09:00:00")
            self.assertEqual(self.account("second")["created_at"], "2026-11-22 01:00:00")
            self.assertEqual(len(self.accounts.list_accounts()), 1)


if __name__ == "__main__":
    unittest.main()
