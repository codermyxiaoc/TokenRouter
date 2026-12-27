//go:build unit

package service

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 模拟前一个账号仅写出保活注释。
func newKeepaliveOnlyChatContext(t *testing.T, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Header("Content-Type", "text/event-stream")
	n, err := io.WriteString(c.Writer, ":\n\n")
	require.NoError(t, err)
	recordOpenAIStreamKeepaliveBytes(c, n)
	return c, rec
}

func TestChatCompletionsErrorsAfterKeepaliveAreSSE(t *testing.T) {
	account := &Account{ID: 1, Platform: PlatformAntigravity, Type: AccountTypeOAuth}
	for name, write := range map[string]func(*gin.Context) error{
		"openai": func(c *gin.Context) error {
			writeChatCompletionsError(c, http.StatusBadRequest, "upstream_error", "boom")
			return nil
		},
		"gemini": func(c *gin.Context) error {
			return (&GeminiMessagesCompatService{}).writeChatCompletionsError(c, http.StatusBadRequest, "upstream_error", "boom")
		},
		"antigravity": func(c *gin.Context) error {
			return (&AntigravityGatewayService{}).writeAntigravityCompatError(c, http.StatusBadRequest, "upstream_error", "boom")
		},
		"antigravity mapped": func(c *gin.Context) error {
			return (&AntigravityGatewayService{}).writeMappedAntigravityCompatError(c, account, http.StatusBadRequest, "rid", []byte(`{"error":{"message":"boom"}}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, rec := newKeepaliveOnlyChatContext(t, nil)
			_ = write(c)
			require.True(t, strings.HasPrefix(rec.Body.String(), ":\n\ndata: {\"error\":{"), rec.Body.String())
			require.True(t, strings.HasSuffix(rec.Body.String(), "}\n\n"), rec.Body.String())
			require.Contains(t, rec.Body.String(), `"type":"upstream_error"`)
			require.True(t, IsResponseCommitted(c), "handler must not append a second error")

			plain := httptest.NewRecorder()
			pc, _ := gin.CreateTestContext(plain)
			pc.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			_ = write(pc)
			require.Equal(t, http.StatusBadRequest, plain.Code)
			require.True(t, strings.HasPrefix(plain.Body.String(), "{"), plain.Body.String())
		})
	}
}
