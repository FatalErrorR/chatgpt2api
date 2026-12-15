package imagegen

// Ported from test/test_image_not_started.py (main 843ae51..a8d2d94): first decide whether upstream
// started drawing this turn, then wait, switch accounts or fail. Fake SSE events drive the real
// parsing and decisions (StreamImageOutputs / GenerateSingleImage); the network calls (conversation
// document, task list, polling, download) are faked by scriptBackend.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/pool"
	"github.com/basketikun/chatgpt2api/internal/settings"
)

const convID = "conv-1"

func sse(events ...map[string]any) []string {
	out := []string{}
	for _, event := range events {
		raw, _ := json.Marshal(event)
		out = append(out, string(raw))
	}
	return append(out, "[DONE]")
}

var (
	evStart    = map[string]any{"type": "resume_conversation_token", "conversation_id": convID}
	evProgress = map[string]any{"type": "title_generation", "title": "创建图像", "conversation_id": convID}
	evTooLarge = map[string]any{"message": nil, "conversation_id": convID, "error": "你提交的消息过长，请编辑后重新发送。",
		"error_code": "input_too_large", "error_reason": "last_user_message"}
	evImageTool = map[string]any{"o": "add", "conversation_id": convID, "v": map[string]any{"message": map[string]any{
		"id": "tool-1", "author": map[string]any{"role": "tool", "name": "t2uay3k.sj1i4kz"}, "metadata": map[string]any{},
		"content": map[string]any{"content_type": "multimodal_text", "parts": []any{
			map[string]any{"content_type": "image_asset_pointer", "asset_pointer": "sediment://file_0000000027908"}}}}}}
	evBlocked = map[string]any{"type": "moderation", "conversation_id": convID,
		"moderation_response": map[string]any{"blocked": true, "flagged": true}}
)

func evMetadata(toolInvoked bool, useCase string) map[string]any {
	return map[string]any{"type": "server_ste_metadata", "metadata": map[string]any{"tool_invoked": toolInvoked, "turn_use_case": useCase}}
}

func evAssistant(text string) map[string]any {
	return map[string]any{"conversation_id": convID, "v": map[string]any{"message": map[string]any{
		"id": "answer-1", "author": map[string]any{"role": "assistant"}, "recipient": "all", "metadata": map[string]any{},
		"status": "finished_successfully", "content": map[string]any{"content_type": "text", "parts": []any{text}}}}}
}

func errorTask(text string) map[string]any {
	return map[string]any{"conversation_id": convID, "image_gen_message": map[string]any{
		"author": map[string]any{"role": "assistant"}, "metadata": map[string]any{"is_error": true},
		"content": map[string]any{"content_type": "text", "parts": []any{text}}}}
}

const (
	imagePolicy    = "非常抱歉，生成的图片可能违反了关于裸露、色情或情色内容的防护限制。如果你认为此判断有误，请重试或修改提示语。"
	posterReply    = "好的，我会为你制作这张介绍内容政策的海报。"
	serviceDown    = "生图服务暂时不可用，无法生成图片，请稍后再试。"
	copyOnly       = "你的提示词已经非常完整，以下是整理后的精简版本：画面中央一只猫，暖色调，柔和光线。"
	cannotGenText  = "目前无法在此对话中直接生成图片。\n\n可以使用以下精简提示词：纯白背景，中央一个小黑点。"
	quotaExhausted = "你已达到免费套餐的图片生成上限，限制将在 23 小时 10 分钟后重置。"
	policyText     = "非常抱歉，该提示可能违反了我们的内容政策。如果你认为此判断有误，请重试或修改提示语。"
)

// scriptBackend is FakeBackend: canned SSE, a conversation document (by what it holds), a task list;
// polling always times out (recording how long it would wait).
type scriptBackend struct {
	mu            sync.Mutex
	payloads      []string
	docFiles      []string
	docRunning    bool // the document holds an image task (tool call / image_gen message)
	docErr        error
	tasks         []map[string]any
	tasksErr      error
	pollTaskError string // the wait timed out and the task list then reported this
	pollTimeouts  []float64
	docReads      int
}

func (b *scriptBackend) StreamPicture(context.Context, string, string, []string, string) (<-chan string, func() error, error) {
	ch := make(chan string, len(b.payloads))
	for _, payload := range b.payloads {
		ch <- payload
	}
	close(ch)
	return ch, func() error { return nil }, nil
}
func (b *scriptBackend) QueryTasks(context.Context, string, time.Duration) ([]map[string]any, error) {
	if b.tasksErr != nil {
		return nil, b.tasksErr
	}
	return b.tasks, nil
}

