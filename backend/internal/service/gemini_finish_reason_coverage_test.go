//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 官方枚举全集（Gemini API Candidate.FinishReason + Vertex FinishReason）逐个核对映射。
func TestMapGeminiFinishReasonToClaudeStopReason_OfficialEnums(t *testing.T) {
	cases := map[string]string{
		"FINISH_REASON_UNSPECIFIED": "end_turn",
		"STOP":                      "end_turn",
		"":                          "end_turn",
		"MAX_TOKENS":                "max_tokens",
		"CONTINUATION":              "max_tokens",
		"SAFETY":                    "refusal",
		"RECITATION":                "refusal",
		"LANGUAGE":                  "refusal",
		"BLOCKLIST":                 "refusal",
		"PROHIBITED_CONTENT":        "refusal",
		"SPII":                      "refusal",
		"IMAGE_SAFETY":              "refusal",
		"IMAGE_PROHIBITED_CONTENT":  "refusal",
		"IMAGE_RECITATION":          "refusal",
		"ESCALATION":                "refusal",
		"MODEL_ARMOR":               "refusal",
		// 换号类：有内容时按正常结束转发，没内容时由空回复判定换号。
		"OTHER":                     "end_turn",
		"MALFORMED_RESPONSE":        "end_turn",
		"MALFORMED_FUNCTION_CALL":   "end_turn",
		"UNEXPECTED_TOOL_CALL":      "end_turn",
		"TOO_MANY_TOOL_CALLS":       "end_turn",
		"MISSING_THOUGHT_SIGNATURE": "end_turn",
		"NO_IMAGE":                  "end_turn",
		"IMAGE_OTHER":               "end_turn",
		"PUP_LIMITED_DISABLED":      "end_turn",
		" max_tokens ":              "max_tokens",
	}
	for in, want := range cases {
		require.Equal(t, want, mapGeminiFinishReasonToClaudeStopReason(in), in)
	}
}

// 官方枚举里每个值都必须落在某一类（或是正常结束），不能漏掉。
func TestGeminiFinishReasonClassesCoverOfficialEnums(t *testing.T) {
	official := []string{
		"FINISH_REASON_UNSPECIFIED", "STOP", "MAX_TOKENS", "SAFETY", "RECITATION", "LANGUAGE", "OTHER",
		"BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "MALFORMED_FUNCTION_CALL", "IMAGE_SAFETY",
		"IMAGE_PROHIBITED_CONTENT", "IMAGE_OTHER", "NO_IMAGE", "IMAGE_RECITATION", "UNEXPECTED_TOOL_CALL",
		"TOO_MANY_TOOL_CALLS", "MISSING_THOUGHT_SIGNATURE", "MALFORMED_RESPONSE", "ESCALATION",
		"PUP_LIMITED_DISABLED", "CONTINUATION", "MODEL_ARMOR",
	}
	for _, fr := range official {
		classes := 0
		for _, set := range []map[string]bool{geminiRefusalFinishReasons, geminiLengthFinishReasons, geminiRetryableFinishReasons} {
			if set[fr] {
				classes++
			}
		}
		if fr == "STOP" || fr == "FINISH_REASON_UNSPECIFIED" {
			require.Zero(t, classes, fr)
			continue
		}
		require.Equal(t, 1, classes, "%s must be in exactly one class", fr)
	}
}

func TestGeminiClaudeStopReason_PromptBlocked(t *testing.T) {
	for _, br := range []string{"SAFETY", "OTHER", "BLOCKLIST", "PROHIBITED_CONTENT", "IMAGE_SAFETY", "MODEL_ARMOR", "JAILBREAK"} {
		resp := map[string]any{"promptFeedback": map[string]any{"blockReason": br}}
		require.Equal(t, "refusal", geminiClaudeStopReason(extractGeminiFinishReason(resp), extractGeminiBlockReason(resp)), br)
	}
	for _, br := range []string{"BLOCK_REASON_UNSPECIFIED", "BLOCKED_REASON_UNSPECIFIED", ""} {
		resp := map[string]any{"promptFeedback": map[string]any{"blockReason": br}}
		require.Equal(t, "end_turn", geminiClaudeStopReason("", extractGeminiBlockReason(resp)), br)
	}
	// 有 finishReason 时以它为准。
	require.Equal(t, "max_tokens", geminiClaudeStopReason("MAX_TOKENS", "SAFETY"))
}

func TestGeminiEmptyResponseDetector_RetryableFinishReasons(t *testing.T) {
	peek := func(t *testing.T, body string, stream bool) *geminiEmptyResponseDetector {
		t.Helper()
		_, det, err := peekGeminiResponseForEmpty(io.NopCloser(strings.NewReader(body)), stream, 0)
		require.NoError(t, err)
		return det
	}

	t.Run("malformed function call without content is empty", func(t *testing.T) {
		det := peek(t, `{"candidates":[{"content":{"role":"model"},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":37}}`, false)
		require.True(t, det.empty())
		require.True(t, det.emptyForPath("chat_completions"))
		require.False(t, det.emptyForPath("native_generateContent"), "native clients still see the raw finishReason")
	})
	t.Run("unexpected tool call stream without content is empty", func(t *testing.T) {
		det := peek(t, geminiSSE(`{"candidates":[{"content":{"parts":[]},"finishReason":"UNEXPECTED_TOOL_CALL"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":0}}`), true)
		require.True(t, det.emptyForPath("messages"))
	})
	t.Run("retryable finish after real text passes through", func(t *testing.T) {
		det := peek(t, geminiSSE(
			`{"candidates":[{"content":{"parts":[{"text":"partial answer"}]}}]}`,
			`{"candidates":[{"content":{"parts":[]},"finishReason":"OTHER"}],"usageMetadata":{"candidatesTokenCount":3}}`,
		), true)
		require.False(t, det.emptyForPath("chat_completions"))
	})
	t.Run("prompt blocked passes through", func(t *testing.T) {
		det := peek(t, `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":12}}`, false)
		require.False(t, det.emptyForPath("chat_completions"))
		require.Equal(t, "PROHIBITED_CONTENT", det.blockReason)
	})
	t.Run("unspecified block reason is not a block", func(t *testing.T) {
		det := peek(t, `{"promptFeedback":{"blockReason":"BLOCK_REASON_UNSPECIFIED"},"candidates":[]}`, false)
		require.True(t, det.emptyForPath("chat_completions"))
	})
	t.Run("content filter finish still passes through", func(t *testing.T) {
		det := peek(t, `{"candidates":[{"finishReason":"IMAGE_PROHIBITED_CONTENT"}]}`, false)
		require.False(t, det.emptyForPath("chat_completions"))
	})
}

