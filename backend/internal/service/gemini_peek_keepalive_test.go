//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	geminiPeekThoughtFrame = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"**Thinking**\",\"thought\":true}]}}]}\n\n"
	geminiPeekAnswerFrame  = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Hello\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":5,\"candidatesTokenCount\":7}}\n\n"
)

// slowGeminiStream 先写 first，等 delay 再写 rest；rest 为空时一直不结束（直到被关）。
func slowGeminiStream(first string, delay time.Duration, rest string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		if first != "" {
			if _, err := pw.Write([]byte(first)); err != nil {
				return
			}
		}
		if rest == "" {
			return // 不关：模拟上游思考期间一个字节都不发
		}
		time.Sleep(delay)
		_, _ = pw.Write([]byte(rest))
		_ = pw.Close()
	}()
	return pr
}

func newGeminiPeekService(interval, maxWait int, bodies ...io.ReadCloser) *GeminiMessagesCompatService {
	svc, stub := newGeminiSkippedWriteService(http.StatusOK, "")
	svc.cfg = &config.Config{}
	svc.cfg.Gateway.GeminiPeekKeepaliveInterval = interval
	svc.cfg.Gateway.GeminiPeekMaxWait = maxWait
	stub.response = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       bodies[0],
	}
	return svc
}

func chatStreamBody() []byte {
	return []byte(strings.Replace(geminiChatTestBody, "%s", "true", 1))
}

// 长思考：预读期间先发保活，第一段回答出来后照常转发。
func TestGeminiPeekKeepalive_SlowThinkingThenAnswer(t *testing.T) {
	svc := newGeminiPeekService(1, 0, slowGeminiStream(geminiPeekThoughtFrame, 2500*time.Millisecond, geminiPeekAnswerFrame))
	c, rec := newGeminiEmptyTestContext("/v1/chat/completions")

	res, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), chatStreamBody())
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code)
	out := rec.Body.String()
	require.True(t, strings.HasPrefix(out, ": keepalive\n\n"), "keepalive must reach the client while the guard waits: %q", out)
	require.Contains(t, out, "Hello")
	require.True(t, GeminiPeekKeepaliveCommitted(c))
	require.Greater(t, GeminiPeekAdjustedWrittenSize(c), 0, "the answer counts as written output")
}

// 保活之后判空：照样换号，保活字节不算回答。
func TestGeminiPeekKeepalive_EmptyAfterKeepaliveStillFailsOver(t *testing.T) {
	svc := newGeminiPeekService(1, 0, slowGeminiStream(geminiPeekThoughtFrame, 1500*time.Millisecond, geminiEmptyStopStream))
	c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
	before := GeminiPeekAdjustedWrittenSize(c)

	res, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), chatStreamBody())
	require.Nil(t, res)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, GeminiEmptyResponseReason, failoverErr.Reason)
	require.True(t, GeminiPeekKeepaliveCommitted(c))
	require.Equal(t, before, GeminiPeekAdjustedWrittenSize(c), "keepalive bytes must not block failover")
	require.Equal(t, strings.Repeat(": keepalive\n\n", strings.Count(rec.Body.String(), ": keepalive")), rec.Body.String())

	// 下一个账号给出回答：同一个响应里接着写，不重复写响应头。
	svc2 := newGeminiPeekService(1, 0, io.NopCloser(strings.NewReader(geminiPeekAnswerFrame)))
	_, err = svc2.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), chatStreamBody())
	require.NoError(t, err)
	require.Contains(t, rec.Body.String(), "Hello")
	require.Equal(t, http.StatusOK, rec.Code)
}

// 很快就判空：首拍之前就结束，保持原来的「什么都没写」，HTTP 状态码照旧。
func TestGeminiPeekKeepalive_FastEmptyWritesNothing(t *testing.T) {
	svc := newGeminiPeekService(1, 0, io.NopCloser(strings.NewReader(geminiEmptyStopStream)))
	c, rec := newGeminiEmptyTestContext("/v1/chat/completions")

	res, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), chatStreamBody())
	require.Nil(t, res)
	requireGeminiEmptyFailover(t, c, rec, err)
	require.False(t, GeminiPeekKeepaliveCommitted(c))
	time.Sleep(1200 * time.Millisecond)
	require.Zero(t, rec.Body.Len(), "keepalive must stop once the guard returns")
}