// CheckTaskError mirrors chatgptweb's check_task_error.
func (b *scriptBackend) CheckTaskError(task map[string]any) (bool, string) {
	message, _ := task["image_gen_message"].(map[string]any)
	metadata, _ := message["metadata"].(map[string]any)
	content, _ := message["content"].(map[string]any)
	isError, _ := metadata["is_error"].(bool)
	if !isError || content["content_type"] != "text" {
		return isError, ""
	}
	text := ""
	for _, part := range content["parts"].([]any) {
		text += part.(string)
	}
	return true, text
}
func (b *scriptBackend) ConversationImageState(context.Context, string) ([]string, []string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.docReads++
	if b.docErr != nil {
		return nil, nil, false, b.docErr
	}
	return nil, b.docFiles, b.docRunning || len(b.docFiles) > 0, nil
}
func (b *scriptBackend) FindConversationByPrompt(context.Context, string, time.Time, time.Duration) (string, error) {
	return "", nil
}
func (b *scriptBackend) pollTimeout(conversationID string, timeout float64) error {
	b.mu.Lock()
	b.pollTimeouts = append(b.pollTimeouts, timeout)
	b.mu.Unlock()
	if b.pollTaskError != "" {
		if IsPolicyRefusal(b.pollTaskError) {
			return &ContentPolicyError{Message: b.pollTaskError, ConversationID: conversationID}
		}
		return &UpstreamTaskError{Message: b.pollTaskError, ConversationID: conversationID}
	}
	return &PollTimeoutError{Message: fmt.Sprintf("ChatGPT 生图超时（已等待 %v 秒）。", timeout), ConversationID: conversationID}
}
func (b *scriptBackend) ResolveImageURLs(_ context.Context, conversationID string, files, sediments []string, timeout float64, poll bool) ([]string, error) {
	if len(files) > 0 || len(sediments) > 0 {
		return []string{"https://files.example/image.png"}, nil
	}
	if poll && conversationID != "" {
		return nil, b.pollTimeout(conversationID, timeout)
	}
	return nil, nil
}
func (b *scriptBackend) PollImageResults(_ context.Context, conversationID string, timeout float64, _, _ []string) ([]string, []string, error) {
	return nil, nil, b.pollTimeout(conversationID, timeout)
}
func (b *scriptBackend) DownloadImages(_ context.Context, urls []string) ([][]byte, error) {
	out := [][]byte{}
	for range urls {
		out = append(out, []byte("png-bytes"))
	}
	return out, nil
}
func (b *scriptBackend) DeleteConversation(context.Context, string) error { return nil }
func (b *scriptBackend) Close()                                           {}

func copyOnlyBackend() *scriptBackend {
	return &scriptBackend{payloads: sse(evStart, evProgress, evAssistant(copyOnly), evMetadata(false, "multimodal"))}
}

func drawingBackend() *scriptBackend {
	return &scriptBackend{payloads: sse(evStart, evProgress, evImageTool, evMetadata(true, "image gen"))}
}

type sleepTotal struct {
	mu    sync.Mutex
	total time.Duration
}

func testPipeline(cfg map[string]any) (*Pipeline, *sleepTotal, *[]map[string]any) {
	p := NewPipeline(settings.NewForTest(cfg, ""), Hooks{})
	sleeps := &sleepTotal{}
	p.Sleep = func(_ context.Context, d time.Duration) {
		sleeps.mu.Lock()
		sleeps.total += d
		sleeps.mu.Unlock()
	}
	p.Background = func(func()) {}
	var mu sync.Mutex
	logs := &[]map[string]any{}
	p.Log = func(fields map[string]any) {
		mu.Lock()
		*logs = append(*logs, fields)
		mu.Unlock()
	}
	return p, sleeps, logs
}

// runStream is StreamAssessmentTests.run_stream.
func runStream(backend *scriptBackend, images bool, messageAsError bool) ([]Output, error, time.Duration) {
	p, sleeps, _ := testPipeline(nil)
	req := Request{Model: "gpt-image-2", Prompt: "a cat", MessageAsError: messageAsError, FailoverTimeoutSecs: 60, TaskPollTimeoutSecs: 540}
	if images {
		req.Images = []string{"ref"}
	}
	outputs := []Output{}
	err := p.StreamImageOutputs(context.Background(), backend, req, 1, 1, func(out Output) { outputs = append(outputs, out) })
	return outputs, err, sleeps.total
}

func lastOf(outputs []Output) Output {
	if len(outputs) == 0 {
		return Output{}
	}
	return outputs[len(outputs)-1]
}

func isPollTimeout(err error) (*PollTimeoutError, bool) {
	var timeout *PollTimeoutError
	return timeout, errors.As(err, &timeout)
}

// ---- StreamAssessmentTests ----

