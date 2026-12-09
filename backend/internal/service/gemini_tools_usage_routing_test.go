//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ---- /v1/messages 也走「内置工具 + 函数」的同号两步重试 ----

const geminiMixedToolsErr = `{"error":{"code":400,"message":"Please enable tool_config.include_server_side_tool_invocations to use Built-in tools with Function calling.","status":"INVALID_ARGUMENT"}}`

// Claude Code 的请求：web_search 服务端工具 + 自己的函数，再加一个强制调用。
const geminiClaudeMixedToolsBody = `{"model":"gemini-4-hydrogen","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],
	"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":5},{"name":"read_file","description":"r","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],
	"tool_choice":{"type":"any"}}`

const geminiTextAnswerJSON = `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1}}`

func newGeminiMixedToolsMessagesService(responses ...geminiStubResponse) (*GeminiMessagesCompatService, *geminiCompatHTTPUpstreamSeqStub) {
	stub := &geminiCompatHTTPUpstreamSeqStub{responses: responses}
	return &GeminiMessagesCompatService{
		httpUpstream:     stub,
		cfg:              &config.Config{},
		rateLimitService: NewRateLimitService(&errorPolicyRepoStub{}, nil, &config.Config{}, nil, nil),
	}, stub
}

func geminiRequestHasSearch(body []byte) bool {
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		if tool.Get("googleSearch").Exists() || tool.Get("google_search").Exists() {
			return true
		}
	}
	return false
}

func TestGeminiForwardMessages_MixedBuiltinToolsRetryWithServerSideInvocations(t *testing.T) {
	account := geminiPoolModeAPIKeyAccount()
	account.ID = 77101

	svc, stub := newGeminiMixedToolsMessagesService(
		geminiStubResponse{status: http.StatusBadRequest, body: geminiMixedToolsErr},
		geminiStubResponse{status: http.StatusOK, body: geminiTextAnswerJSON},
	)
	c, rec := newGeminiEmptyTestContext("/v1/messages")
	_, err := svc.Forward(context.Background(), c, account, []byte(geminiClaudeMixedToolsBody))
	require.NoError(t, err, rec.Body.String())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, stub.bodies, 2)
	require.False(t, gjson.GetBytes(stub.bodies[0], "toolConfig.includeServerSideToolInvocations").Exists())
	require.True(t, gjson.GetBytes(stub.bodies[1], "toolConfig.includeServerSideToolInvocations").Bool(), string(stub.bodies[1]))
	require.Equal(t, "ANY", gjson.GetBytes(stub.bodies[1], "toolConfig.functionCallingConfig.mode").String(), "forced call kept")
	require.True(t, geminiRequestHasSearch(stub.bodies[1]))

	// 同一个号的下一次请求第一次就带上；chat / responses 记住的也是同一张表。
	svc2, stub2 := newGeminiMixedToolsMessagesService(geminiStubResponse{status: http.StatusOK, body: geminiTextAnswerJSON})
	c2, _ := newGeminiEmptyTestContext("/v1/messages")
	_, err = svc2.Forward(context.Background(), c2, account, []byte(geminiClaudeMixedToolsBody))
	require.NoError(t, err)
	require.Len(t, stub2.bodies, 1)
	require.True(t, gjson.GetBytes(stub2.bodies[0], "toolConfig.includeServerSideToolInvocations").Bool())

	// 没有 web_search 的请求不加字段。
	plain := `{"model":"gemini-4-hydrogen","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"read_file","input_schema":{"type":"object"}}]}`
	svc3, stub3 := newGeminiMixedToolsMessagesService(geminiStubResponse{status: http.StatusOK, body: geminiTextAnswerJSON})
	c3, _ := newGeminiEmptyTestContext("/v1/messages")
	_, err = svc3.Forward(context.Background(), c3, account, []byte(plain))
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(stub3.bodies[0], "toolConfig.includeServerSideToolInvocations").Exists())
}

func TestGeminiForwardMessages_MixedBuiltinToolsDropSearchWhenFlagIgnored(t *testing.T) {
	account := geminiPoolModeAPIKeyAccount()
	account.ID = 77102

	svc, stub := newGeminiMixedToolsMessagesService(
		geminiStubResponse{status: http.StatusBadRequest, body: geminiMixedToolsErr},
		geminiStubResponse{status: http.StatusBadRequest, body: geminiMixedToolsErr},
		geminiStubResponse{status: http.StatusOK, body: geminiTextAnswerJSON},
	)
	c, rec := newGeminiEmptyTestContext("/v1/messages")
	_, err := svc.Forward(context.Background(), c, account, []byte(geminiClaudeMixedToolsBody))
	require.NoError(t, err, rec.Body.String())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, stub.bodies, 3)
	require.True(t, geminiRequestHasSearch(stub.bodies[1]))
	require.False(t, geminiRequestHasSearch(stub.bodies[2]))
	require.False(t, gjson.GetBytes(stub.bodies[2], "toolConfig.includeServerSideToolInvocations").Exists())
	require.True(t, gjson.GetBytes(stub.bodies[2], `tools.#(functionDeclarations).functionDeclarations.#(name=="read_file")`).Exists(), string(stub.bodies[2]))

	// 之后这个号直接去掉搜索发。
	svc2, stub2 := newGeminiMixedToolsMessagesService(geminiStubResponse{status: http.StatusOK, body: geminiTextAnswerJSON})
	c2, _ := newGeminiEmptyTestContext("/v1/messages")
	_, err = svc2.Forward(context.Background(), c2, account, []byte(geminiClaudeMixedToolsBody))
	require.NoError(t, err)
	require.Len(t, stub2.bodies, 1)
	require.False(t, geminiRequestHasSearch(stub2.bodies[0]))
}

