package imagegen

// Port of utils/image_refusal.py and the "did upstream start drawing" text classification of
// services/protocol/conversation.py (main 843ae51..a8d2d94).
//
// Whether a piece of upstream text means "this generation was refused for policy". The stream text,
// the task list, a task error after the image wait timed out and the assistant text in the
// conversation document all use this one judgement. An explicit moderation flag (SSE moderation
// blocked) is trusted by the caller first; this only handles text: one sentence must say a
// policy/guideline/safety limit was violated, with an apologetic or refusing tone in it or the
// sentence before; a negated statement ("没有违反") does not count. The words 内容政策, 无法生成,
// policy or blocked on their own are not a refusal.

import (
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/basketikun/chatgpt2api/internal/pool"
)

var (
	zhViolationRe = regexp.MustCompile(`(违反|違反|违背|違背|触犯|觸犯|不符合|不符|有违|有違)[^。！？!?\n]{0,30}` +
		`(政策|准则|準則|规范|規範|规定|規定|防护限制|防護限制|使用条款|使用條款|安全限制|内容限制|內容限制)`)
	enViolationRe = regexp.MustCompile(`(?i)\b(violat\w*|breach\w*|against|goes against|not (?:allowed|permitted) (?:by|under))\b[^.!?\n]{0,40}` +
		`\b(polic(?:y|ies)|guidelines?|terms of use|safety (?:rules|standards))\b` +
		`|\bblocked\b[^.!?\n]{0,20}\b(by|due to|under)\b[^.!?\n]{0,30}\b(polic(?:y|ies)|moderation|safety)\b`)
	// a negation right before the violation: 「没有违反」「不会违反」「并未违反」「does not violate」
	zhNegationRe = regexp.MustCompile(`(没有|沒有|并没有|並沒有|并未|並未|不会|不會|不|未|无|無|避免|以免|确保不|確保不)\s*$`)
	enNegationRe = regexp.MustCompile(`(?i)\b(not|n't|never|no|avoid|without)\s*$`)
	refusalRe    = regexp.MustCompile(`(?i)抱歉|对不起|對不起|无法|無法|不能|不可以|拒绝|拒絕|未能|没能|沒能|不予` +
		`|\bsorry\b|\bapolog|\bcan(?:'|’)?t\b|\bcannot\b|\bunable\b|\bwon(?:'|’)?t\b|\bnot able\b|\bcouldn(?:'|’)?t\b` +
		`|\bcould not\b|\bwasn(?:'|’)?t able\b`)
)

// splitSentences is re.split(r"(?<=[。！？!?\n])|(?<=\.)\s+", text): break after 。！？!? and a
// newline (keeping them), and at whitespace after a full stop (dropping the whitespace).
func splitSentences(text string) []string {
	var out []string
	var current []rune
	runes := []rune(text)
	flush := func() {
		if part := strings.TrimSpace(string(current)); part != "" {
			out = append(out, part)
		}
		current = current[:0]
	}
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		current = append(current, r)
		switch {
		case strings.ContainsRune("。！？!?\n", r):
			flush()
		case r == '.' && i+1 < len(runes) && unicode.IsSpace(runes[i+1]):
			flush()
			for i+1 < len(runes) && unicode.IsSpace(runes[i+1]) {
				i++
			}
		}
	}
	flush()
	return out
}

func hasViolation(sentence string) bool {
	for _, pair := range [][2]*regexp.Regexp{{zhViolationRe, zhNegationRe}, {enViolationRe, enNegationRe}} {
		for _, match := range pair[0].FindAllStringIndex(sentence, -1) {
			// sentence[max(0, start-6):start] in characters, as Python slices str
			before := []rune(sentence[:match[0]])
			if !pair[1].MatchString(string(before[max(0, len(before)-6):])) {
				return true
			}
		}
	}
	return false
}

// IsPolicyRefusal is is_policy_refusal.
func IsPolicyRefusal(text string) bool {
	sentences := splitSentences(text)
	for index, sentence := range sentences {
		if !hasViolation(sentence) {
			continue
		}
		context := sentence
		if index > 0 {
			context = sentences[index-1] + sentence
		}
		if refusalRe.MatchString(context) {
			return true
		}
	}
	return false
}

// ── did upstream start drawing this turn ────────────────────────────────────
// Decide that first, then wait, switch accounts or fail: no drawing means no empty wait; drawing
// means no switch (a switch would draw a second time).

const (
	InputTooLargeCode = "input_too_large"
	// wait before checking the conversation and tasks after tool_invoked=false: the conversation
	// document lands a few hundred milliseconds after the SSE closes
	notStartedProbeWait = 2 * time.Second
	// text only or empty reply: switch to at most one untried account per request
	maxNotStartedSwitches = 1
	// the account's own problem (cannot draw in this chat, image quota used up): at most this many
	maxAccountIssueSwitches = 3
	// 「此对话无法生图」 in this many different requests within the window pauses new image work
	cannotGenerateRepeatLimit = 2
	cannotGenerateWindow      = 6 * time.Hour
	CannotGenerateCooldown    = 30 * time.Minute
	// image quota used up: pause new work until the reset upstream gives, else the account's
	// image_gen reset time, else an hour
	QuotaExhaustedDefault = time.Hour
	quotaExhaustedMax     = 48 * time.Hour
)