func TestInputTooLargeWithAnImageInTheSameTurnStillSucceeds(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evImageTool, evTooLarge, evMetadata(true, "image gen"))}
	outputs, err, _ := runStream(backend, false, true)
	if err != nil || lastOf(outputs).Kind != "result" || len(backend.pollTimeouts) != 0 || backend.docReads != 0 {
		t.Fatalf("%v %v %v reads=%d", err, lastOf(outputs).Kind, backend.pollTimeouts, backend.docReads)
	}
}

func TestInputTooLargeWithoutImageOrTaskIsA400(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evTooLarge, evMetadata(false, "unknown"))}
	_, err, _ := runStream(backend, true, true)
	var tooLarge *InputTooLargeError
	if !errors.As(err, &tooLarge) || tooLarge.StatusCode != 400 || tooLarge.Code != InputTooLargeCode || !strings.Contains(err.Error(), "缩短") {
		t.Fatalf("%#v", err)
	}
	if len(backend.pollTimeouts) != 0 {
		t.Fatal("waited")
	}
}

func TestInputTooLargeButTaskRunningKeepsWaiting(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evTooLarge, evMetadata(false, "unknown")), docRunning: true}
	_, err, _ := runStream(backend, true, true)
	if _, ok := isPollTimeout(err); !ok || !reflect.DeepEqual(backend.pollTimeouts, []float64{540}) {
		t.Fatalf("%v %v", err, backend.pollTimeouts)
	}
}

func TestCopyOnlyReplyOnAnEditDoesNotWaitForAnImage(t *testing.T) {
	backend := copyOnlyBackend()
	_, err, slept := runStream(backend, true, true)
	var notStarted *NotStartedError
	if !errors.As(err, &notStarted) || notStarted.Reason != "text_only" {
		t.Fatalf("%v", err)
	}
	if len(backend.pollTimeouts) != 0 || slept > notStartedProbeWait || backend.docReads != 1 {
		t.Fatalf("polls %v slept %s reads %d", backend.pollTimeouts, slept, backend.docReads)
	}
}

func TestEmptyReplyAfterLongInputIsReportedAsNotStarted(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evProgress, evMetadata(false, "unknown"))}
	_, err, _ := runStream(backend, true, true)
	var notStarted *NotStartedError
	if !errors.As(err, &notStarted) || notStarted.Reason != "empty" || len(backend.pollTimeouts) != 0 {
		t.Fatalf("%v %v", err, backend.pollTimeouts)
	}
}

func TestCannotGenerateAndQuotaTextsAreToldApart(t *testing.T) {
	for text, reason := range map[string]string{cannotGenText: "cannot_generate", quotaExhausted: "quota_exhausted"} {
		backend := &scriptBackend{payloads: sse(evStart, evAssistant(text), evMetadata(false, "chat"))}
		_, err, _ := runStream(backend, false, true)
		var notStarted *NotStartedError
		if !errors.As(err, &notStarted) || notStarted.Reason != reason {
			t.Fatalf("%s: %v", reason, err)
		}
	}
}

func TestPolicyRefusalKeepsTheExistingHandling(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evAssistant(policyText), evMetadata(false, "chat"))}
	outputs, err, _ := runStream(backend, false, true)
	if err != nil || lastOf(outputs).Kind != "message" || lastOf(outputs).Text != policyText || backend.docReads != 0 {
		t.Fatalf("%v %+v reads=%d", err, lastOf(outputs), backend.docReads)
	}
}

func TestTaskFoundByTheCheckWaitsOnTheSameAccount(t *testing.T) {
	backend := copyOnlyBackend()
	backend.docRunning = true
	_, err, _ := runStream(backend, true, true)
	timeout, ok := isPollTimeout(err)
	if !ok || !timeout.TaskStarted || !reflect.DeepEqual(backend.pollTimeouts, []float64{540}) {
		t.Fatalf("%v %v", err, backend.pollTimeouts) // the remaining budget, not the per-account 60 s
	}
}

func TestUnfinishedTaskInTheTaskListCountsAsRunning(t *testing.T) {
	task := map[string]any{"conversation_id": convID, "image_gen_message": map[string]any{"author": map[string]any{"role": "tool"},
		"metadata": map[string]any{}, "content": map[string]any{"content_type": "multimodal_text"}}}
	backend := &scriptBackend{payloads: sse(evStart, evMetadata(false, "unknown")), tasks: []map[string]any{task}}
	_, err, _ := runStream(backend, true, true)
	if timeout, ok := isPollTimeout(err); !ok || !timeout.TaskStarted {
		t.Fatalf("%v", err)
	}
}

func TestStartedTurnWaitsTheRemainingBudgetOnTheSameAccount(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evProgress, evMetadata(true, "image gen"))}
	_, err, _ := runStream(backend, false, true)
	if timeout, ok := isPollTimeout(err); !ok || !timeout.TaskStarted || !reflect.DeepEqual(backend.pollTimeouts, []float64{540}) {
		t.Fatalf("%v %v", err, backend.pollTimeouts)
	}
}

