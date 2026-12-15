package imagegen

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/basketikun/chatgpt2api/internal/pool"
)

const (
	maxTextReplyRetries          = 3
	maxTLSRetries                = 3
	maxConnTimeoutRetries        = 3
	maxPollTimeoutRetries        = 4
	minFailoverSecs              = 15
	maxEditUploadThrottleRetries = 5
	maxForbiddenRetries          = 3
)

// requestKeys numbers API requests (Python's id(request)), to tell 「此对话无法生图」 in different
// requests from the same request retrying.
var requestKeys atomic.Uint64

// logAttempt is _log_attempt: how one attempt ended (success, wait, switch or finish) and why;
// never the prompt or the whole token.
func (g *Generator) logAttempt(index int, token, email, decision, reason string, err error, conversationID string, extra map[string]any) {
	fields := map[string]any{"event": "image_attempt_outcome", "index": index, "token": pool.AnonymizeToken(token),
		"account_email": email, "conversation_id": conversationID, "error_code": "", "code": "", "tool_invoked": nil,
		"task_state": "", "decision": decision, "reason": reason}
	var generation *GenerationError
	var notStarted *NotStartedError
	var tooLarge *InputTooLargeError
	if errors.As(err, &generation) {
		fields["code"] = generation.Code
		fields["conversation_id"] = firstNonEmpty(conversationID, generation.ConversationID)
	}
	switch {
	case errors.As(err, &notStarted):
		fields["error_code"], fields["tool_invoked"], fields["task_state"] = notStarted.UpstreamCode, false, "none"
	case errors.As(err, &tooLarge):
		fields["error_code"], fields["tool_invoked"], fields["task_state"] = InputTooLargeCode, false, "none"
	}
	for key, value := range extra {
		fields[key] = value
	}
	g.logEvent(fields)
}

// Accounts is the part of the account pool the retry loop uses.
type Accounts interface {
	GetAvailableAccessToken(ctx context.Context, filter pool.Filter, forEdits bool) (string, error)
	GetAccount(token string) pool.Account
	MarkImageResult(token string, success bool) pool.Account
	ReleaseImageSlot(token string)
	SidelineImageAccount(token string, d time.Duration)
	SameProxyTokens(token string) map[string]bool
	RefreshAccessToken(ctx context.Context, token string, force bool, event string) string
	RemoveInvalidToken(token, event string, quiet bool, cause string) bool
	MarkEditUploadCooldown(token string, cause any) string
}

// Generator runs whole image requests: account selection, attempts and retries.
type Generator struct {
	*Pipeline
	Accounts Accounts
	// NewBackend opens a ChatGPT client for one account.
	NewBackend func(token string, account pool.Account) (Backend, error)
	// Codex runs one attempt on the Codex route (stream_codex_image_outputs); nil = not available.
	Codex func(ctx context.Context, token string, account pool.Account, req Request, index, total int, emit func(Output)) error
	// Stream replaces StreamImageOutputs for one web attempt (tests mock it like the Python tests do).
	Stream func(ctx context.Context, backend Backend, req Request, index, total int, emit func(Output)) error
}

func accountEmail(account pool.Account) string {
	email, _ := account["email"].(string)
	return strings.TrimSpace(email)
}

func withAccount(err *GenerationError, email string) *GenerationError {
	if email != "" && err.AccountEmail == "" {
		err.AccountEmail = email
	}
	return err
}

// attemptResult says how one attempt ended.
type attemptResult struct {
	outputs []Output
	// emitted: any output, progress included (Python's emitted_for_token).
	emitted bool
	// delivered: a result or a message came back. Only then is switching accounts pointless; until
	// then nothing reached the caller (outputs are collected before responding), so a failure after
	// progress events may still try another account. Deliberate difference from Python, which
	// stopped retrying after the first progress event (see docs/go-migration.md).
	delivered bool
	message   bool
	result    bool
	lastConv  string
}

