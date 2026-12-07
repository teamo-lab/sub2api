package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type gemini5MDFixUpstreamStub struct {
	mu           sync.Mutex
	capturedURLs []string
	capturedBody [][]byte
	respond      func(callIdx int, req *http.Request, body []byte) *http.Response
}

func (u *gemini5MDFixUpstreamStub) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	u.mu.Lock()
	callIdx := len(u.capturedBody)
	u.capturedURLs = append(u.capturedURLs, req.URL.String())
	u.capturedBody = append(u.capturedBody, body)
	u.mu.Unlock()
	return u.respond(callIdx, req, body), nil
}

func (u *gemini5MDFixUpstreamStub) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func newGemini5MDTestService(upstream HTTPUpstream, cache GatewayCache) *GeminiMessagesCompatService {
	cfg := &config.Config{
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true},
		},
	}
	return NewGeminiMessagesCompatService(nil, nil, cache, nil, nil, nil, upstream, nil, cfg)
}

func newGemini5MDTestAccount() *Account {
	return &Account{
		ID:       165,
		Name:     "gemini-apikey-165",
		Platform: PlatformGemini,
		Type:     AccountTypeAPIKey,
		Status:   StatusActive,
		Credentials: map[string]any{
			"api_key":  "test-gemini-key",
			"base_url": "https://generativelanguage.googleapis.com",
		},
	}
}

func TestGeminiToolResultPDFOnlyWithoutTextAndTextDocument(t *testing.T) {
	claudeBody := `{
		"model": "gemini-4-hydrogen",
		"max_tokens": 1024,
		"messages": [
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "t1", "name": "Read", "input": {}},
				{"type": "tool_use", "id": "t2", "name": "Read", "input": {}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "t1", "content": [
					{"type": "document", "source": {"type": "base64", "media_type": "application/pdf", "data": "JVBERi0="}}
				]},
				{"type": "tool_result", "tool_use_id": "t2", "content": [
					{"type": "document", "source": {"type": "text", "media_type": "text/plain", "data": "Plain text doc"}}
				]}
			]}
		]
	}`

	out, err := convertClaudeMessagesToGeminiGenerateContent([]byte(claudeBody))
	require.NoError(t, err)

	contents := gjson.GetBytes(out, "contents").Array()
	require.Len(t, contents, 3)
	require.Equal(t, "Plain text doc", contents[1].Get("parts.1.functionResponse.response.content").String())
	require.Equal(t, "application/pdf", contents[2].Get("parts.0.inlineData.mimeType").String())
	require.Equal(t, 1, strings.Count(string(out), "JVBERi0="))
}