func TestToolInvokedForAnotherToolIsNotTreatedAsDrawing(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evMetadata(true, "data analysis"))}
	_, err, _ := runStream(backend, true, true)
	if timeout, ok := isPollTimeout(err); !ok || timeout.TaskStarted || !reflect.DeepEqual(backend.pollTimeouts, []float64{60}) {
		t.Fatalf("%v %v", err, backend.pollTimeouts)
	}
}

func TestFailedCheckKeepsTheStateUnknown(t *testing.T) {
	backend := copyOnlyBackend()
	backend.docErr = errors.New("network down")
	_, err, _ := runStream(backend, true, true)
	if _, ok := isPollTimeout(err); !ok || !reflect.DeepEqual(backend.pollTimeouts, []float64{60}) {
		t.Fatalf("%v %v", err, backend.pollTimeouts)
	}
}

func TestTaskListTimeoutKeepsTheStateUnknownAndWaitsOnTheSameAccount(t *testing.T) {
	backend := copyOnlyBackend()
	backend.tasksErr = errors.New("tasks timed out")
	_, err, _ := runStream(backend, false, true)
	if timeout, ok := isPollTimeout(err); !ok || timeout.TaskStarted || !reflect.DeepEqual(backend.pollTimeouts, []float64{60}) {
		t.Fatalf("%v %v", err, backend.pollTimeouts)
	}
}

func TestTaskListRefusalWithoutTextEndsWithTheRefusal(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evMetadata(false, "unknown")),
		tasks: []map[string]any{errorTask("非常抱歉，生成的图片可能违反了我们的内容政策。")}}
	outputs, err, _ := runStream(backend, true, true)
	if err != nil || lastOf(outputs).Kind != "message" || !strings.Contains(lastOf(outputs).Text, "内容政策") || len(backend.pollTimeouts) != 0 {
		t.Fatalf("%v %+v %v", err, lastOf(outputs), backend.pollTimeouts)
	}
}

func TestToolParamsMarkedAsTaskErrorStillCountsAsRunning(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evMetadata(false, "unknown")),
		tasks: []map[string]any{errorTask(`{"size":"1024x1024","n":1}`)}}
	_, err, _ := runStream(backend, true, true)
	if timeout, ok := isPollTimeout(err); !ok || !timeout.TaskStarted {
		t.Fatalf("%v", err)
	}
}

func TestInputTooLargeWithoutToolInvokedIsCheckedToo(t *testing.T) {
	for _, running := range []bool{false, true} {
		backend := &scriptBackend{payloads: sse(evStart, evTooLarge), docRunning: running} // no server_ste_metadata
		_, err, _ := runStream(backend, true, true)
		var tooLarge *InputTooLargeError
		_, timedOut := isPollTimeout(err)
		if (running && !timedOut) || (!running && !errors.As(err, &tooLarge)) || backend.docReads != 1 {
			t.Fatalf("running=%v: %v reads=%d", running, err, backend.docReads)
		}
	}
}

func TestMissingToolInvokedKeepsTheStateUnknown(t *testing.T) {
	backend := &scriptBackend{payloads: sse(evStart, evProgress)}
	_, err, _ := runStream(backend, true, true)
	if _, ok := isPollTimeout(err); !ok || backend.docReads != 0 || !reflect.DeepEqual(backend.pollTimeouts, []float64{60}) {
		t.Fatalf("%v reads=%d %v", err, backend.docReads, backend.pollTimeouts)
	}
}

func TestChatEndpointsGetTheTextBackWithoutWaiting(t *testing.T) {
	backend := copyOnlyBackend()
	outputs, err, _ := runStream(backend, true, false)
	if err != nil || lastOf(outputs).Kind != "message" || lastOf(outputs).Text != copyOnly || len(backend.pollTimeouts) != 0 {
		t.Fatalf("%v %+v", err, lastOf(outputs))
	}
}

func TestModerationBlockedWithEmptyTextEndsWithoutWaitingOrReading(t *testing.T) {
	for _, tail := range [][]map[string]any{{evMetadata(false, "unknown")}, nil} {
		events := append([]map[string]any{evStart, evProgress, evBlocked}, tail...)
		backend := &scriptBackend{payloads: sse(events...)}
		outputs, err, _ := runStream(backend, true, true)
		if err != nil || lastOf(outputs).Kind != "message" || lastOf(outputs).Text == "" || len(backend.pollTimeouts) != 0 || backend.docReads != 0 {
			t.Fatalf("%v %+v polls=%v reads=%d", err, lastOf(outputs), backend.pollTimeouts, backend.docReads)
		}
	}
}