func (g *Generator) attempt(ctx context.Context, token string, account pool.Account, req Request, index, total int, email string) (attemptResult, error) {
	var res attemptResult
	backend, err := g.NewBackend(token, account)
	if err != nil {
		return res, err
	}
	defer backend.Close()
	var raised error
	emit := func(out Output) {
		if raised != nil {
			return
		}
		res.lastConv = firstNonEmpty(out.ConversationID, res.lastConv)
		if email != "" && out.AccountEmail == "" {
			out.AccountEmail = email
		}
		if out.Kind == "message" && req.MessageAsError {
			raised = &GenerationError{Message: firstNonEmpty(out.Text, "Image generation was rejected by upstream policy."), StatusCode: 400,
				ErrorType: "invalid_request_error", Code: "content_policy_violation", AccountEmail: email, ConversationID: out.ConversationID}
			return
		}
		res.emitted = true
		if out.Kind == "message" || out.Kind == "result" {
			res.delivered = true
		}
		res.message = out.Kind == "message"
		res.result = res.result || out.Kind == "result"
		res.outputs = append(res.outputs, out)
	}
	if IsCodexImageModel(req.Model) {
		if g.Codex == nil {
			err = NewGenerationError("the Codex image route is not available")
		} else {
			err = g.Codex(ctx, token, account, req, index, total, emit)
		}
	} else if g.Stream != nil {
		err = g.Stream(ctx, backend, req, index, total, emit)
	} else {
		err = g.StreamImageOutputs(ctx, backend, req, index, total, emit)
	}
	if raised != nil {
		err = raised
	}
	if err != nil {
		var policy *ContentPolicyError
		var timeout *PollTimeoutError
		var generation *GenerationError
		switch {
		case errors.As(err, &policy):
			res.lastConv = firstNonEmpty(res.lastConv, policy.ConversationID)
		case errors.As(err, &timeout):
			res.lastConv = firstNonEmpty(res.lastConv, timeout.ConversationID)
		case errors.As(err, &generation):
			res.lastConv = firstNonEmpty(res.lastConv, generation.ConversationID)
		}
	}
	g.removeConversationLater(backend, res.lastConv, res.result)
	return res, err
}

