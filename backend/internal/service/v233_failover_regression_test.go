//go:build unit

package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 组内故障转移、池模式和智能路由必须一致地把内容拒绝留在当前请求。
func TestV233PolicyRefusalIsRequestScoped(t *testing.T) {
	account := &Account{ID: 33, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"pool_mode": true}}
	svc := &OpenAIGatewayService{}
	body := []byte(`{"error":{"code":"content_policy_violation","message":"Content policy violation"}}`)
	const status = http.StatusForbidden
	require.True(t, account.IsPoolModeRetryableStatus(status))
	require.False(t, svc.shouldFailoverTextHTTPResponse(t.Context(), account, status, "", body))
	require.False(t, shouldFailoverOpenAIPassthroughResponse(account, status, body))
	require.True(t, detectOpenAIWSHTTPBridgeRequestScopedError(account, status, "", body))

	for _, mode := range []string{"responses", "passthrough", "chat_messages"} {
		t.Run(mode, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}
			var err error
			switch mode {
			case "responses":
				_, err = svc.handleErrorResponse(t.Context(), resp, c, account, nil)
			case "passthrough":
				err = svc.handleErrorResponsePassthrough(t.Context(), resp, c, account, nil, body)
			case "chat_messages":
				require.Nil(t, svc.failoverOpenAIUpstreamHTTPError(t.Context(), c, account, resp, body, "", "gpt-5.4"))
				_, err = svc.handleCompatErrorResponse(resp, c, account, writeOpenAIJSONOrCommittedSSEError, nil)
			}
			require.Error(t, err)
			var retry *UpstreamFailoverError
			require.NotErrorAs(t, err, &retry)
			require.Equal(t, status, rec.Code)
			require.True(t, IsOpsRequestScopedError(c))
			require.Nil(t, GetOpsCyberPolicy(c))
		})
	}
}

// 账号权限、配额和真实服务故障保留原有恢复能力。
func TestV233AccountFailuresStillRecover(t *testing.T) {
	account := &Account{ID: 33, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"pool_mode": true}}
	svc := &OpenAIGatewayService{}
	for _, tc := range []struct {
		status int
		body   string
	}{
		{403, `{"error":{"type":"policy_error","message":"Organization policy denies this IP address"}}`},
		{429, `{"error":{"code":"usage_limit_reached","message":"Quota exhausted"}}`},
		{503, `{"error":{"type":"server_error","message":"Service unavailable"}}`},
	} {
		body := []byte(tc.body)
		require.True(t, svc.shouldFailoverTextHTTPResponse(t.Context(), account, tc.status, "", body), tc.body)
		require.True(t, shouldFailoverOpenAIPassthroughResponse(account, tc.status, body), tc.body)
		require.False(t, detectOpenAIWSHTTPBridgeRequestScopedError(account, tc.status, "", body), tc.body)
	}
}

// 流内明确拒答不能变成 502 账号故障，亦不能命中管理员针对 403 的账号停调规则。
func TestV233StreamRefusalDoesNotDisableAccount(t *testing.T) {
	account := &Account{ID: 33, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(403), float64(502)}}}
	svc := &OpenAIGatewayService{}
	body := []byte(`{"type":"response.failed","response":{"error":{"type":"refusal","code":"refusal","message":"Request declined"}}}`)
	require.False(t, openAIStreamFailedEventShouldFailover(body, "Request declined"))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	_, disabled := svc.handleOpenAIStreamTerminalAccountSideEffects(c, account, body, "Request declined", nil, "gpt-5.4")
	require.False(t, disabled)
	require.True(t, IsOpsRequestScopedError(c))
	_, decision := svc.applyOpenAIStreamFailedAccountPolicy(t.Context(), account, "gpt-5.4", nil, body, "Request declined")
	require.Equal(t, ErrorPolicyNone, decision.Policy)
	require.False(t, decision.StopScheduling)
}

// 兼容接口在组内已终止时，还须向智能选组器标记当前请求的终态。
func TestV233BridgeStreamRefusalStopsSmartRouting(t *testing.T) {
	svc := &OpenAIGatewayService{}
	account := &Account{ID: 33, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	body := []byte(`{"type":"response.failed","response":{"error":{"status_code":403,"code":"content_policy_violation","message":"Content policy violation"}}}`)
	for _, kind := range []string{"http_error", "stream_error_recovered"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		svc.recordOpenAIStreamUpstreamError(c, account, false, "request-33", kind, body, "Content policy violation")
		require.Equal(t, kind == "http_error", IsOpsRequestScopedError(c), kind)
	}
}

// 渠道对请求的明确拒绝仅适用于 HTTP 400 的标准错误码，不扩大审核记录和重试范围。
func TestV233RequestFilteredStopsAtOriginalGroup(t *testing.T) {
	account := &Account{ID: 33, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"pool_mode": true, "pool_mode_retry_status_codes": []any{float64(400)},
	}}
	const payload = `{"error":{"code":"request_filtered","message":"Request filtered"}}`
	body := []byte(payload)
	require.True(t, isOpenAIRequestPolicyRefusal(http.StatusBadRequest, body))
	require.False(t, isOpenAIRequestPolicyRefusal(http.StatusBadRequest, []byte(`{"error":{"message":"request_filtered"}}`)))
	require.False(t, isOpenAIRequestPolicyRefusal(http.StatusServiceUnavailable, body))
	hit, _, _, _, _ := DetectOpenAIUpstreamSafetyRefusal(http.StatusBadRequest, body)
	require.False(t, hit)
	require.False(t, shouldFailoverOpenAIPassthroughResponse(account, http.StatusBadRequest, body))
	svc := &OpenAIGatewayService{}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(payload))}
	_, err := svc.handleErrorResponse(t.Context(), resp, c, account, nil)
	require.Error(t, err)
	var retry *UpstreamFailoverError
	require.NotErrorAs(t, err, &retry)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "request_filtered")
	require.True(t, IsOpsRequestScopedError(c))
}
