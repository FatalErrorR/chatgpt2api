package imagegen

import (
	"context"
	"sync"
	"time"
)

// taskProbe is ImageTaskProbe. state: images (the conversation already has images), running (an
// image task is there, no image yet), refused (the task list says policy refusal), service_error
// (the task list reports another error, such as 服务暂时不可用), none (both looked at, nothing
// there), unknown (one of them could not be read).
type taskProbe struct {
	state       string
	fileIDs     []string
	sedimentIDs []string
	taskError   string
}

// probeImageTask is probe_image_task: read the conversation and the task list once to settle
// whether upstream started drawing. Any read that fails gives "unknown", never "none": a task that is
// still running must not be taken for one that never started and drawn again on another account.
func (p *Pipeline) probeImageTask(ctx context.Context, backend Backend, conversationID string) taskProbe {
	if conversationID == "" {
		return taskProbe{state: "unknown"}
	}
	p.Sleep(ctx, notStartedProbeWait)
	files, sediments, running, err := backend.ConversationImageState(ctx, conversationID)
	if err != nil {
		p.logEvent(map[string]any{"event": "image_task_probe_failed", "conversation_id": conversationID, "source": "conversation",
			"error": truncateRunes(err.Error(), 300)})
		return taskProbe{state: "unknown"}
	}
	probe := taskProbe{state: "none", fileIDs: files, sedimentIDs: sediments}
	if len(files) > 0 || len(sediments) > 0 {
		probe.state = "images"
		return probe
	}
	tasks, err := backend.QueryTasks(ctx, conversationID, 5*time.Second)
	if err != nil {
		p.logEvent(map[string]any{"event": "image_task_probe_failed", "conversation_id": conversationID, "source": "tasks",
			"error": truncateRunes(err.Error(), 300)})
		probe.state = "unknown"
		if running {
			probe.state = "running"
		}
		return probe
	}
	for _, task := range tasks {
		if isError, message := backend.CheckTaskError(task); isError && message != "" && !IsModelTextReplyInsteadOfImage(message) {
			probe.taskError = message
		} else {
			// a task without an error is running; upstream sometimes marks the tool's parameter JSON
			// is_error while the image is in fact still being drawn
			running = true
		}
	}
	switch {
	case running:
		probe.state = "running"
	case probe.taskError != "" && IsPolicyRefusal(probe.taskError):
		probe.state = "refused"
	case probe.taskError != "":
		probe.state = "service_error"
	}
	return probe
}

// logTurnAssessment is _log_turn_assessment: what one attempt concluded after reading upstream.
func (p *Pipeline) logTurnAssessment(conversationID string, toolInvoked *bool, errorCode, taskState, textKind string, started bool) {
	next := "resolve"
	switch {
	case started:
		next = "wait_same_account"
	case taskState == "none":
		next = "not_started"
	}
	var invoked any
	if toolInvoked != nil {
		invoked = *toolInvoked
	}
	p.logEvent(map[string]any{"event": "image_turn_assessed", "conversation_id": conversationID, "tool_invoked": invoked,
		"error_code": errorCode, "task_state": taskState, "text_kind": textKind, "next": next})
}

// cannotGenerate remembers 「此对话无法生图」 per account: (time, request key) within the window.
var cannotGenerate = struct {
	sync.Mutex
	seen map[string][]cannotGenerateSeen
}{seen: map[string][]cannotGenerateSeen{}}

type cannotGenerateSeen struct {
	at  time.Time
	key uint64
}

// noteCannotGenerate is note_cannot_generate: record one 「此对话无法生图」; true when the same
// account said it in enough different requests within the window.
func noteCannotGenerate(account string, requestKey uint64, now time.Time) bool {
	cannotGenerate.Lock()
	defer cannotGenerate.Unlock()
	kept := []cannotGenerateSeen{}
	for _, item := range cannotGenerate.seen[account] {
		if now.Sub(item.at) < cannotGenerateWindow {
			kept = append(kept, item)
		}
	}
	kept = append(kept, cannotGenerateSeen{now, requestKey})
	cannotGenerate.seen[account] = kept
	keys := map[uint64]bool{}
	for _, item := range kept {
		keys[item.key] = true
	}
	return len(keys) >= cannotGenerateRepeatLimit
}

func resetCannotGenerate() {
	cannotGenerate.Lock()
	cannotGenerate.seen = map[string][]cannotGenerateSeen{}
	cannotGenerate.Unlock()
}
