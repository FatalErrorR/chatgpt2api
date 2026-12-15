package pool

import (
	"context"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"
)

// Ported from test/test_account_watcher.py (main 433fa33): limited accounts are checked only after
// their reset time; normal accounts get one full refresh per refresh_account_interval_minute.

func TestOnlyLimitedAccountsPastTheirResetTimeAreDue(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	s, _ := newService(t, nil)
	add := func(token, status string, restoreAt any) {
		s.AddAccountItems([]Account{{"access_token": token}})
		s.UpdateAccount(token, Account{"status": status, "quota": 0, "restore_at": restoreAt}, true)
	}
	add("not-yet", StatusLimited, now.Add(20*time.Hour).Format("2006-01-02T15:04:05-07:00"))
	add("due", StatusLimited, now.Add(-time.Minute).Format("2006-01-02T15:04:05-07:00"))
	add("due-z", StatusLimited, "2026-11-30T11:00:00Z")
	add("no-time", StatusLimited, nil)
	add("bad-time", StatusLimited, "soon")
	add("normal-past", StatusNormal, now.Add(-time.Hour).Format("2006-01-02T15:04:05-07:00"))
	due := s.ListDueLimitedTokens(now)
	sort.Strings(due)
	if !reflect.DeepEqual(due, []string{"bad-time", "due", "due-z", "no-time"}) {
		t.Fatalf("%v", due)
	}
}

// watchService has one limited account past its reset and one normal account; it records which
// accounts each tick asked upstream about.
func watchService(t *testing.T, interval int) (*Service, func() []string) {
	t.Helper()
	s, _ := newService(t, map[string]any{"refresh_account_interval_minute": interval})
	s.AddAccountItems([]Account{{"access_token": "limited-due"}, {"access_token": "normal"}, {"access_token": "limited-later"}})
	s.UpdateAccount("limited-due", Account{"status": StatusLimited, "quota": 0, "restore_at": "2000-01-01T00:00:00Z"}, true)
	s.UpdateAccount("limited-later", Account{"status": StatusLimited, "quota": 0, "restore_at": "2999-01-01T00:00:00Z"}, true)
	s.UpdateAccount("normal", Account{"status": StatusNormal, "quota": 5}, true)
	var mu sync.Mutex
	var asked []string
	s.Remote = &echoRemote{userInfo: func(token string) (Account, error) {
		mu.Lock()
		asked = append(asked, token)
		mu.Unlock()
		return s.GetAccount(token), nil
	}}
	return s, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), asked...)
		sort.Strings(out)
		asked = nil
		return out
	}
}

func TestFirstTickRefreshesNormalAccountsToo(t *testing.T) {
	s, asked := watchService(t, 60)
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if last := s.WatchOnce(context.Background(), start, time.Time{}); !last.Equal(start) {
		t.Fatalf("last %v", last)
	}
	if got := asked(); !reflect.DeepEqual(got, []string{"limited-due", "normal"}) {
		t.Fatalf("%v", got) // limited-later is not due yet
	}
}

func TestNormalAccountsWaitForTheRefreshInterval(t *testing.T) {
	s, asked := watchService(t, 60)
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if last := s.WatchOnce(context.Background(), start.Add(5*time.Minute), start); !last.Equal(start) {
		t.Fatalf("last %v", last)
	}
	if got := asked(); !reflect.DeepEqual(got, []string{"limited-due"}) {
		t.Fatalf("%v", got)
	}
	if last := s.WatchOnce(context.Background(), start.Add(time.Hour), start); !last.Equal(start.Add(time.Hour)) {
		t.Fatalf("last %v", last)
	}
	if got := asked(); !reflect.DeepEqual(got, []string{"limited-due", "normal"}) {
		t.Fatalf("%v", got)
	}
}

func TestIntervalChangeAppliesWithoutRestart(t *testing.T) {
	s, asked := watchService(t, 60)
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if _, err := s.settings.Update(map[string]any{"refresh_account_interval_minute": 10}); err != nil {
		t.Fatal(err)
	}
	if last := s.WatchOnce(context.Background(), start.Add(10*time.Minute), start); !last.Equal(start.Add(10 * time.Minute)) {
		t.Fatalf("last %v", last)
	}
	if got := asked(); !reflect.DeepEqual(got, []string{"limited-due", "normal"}) {
		t.Fatalf("%v", got)
	}
}

func TestNothingDueSendsNoRequests(t *testing.T) {
	s, asked := watchService(t, 60)
	s.UpdateAccount("limited-due", Account{"restore_at": "2999-01-01T00:00:00Z"}, true)
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	s.WatchOnce(context.Background(), start.Add(5*time.Minute), start)
	if got := asked(); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}
