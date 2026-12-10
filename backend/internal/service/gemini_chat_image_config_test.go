//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGeminiChatImageConfigFromBody(t *testing.T) {
	tests := []struct {
		name string
		body string
		want map[string]any
	}{
		{
			name: "extra_body google image_config (Gemini OpenAI compat / new-api)",
			body: `{"model":"gemini-nano-banana-3","extra_body":{"google":{"image_config":{"image_size":"8k","aspect_ratio":"16:9","background":"TRANSPARENT","task":"UPSCALE"}}}}`,
			want: map[string]any{"imageSize": "8K", "aspectRatio": "16:9", "background": "TRANSPARENT", "task": "UPSCALE"},
		},
		{
			name: "extra_body google generation_config image_config (TeamoRouter docs)",
			body: `{"extra_body":{"google":{"generation_config":{"image_config":{"image_size":"2K"}}}}}`,
			want: map[string]any{"imageSize": "2K"},
		},
		{
			name: "top-level google merged by OpenAI SDK, camelCase keys",
			body: `{"google":{"image_config":{"imageSize":"4K","aspectRatio":"9:16"}}}`,
			want: map[string]any{"imageSize": "4K", "aspectRatio": "9:16"},
		},
		{
			name: "SDK-merged google generation_config image_config",
			body: `{"google":{"generation_config":{"image_config":{"image_size":"8K"}}}}`,
			want: map[string]any{"imageSize": "8K"},
		},
		{
			name: "OpenAI-style image_size values are dropped, other fields kept",
			body: `{"extra_body":{"google":{"image_config":{"image_size":"auto","aspect_ratio":"1:1"}}}}`,
			want: map[string]any{"aspectRatio": "1:1"},
		},
		{
			name: "WxH image_size alone is dropped",
			body: `{"extra_body":{"google":{"image_config":{"image_size":"1024x1024"}}}}`,
			want: nil,
		},
		{
			name: "unknown aspect_ratio / background / task values are dropped",
			body: `{"extra_body":{"google":{"image_config":{"image_size":"2K","aspect_ratio":"16x9","background":"white","task":"enhance"}}}}`,
			want: map[string]any{"imageSize": "2K"},
		},
		{
			name: "background and task are normalized to upper case",
			body: `{"extra_body":{"google":{"image_config":{"background":"transparent","task":"svg_layering"}}}}`,
			want: map[string]any{"background": "TRANSPARENT", "task": "SVG_LAYERING"},
		},
		{
			name: "512 is a Gemini size",
			body: `{"image_config":{"image_size":"512"}}`,
			want: map[string]any{"imageSize": "512"},
		},
		{
			name: "top-level image_config",
			body: `{"image_config":{"aspect_ratio":"21:9"}}`,
			want: map[string]any{"aspectRatio": "21:9"},
		},
		{
			name: "first non-empty location wins",
			body: `{"extra_body":{"google":{"image_config":{"image_size":"4K"}}},"image_config":{"image_size":"1K"}}`,
			want: map[string]any{"imageSize": "4K"},
		},
		{
			name: "empty or non-string values are ignored",
			body: `{"extra_body":{"google":{"image_config":{"image_size":"","aspect_ratio":3}}}}`,
			want: nil,
		},
		{name: "no image config", body: `{"model":"x","messages":[]}`, want: nil},
		{name: "invalid json", body: `{`, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := geminiChatImageConfigFromBody([]byte(tt.body))
			if tt.want == nil {
				require.Nil(t, got)
				return
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestApplyGeminiChatImageConfig(t *testing.T) {
	chatBody := []byte(`{"model":"gemini-nano-banana-3","extra_body":{"google":{"image_config":{"image_size":"8K","aspect_ratio":"16:9"}}}}`)

	t.Run("adds imageConfig and returns billing size", func(t *testing.T) {
		geminiReq := []byte(`{"contents":[{"role":"user","parts":[{"text":"apple"}]}],"generationConfig":{"temperature":1}}`)
		out, size := applyGeminiChatImageConfig(geminiReq, chatBody, &geminiOpenAICompatClient{originalBody: chatBody})
		require.Equal(t, "8K", size)
		require.Equal(t, "8K", gjson.GetBytes(out, "generationConfig.imageConfig.imageSize").String())
		require.Equal(t, "16:9", gjson.GetBytes(out, "generationConfig.imageConfig.aspectRatio").String())
		require.Equal(t, float64(1), gjson.GetBytes(out, "generationConfig.temperature").Float())
	})

	t.Run("keeps existing imageConfig fields", func(t *testing.T) {
		geminiReq := []byte(`{"contents":[],"generationConfig":{"imageConfig":{"imageSize":"2K"}}}`)
		out, size := applyGeminiChatImageConfig(geminiReq, chatBody, &geminiOpenAICompatClient{originalBody: chatBody})
		require.Equal(t, "2K", size)
		require.Equal(t, "2K", gjson.GetBytes(out, "generationConfig.imageConfig.imageSize").String())
		require.Equal(t, "16:9", gjson.GetBytes(out, "generationConfig.imageConfig.aspectRatio").String())
	})

	t.Run("images API client is left alone", func(t *testing.T) {
		geminiReq := []byte(`{"contents":[]}`)
		out, size := applyGeminiChatImageConfig(geminiReq, chatBody, &geminiOpenAICompatClient{originalBody: chatBody, images: &geminiImagesCollector{}})
		require.Equal(t, "", size)
		require.JSONEq(t, string(geminiReq), string(out))
	})

	t.Run("no image config leaves request unchanged", func(t *testing.T) {
		geminiReq := []byte(`{"contents":[]}`)
		plain := []byte(`{"model":"gemini-nano-banana-3","messages":[]}`)
		out, size := applyGeminiChatImageConfig(geminiReq, plain, &geminiOpenAICompatClient{originalBody: plain})
		require.Equal(t, "", size)
		require.Equal(t, string(geminiReq), string(out))
	})
}

// chat 客户端要 8K 的 nano-banana-3：上游请求带 imageConfig，结果按回来的图计费、档位 8K。
func TestGeminiForwardAsChatCompletions_ImageConfigAndObservedImageBilling(t *testing.T) {
	imageResp := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/jpeg","data":"SU1BR0U="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":11340}}`
	body := `{"model":"gemini-nano-banana-3","messages":[{"role":"user","content":"a red apple"}],"extra_body":{"google":{"image_config":{"image_size":"8K","aspect_ratio":"16:9"}}}}`

	t.Run("non-stream", func(t *testing.T) {
		svc, stub, account := newGeminiPicksTestService(imageResp, "application/json")
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
		result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		sent, err := io.ReadAll(stub.lastReq.Body)
		require.NoError(t, err)
		require.Equal(t, "8K", gjson.GetBytes(sent, "generationConfig.imageConfig.imageSize").String(), string(sent))
		require.Equal(t, "16:9", gjson.GetBytes(sent, "generationConfig.imageConfig.aspectRatio").String(), string(sent))
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, "8K", result.ImageSize)
	})

	t.Run("stream", func(t *testing.T) {
		svc, _, account := newGeminiPicksTestService("data: "+imageResp+"\n\n", "text/event-stream")
		streamBody := strings.Replace(body, `"model":`, `"stream":true,"model":`, 1)
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(streamBody)))
		result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(streamBody))
		require.NoError(t, err)
		require.Equal(t, 1, result.ImageCount)
		require.Equal(t, "8K", result.ImageSize)
	})

	t.Run("text-only answer from an image model is not billed as an image", func(t *testing.T) {
		svc, _, account := newGeminiPicksTestService(
			`{"candidates":[{"content":{"parts":[{"text":"Hello!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3}}`,
			"application/json")
		plain := `{"model":"gemini-nano-banana-3","messages":[{"role":"user","content":"hi"}]}`
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(plain)))
		result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(plain))
		require.NoError(t, err)
		require.Equal(t, 0, result.ImageCount)
	})
}

// Gemini 不带尺寸默认出 1K，计费也按 1K；"512" 小图档按 1K；8K 认得出来。
func TestGeminiImageBillingTier(t *testing.T) {
	cases := map[string]string{
		"":     "1K",
		"   ":  "1K",
		"auto": "1K",
		"3K":   "1K",
		"512":  "1K",
		"1K":   "1K",
		"2k":   "2K",
		"4K":   "4K",
		"8K":   "8K",
	}
	for in, want := range cases {
		require.Equal(t, want, geminiImageBillingTier(in), in)
	}
}