func TestGeminiForwardAsChatCompletions_PromptBlockedIsContentFilter(t *testing.T) {
	blocked := `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":12,"totalTokenCount":12}}`
	t.Run("stream", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, geminiSSE(blocked))
		c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
		body := []byte(strings.Replace(geminiChatTestBody, "%s", "true", 1))
		_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
		require.NoError(t, err)
		require.Contains(t, rec.Body.String(), `"finish_reason":"content_filter"`, rec.Body.String())
		require.NotContains(t, rec.Body.String(), `"finish_reason":"stop"`, rec.Body.String())
	})
	t.Run("non-stream", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, blocked)
		c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
		body := []byte(strings.Replace(geminiChatTestBody, "%s", "false", 1))
		_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
		require.NoError(t, err)
		require.Equal(t, "content_filter", gjson.Get(rec.Body.String(), "choices.0.finish_reason").String(), rec.Body.String())
	})
}

func TestGeminiForwardAsChatCompletions_ContinuationIsLength(t *testing.T) {
	stream := geminiSSE(`{"candidates":[{"content":{"parts":[{"text":"half"}]},"finishReason":"CONTINUATION"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`)
	svc, _ := newGeminiSkippedWriteService(http.StatusOK, stream)
	c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
	body := []byte(strings.Replace(geminiChatTestBody, "%s", "true", 1))
	_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
	require.NoError(t, err)
	require.Contains(t, rec.Body.String(), `"finish_reason":"length"`, rec.Body.String())
}

func TestGeminiForwardAsChatCompletions_MalformedFunctionCallWithoutContentFailsOver(t *testing.T) {
	stream := geminiSSE(`{"candidates":[{"content":{"role":"model"},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":37}}`)
	svc, _ := newGeminiSkippedWriteService(http.StatusOK, stream)
	c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
	body := []byte(strings.Replace(geminiChatTestBody, "%s", "true", 1))
	res, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
	require.Nil(t, res)
	requireGeminiEmptyFailover(t, c, rec, err)

	v, _ := c.Get(OpsUpstreamErrorsKey)
	events := v.([]*OpsUpstreamErrorEvent)
	require.Contains(t, events[len(events)-1].Message, "MALFORMED_FUNCTION_CALL")
}

func TestGeminiForwardAsChatCompletions_RetryableFinishAfterTextPassesThrough(t *testing.T) {
	stream := geminiSSE(
		`{"candidates":[{"content":{"parts":[{"text":"partial answer"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`,
		`{"candidates":[{"content":{"parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`,
	)
	svc, _ := newGeminiSkippedWriteService(http.StatusOK, stream)
	c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
	body := []byte(strings.Replace(geminiChatTestBody, "%s", "true", 1))
	_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
	require.NoError(t, err)
	require.Contains(t, rec.Body.String(), "partial answer")
	require.Contains(t, rec.Body.String(), `"finish_reason":"stop"`)
}

func TestGeminiForwardNative_MalformedFunctionCallPassesThrough(t *testing.T) {
	upstream := `{"candidates":[{"content":{"role":"model"},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":0}}`
	svc, _ := newGeminiSkippedWriteService(http.StatusOK, upstream)
	c, rec := newGeminiEmptyTestContext("/v1beta/models/gemini-3.8-flash:generateContent")
	_, err := svc.ForwardNative(context.Background(), c, geminiPoolModeAPIKeyAccount(), "gemini-3.8-flash", "generateContent", false, []byte(geminiUsageTestRequest))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, upstream, rec.Body.String())
}

func TestGeminiForwardMessages_PromptBlockedIsRefusal(t *testing.T) {
	blocked := `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":12}}`
	t.Run("stream", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, geminiSSE(blocked))
		c, rec := newGeminiEmptyTestContext("/v1/messages")
		body := []byte(`{"model":"gemini-3.8-flash","max_tokens":256,"stream":true,"messages":[{"role":"user","content":"hello"}]}`)
		_, err := svc.Forward(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
		require.NoError(t, err)
		require.Contains(t, rec.Body.String(), `"stop_reason":"refusal"`, rec.Body.String())
	})
	t.Run("non-stream", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, blocked)
		c, rec := newGeminiEmptyTestContext("/v1/messages")
		body := []byte(`{"model":"gemini-3.8-flash","max_tokens":256,"messages":[{"role":"user","content":"hello"}]}`)
		_, err := svc.Forward(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
		require.NoError(t, err)
		require.Equal(t, "refusal", gjson.Get(rec.Body.String(), "stop_reason").String(), rec.Body.String())
	})
}
