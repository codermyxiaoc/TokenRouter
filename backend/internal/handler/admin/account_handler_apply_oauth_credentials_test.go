package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/TokenFlux/TokenRouter/internal/service"
)

type applyOAuthTokenInvalidator struct {
	accounts []*service.Account
}

func (i *applyOAuthTokenInvalidator) InvalidateToken(ctx context.Context, account *service.Account) error {
	i.accounts = append(i.accounts, account)
	return nil
}

func TestAccountHandlerApplyOAuthCredentials_RejectsOpenAITierOverrideBeforeMutation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, value := range []string{"true", "false", `"true"`, "null"} {
		t.Run(value, func(t *testing.T) {
			adminSvc := newStubAdminService()
			adminSvc.accounts = []service.Account{{
				ID:          1,
				Platform:    service.PlatformOpenAI,
				Type:        service.AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "old-token"},
			}}
			invalidator := &applyOAuthTokenInvalidator{}
			handler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, invalidator)
			router := gin.New()
			router.POST("/accounts/:id/apply-oauth-credentials", handler.ApplyOAuthCredentials)
			body := `{"type":"oauth","credentials":{"access_token":"new-token"},"extra":{"openai_ignore_default_service_tier_downgrade":` + value + `,"account_uuid":"new-uuid"}}`
			req := httptest.NewRequest(http.MethodPost, "/accounts/1/apply-oauth-credentials", bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusBadRequest, w.Code)
			var result struct {
				Reason string `json:"reason"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.Equal(t, "OPENAI_TIER_OVERRIDE_INVALID", result.Reason)
			// 校验失败时保留旧凭据，也不能触发重新授权成功后的清理。
			require.Equal(t, "old-token", adminSvc.accounts[0].Credentials["access_token"])
			require.Nil(t, adminSvc.updateAccountInput)
			require.Empty(t, adminSvc.updateExtraCalls)
			require.Empty(t, adminSvc.clearAccountErrorIDs)
			require.Empty(t, invalidator.accounts)
		})
	}
}

func TestAccountHandlerApplyOAuthCredentials_MergesExtraAndInvalidatesToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adminSvc := newStubAdminService()
	invalidator := &applyOAuthTokenInvalidator{}
	handler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, invalidator)
	router := gin.New()
	router.POST("/api/v1/admin/accounts/:id/apply-oauth-credentials", handler.ApplyOAuthCredentials)

	payload := map[string]any{
		"type": "oauth",
		"credentials": map[string]any{
			"access_token": "new-access-token",
			"expires_at":   "1893456000",
		},
		"extra": map[string]any{
			"account_uuid": "new-account-uuid",
		},
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	req, err := http.NewRequest(http.MethodPost, "/api/v1/admin/accounts/3/apply-oauth-credentials", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.NotNil(t, adminSvc.updateAccountInput)
	require.Equal(t, service.AccountTypeOAuth, adminSvc.updateAccountInput.Type)
	require.Equal(t, "new-access-token", adminSvc.updateAccountInput.Credentials["access_token"])
	require.Nil(t, adminSvc.updateAccountInput.Extra, "凭据更新不应全量覆盖 Extra")
	require.Len(t, adminSvc.updateExtraCalls, 1)
	require.Equal(t, "new-account-uuid", adminSvc.updateExtraCalls[0]["account_uuid"])
	require.Equal(t, []int64{int64(3)}, adminSvc.clearAccountErrorIDs)
	require.Len(t, invalidator.accounts, 1)
	require.Equal(t, int64(3), invalidator.accounts[0].ID)
}
