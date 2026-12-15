package handler

import (
	"net/http/httptest"
	"testing"

	"github.com/TokenFlux/TokenRouter/internal/server/middleware"
	"github.com/TokenFlux/TokenRouter/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 验证上轮普通账号的放行不能延续到新载荷，旧的运维账号标签也不是选号证据。
func TestContentModerationAccountExclusionTurnAndSlot(t *testing.T) {
	settings := &contentModerationHandlerSettingRepo{values: map[string]string{
		service.SettingKeyRiskControlEnabled:      "true",
		service.SettingKeyContentModerationConfig: `{"enabled":true,"all_groups":true,"mode":"pre_block","blocked_keywords":["deny-test"],"keyword_blocking_mode":"keyword_only","account_exclusion_enabled":true,"excluded_account_ids":[4]}`,
	}}
	svc := service.NewContentModerationService(settings, &contentModerationHandlerTestRepo{}, nil, nil, nil, nil, nil)
	defer svc.Stop()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/responses", nil)
	setOpsSelectedAccount(c, 4, "openai")
	prepare := func(payload string) *service.ContentModerationAccountCheck {
		gate, d := prepareContentModeration(c, nil, svc, &service.APIKey{ID: 4}, middleware.AuthSubject{UserID: 4}, service.ContentModerationProtocolOpenAIResponses, "example", []byte(payload))
		require.Nil(t, d)
		require.NotNil(t, gate)
		return gate
	}
	first := prepare(`{"input":"ok"}`)
	require.Nil(t, selectedAccountBlock(c, first, 7, nil))
	next := prepare(`{"input":"deny-test"}`)
	released := 0
	release := func() { released++ }
	require.Nil(t, selectedAccountBlock(c, next, 4, release))
	require.Zero(t, released)
	require.NotNil(t, selectedAccountBlock(c, next, 7, release))
	require.Equal(t, 1, released)
	require.True(t, service.HasOpsClientBusinessLimited(c))
}