func TestServiceErrorsAreUpstreamErrorsNotPolicy(t *testing.T) {
	cases := map[string]*scriptBackend{
		"task list after tool_invoked=false": {payloads: sse(evStart, evMetadata(false, "unknown")), tasks: []map[string]any{errorTask(serviceDown)}},
		"stream text":                        {payloads: sse(evStart, evAssistant(serviceDown), evMetadata(false, "chat"))},
		"task list before waiting":           {payloads: sse(evStart), tasks: []map[string]any{errorTask(serviceDown)}},
	}
	for name, backend := range cases {
		_, err, _ := runStream(backend, name != "task list before waiting", true)
		var upstream *UpstreamTaskError
		if !errors.As(err, &upstream) || !strings.Contains(upstream.Message, "暂时不可用") || len(backend.pollTimeouts) != 0 {
			t.Fatalf("%s: %v %v", name, err, backend.pollTimeouts)
		}
	}
}

// ---- GenerateAttemptTests ----

// pickingAccounts is the mocked account_service of the Python tests: hands out the first listed
// token not excluded.
type pickingAccounts struct {
	mu        sync.Mutex
	tokens    []string
	picked    []map[string]bool // the excluded set of each pick
	marks     []call
	releases  []string
	sidelined map[string]time.Duration
}

func (a *pickingAccounts) GetAvailableAccessToken(_ context.Context, filter pool.Filter, _ bool) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	excluded := map[string]bool{}
	for token := range filter.Excluded {
		excluded[token] = true
	}
	a.picked = append(a.picked, excluded)
	for _, token := range a.tokens {
		if !excluded[token] {
			return token, nil
		}
	}
	return "", errors.New("no available image quota")
}
func (a *pickingAccounts) GetAccount(token string) pool.Account {
	for i, t := range a.tokens {
		if t == token {
			return pool.Account{"email": fmt.Sprintf("account%d@example.com", i+1)}
		}
	}
	return pool.Account{}
}
func (a *pickingAccounts) MarkImageResult(token string, success bool) pool.Account {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.marks = append(a.marks, call{token, success})
	return nil
}
func (a *pickingAccounts) ReleaseImageSlot(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.releases = append(a.releases, token)
}
func (a *pickingAccounts) SidelineImageAccount(token string, d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sidelined == nil {
		a.sidelined = map[string]time.Duration{}
	}
	a.sidelined[token] = d
}
func (a *pickingAccounts) SameProxyTokens(string) map[string]bool { return nil }
func (a *pickingAccounts) RefreshAccessToken(_ context.Context, token string, _ bool, _ string) string {
	return token
}
func (a *pickingAccounts) RemoveInvalidToken(string, string, bool, string) bool { return false }
func (a *pickingAccounts) MarkEditUploadCooldown(string, any) string            { return "" }

// everyAccountReleasedOnce: each attempt gave its slot back exactly once (a mark or a release).
func (a *pickingAccounts) slotReturns() []string {
	out := append([]string(nil), a.releases...)
	for _, mark := range a.marks {
		out = append(out, mark.token)
	}
	sort.Strings(out)
	return out
}

type runResult struct {
	outputs  []Output
	err      error
	accounts *pickingAccounts
	logs     []map[string]any
}

func runGenerate(t *testing.T, backends map[string]*scriptBackend, tokens []string, images bool, prompt string) runResult {
	t.Helper()
	if tokens == nil {
		tokens = []string{"one", "two", "three", "four", "five"}
	}
	p, _, logs := testPipeline(map[string]any{"image_failover_enabled": true, "image_failover_secs": 60, "image_poll_timeout_secs": 600})
	accounts := &pickingAccounts{tokens: tokens}
	g := &Generator{Pipeline: p, Accounts: accounts, NewBackend: func(token string, _ pool.Account) (Backend, error) {
		backend, ok := backends[token]
		if !ok {
			t.Fatalf("no backend for %s", token)
		}
		return backend, nil
	}}
	req := Request{Model: "gpt-image-2", Prompt: prompt, MessageAsError: true}
	if images {
		req.Images = []string{"ref"}
	}
	outputs, err := g.GenerateSingleImage(context.Background(), req, 1, 1)
	return runResult{outputs, err, accounts, *logs}
}