func TestGeminiForwardMessages_OtherBadRequestIsNotRetriedAsMixedTools(t *testing.T) {
	account := geminiPoolModeAPIKeyAccount()
	account.ID = 77103
	svc, stub := newGeminiMixedToolsMessagesService(geminiStubResponse{status: http.StatusBadRequest, body: `{"error":{"code":400,"message":"Request contains an invalid argument.","status":"INVALID_ARGUMENT"}}`})
	c, _ := newGeminiEmptyTestContext("/v1/messages")
	_, _ = svc.Forward(context.Background(), c, account, []byte(geminiClaudeMixedToolsBody))
	for _, b := range stub.bodies {
		require.False(t, gjson.GetBytes(b, "toolConfig.includeServerSideToolInvocations").Exists())
	}
	require.Equal(t, geminiMixedToolsModeNone, geminiMixedToolsModeFor(account))
}

// ---- 思考 token 报成 reasoning_tokens ----

const geminiThoughtsUsage = `"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":40,"totalTokenCount":55}`

func TestGeminiForwardAsChatCompletions_ReportsReasoningTokens(t *testing.T) {
	frame := `{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],` + geminiThoughtsUsage + `}`
	t.Run("stream", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, geminiSSE(frame))
		c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
		body := []byte(`{"model":"gemini-3.8-flash","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`)
		res, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
		require.NoError(t, err)
		require.Equal(t, 45, res.Usage.OutputTokens)
		usage := lastChatStreamUsage(t, rec.Body.String())
		require.Equal(t, int64(45), usage.Get("completion_tokens").Int(), rec.Body.String())
		require.Equal(t, int64(40), usage.Get("completion_tokens_details.reasoning_tokens").Int(), rec.Body.String())
	})
	t.Run("non-stream", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, frame)
		c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
		body := []byte(strings.Replace(geminiChatTestBody, "%s", "false", 1))
		_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
		require.NoError(t, err)
		out := gjson.Parse(rec.Body.String())
		require.Equal(t, int64(45), out.Get("usage.completion_tokens").Int(), rec.Body.String())
		require.Equal(t, int64(40), out.Get("usage.completion_tokens_details.reasoning_tokens").Int(), rec.Body.String())
	})
	t.Run("no thoughts leaves details out", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, `{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`)
		c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
		body := []byte(strings.Replace(geminiChatTestBody, "%s", "false", 1))
		_, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
		require.NoError(t, err)
		require.False(t, gjson.Get(rec.Body.String(), "usage.completion_tokens_details").Exists(), rec.Body.String())
	})
}

func TestGeminiForwardAsResponses_ReportsReasoningTokens(t *testing.T) {
	frame := `{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],` + geminiThoughtsUsage + `}`
	t.Run("stream", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, geminiSSE(frame))
		c, rec := newGeminiEmptyTestContext("/v1/responses")
		_, err := svc.ForwardAsResponses(context.Background(), c, geminiResponsesTestAccount(700), []byte(`{"model":"gemini-3.8-flash","stream":true,"input":"hi"}`))
		require.NoError(t, err)
		var completed gjson.Result
		for _, line := range strings.Split(rec.Body.String(), "\n") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if gjson.Get(data, "type").String() == "response.completed" {
				completed = gjson.Get(data, "response.usage")
			}
		}
		require.True(t, completed.Exists(), rec.Body.String())
		require.Equal(t, int64(45), completed.Get("output_tokens").Int(), rec.Body.String())
		require.Equal(t, int64(40), completed.Get("output_tokens_details.reasoning_tokens").Int(), rec.Body.String())
	})
	t.Run("non-stream", func(t *testing.T) {
		svc, _ := newGeminiSkippedWriteService(http.StatusOK, frame)
		c, rec := newGeminiEmptyTestContext("/v1/responses")
		_, err := svc.ForwardAsResponses(context.Background(), c, geminiResponsesTestAccount(700), []byte(`{"model":"gemini-3.8-flash","input":"hi"}`))
		require.NoError(t, err)
		require.Equal(t, int64(40), gjson.Get(rec.Body.String(), "usage.output_tokens_details.reasoning_tokens").Int(), rec.Body.String())
	})
}

