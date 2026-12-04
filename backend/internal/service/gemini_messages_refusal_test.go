//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGeminiMessagesForwardRefusal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tool := `{"functionCall":{"name":"lookup","args":{}}}`
	for _, reason := range []string{"SAFETY", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "IMAGE_SAFETY", "RECITATION", "prompt block", "STOP", "MAX_TOKENS"} {
		for _, mode := range []string{"stream", "nonstream", "collected"} {
			t.Run(mode+"/"+reason, func(t *testing.T) {
				part, want := tool, "refusal"
				switch reason {
				case "STOP":
					want = "tool_use"
				case "MAX_TOKENS":
					part, want = `{"text":"partial"}`, "max_tokens"
				}
				frame := fmt.Sprintf(`{"candidates":[{"content":{"parts":[%s]},"finishReason":%q}]}`, part, reason)
				if reason == "prompt block" {
					frame = `{"promptFeedback":{"blockReason":"SAFETY"}}`
				}
				payload, contentType := frame, "application/json"
				account := &Account{ID: 1, Platform: PlatformGemini, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test"}}
				if mode != "nonstream" {
					contentType = "text/event-stream"
					payload = "data: " + frame + "\n\ndata: {\"usageMetadata\":{\"promptTokenCount\":9}}\n\ndata: [DONE]\n\n"
				}
				if mode == "collected" {
					account.Type = AccountTypeOAuth
					account.Credentials = map[string]any{"access_token": "test", "project_id": "test"}
				}
				upstream := &geminiCompatHTTPUpstreamStub{response: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(payload))}}
				svc := &GeminiMessagesCompatService{httpUpstream: upstream, tokenProvider: &GeminiTokenProvider{}, cfg: &config.Config{}}
				rec := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(rec)
				body := fmt.Sprintf(`{"model":"gemini-2.5-flash","stream":%t,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, mode == "stream")
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				result, err := svc.Forward(context.Background(), ctx, account, []byte(body))
				require.NoError(t, err)
				require.Equal(t, 1, upstream.calls)
				require.Equal(t, http.StatusOK, rec.Code)
				require.Contains(t, rec.Body.String(), `"stop_reason":"`+want+`"`)
				if mode != "nonstream" {
					require.Equal(t, 9, result.Usage.InputTokens)
				}
			})
		}
	}
}
