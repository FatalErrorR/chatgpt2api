package pool

import (
	"testing"
	"time"
)

// Ported from test/test_account_imported_at.py (main afdbd0c): every import writes its time.

func clockAt(s *Service, at *string) {
	s.now = func() time.Time {
		parsed, _ := time.Parse("2006-01-02 15:04:05", *at)
		return parsed
	}
}

func TestEveryImportPathRecordsTheImportTime(t *testing.T) {
	s, _ := newService(t, nil)
	now := "2026-11-22 01:00:00"
	clockAt(s, &now)
	s.AddAccounts([]string{"plain"}, "")
	s.AddAccounts([]string{"cpa"}, "codex")
	s.AddAccountItems([]Account{{"access_token": "json", "email": "a@example.com"}})
	s.AddAccountItems([]Account{{"access_token": "oauth", "source_type": "oauth_login"}})
	for _, token := range []string{"plain", "cpa", "json", "oauth"} {
		account := s.GetAccount(token)
		if account["imported_at"] != now || account["created_at"] != now {
			t.Errorf("%s: imported %v created %v", token, account["imported_at"], account["created_at"])
		}
	}
	for _, account := range s.ListAccounts() {
		if account["imported_at"] == nil || account["imported_at"] == "" {
			t.Errorf("list: %v", account)
		}
	}
}

func TestReimportUpdatesTheImportTimeAndKeepsTheFirstAddedTime(t *testing.T) {
	s, _ := newService(t, nil)
	now := "2026-11-22 01:00:00"
	clockAt(s, &now)
	s.AddAccounts([]string{"one"}, "")
	now = "2026-11-23 08:30:00"
	if result := s.AddAccounts([]string{"one"}, ""); result.Skipped != 1 {
		t.Fatalf("%+v", result)
	}
	if account := s.GetAccount("one"); account["imported_at"] != "2026-11-23 08:30:00" || account["created_at"] != "2026-11-22 01:00:00" {
		t.Fatalf("%v %v", account["imported_at"], account["created_at"])
	}
}

func TestAnImportedFileCannotBringItsOwnImportTime(t *testing.T) {
	s, _ := newService(t, nil)
	now := "2026-11-22 01:00:00"
	clockAt(s, &now)
	s.AddAccountItems([]Account{{"access_token": "old", "created_at": "2026-10-01 00:00:00", "imported_at": "2026-10-01 00:00:00"}})
	if account := s.GetAccount("old"); account["imported_at"] != now || account["created_at"] != "2026-10-01 00:00:00" {
		t.Fatalf("%v %v", account["imported_at"], account["created_at"])
	}
}

func TestOtherUpdatesDoNotTouchTheImportTime(t *testing.T) {
	s, _ := newService(t, nil)
	now := "2026-11-22 01:00:00"
	clockAt(s, &now)
	s.AddAccounts([]string{"one"}, "")
	now = "2026-11-24 00:00:00"
	s.UpdateAccount("one", Account{"status": StatusLimited, "quota": 0}, false)
	s.ApplyRefreshedTokens("one", map[string]string{"access_token": "one-rotated"}, "test")
	if got := s.GetAccount("one-rotated")["imported_at"]; got != "2026-11-22 01:00:00" {
		t.Fatalf("%v", got)
	}
}

func TestAccountsWithoutAnImportRecordFallBackToTheFirstAddedTime(t *testing.T) {
	s, _ := newService(t, nil, Account{"access_token": "legacy", "created_at": "2026-10-31 04:52:03"})
	if got := s.GetAccount("legacy")["imported_at"]; got != "2026-10-31 04:52:03" {
		t.Fatalf("%v", got)
	}
	if got := s.ListAccounts()[0]["imported_at"]; got != "2026-10-31 04:52:03" {
		t.Fatalf("list %v", got)
	}
}