func TestGeminiForwardMessages_UsageHasNoReasoningField(t *testing.T) {
	// Anthropic 协议没有 reasoning_tokens 字段，内部拆分不能漏到 Claude 回包里。
	svc, _ := newGeminiSkippedWriteService(http.StatusOK, `{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],`+geminiThoughtsUsage+`}`)
	c, rec := newGeminiEmptyTestContext("/v1/messages")
	res, err := svc.Forward(context.Background(), c, geminiPoolModeAPIKeyAccount(), []byte(`{"model":"gemini-3.8-flash","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`))
	require.NoError(t, err)
	require.Equal(t, 45, res.Usage.OutputTokens)
	require.Equal(t, int64(45), gjson.Get(rec.Body.String(), "usage.output_tokens").Int(), rec.Body.String())
	require.NotContains(t, rec.Body.String(), "reasoning", rec.Body.String())
}

func TestSetResponsesReasoningTokens(t *testing.T) {
	u := &apicompat.ResponsesUsage{OutputTokens: 30}
	apicompat.SetResponsesReasoningTokens(u, 50)
	require.Equal(t, 30, u.OutputTokensDetails.ReasoningTokens, "capped at output tokens")

	empty := &apicompat.ResponsesUsage{OutputTokens: 0}
	apicompat.SetResponsesReasoningTokens(empty, 10)
	require.Nil(t, empty.OutputTokensDetails)

	apicompat.SetResponsesReasoningTokens(nil, 10) // 不 panic

	b, err := json.Marshal(ClaudeUsage{OutputTokens: 5, ReasoningOutputTokens: 4})
	require.NoError(t, err)
	require.NotContains(t, string(b), "reasoning", "internal split is never serialized")
}

func lastChatStreamUsage(t *testing.T, sse string) gjson.Result {
	t.Helper()
	var usage gjson.Result
	for _, line := range strings.Split(sse, "\n") {
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if u := gjson.Get(data, "usage"); u.Exists() && u.Type != gjson.Null {
			usage = u
		}
	}
	require.True(t, usage.Exists(), sse)
	return usage
}

// ---- /v1/messages 的选路能力 ----

func TestParseClaudeMessagesRouteRequest(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		needs    []string
		thinking string
	}{
		{
			name:  "plain request still declares output limits",
			body:  `{"model":"m","max_tokens":1024,"messages":[]}`,
			needs: []string{RouteCapOutputLimits},
		},
		{
			name:  "web search and forced tool",
			body:  `{"model":"m","max_tokens":10,"tools":[{"type":"web_search_20250305","name":"web_search"},{"name":"f","input_schema":{}}],"tool_choice":{"type":"tool","name":"f"}}`,
			needs: []string{RouteCapGoogleSearch, RouteCapForcedToolCall, RouteCapOutputLimits},
		},
		{
			name:  "function named web_search is not google search; auto is not forced",
			body:  `{"model":"m","tools":[{"name":"web_search","input_schema":{}}],"tool_choice":{"type":"auto"}}`,
			needs: nil,
		},
		{
			name:  "tool_choice any",
			body:  `{"model":"m","tool_choice":{"type":"any"},"stop_sequences":["X"]}`,
			needs: []string{RouteCapForcedToolCall, RouteCapOutputLimits},
		},
		{
			name:     "effort wins over thinking budget",
			body:     `{"model":"m","output_config":{"effort":"high"},"thinking":{"type":"enabled","budget_tokens":1000}}`,
			thinking: "high",
		},
		{
			name:     "thinking budget is banded",
			body:     `{"model":"m","thinking":{"type":"enabled","budget_tokens":4000}}`,
			thinking: "medium",
		},
		{
			name:     "thinking disabled",
			body:     `{"model":"m","thinking":{"type":"disabled"}}`,
			thinking: "minimal",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := ParseClaudeMessagesRouteRequest([]byte(tc.body), true)
			require.Equal(t, tc.needs, req.Needs)
			require.Equal(t, tc.thinking, req.Thinking)
			require.True(t, req.Stream)
			require.Equal(t, len(tc.body), req.BodyBytes)
		})
	}

	// 声明缺 google_search@模型 的号在带 web_search 的 Claude 请求里不算合格。
	account := &Account{ID: 1, Platform: PlatformGemini, Extra: map[string]any{"route_missing_caps": []any{"google_search@gemini-4-neon"}}}
	req := ParseClaudeMessagesRouteRequest([]byte(`{"model":"gemini-4-neon","tools":[{"type":"web_search_20250305","name":"web_search"}]}`), false)
	req.Model = "gemini-4-neon"
	ctx := WithGeminiRouteRequest(context.Background(), req)
	require.False(t, routeAccountFitsRequest(ctx, account))
	other := &Account{ID: 2, Platform: PlatformGemini}
	require.Equal(t, []*Account{other}, preferRouteFittingAccounts(ctx, []*Account{account, other}))
}
