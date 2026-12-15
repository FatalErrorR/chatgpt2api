package compat

import (
	"testing"

	"github.com/basketikun/chatgpt2api/internal/logs"
)

// Ported from LogFilterApiTest (test_log_filters.py, main dcc76ae).
func TestLogsErrorsAndKeywordParams(t *testing.T) {
	h := newHarness(t)
	if err := logs.Migrate(h.deps.DB); err != nil {
		t.Fatal(err)
	}
	h.deps.Logs = logs.New(h.deps.DB)
	t.Cleanup(h.deps.Logs.Flush)
	h.deps.Logs.Add("call", "调用完成", map[string]any{"status": "success", "account_email": "a@example.com"})
	h.deps.Logs.Add("call", "调用失败", map[string]any{"status": "failed", "error": "Cloudflare challenge", "account_email": "b@example.com"})
	get := func(query string) map[string]any {
		t.Helper()
		status, body := h.do("GET", "/api/logs?"+query, adminKey, nil)
		if status != 200 {
			t.Fatalf("%s: %d %v", query, status, body)
		}
		return body
	}
	field := func(body map[string]any, key string) []any {
		out := []any{}
		for _, item := range body["items"].([]any) {
			out = append(out, item.(map[string]any)["detail"].(map[string]any)[key])
		}
		return out
	}
	if n := len(get("type=call")["items"].([]any)); n != 2 {
		t.Fatalf("all calls %d", n)
	}
	if got := field(get("type=call&errors=true"), "error"); len(got) != 1 || got[0] != "Cloudflare challenge" {
		t.Fatalf("errors %v", got)
	}
	if got := field(get("q=A%40EXAMPLE"), "account_email"); len(got) != 1 || got[0] != "a@example.com" {
		t.Fatalf("keyword %v", got)
	}
	if got := get("errors=true&q=a%40example")["items"].([]any); len(got) != 0 {
		t.Fatalf("combined %v", got)
	}
	if limit := get("type=call")["limit"]; limit != float64(200) {
		t.Fatalf("limit %v", limit)
	}
	if status, _ := h.do("GET", "/api/logs?errors=maybe", adminKey, nil); status != 422 {
		t.Fatalf("errors=maybe: %d", status)
	}
}
