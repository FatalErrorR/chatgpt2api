package logs

import (
	"encoding/json"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// Ported from test_log_utc8_filter.py (main 3f872bd) and test_log_filters.py (main dcc76ae).

func addLine(t *testing.T, s *Service, seq *int64, id, at, kind, summary string, detail map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(detail)
	*seq++
	if err := s.db.Create(&Entry{ID: id, Seq: *seq, Time: at, Type: kind, Summary: summary, Detail: string(raw)}).Error; err != nil {
		t.Fatal(err)
	}
}

func listIDs(t *testing.T, s *Service, f Filter) []string {
	t.Helper()
	if f.Limit == 0 {
		f.Limit = ListLimit
	}
	items, err := s.ListFiltered(f)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, item := range items {
		ids = append(ids, item["id"].(string))
	}
	return ids
}

func TestADayIsTheUTC8Day(t *testing.T) {
	s := newService(t)
	s.loc = time.UTC // the production container
	var seq int64
	for _, line := range [][2]string{
		{"a", "2026-11-21 15:59:59"}, // UTC+8 11-21 23:59:59
		{"b", "2026-11-21 16:00:00"}, // UTC+8 11-22 00:00:00
		{"c", "2026-11-22 06:38:48"},
		{"d", "2026-11-22 15:59:59"},
		{"e", "2026-11-22 16:00:00"}, // UTC+8 11-23 00:00:00
	} {
		addLine(t, s, &seq, line[0], line[1], "call", "", map[string]any{})
	}
	for _, c := range []struct {
		filter Filter
		want   []string
	}{
		{Filter{StartDate: "2026-11-22", EndDate: "2026-11-22"}, []string{"d", "c", "b"}},
		{Filter{StartDate: "2026-11-23"}, []string{"e"}},
		{Filter{EndDate: "2026-11-21"}, []string{"a"}},
	} {
		if got := listIDs(t, s, c.filter); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%+v: %v", c.filter, got)
		}
	}
	s.loc = time.FixedZone("UTC+8", 8*3600) // a server already on UTC+8 needs no shift
	if got := listIDs(t, s, Filter{StartDate: "2026-11-22", EndDate: "2026-11-22"}); !reflect.DeepEqual(got, []string{"e", "d", "c"}) {
		t.Errorf("utc+8 server: %v", got)
	}
}

func seedMixed(t *testing.T, s *Service) {
	var seq int64
	addLine(t, s, &seq, "ok", "2026-12-01 01:00:00", "call", "调用完成", map[string]any{"endpoint": "/v1/images/generations", "model": "gpt-image-2", "status": "success", "account_email": "Alice@Example.com"})
	addLine(t, s, &seq, "quota", "2026-12-01 02:00:00", "call", "调用失败", map[string]any{"endpoint": "/v1/images/generations", "status": "failed", "error": "no available image quota"})
	addLine(t, s, &seq, "no-msg", "2026-12-01 03:00:00", "call", "调用失败", map[string]any{"endpoint": "/v1/chat/completions", "status": "failed"})
	addLine(t, s, &seq, "normal", "2026-12-01 04:00:00", "account", "更新账号", map[string]any{"token": "token:aaa", "status": "正常"})
	addLine(t, s, &seq, "refresh", "2026-12-01 05:00:00", "account", "refresh_token 刷新 access_token 失败", map[string]any{"token": "token:bbb", "error": "oauth_refresh_http_401"})
	addLine(t, s, &seq, "abnormal", "2026-12-01 06:00:00", "account", "更新账号", map[string]any{"token": "token:ccc", "status": "异常"})
	addLine(t, s, &seq, "removed", "2026-12-01 07:00:00", "account", "自动移除异常账号", map[string]any{"token": "token:ddd"})
	addLine(t, s, &seq, "legacy", "2026-12-01 08:00:00", "call", "调用失败", map[string]any{"status": "failed", "error": `old "quoted" <x> error`})
	addLine(t, s, &seq, "slash", "2026-12-01 09:00:00", "call", "调用失败", map[string]any{"status": "failed", "error": `path C:\tmp\x 100%_done`})
}

func TestErrorsOnlyAndKeywordFilters(t *testing.T) {
	s := newService(t)
	s.loc = time.UTC
	seedMixed(t, s)
	for _, c := range []struct {
		filter Filter
		want   []string
	}{
		{Filter{ErrorOnly: true}, []string{"slash", "legacy", "abnormal", "refresh", "no-msg", "quota"}},
		{Filter{Type: "call", ErrorOnly: true}, []string{"slash", "legacy", "no-msg", "quota"}},
		{Filter{Type: "account", ErrorOnly: true}, []string{"abnormal", "refresh"}},
		{Filter{Keyword: "alice@example"}, []string{"ok"}},
		{Filter{Keyword: "  QUOTA "}, []string{"quota"}},
		{Filter{Keyword: "刷新 access_token"}, []string{"refresh"}}, // the summary is searched too
		{Filter{Keyword: "token:ccc"}, []string{"abnormal"}},
		{Filter{Keyword: "endpoint"}, []string{}}, // field names do not match
		{Filter{Keyword: "status"}, []string{}},
		{Filter{Keyword: `"quoted"`}, []string{"legacy"}}, // escaped in the stored JSON
		{Filter{Keyword: "<x>"}, []string{"legacy"}},
		{Filter{Keyword: `c:\tmp`}, []string{"slash"}},
		{Filter{Keyword: "100%_d"}, []string{"slash"}}, // LIKE wildcards are literal
		{Filter{Keyword: "%"}, []string{"slash"}},
		{Filter{Type: "call", ErrorOnly: true, Keyword: "chat/completions"}, []string{"no-msg"}},
		{Filter{Type: "account", Keyword: "quota"}, []string{}},
	} {
		if got := listIDs(t, s, c.filter); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%+v: %v", c.filter, got)
		}
	}
	if got := listIDs(t, s, Filter{}); len(got) != 9 {
		t.Errorf("all: %v", got)
	}
}

func TestLimitCountsMatchesNotScannedRows(t *testing.T) {
	s := newService(t)
	var seq int64
	for n := 0; n < 1200; n++ { // more than one batch
		addLine(t, s, &seq, "ok"+strconv.Itoa(n), "2026-12-01 01:00:00", "call", "调用完成", map[string]any{"status": "success", "error": ""})
		if n%400 == 0 {
			addLine(t, s, &seq, "bad"+strconv.Itoa(n), "2026-12-01 01:00:00", "call", "调用失败", map[string]any{"status": "failed", "error": "boom"})
		}
	}
	if got := listIDs(t, s, Filter{ErrorOnly: true, Limit: 2}); !reflect.DeepEqual(got, []string{"bad800", "bad400"}) {
		t.Fatalf("%v", got)
	}
	if got := listIDs(t, s, Filter{ErrorOnly: true}); !reflect.DeepEqual(got, []string{"bad800", "bad400", "bad0"}) {
		t.Fatalf("%v", got) // found across batches
	}
}