func TestCopyOnlySwitchesOnceThenReportsNotStarted(t *testing.T) {
	resetCannotGenerate()
	backends := map[string]*scriptBackend{"one": copyOnlyBackend(), "two": copyOnlyBackend(), "three": copyOnlyBackend()}
	r := runGenerate(t, backends, nil, true, "a cat")
	var notStarted *NotStartedError
	if !errors.As(r.err, &notStarted) || notStarted.Code != "image_generation_not_started" || !strings.Contains(r.err.Error(), "上游未启动生图") {
		t.Fatalf("%v", r.err)
	}
	if len(r.accounts.picked) != 2 || !r.accounts.picked[1]["one"] {
		t.Fatalf("picks %v", r.accounts.picked) // only one switch, and not back to "one"
	}
	if len(backends["one"].pollTimeouts)+len(backends["two"].pollTimeouts) != 0 || len(r.accounts.marks) != 0 {
		t.Fatalf("waited or marked failure: %v", r.accounts.marks) // a copy-only reply is not an account failure
	}
	if got := r.accounts.slotReturns(); !reflect.DeepEqual(got, []string{"one", "two"}) {
		t.Fatalf("slots %v", got)
	}
	var generation *GenerationError
	if !errors.As(r.err, &generation) || generation.StatusCode != 502 || generation.AccountEmail != "account2@example.com" {
		t.Fatalf("as GenerationError: %+v", generation)
	}
}

func TestCopyOnlyThenAWorkingAccountSucceeds(t *testing.T) {
	resetCannotGenerate()
	r := runGenerate(t, map[string]*scriptBackend{"one": copyOnlyBackend(), "two": drawingBackend()}, nil, true, "a cat")
	if r.err != nil || lastOf(r.outputs).Kind != "result" || !reflect.DeepEqual(r.accounts.marks, []call{{"two", true}}) {
		t.Fatalf("%v %v", r.err, r.accounts.marks)
	}
	if got := r.accounts.slotReturns(); !reflect.DeepEqual(got, []string{"one", "two"}) {
		t.Fatalf("slots %v", got)
	}
}

func cannotBackend() *scriptBackend {
	return &scriptBackend{payloads: sse(evStart, evAssistant(cannotGenText), evMetadata(false, "chat"))}
}

func TestCannotGenerateSwitchesToAnUntriedAccount(t *testing.T) {
	resetCannotGenerate()
	r := runGenerate(t, map[string]*scriptBackend{"one": cannotBackend(), "two": drawingBackend()}, nil, false, "a cat")
	if r.err != nil || !r.accounts.picked[1]["one"] {
		t.Fatalf("%v %v", r.err, r.accounts.picked)
	}
	if !reflect.DeepEqual(r.accounts.marks, []call{{"one", false}, {"two", true}}) || len(r.accounts.sidelined) != 0 {
		t.Fatalf("marks %v sidelined %v", r.accounts.marks, r.accounts.sidelined) // once: a failure, no pause
	}
}

func TestSameAccountRepeatingCannotGenerateAcrossRequestsIsSidelined(t *testing.T) {
	resetCannotGenerate()
	var last runResult
	for i := 0; i < 2; i++ { // two different requests
		last = runGenerate(t, map[string]*scriptBackend{"one": cannotBackend(), "two": drawingBackend()}, nil, false, "a cat")
		if last.err != nil {
			t.Fatal(last.err)
		}
	}
	if !reflect.DeepEqual(last.accounts.sidelined, map[string]time.Duration{"one": CannotGenerateCooldown}) {
		t.Fatalf("%v", last.accounts.sidelined)
	}
}

func TestQuotaExhaustedPausesNewWorkUntilTheReset(t *testing.T) {
	resetCannotGenerate()
	quota := &scriptBackend{payloads: sse(evStart, evAssistant(quotaExhausted), evMetadata(false, "chat"))}
	r := runGenerate(t, map[string]*scriptBackend{"one": quota, "two": drawingBackend()}, nil, false, "a cat")
	if r.err != nil || r.accounts.sidelined["one"] != 23*time.Hour+10*time.Minute {
		t.Fatalf("%v %v", r.err, r.accounts.sidelined)
	}
	for _, mark := range r.accounts.marks {
		if mark.token == "one" {
			t.Fatal("quota used up was counted as an account failure")
		}
	}
}

func TestInputTooLargeIsA400AndNotAnAccountFailure(t *testing.T) {
	resetCannotGenerate()
	tooLarge := &scriptBackend{payloads: sse(evStart, evTooLarge, evMetadata(false, "unknown"))}
	r := runGenerate(t, map[string]*scriptBackend{"one": tooLarge}, nil, true, "a cat")
	var generation *GenerationError
	if !errors.As(r.err, &generation) || generation.StatusCode != 400 || generation.Code != InputTooLargeCode {
		t.Fatalf("%v", r.err)
	}
	if len(r.accounts.picked) != 1 || len(r.accounts.marks) != 0 || !reflect.DeepEqual(r.accounts.releases, []string{"one"}) {
		t.Fatalf("picks %d marks %v releases %v", len(r.accounts.picked), r.accounts.marks, r.accounts.releases)
	}
}

