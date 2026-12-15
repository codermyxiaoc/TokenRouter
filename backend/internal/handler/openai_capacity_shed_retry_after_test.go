//go:build unit

package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func capacityShedSSEOverloadResponse(retryAfterSec string) *http.Response {
	stream := fmt.Sprintf(
		"event: response.created\n"+
			"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_shed\"}}\n\n"+
			"event: error\n"+
			"data: {\"type\":\"error\",\"error\":{\"type\":\"service_unavailable_error\",\"code\":\"server_is_overloaded\",\"message\":\"Our servers are currently overloaded. Please try again later.\",\"headers\":{\"retry-after\":%q}}}\n\n",
		retryAfterSec,
	)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(bytes.NewBufferString(stream)),
	}
}

func capacityShedHTTPOverloadResponse(retryAfterMs string) *http.Response {
	h := http.Header{"Content-Type": []string{"application/json"}}
	if retryAfterMs != "" {
		h.Set("Retry-After-Ms", retryAfterMs)
	}
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     h,
		Body: io.NopCloser(bytes.NewBufferString(
			`{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`,
		)),
	}
}

func TestOpenAIGatewayHandlerResponses_LongOverloadRetryAfterSwitchesImmediately(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := capacityShedFixture(capacityShedSSEOverloadResponse("315"), capacityShedSuccess())
	handler := newOpenAIResponsesFailoverTestHandler(t, upstream)
	c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())

	handler.Responses(c)

	accountIDs := upstream.callIDs()
	require.Equal(t, []int64{1, 2}, accountIDs)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "completed", gjson.GetBytes(rec.Body.Bytes(), "status").String())
}

func TestOpenAIGatewayHandlerResponses_ShortOverloadRetryAfterRetriesSameAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := capacityShedFixture(capacityShedHTTPOverloadResponse("10"), capacityShedSuccess())
	handler := newOpenAIResponsesFailoverTestHandler(t, upstream)
	c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())

	handler.Responses(c)

	accountIDs := upstream.callIDs()
	require.Equal(t, []int64{1, 1}, accountIDs)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestOpenAIGatewayHandlerResponses_AllAccountsLongOverloadFailsFast503(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := capacityShedFixture(
		capacityShedSSEOverloadResponse("315"),
		capacityShedSSEOverloadResponse("335"),
	)
	handler := newOpenAIResponsesFailoverTestHandler(t, upstream)
	c, rec := newOpenAIResponsesFailoverTestContext(t, context.Background())

	handler.Responses(c)

	accountIDs := upstream.callIDs()
	require.Equal(t, []int64{1, 2}, accountIDs)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "servers are currently overloaded")
}

// 共用已经记录账号顺序的可控上游，验证真实 HTTP 及 SSE 请求的重试决策。
func capacityShedFixture(responses ...*http.Response) *openAIPassthroughKeepaliveUpstream {
	return &openAIPassthroughKeepaliveUpstream{responses: responses}
}

func capacityShedSuccess() *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(`{"id":"resp_ok","status":"completed","model":"gpt-5.1","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":2}}`))}
}
