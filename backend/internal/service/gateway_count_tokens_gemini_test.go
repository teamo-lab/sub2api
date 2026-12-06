package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestForwardCountTokensGeminiAccountReturnsNotFoundWithoutUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
	account := &Account{ID: 8, Platform: PlatformGemini, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "google-secret-key"}}
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"my-model","messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
	require.NoError(t, err)

	require.NoError(t, (&GatewayService{}).ForwardCountTokens(context.Background(), c, account, parsed))
	require.Equal(t, http.StatusNotFound, rec.Code)
}
