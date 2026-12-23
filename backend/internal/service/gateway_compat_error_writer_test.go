//go:build unit

package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 沿用上游的两条心跳后错误回写用例。
func TestGatewayCompatErrorWriters_EmitSSEFramesWhenStreamAlreadyCommitted(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("chat_completions_error_writer_after_keepalive", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.WriteHeader(http.StatusOK)
		_, _ = c.Writer.Write([]byte(": keepalive\n\n"))

		writeGatewayCCError(c, http.StatusBadRequest, "invalid_request_error", "Output blocked by content filtering policy")

		require.Equal(t, http.StatusOK, rec.Code)
		out := rec.Body.String()
		require.Contains(t, out, "data: {")
		require.Contains(t, out, `"invalid_request_error"`)
		require.Contains(t, out, "Output blocked by content filtering policy")
	})

	t.Run("responses_error_writer_after_keepalive", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.WriteHeader(http.StatusOK)
		_, _ = c.Writer.Write([]byte(": keepalive\n\n"))

		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", "Request blocked by safeguards")

		require.Equal(t, http.StatusOK, rec.Code)
		out := rec.Body.String()
		require.Contains(t, out, "event: response.failed\ndata: {")
		require.Contains(t, out, `"invalid_request_error"`)
		require.Contains(t, out, "Request blocked by safeguards")
	})
}

// 未发生心跳时保留 HTTP 状态和原始 JSON，避免将普通请求错误改为流事件。
func TestGatewayCompatErrorWriters_UncommittedJSON(t *testing.T) {
	for _, tc := range []struct {
		path, field string
		write       func(*gin.Context, int, string, string)
	}{
		{"/v1/chat/completions", "type", writeGatewayCCError},
		{"/v1/responses", "code", writeResponsesError},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
			tc.write(c, http.StatusBadRequest, "invalid_request_error", "bad request")
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.JSONEq(t, "{\"error\":{\""+tc.field+"\":\"invalid_request_error\",\"message\":\"bad request\"}}", rec.Body.String())
			require.True(t, IsResponseCommitted(c))
			_, marked := GetOpsStreamError(c)
			require.False(t, marked)
		})
	}
}

// 流一旦已发出，原本的逻辑状态应保存在运维上下文，正文中的换行不能生成额外事件。
func TestGatewayCompatErrorWriters_StreamStatusAndSingleFrame(t *testing.T) {
	for _, tc := range []struct {
		path, prefix, errorPath string
		write                   func(*gin.Context, int, string, string)
	}{
		{"/v1/chat/completions", "data: ", "error.message", writeGatewayCCError},
		{"/v1/responses", "event: response.failed\ndata: ", "response.error.message", writeResponsesError},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
			c.Header("Content-Type", "text/event-stream; charset=utf-8")
			const heartbeat = ": keepalive\n\n"
			const message = "rate limit\nsecond line"
			_, err := c.Writer.Write([]byte(heartbeat))
			require.NoError(t, err)
			tc.write(c, http.StatusTooManyRequests, "rate_limit_error", message)
			require.True(t, rec.Flushed)
			require.Equal(t, http.StatusOK, rec.Code)
			require.True(t, IsResponseCommitted(c))
			mark, ok := GetOpsStreamError(c)
			require.True(t, ok)
			require.Equal(t, http.StatusTooManyRequests, mark.IntendedStatus)
			frame := strings.TrimPrefix(rec.Body.String(), heartbeat)
			require.Equal(t, 1, strings.Count(frame, "\n\n"))
			require.True(t, strings.HasPrefix(frame, tc.prefix))
			body := strings.TrimPrefix(frame, tc.prefix)
			require.True(t, gjson.Valid(body))
			require.Equal(t, message, gjson.Get(body, tc.errorPath).String())
			if tc.path == "/v1/responses" {
				require.Equal(t, "0", gjson.Get(body, "sequence_number").Raw)
				require.Equal(t, "failed", gjson.Get(body, "response.status").String())
				require.True(t, strings.HasPrefix(gjson.Get(body, "response.id").String(), "resp_"))
				require.Positive(t, gjson.Get(body, "response.created_at").Int())
			}
		})
	}
}