// GenerateSingleImage is _generate_single_image: pick an account, run one attempt, and on failure
// decide whether to switch accounts. Every path gives the account's slot back.
func (g *Generator) GenerateSingleImage(ctx context.Context, req Request, index, total int) ([]Output, error) {
	req = req.withDefaults()
	if req.key == 0 {
		req.key = requestKeys.Add(1)
	}
	var (
		textReplyRetries, tlsRetries, connTimeoutRetries, pollTimeoutRetries    int
		editUploadRetries, modelNotFoundRetries, forbiddenRetries, resetRetries int
		notStartedSwitches, accountIssueSwitches                                int
	)
	triedUpload := map[string]bool{}
	avoided := map[string]bool{}
	// accounts switched away from after upstream did not start drawing: not picked again in this
	// request (unlike avoided, not cleared when nothing else is free)
	notStarted := map[string]bool{}
	var lastNotStarted *NotStartedError
	failoverEnabled := g.Settings.ImageFailoverEnabled() && req.PollTimeoutSecs == 0
	failoverBudget := g.Settings.ImagePollTimeoutSecs()
	forEdits := len(req.Images) > 0
	email := ""
	plan, _ := SplitImageModel(req.Model)
	codex := IsCodexImageModel(req.Model)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req.progress("getting_account")
		filter := pool.Filter{PlanType: plan, Excluded: map[string]bool{}}
		if codex {
			filter.SourceType = "codex"
			if plan == "" {
				filter.PlanTypes = []string{"plus", "team", "pro"}
			}
		}
		for token := range triedUpload {
			filter.Excluded[token] = true
		}
		for token := range avoided {
			filter.Excluded[token] = true
		}
		for token := range notStarted {
			filter.Excluded[token] = true
		}
		token, err := g.Accounts.GetAvailableAccessToken(ctx, filter, forEdits)
		if err != nil {
			if len(avoided) > 0 {
				avoided = map[string]bool{} // no account on another egress: fall back to the same one
				continue
			}
			if lastNotStarted != nil {
				// no untried account left: the last not-started reason says more than "no quota"
				return nil, lastNotStarted
			}
			message := err.Error()
			if message == "" {
				message = "image generation failed"
			}
			return nil, withAccount(NewGenerationError(message), email)
		}

		attemptReq := req
		attemptWait := 0
		if failoverEnabled {
			attemptWait = max(1, min(g.Settings.ImageFailoverSecs(), failoverBudget))
			attemptReq.FailoverTimeoutSecs = attemptWait
			attemptReq.TaskPollTimeoutSecs = failoverBudget
		}
		account := g.Accounts.GetAccount(token)
		email = accountEmail(account)
		res, err := g.attempt(ctx, token, account, attemptReq, index, total, email)
		logAttempt := func(decision, reason string, extra map[string]any) {
			g.logAttempt(index, token, email, decision, reason, err, res.lastConv, extra)
		}
		if err == nil {
			switch {
			case res.message:
				g.Accounts.MarkImageResult(token, false)
				logAttempt("finish", "returned_message", nil)
				return res.outputs, nil
			case !res.result:
				g.Accounts.MarkImageResult(token, false)
				if res.emitted {
					conv := ""
					if len(res.outputs) > 0 {
						conv = res.outputs[len(res.outputs)-1].ConversationID
					}
					return nil, &GenerationError{Message: "upstream completed without generating images", StatusCode: 400,
						ErrorType: "invalid_request_error", Code: "no_image_generated", AccountEmail: email, ConversationID: conv}
				}
				return res.outputs, nil
			}
			g.Accounts.MarkImageResult(token, true)
			logAttempt("success", "image_returned", nil)
			return res.outputs, nil
		}

		var timeout *PollTimeoutError
		var policy *ContentPolicyError
		var generation *GenerationError
		var tooLarge *InputTooLargeError
		var notStartedErr *NotStartedError
		var upstreamTask *UpstreamTaskError
		switch {
		case errors.As(err, &tooLarge):
			// the request itself is too long: every account would say the same; not the account's fault
			g.Accounts.ReleaseImageSlot(token)
			withAccount(&tooLarge.GenerationError, email)
			logAttempt("finish", "input_too_large", nil)
			return nil, tooLarge

		case errors.As(err, &notStartedErr):
			withAccount(&notStartedErr.GenerationError, email)
			switch notStartedErr.Reason {
			case "cannot_generate":
				// this account cannot draw in this chat: one failure; paused only when it repeats
				// across different requests
				g.Accounts.MarkImageResult(token, false)
				if noteCannotGenerate(firstNonEmpty(email, token), req.key, g.now()) {
					g.Accounts.SidelineImageAccount(token, CannotGenerateCooldown)
					logAttempt("sideline", "cannot_generate_repeated", map[string]any{"sideline_secs": int(CannotGenerateCooldown.Seconds())})
				}
			case "quota_exhausted":
				// quota used up: no new image work until the reset; status and running work untouched
				g.Accounts.ReleaseImageSlot(token)
				reset := QuotaResetAfter(notStartedErr.UpstreamText, account, g.now())
				g.Accounts.SidelineImageAccount(token, reset)
				logAttempt("sideline", "quota_exhausted", map[string]any{"sideline_secs": int(reset.Seconds())})
			default:
				// text only or empty: most likely about this request, not an account failure
				g.Accounts.ReleaseImageSlot(token)
			}
			notStarted[token] = true
			lastNotStarted = notStartedErr
			canSwitch := false
			if notStartedErr.Reason == "cannot_generate" || notStartedErr.Reason == "quota_exhausted" {
				if canSwitch = accountIssueSwitches < maxAccountIssueSwitches; canSwitch {
					accountIssueSwitches++
				}
			} else if canSwitch = notStartedSwitches < maxNotStartedSwitches; canSwitch {
				notStartedSwitches++
			}
			if canSwitch {
				logAttempt("switch", "not_started:"+notStartedErr.Reason, nil)
				continue
			}
			logAttempt("finish", "not_started:"+notStartedErr.Reason, nil)
			return nil, notStartedErr

		case errors.As(err, &upstreamTask):
			// upstream's image service failing: not the account, not the prompt
			g.Accounts.ReleaseImageSlot(token)
			logAttempt("finish", "upstream_service_error", map[string]any{"error": truncateRunes(upstreamTask.Message, 200)})
			message := truncateRunes(upstreamTask.Message, 200)
			if message == "" {
				message = "未知错误"
			}
			return nil, &GenerationError{Message: "上游生图服务出错：" + message + "，请稍后重试。", StatusCode: 502, ErrorType: "server_error",
				Code: "upstream_service_error", AccountEmail: email, ConversationID: upstreamTask.ConversationID}

		case errors.As(err, &timeout) && timeout.TaskStarted:
			// upstream was drawing and the attempt already waited the rest of the budget on this
			// account: no switch (that would draw a second time)
			g.Accounts.MarkImageResult(token, false)
			waited := timeout.WaitedSecs
			if waited == 0 {
				waited = failoverBudget
			}
			logAttempt("finish", "task_started_timeout", map[string]any{"waited_secs": waited})
			return nil, &PollTimeoutError{Message: fmt.Sprintf("ChatGPT 生图超时：上游已经开始生成，同一个账号等了 %d 秒仍没有出图。为免重复生成没有换号，请稍后重试。", waited),
				ConversationID: timeout.ConversationID, AccountEmail: email}

		case errors.As(err, &timeout):
			if failoverEnabled {
				// 换号生成: the conversation got stuck, which is not the account's fault
				failoverBudget -= attemptWait
				if !(res.message || res.result) && failoverBudget >= minFailoverSecs && pollTimeoutRetries < maxPollTimeoutRetries {
					pollTimeoutRetries++
					avoided[token] = true
					g.Accounts.ReleaseImageSlot(token) // no result recorded, but the slot must come back
					logAttempt("switch", "failover_timeout", map[string]any{"waited_secs": attemptWait, "budget_left_secs": failoverBudget,
						"retry_count": pollTimeoutRetries})
					continue
				}
				g.Accounts.MarkImageResult(token, false)
				logAttempt("finish", "failover_exhausted", map[string]any{"retry_count": pollTimeoutRetries})
				return nil, &PollTimeoutError{
					Message: fmt.Sprintf("ChatGPT 生图超时：换了 %d 个账号，每个最多等 %d 秒都没有出图，上游可能正拥堵，请稍后重试。",
						pollTimeoutRetries+1, g.Settings.ImageFailoverSecs()),
					ConversationID: timeout.ConversationID, AccountEmail: email,
				}
			}
			g.Accounts.MarkImageResult(token, false)
			timeout.AccountEmail = firstNonEmpty(timeout.AccountEmail, email)
			// kept as in Python: after progress, a plain (non-failover) timeout does not switch, or one
			// request could wait image_poll_timeout_secs five times over
			if !res.emitted {
				pollTimeoutRetries++
				if pollTimeoutRetries <= maxPollTimeoutRetries {
					logAttempt("switch", "poll_timeout", map[string]any{"retry_count": pollTimeoutRetries})
					continue
				}
				logAttempt("finish", "poll_timeout_exhausted", map[string]any{"retry_count": pollTimeoutRetries})
			}
			return nil, timeout

		case errors.As(err, &policy):
			g.Accounts.MarkImageResult(token, false)
			logAttempt("finish", "content_policy", map[string]any{"error": truncateRunes(policy.Message, 200)})
			return nil, &GenerationError{Message: firstNonEmpty(policy.Message, "Image generation was rejected by upstream policy."), StatusCode: 400,
				ErrorType: "invalid_request_error", Code: "content_policy_violation", AccountEmail: email, ConversationID: policy.ConversationID}

		case errors.As(err, &generation):
			g.Accounts.MarkImageResult(token, false)
			withAccount(generation, email)
			// the model answered with the image tool's parameter JSON and no image came: try an untried
			// account. Only whether an image came back matters; progress events do not block it.
			if IsModelTextReplyInsteadOfImage(generation.Message) && !res.result {
				textReplyRetries++
				notStarted[token] = true
				if textReplyRetries <= maxTextReplyRetries {
					logAttempt("switch", "text_reply_with_tool_params", map[string]any{"retry_count": textReplyRetries})
					continue
				}
				logAttempt("finish", "text_reply_retries_exhausted", map[string]any{"retry_count": textReplyRetries})
				return nil, &GenerationError{Message: "Image generation failed: the upstream model returned a text description instead of generating an image. Please try again later.",
					StatusCode: 502, ErrorType: "server_error", Code: "upstream_text_reply", AccountEmail: email, ConversationID: generation.ConversationID}
			}
			logAttempt("finish", "generation_error", map[string]any{"error": truncateRunes(generation.Message, 200)})
			return nil, generation
		}

		// any other failure
		g.Accounts.MarkImageResult(token, false)
		last := err.Error()
		if !res.delivered && IsImageModelNotFound(err) {
			g.Accounts.SidelineImageAccount(token, ModelNotFoundCooldown)
			modelNotFoundRetries++
			if modelNotFoundRetries <= maxPollTimeoutRetries {
				continue
			}
		}
		if !res.delivered && IsTokenInvalidError(last) {
			if refreshed := g.Accounts.RefreshAccessToken(ctx, token, true, "image_stream"); refreshed != "" && refreshed != token {
				continue
			}
			g.Accounts.RemoveInvalidToken(token, "image_stream", false, last)
			continue
		}
		if IsUpstreamForbidden(err) {
			// 403 is usually Cloudflare checking the egress IP: cool the account, avoid its egress this time
			g.Accounts.SidelineImageAccount(token, ForbiddenCooldown)
			forbiddenRetries++
			if !res.delivered && forbiddenRetries <= maxForbiddenRetries {
				for other := range g.Accounts.SameProxyTokens(token) {
					avoided[other] = true
				}
				continue
			}
		}
		if !res.delivered && IsStreamResetError(last) {
			open := g.breaker.note()
			resetRetries++
			if !open && resetRetries <= maxStreamResetRetries {
				avoided[token] = true
				continue
			}
		}
		if !res.delivered && IsTLSConnectionError(last) {
			tlsRetries++
			if tlsRetries <= maxTLSRetries {
				g.Sleep(ctx, time.Duration(min(2*tlsRetries, 10))*time.Second)
				continue
			}
		}
		if !res.delivered && IsConnectionTimeoutError(last) {
			connTimeoutRetries++
			if connTimeoutRetries <= maxConnTimeoutRetries {
				g.Sleep(ctx, time.Duration(min(3*connTimeoutRetries, 9))*time.Second)
				continue
			}
		}
		if forEdits && g.Settings.ImageEditUploadCooldownEnabled() && !res.delivered && pool.IsEditUploadThrottled(last) {
			g.Accounts.MarkEditUploadCooldown(token, last)
			triedUpload[token] = true
			editUploadRetries++
			if editUploadRetries <= maxEditUploadThrottleRetries {
				continue
			}
		}
		return nil, &GenerationError{Message: ImageStreamErrorMessage(last), StatusCode: 502, ErrorType: "server_error", Code: "upstream_error", AccountEmail: email}
	}
}