func TestGeminiGroundingMetadata_AllThreeCompatEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groundingJSON := `{
		"candidates": [{
			"content": {"role": "model", "parts": [{"text": "答案见来源。"}]},
			"finishReason": "STOP",
			"groundingMetadata": {
				"webSearchQueries": ["Go 1.26 release date", "golang 1.26"],
				"groundingChunks": [
					{"web": {"uri": "https://go.dev/doc/devel/release", "title": "Go Release History"}},
					{"web": {"uri": "https://go.dev/blog/go1.26", "title": "Go 1.26 Blog"}}
				],
				"groundingSupports": [
					{
						"segment": {"startIndex": 0, "endIndex": 18, "text": "答案见来源。"},
						"groundingChunkIndices": [0, 1]
					}
				]
			}
		}],
		"usageMetadata": {"promptTokenCount": 40, "cachedContentTokenCount": 10, "candidatesTokenCount": 9}
	}`

	var sample map[string]any
	require.NoError(t, json.Unmarshal([]byte(groundingJSON), &sample))
	candidate := sample["candidates"].([]any)[0].(map[string]any)
	delete(candidate, "content")
	terminal, err := json.Marshal(sample)
	require.NoError(t, err)
	groundingSSE := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"答案见来源。\"}]}}]}\n\n" + "data: " + string(terminal) + "\n\n"

	withTool := strings.Replace(groundingSSE, "data: "+string(terminal), "data: "+`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"check","args":{}}},{"text":"后续段落"}]}}]}`+"\n\ndata: "+string(terminal), 1)
	t.Run("messages_non_stream", func(t *testing.T) {
		upstream := &gemini5MDFixUpstreamStub{
			respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(groundingJSON)),
				}
			},
		}
		svc := newGemini5MDTestService(upstream, nil)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := `{"model":"gemini-4-hydrogen","max_tokens":1024,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"When was Go 1.26 released?"}]}`
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))

		_, err := svc.Forward(context.Background(), c, newGemini5MDTestAccount(), []byte(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)

		respBody := rec.Body.String()
		content := gjson.Get(respBody, "content").Array()
		// 2 queries -> 2 pairs of (server_tool_use + web_search_tool_result) + 1 text block = 5 blocks.
		require.Len(t, content, 5)
		require.Equal(t, "server_tool_use", content[0].Get("type").String())
		require.Equal(t, "web_search", content[0].Get("name").String())
		require.Equal(t, "Go 1.26 release date", content[0].Get("input.query").String())
		require.Equal(t, "web_search_tool_result", content[1].Get("type").String())
		require.Equal(t, content[0].Get("id").String(), content[1].Get("tool_use_id").String())
		require.Len(t, content[1].Get("content").Array(), 2)
		require.Equal(t, "https://go.dev/doc/devel/release", content[1].Get("content.0.url").String())
		require.Equal(t, "Go Release History", content[1].Get("content.0.title").String())

		textBlock := content[4]
		require.Equal(t, "text", textBlock.Get("type").String())
		require.Equal(t, "答案见来源。", textBlock.Get("text").String())
		require.Len(t, textBlock.Get("citations").Array(), 2)
		require.Equal(t, "web_search_result_location", textBlock.Get("citations.0.type").String())
		require.Equal(t, "https://go.dev/doc/devel/release", textBlock.Get("citations.0.url").String())
		require.Equal(t, "答案见来源。", textBlock.Get("citations.0.cited_text").String())
	})

	t.Run("messages_stream", func(t *testing.T) {
		upstream := &gemini5MDFixUpstreamStub{
			respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(withTool)),
				}
			},
		}
		svc := newGemini5MDTestService(upstream, nil)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := `{"model":"gemini-4-hydrogen","max_tokens":1024,"stream":true,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"When was Go 1.26 released?"}]}`
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))

		_, err := svc.Forward(context.Background(), c, newGemini5MDTestAccount(), []byte(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)

		sseOut := rec.Body.String()
		require.Contains(t, sseOut, `"type":"citations_delta"`)
		require.Less(t, strings.Index(sseOut, `"type":"citations_delta"`), strings.Index(sseOut, `"name":"check"`))
		require.Contains(t, sseOut, `"https://go.dev/doc/devel/release"`)
		require.Contains(t, sseOut, `"type":"server_tool_use"`)
		require.Contains(t, sseOut, `"type":"web_search_tool_result"`)
	})

	t.Run("responses_non_stream", func(t *testing.T) {
		upstream := &gemini5MDFixUpstreamStub{
			respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(groundingJSON)),
				}
			},
		}
		svc := newGemini5MDTestService(upstream, nil)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := `{"model":"gemini-4-hydrogen","tools":[{"type":"web_search_preview"}],"input":"When was Go 1.26 released?"}`
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))

		_, err := svc.ForwardAsResponses(context.Background(), c, newGemini5MDTestAccount(), []byte(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		// Verify google_search tool was sent to AI Studio /v1beta.
		require.True(t, gjson.GetBytes(upstream.capturedBody[0], "tools.0.google_search").Exists())

		respBody := rec.Body.String()
		output := gjson.Get(respBody, "output").Array()
		require.Len(t, output, 2)
		require.Equal(t, "web_search_call", output[0].Get("type").String())
		require.Equal(t, "completed", output[0].Get("status").String())
		require.Equal(t, "search", output[0].Get("action.type").String())
		require.Equal(t, "Go 1.26 release date", output[0].Get("action.query").String())
		require.Len(t, output[0].Get("action.queries").Array(), 2)
		require.Len(t, output[0].Get("action.sources").Array(), 2)
		require.Equal(t, "https://go.dev/doc/devel/release", output[0].Get("action.sources.0.url").String())

		require.Equal(t, "message", output[1].Get("type").String())
		anns := output[1].Get("content.0.annotations").Array()
		require.Len(t, anns, 2)
		require.Equal(t, "url_citation", anns[0].Get("type").String())
		require.Equal(t, "https://go.dev/doc/devel/release", anns[0].Get("url").String())
		require.Equal(t, "Go Release History", anns[0].Get("title").String())
		require.Equal(t, int64(6), anns[0].Get("end_index").Int())
	})

	t.Run("responses_stream", func(t *testing.T) {
		upstream := &gemini5MDFixUpstreamStub{
			respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(withTool)),
				}
			},
		}
		svc := newGemini5MDTestService(upstream, nil)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := `{"model":"gemini-4-hydrogen","stream":true,"tools":[{"type":"web_search"}],"input":"When was Go 1.26 released?"}`
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))

		_, err := svc.ForwardAsResponses(context.Background(), c, newGemini5MDTestAccount(), []byte(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)

		sseOut := rec.Body.String()
		require.Contains(t, sseOut, "event: response.output_text.annotation.added")
		require.Contains(t, sseOut, "event: response.web_search_call.completed")
		require.Contains(t, sseOut, `"type":"web_search_call"`)
		require.Contains(t, sseOut, `"type":"url_citation"`)
		require.Contains(t, sseOut, `"https://go.dev/doc/devel/release"`)

		var completedData string
		for _, line := range strings.Split(sseOut, "\n") {
			if strings.HasPrefix(line, "data: ") {
				d := strings.TrimPrefix(line, "data: ")
				if gjson.Get(d, "type").String() == "response.completed" {
					completedData = d
				}
			}
		}
		require.NotEmpty(t, completedData)
		require.Equal(t, "function_call", gjson.Get(completedData, "response.output.1.type").String())
		require.Equal(t, "后续段落", gjson.Get(completedData, "response.output.2.content.0.text").String())
		require.False(t, gjson.Get(completedData, "response.output.2.content.0.annotations").Exists())
		require.Equal(t, 2, strings.Count(sseOut, "event: response.output_text.annotation.added"))
		require.Len(t, gjson.Get(completedData, "response.output").Array(), 4)
		require.Equal(t, "url_citation", gjson.Get(completedData, "response.output.0.content.0.annotations.0.type").String())
		require.Equal(t, "web_search_call", gjson.Get(completedData, "response.output.3.type").String())
		require.Equal(t, "Go 1.26 release date", gjson.Get(completedData, "response.output.3.action.query").String())
		require.Equal(t, "https://go.dev/doc/devel/release", gjson.Get(completedData, "response.output.3.action.sources.0.url").String())
	})

	for _, direct := range []bool{false, true} {
		t.Run("chat_completions_non_stream", func(t *testing.T) {
			upstream := &gemini5MDFixUpstreamStub{
				respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(groundingJSON)),
					}
				},
			}
			svc := newGemini5MDTestService(upstream, nil)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := `{"model":"gemini-4-hydrogen","web_search_options":{},"messages":[{"role":"user","content":"When was Go 1.26 released?"}]}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

			account := newGemini5MDTestAccount()
			account.Credentials["gemini_direct_chat_conversion"] = direct
			_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body))
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code)
			// Verify web_search_options promoted to Gemini google_search tool.
			require.True(t, gjson.GetBytes(upstream.capturedBody[0], "tools.0.google_search").Exists())

			respBody := rec.Body.String()
			anns := gjson.Get(respBody, "choices.0.message.annotations").Array()
			require.Len(t, anns, 2)
			require.Equal(t, "url_citation", anns[0].Get("type").String())
			require.Equal(t, "https://go.dev/doc/devel/release", anns[0].Get("url_citation.url").String())
			require.Equal(t, "Go Release History", anns[0].Get("url_citation.title").String())
			require.Equal(t, int64(6), anns[0].Get("url_citation.end_index").Int())
		})

		t.Run("chat_completions_stream", func(t *testing.T) {
			upstream := &gemini5MDFixUpstreamStub{
				respond: func(_ int, _ *http.Request, _ []byte) *http.Response {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(groundingSSE)),
					}
				},
			}
			svc := newGemini5MDTestService(upstream, nil)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := `{"model":"gemini-4-hydrogen","stream":true,"tools":[{"type":"web_search"}],"messages":[{"role":"user","content":"When was Go 1.26 released?"}]}`
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

			account := newGemini5MDTestAccount()
			account.Credentials["gemini_direct_chat_conversion"] = direct
			_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body))
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code)

			sseOut := rec.Body.String()
			require.Contains(t, sseOut, `"annotations":[{"type":"url_citation"`)
			require.Contains(t, sseOut, `"https://go.dev/doc/devel/release"`)
			require.Contains(t, sseOut, "data: [DONE]")
		})
	}

}

func TestCollectGeminiSSE_PreservesGroundingMetadataOnFinalMetadataOnlyChunk(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hello world"}]}}]}`,
		`data: {"candidates":[{"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["hello"],"groundingChunks":[{"web":{"uri":"https://example.com","title":"Example"}}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3}}`,
		"",
	}, "\n\n")

	collected, usage, err := collectGeminiSSE(strings.NewReader(sse), false)
	require.NoError(t, err)
	require.Equal(t, 10, usage.InputTokens)
	require.Equal(t, 3, usage.OutputTokens)

	info := extractGeminiGroundingMetadata(collected)
	require.NotNil(t, info)
	require.Equal(t, []string{"hello"}, info.Queries)
	require.Len(t, info.Sources, 1)
	require.Equal(t, "https://example.com", info.Sources[0].URL)
}