func TestStartedTaskTimeoutDoesNotSwitchAccounts(t *testing.T) {
	resetCannotGenerate()
	slow := &scriptBackend{payloads: sse(evStart, evProgress, evMetadata(true, "image gen"))}
	r := runGenerate(t, map[string]*scriptBackend{"one": slow, "two": drawingBackend()}, nil, false, "a cat")
	timeout, ok := isPollTimeout(r.err)
	if !ok || !strings.Contains(timeout.Message, "同一个账号") || len(r.accounts.picked) != 1 || !reflect.DeepEqual(slow.pollTimeouts, []float64{600}) {
		t.Fatalf("%v picks=%d polls=%v", r.err, len(r.accounts.picked), slow.pollTimeouts)
	}
	if got := r.accounts.slotReturns(); !reflect.DeepEqual(got, []string{"one"}) {
		t.Fatalf("slots %v", got)
	}
}

func TestNoUntriedAccountLeftReportsTheNotStartedReason(t *testing.T) {
	resetCannotGenerate()
	r := runGenerate(t, map[string]*scriptBackend{"one": copyOnlyBackend()}, []string{"one"}, true, "a cat")
	var notStarted *NotStartedError
	if !errors.As(r.err, &notStarted) {
		t.Fatalf("%v", r.err)
	}
}

func TestServiceDownIs502OnOneAccountAndNotAnAccountFailure(t *testing.T) {
	resetCannotGenerate()
	down := &scriptBackend{payloads: sse(evStart, evMetadata(false, "unknown")), tasks: []map[string]any{errorTask(serviceDown)}}
	r := runGenerate(t, map[string]*scriptBackend{"one": down, "two": down}, nil, true, "a cat")
	var generation *GenerationError
	if !errors.As(r.err, &generation) || generation.StatusCode != 502 || generation.Code != "upstream_service_error" || !strings.Contains(generation.Message, serviceDown) {
		t.Fatalf("%v", r.err)
	}
	if len(r.accounts.picked) != 1 || len(r.accounts.marks) != 0 || !reflect.DeepEqual(r.accounts.releases, []string{"one"}) {
		t.Fatalf("picks %d marks %v releases %v", len(r.accounts.picked), r.accounts.marks, r.accounts.releases)
	}
}

func TestServiceDownAfterThePollTimesOutIs502Too(t *testing.T) {
	resetCannotGenerate()
	backend := &scriptBackend{payloads: sse(evStart, evProgress, evMetadata(true, "image gen")), pollTaskError: serviceDown}
	r := runGenerate(t, map[string]*scriptBackend{"one": backend, "two": backend}, nil, true, "a cat")
	var generation *GenerationError
	if !errors.As(r.err, &generation) || generation.Code != "upstream_service_error" || len(r.accounts.picked) != 1 || len(r.accounts.marks) != 0 {
		t.Fatalf("%v picks=%d marks=%v", r.err, len(r.accounts.picked), r.accounts.marks)
	}
}

func TestPolicyRefusalTakesOneAccountAndEnds(t *testing.T) {
	resetCannotGenerate()
	for name, backend := range map[string]*scriptBackend{
		"reply text":       {payloads: sse(evStart, evAssistant(policyText), evMetadata(false, "chat"))},
		"task list":        {payloads: sse(evStart, evMetadata(false, "unknown")), tasks: []map[string]any{errorTask("非常抱歉，生成的图片可能违反了我们的内容政策。")}},
		"edit, tool ran":   {payloads: sse(evStart, evProgress, evAssistant(imagePolicy), evMetadata(true, "image gen"))},
		"blocked, no text": {payloads: sse(evStart, evProgress, evBlocked)},
	} {
		r := runGenerate(t, map[string]*scriptBackend{"one": backend, "two": backend}, nil, true, "a cat")
		var generation *GenerationError
		if !errors.As(r.err, &generation) || generation.StatusCode != 400 || generation.Code != "content_policy_violation" || len(r.accounts.picked) != 1 {
			t.Fatalf("%s: %v picks=%d", name, r.err, len(r.accounts.picked))
		}
		if len(backend.pollTimeouts) != 0 || !reflect.DeepEqual(r.accounts.marks, []call{{"one", false}}) {
			t.Fatalf("%s: polls %v marks %v", name, backend.pollTimeouts, r.accounts.marks)
		}
	}
}

func TestTaskCheckFailureWaitsOnTheSameAccountBeforeSwitching(t *testing.T) {
	resetCannotGenerate()
	unsure := copyOnlyBackend()
	unsure.tasksErr = errors.New("tasks timed out")
	r := runGenerate(t, map[string]*scriptBackend{"one": unsure, "two": drawingBackend()}, nil, false, "a cat")
	if r.err != nil || !reflect.DeepEqual(unsure.pollTimeouts, []float64{60}) || len(r.accounts.picked) != 2 {
		t.Fatalf("%v polls=%v picks=%d", r.err, unsure.pollTimeouts, len(r.accounts.picked))
	}
}