// StreamWithPool is stream_image_outputs_with_pool: n images in parallel (or one after another),
// successful images first; an error only when none succeeded.
func (g *Generator) StreamWithPool(ctx context.Context, req Request) ([]Output, error) {
	req = req.withDefaults()
	if !IsSupportedImageModel(req.Model) {
		return nil, NewGenerationError("unsupported image model,supported models: " + strings.Join(ImageModels(), ", "))
	}
	if strings.ToLower(req.OutputFormat) == "gif" && len(req.Images) > 0 {
		return nil, NewGenerationError("GIF output is not supported for image edits")
	}
	req.key = requestKeys.Add(1)
	if req.N <= 1 {
		return g.GenerateSingleImage(ctx, req, 1, 1)
	}
	results := make([][]Output, req.N+1)
	errs := make([]error, req.N+1)
	if !g.Settings.ImageParallelGeneration() {
		out := []Output{}
		for index := 1; index <= req.N; index++ {
			outputs, err := g.GenerateSingleImage(ctx, req, index, req.N)
			if err != nil {
				return nil, err // serial mode stops at the first failure, like the Python generator
			}
			out = append(out, outputs...)
		}
		return out, nil
	}
	var wg sync.WaitGroup
	for index := 1; index <= req.N; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index], errs[index] = g.GenerateSingleImage(ctx, req, index, req.N)
		}(index)
	}
	wg.Wait()
	out := []Output{}
	last := ""
	for index := 1; index <= req.N; index++ {
		if errs[index] != nil {
			last = errs[index].Error()
			continue
		}
		out = append(out, results[index]...)
	}
	if len(out) == 0 {
		// every image failed: a clear error (400 input_too_large, 上游未启动生图, …) goes out as is,
		// not wrapped into a 502
		for index := 1; index <= req.N; index++ {
			var generation *GenerationError
			if errs[index] != nil && errors.As(errs[index], &generation) {
				return nil, errs[index]
			}
		}
		if last == "" {
			last = "no account in the pool could generate images — check account quota and rate-limit status"
		}
		return nil, NewGenerationError(ImageStreamErrorMessage(last))
	}
	return out, nil
}