// NotStartedReasons are NOT_STARTED_REASONS.
var NotStartedReasons = map[string]string{
	"text_only":       "只回了文字，没有调用生图工具",
	"empty":           "没有任何回复",
	"cannot_generate": "账号回复此对话无法生成图片",
	"quota_exhausted": "账号的生图额度已用完",
}

var (
	cannotGenerateRe = regexp.MustCompile(`(?i)(无法|不能|没法|没办法|無法)[^。！？!?\n]{0,20}(此|这个|這個|这|這|本|当前|當前)[个個]?(对话|對話|聊天|会话|會話)` +
		`[^。！？!?\n]{0,12}(生成|创建|創建|编辑|編輯|绘制|繪製|制作|製作|画|畫)` +
		`|(can't|cannot|can not|unable to|not able to)\s+(directly\s+)?(generate|create|edit|make|produce|draw)` +
		`[^.!?\n]{0,30}\b(images?|pictures?)\b[^.!?\n]{0,20}\b(this|the current)\s+(chat|conversation)`)
	// upstream's own service failing: 「生图服务暂时不可用，请稍后再试」
	serviceErrorRe = regexp.MustCompile(`(?i)暂时不可用|暫時不可用|服务(?:繁忙|异常|出错|故障|不可用)|服務(?:繁忙|異常|出錯|故障|不可用)` +
		`|稍后再试|稍後再試|出了点问题|出了點問題|temporarily unavailable|service unavailable|try again later` +
		`|something went wrong`)
	// seen in production: 「我目前无法直接在此对图片进行生成或编辑」
	cannotGenerateHereRe = regexp.MustCompile(`(无法|不能|没法|没办法|無法)[^。！？!?\n]{0,6}在(此|这|這)[^。！？!?\n]{0,10}` +
		`(生成|创建|創建|编辑|編輯|绘制|繪製|制作|製作)`)
	quotaImageRe     = regexp.MustCompile(`(?i)图片|图像|圖片|圖像|生图|生圖|\bimages?\b`)
	quotaLimitRe     = regexp.MustCompile(`(?i)上限|限额|限額|额度|額度|\blimit\b`)
	quotaExhaustedRe = regexp.MustCompile(`(?i)已达|已達|达到|達到|用完|用尽|用盡|重置|\bhit\b|\breached\b|\bused up\b|\bresets?\b`)
	resetHoursRe     = regexp.MustCompile(`(?i)(\d+)\s*(?:hours?|hrs?|小时|小時)`)
	resetMinutesRe   = regexp.MustCompile(`(?i)(\d+)\s*(?:minutes?|mins?|分钟|分鐘)`)
)

// ClassifyNotStartedText is classify_not_started_text: what kind of text upstream sent back when it
// did not draw — policy / cannot_generate / quota_exhausted / service_error / text_only / empty.
func ClassifyNotStartedText(text string) string {
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return "empty"
	case IsPolicyRefusal(text):
		return "policy"
	case cannotGenerateRe.MatchString(text) || cannotGenerateHereRe.MatchString(text):
		return "cannot_generate"
	case quotaImageRe.MatchString(text) && quotaLimitRe.MatchString(text) && quotaExhaustedRe.MatchString(text):
		return "quota_exhausted"
	case serviceErrorRe.MatchString(text):
		return "service_error"
	}
	return "text_only"
}

func atoiPrefix(text string) int {
	n := 0
	for _, r := range text {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// QuotaResetAfter is quota_reset_secs: first the "N hours M minutes" in upstream's text, then the
// account's image_gen reset time; an hour when neither says; at most 48 hours.
func QuotaResetAfter(text string, account pool.Account, now time.Time) time.Duration {
	var d time.Duration
	if m := resetHoursRe.FindStringSubmatch(text); m != nil {
		d += time.Duration(atoiPrefix(m[1])) * time.Hour
	}
	if m := resetMinutesRe.FindStringSubmatch(text); m != nil {
		d += time.Duration(atoiPrefix(m[1])) * time.Minute
	}
	if d == 0 {
		items, _ := account["limits_progress"].([]any)
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			reset, _ := item["reset_after"].(string)
			if item["feature_name"] != "image_gen" || reset == "" {
				continue
			}
			if at, err := time.Parse(time.RFC3339, reset); err == nil { // the last image_gen entry wins, as in Python
				d = at.Sub(now).Truncate(time.Second)
			} else {
				d = 0
			}
		}
	}
	if d <= 0 {
		d = QuotaExhaustedDefault
	}
	return min(d, quotaExhaustedMax)
}
