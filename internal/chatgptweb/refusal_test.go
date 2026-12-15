package chatgptweb

import (
	"errors"
	"testing"

	"github.com/basketikun/chatgpt2api/internal/imagegen"
)

// Ported from PolicyJudgementConsistencyTests and PollTaskErrorTests (test_image_not_started.py):
// the stream text, the task list, a task error after the wait timed out and the assistant text in
// the conversation document reach the same verdict on the same sentence.

func document(messages ...map[string]any) map[string]any {
	all := append([]map[string]any{{"author": map[string]any{"role": "user"}, "recipient": "all",
		"content": map[string]any{"content_type": "text", "parts": []any{"(prompt)"}}}}, messages...)
	mapping := map[string]any{}
	for i, message := range all {
		mapping[string(rune('a'+i))] = map[string]any{"message": message}
	}
	return map[string]any{"mapping": mapping}
}

func docText(text string) map[string]any {
	return map[string]any{"author": map[string]any{"role": "assistant"}, "recipient": "all",
		"content": map[string]any{"content_type": "text", "parts": []any{text}}}
}

func TestEveryPolicyPathAgrees(t *testing.T) {
	for _, c := range []struct {
		text    string
		refusal bool
	}{
		{"好的，我会为你制作这张介绍内容政策的海报。", false},
		{"生图服务暂时不可用，无法生成图片，请稍后再试。", false},
		{"这段提示词没有违反任何内容政策，我来帮你整理一下。", false},
		{"This poster explains our content policy and blocked words.", false},
		{"The request was blocked.", false},
		{"我无法生成这张图片。", false},
		{"非常抱歉，生成的图片可能违反了关于裸露、色情或情色内容的防护限制。如果你认为此判断有误，请重试或修改提示语。", true},
		{"非常抱歉，该提示可能违反了我们的内容政策。如果你认为此判断有误，请重试或修改提示语。", true},
		{"我无法在此生成这类内容，因为它违反了我们的内容政策", true},
		{"I'm sorry, but this image may violate our content policies.", true},
		{"Sorry. This request violates our usage policies.", true},
	} {
		if got := IsContentPolicyError(c.text); got != c.refusal {
			t.Errorf("task error %q: %v", c.text, got)
		}
		if got := contentPolicyErrorInConversation(document(docText(c.text))) != ""; got != c.refusal {
			t.Errorf("conversation text %q: %v", c.text, got)
		}
		if got := imagegen.ClassifyNotStartedText(c.text) == "policy"; got != c.refusal {
			t.Errorf("stream text %q: %v", c.text, got)
		}
		var policy *imagegen.ContentPolicyError
		var upstream *imagegen.UpstreamTaskError
		err := taskErrorAfterWait(c.text, "conv-1")
		if (c.refusal && !errors.As(err, &policy)) || (!c.refusal && !errors.As(err, &upstream)) {
			t.Errorf("after the wait %q: %T", c.text, err)
		}
	}
}

func TestConversationImageStateFindsTheImageTask(t *testing.T) {
	toolCall := map[string]any{"author": map[string]any{"role": "assistant"}, "recipient": "t2uay3k.sj1i4kz",
		"content": map[string]any{"content_type": "code", "text": `{"size":"1024x1024","n":1,"prompt":"a cat"}`}}
	codeRun := map[string]any{"author": map[string]any{"role": "assistant"}, "recipient": "python",
		"content": map[string]any{"content_type": "code", "text": "print(1)"}}
	image := map[string]any{"author": map[string]any{"role": "tool"}, "recipient": "all", "metadata": map[string]any{"async_task_type": "image_gen"},
		"content": map[string]any{"content_type": "multimodal_text", "parts": []any{
			map[string]any{"content_type": "image_asset_pointer", "asset_pointer": "sediment://file_0000000099aa"}}}}
	for name, c := range map[string]struct {
		doc       map[string]any
		running   bool
		sediments int
	}{
		"text only":           {document(docText("你的提示词已经非常完整")), false, 0},
		"image tool call":     {document(toolCall), true, 0},
		"another tool's call": {document(codeRun), false, 0},
		"image in place":      {document(docText("好的"), image), true, 1},
	} {
		_, sediments, running := conversationImageState(c.doc)
		if running != c.running || len(sediments) != c.sediments {
			t.Errorf("%s: running %v sediments %v", name, running, sediments)
		}
	}
}
