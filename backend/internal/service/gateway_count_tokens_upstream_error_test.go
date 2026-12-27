//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/config"
	"github.com/TokenFlux/TokenRouter/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestForwardCountTokens_UpstreamErrorResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const invalidField = `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.custom.strict: Input should be a valid boolean"},"request_id":"req_1"}`
	const creditBalance = `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`
	gatewayError := func(message string) string {
		return `{"error":{"message":"` + message + `","type":"upstream_error"},"type":"error"}`
	}
	tests := []struct {
		name             string
		status           int
		upstream         string
		rule             *model.ErrorPassthroughRule
		customErrorCodes []any
		wantStatus       int
		want             string
	}{
		{
			name:       "400 about the request",
			status:     http.StatusBadRequest,
			upstream:   invalidField,
			wantStatus: http.StatusBadRequest,
			want:       `{"error":{"message":"tools.0.custom.strict: Input should be a valid boolean","type":"invalid_request_error"},"type":"error"}`,
		},
		{
			name:       "400 matching an error passthrough rule",
			status:     http.StatusBadRequest,
			upstream:   invalidField,
			rule:       newNonFailoverPassthroughRule(http.StatusBadRequest, "valid boolean", http.StatusTeapot, "Check your tools"),
			wantStatus: http.StatusTeapot,
			want:       gatewayError("Check your tools"),
		},
		{
			name:       "400 about the account",
			status:     http.StatusBadRequest,
			upstream:   creditBalance,
			wantStatus: http.StatusBadRequest,
			want:       gatewayError("Upstream request failed"),
		},
		{
			name:       "400 about the account matching an error passthrough rule",
			status:     http.StatusBadRequest,
			upstream:   creditBalance,
			rule:       newNonFailoverPassthroughRule(http.StatusBadRequest, "credit balance", http.StatusTeapot, "Try another model"),
			wantStatus: http.StatusTeapot,
			want:       gatewayError("Try another model"),
		},
		{
			name:             "400 outside the account's custom error codes",
			status:           http.StatusBadRequest,
			upstream:         invalidField,
			customErrorCodes: []any{float64(http.StatusUnauthorized)},
			wantStatus:       http.StatusInternalServerError,
			want:             gatewayError("Upstream gateway error"),
		},
		{
			name:       "400 without an error message",
			status:     http.StatusBadRequest,
			upstream:   "<html>400 Bad Request</html>",
			wantStatus: http.StatusBadRequest,
			want:       gatewayError("Upstream request failed"),
		},
		{
			name:       "429",
			status:     http.StatusTooManyRequests,
			upstream:   `{"type":"error","error":{"type":"rate_limit_error","message":"upstream words"}}`,
			wantStatus: http.StatusTooManyRequests,
			want:       gatewayError("Rate limit exceeded"),
		},
	}
	for route, passthrough := range map[string]bool{"ordinary": false, "api key passthrough": true} {
		for _, tt := range tests {
			t.Run(route+"/"+tt.name, func(t *testing.T) {
				account := newAnthropicAPIKeyAccountForTest()
				account.Extra["anthropic_passthrough"] = passthrough
				if tt.customErrorCodes != nil {
					account.Credentials["custom_error_codes_enabled"] = true
					account.Credentials["custom_error_codes"] = tt.customErrorCodes
				}
				parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
				require.NoError(t, err)
				cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
				svc := &GatewayService{
					cfg:                  cfg,
					responseHeaderFilter: compileResponseHeaderFilter(cfg),
					httpUpstream: &anthropicHTTPUpstreamRecorder{resp: &http.Response{
						StatusCode: tt.status,
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader(tt.upstream)),
					}},
					rateLimitService: NewRateLimitService(&rateLimitAccountRepoStub{}, nil, cfg, nil, nil),
					settingService:   NewSettingService(&gatewayTTLSettingRepo{}, cfg),
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
				if tt.rule != nil {
					rules := &ErrorPassthroughService{}
					rules.setLocalCache([]*model.ErrorPassthroughRule{tt.rule})
					BindErrorPassthroughService(c, rules)
				}

				err = svc.ForwardCountTokens(context.Background(), c, account, parsed)
				require.Error(t, err)
				// 账号隔离和 429 必须保留本项目的故障转移策略，交由 handler 统一返回错误。
				if tt.status == http.StatusTooManyRequests || tt.upstream == creditBalance {
					var failover *UpstreamFailoverError
					require.ErrorAs(t, err, &failover)
					require.Equal(t, tt.status, failover.StatusCode)
					require.Empty(t, rec.Body.String())
					return
				}
				require.Equal(t, tt.wantStatus, rec.Code)
				require.Equal(t, tt.want, rec.Body.String())
			})
		}
	}
}

// 校验信息可以帮助客户端修正请求，但不能暴露账号信息和原始上游诊断字段。
func TestCountTokensErrorMasksUpstreamCredentials(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", nil)
	account := &Account{Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sample-key-abcdef", "base_url": "https://upstream.internal"}}
	(&GatewayService{}).countTokensUpstreamError(c, account, http.StatusBadRequest, []byte(`{"error":{"type":"invalid_request_error","message":"tools.0 is invalid at upstream.internal (sample-key-abcdef)"},"debug":"omit-me"}`), false, "fallback")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "tools.0")
	for _, secret := range []string{"upstream.internal", "sample-key-abcdef", "omit-me"} {
		require.NotContains(t, rec.Body.String(), secret)
	}
}
