package imagegen

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/pool"
)

// testdata/refusal_vectors.json was produced by Python main's is_policy_refusal and
// classify_not_started_text (utils/image_refusal.py, services/protocol/conversation.py at dcc76ae)
// over the strings of test/test_image_not_started.py and some more; Go must agree on every one.
func TestRefusalJudgementMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("testdata/refusal_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Text    string `json:"text"`
		Refusal bool   `json:"refusal"`
		Kind    string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors) < 30 {
		t.Fatalf("only %d vectors", len(vectors))
	}
	for _, v := range vectors {
		if got := IsPolicyRefusal(v.Text); got != v.Refusal {
			t.Errorf("IsPolicyRefusal(%q) = %v, Python %v", v.Text, got, v.Refusal)
		}
		if got := ClassifyNotStartedText(v.Text); got != v.Kind {
			t.Errorf("ClassifyNotStartedText(%q) = %s, Python %s", v.Text, got, v.Kind)
		}
	}
}

func TestQuotaResetComesFromTheTextThenTheAccount(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		text    string
		account pool.Account
		want    time.Duration
	}{
		{"你已达到免费套餐的图片生成上限，限制将在 23 小时 10 分钟后重置。", nil, 23*time.Hour + 10*time.Minute},
		{"limit resets in 2 hours", nil, 2 * time.Hour},
		{"额度已用完", pool.Account{"limits_progress": []any{map[string]any{"feature_name": "image_gen", "reset_after": "2000-01-01T00:00:00+00:00"}}}, QuotaExhaustedDefault},
		{"额度已用完", pool.Account{"limits_progress": []any{map[string]any{"feature_name": "image_gen", "reset_after": "2026-12-15T05:00:00Z"}}}, 5 * time.Hour},
		{"", nil, QuotaExhaustedDefault},
		{"resets in 99 hours", nil, 48 * time.Hour},
	} {
		if got := QuotaResetAfter(c.text, c.account, now); got != c.want {
			t.Errorf("%q: %s, want %s", c.text, got, c.want)
		}
	}
}