func TestProgressEventsDoNotBlockTheToolParamsTextRetry(t *testing.T) {
	resetCannotGenerate()
	p, _, _ := testPipeline(nil)
	accounts := &pickingAccounts{tokens: []string{"one", "two"}}
	calls := 0
	g := &Generator{Pipeline: p, Accounts: accounts, NewBackend: func(string, pool.Account) (Backend, error) { return &scriptBackend{}, nil },
		Stream: func(_ context.Context, _ Backend, req Request, index, total int, emit func(Output)) error {
			calls++
			emit(newOutput("progress", req, index, total))
			if calls == 1 {
				return NewGenerationError(`我来生成：{"size":"1024x1024","n":1}`)
			}
			out := newOutput("result", req, index, total)
			out.Data = []map[string]any{{"url": "x"}}
			emit(out)
			return nil
		}}
	_, err := g.GenerateSingleImage(context.Background(), Request{Model: "gpt-image-2", Prompt: "a cat", MessageAsError: true}, 1, 1)
	if err != nil || len(accounts.picked) != 2 || !accounts.picked[1]["one"] {
		t.Fatalf("%v %v", err, accounts.picked) // retried on an untried account
	}
}

func TestLogsRecordTheDecisionWithoutPromptOrToken(t *testing.T) {
	resetCannotGenerate()
	secretPrompt := "SECRET-PROMPT-第一行内容"
	token := "eyJ-very-secret-access-token-0123456789"
	r := runGenerate(t, map[string]*scriptBackend{token: copyOnlyBackend(), "two": copyOnlyBackend()}, []string{token, "two"}, true, secretPrompt)
	dumped, _ := json.Marshal(r.logs)
	if strings.Contains(string(dumped), secretPrompt) || strings.Contains(string(dumped), token) {
		t.Fatalf("prompt or token in the logs: %s", dumped)
	}
	var outcomes, assessed []map[string]any
	for _, entry := range r.logs {
		switch entry["event"] {
		case "image_attempt_outcome":
			outcomes = append(outcomes, entry)
		case "image_turn_assessed":
			assessed = append(assessed, entry)
		}
	}
	if len(outcomes) != 2 || outcomes[0]["decision"] != "switch" || outcomes[1]["decision"] != "finish" {
		t.Fatalf("outcomes %v", outcomes)
	}
	first := outcomes[0]
	if first["conversation_id"] != convID || first["tool_invoked"] != false || first["task_state"] != "none" || first["reason"] != "not_started:text_only" {
		t.Fatalf("first outcome %v", first)
	}
	if len(assessed) == 0 || assessed[0]["task_state"] != "none" {
		t.Fatalf("assessed %v", assessed)
	}
}

// ---- ImageApiEntryTests at the pool level: one image and many keep the error's status and code ----

func TestManyImagesKeepTheErrorsStatusAndCode(t *testing.T) {
	for _, parallel := range []bool{true, false} {
		resetCannotGenerate()
		p, _, _ := testPipeline(map[string]any{"image_failover_enabled": true, "image_failover_secs": 60, "image_poll_timeout_secs": 600,
			"image_parallel_generation": parallel})
		accounts := &pickingAccounts{tokens: []string{"one"}}
		g := &Generator{Pipeline: p, Accounts: accounts, NewBackend: func(string, pool.Account) (Backend, error) {
			return &scriptBackend{payloads: sse(evStart, evTooLarge, evMetadata(false, "unknown"))}, nil
		}}
		_, err := g.StreamWithPool(context.Background(), Request{Model: "gpt-image-2", Prompt: "a cat", N: 2, MessageAsError: true, Images: []string{"ref"}})
		var generation *GenerationError
		if !errors.As(err, &generation) || generation.StatusCode != 400 || generation.Code != InputTooLargeCode {
			t.Fatalf("parallel=%v: %v", parallel, err)
		}
	}
	resetCannotGenerate()
	p, _, _ := testPipeline(map[string]any{"image_failover_enabled": true, "image_failover_secs": 60, "image_poll_timeout_secs": 600})
	accounts := &pickingAccounts{tokens: []string{"one", "two", "three"}}
	g := &Generator{Pipeline: p, Accounts: accounts, NewBackend: func(string, pool.Account) (Backend, error) { return copyOnlyBackend(), nil }}
	_, err := g.StreamWithPool(context.Background(), Request{Model: "gpt-image-2", Prompt: "a cat", N: 2, MessageAsError: true})
	var generation *GenerationError
	if !errors.As(err, &generation) || generation.StatusCode != 502 || generation.Code != "image_generation_not_started" {
		t.Fatalf("not started, n=2: %v", err)
	}
	if len(accounts.picked) != 4 { // at most one switch per image
		t.Fatalf("picks %d", len(accounts.picked))
	}
}