// 上游一直不给回答：到 gemini_peek_max_wait 按首字超时换号。
func TestGeminiPeekKeepalive_MaxWaitFailsOver(t *testing.T) {
	svc := newGeminiPeekService(1, 2, slowGeminiStream(geminiPeekThoughtFrame, 0, ""))
	c, _ := newGeminiEmptyTestContext("/v1/chat/completions")

	start := time.Now()
	res, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), chatStreamBody())
	require.Nil(t, res)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, GeminiFirstAnswerTimeoutReason, failoverErr.Reason)
	require.True(t, failoverErr.ShouldRetryNextAccount())
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, -1, GeminiPeekAdjustedWrittenSize(c))
}

// 非流式客户端不发保活。
func TestGeminiPeekKeepalive_NonStreamClientUnchanged(t *testing.T) {
	svc := newGeminiPeekService(1, 0, io.NopCloser(strings.NewReader(`{"candidates":[],"usageMetadata":{"promptTokenCount":0}}`)))
	c, rec := newGeminiEmptyTestContext("/v1/chat/completions")
	body := []byte(strings.Replace(geminiChatTestBody, "%s", "false", 1))

	res, err := svc.ForwardAsChatCompletions(context.Background(), c, geminiPoolModeAPIKeyAccount(), body)
	require.Nil(t, res)
	requireGeminiEmptyFailover(t, c, rec, err)
	_, installed := c.Get(geminiPeekWriterKey)
	require.False(t, installed)
}

func waitGeminiPeekCommitted(t *testing.T, c *gin.Context) {
	t.Helper()
	require.Eventually(t, func() bool { return GeminiPeekKeepaliveCommitted(c) }, 2*time.Second, 5*time.Millisecond)
}

// 提交之后写的 JSON 错误改成 SSE 帧：OpenAI / Gemini 格式直接 data 帧，Anthropic 格式带 event: error。
func TestGeminiPeekWriter_JSONAfterCommitBecomesSSEFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		body gin.H
		want string
	}{
		{"openai", gin.H{"error": gin.H{"type": "server_error", "message": "All available accounts exhausted"}}, "data: {\"error\":{\"message\":\"All available accounts exhausted\",\"type\":\"server_error\"}}\n\n"},
		{"anthropic", gin.H{"type": "error", "error": gin.H{"type": "api_error", "message": "boom"}}, "event: error\ndata: {\"error\":{\"message\":\"boom\",\"type\":\"api_error\"},\"type\":\"error\"}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
			w := geminiPeekWriterFor(c)
			w.startBeats(10 * time.Millisecond)
			waitGeminiPeekCommitted(t, c)
			w.stopBeats()

			c.JSON(http.StatusBadGateway, tc.body)
			require.Equal(t, http.StatusOK, rec.Code, "status is fixed once keepalive committed")
			require.True(t, strings.HasSuffix(rec.Body.String(), tc.want), "got %q", rec.Body.String())
			require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
			v, ok := c.Get(OpsStreamErrorKey)
			require.True(t, ok, "the in-stream failure is recorded for ops")
			require.NotNil(t, v)
		})
	}
}

// 提交之前 JSON 照常带状态码写出；SSE 帧不被改写。
func TestGeminiPeekWriter_PassThroughBeforeCommitAndForSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	geminiPeekWriterFor(c)
	c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "x"}})
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, `{"error":{"message":"x"}}`, rec.Body.String())

	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	w := geminiPeekWriterFor(c2)
	w.startBeats(10 * time.Millisecond)
	waitGeminiPeekCommitted(t, c2)
	_, _ = io.WriteString(c2.Writer, "data: {\"choices\":[]}\n\n")
	require.True(t, strings.HasSuffix(rec2.Body.String(), "data: {\"choices\":[]}\n\n"))
	require.Greater(t, GeminiPeekAdjustedWrittenSize(c2), 0)
}
